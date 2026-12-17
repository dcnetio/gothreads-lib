package net

import (
	"context"
	"errors"
	"fmt"
	nnet "net"
	"strings"
	"sync"
	"time"

	"github.com/dcnetio/gothreads-lib/cbor"
	core "github.com/dcnetio/gothreads-lib/core/net"
	"github.com/dcnetio/gothreads-lib/core/thread"
	sym "github.com/dcnetio/gothreads-lib/crypto/symmetric"
	"github.com/dcnetio/gothreads-lib/logstore/lstoreds"
	pb "github.com/dcnetio/gothreads-lib/net/pb"
	"github.com/gogo/status"
	"github.com/ipfs/go-cid"
	gostream "github.com/libp2p/go-libp2p-gostream"
	"github.com/libp2p/go-libp2p/core/peer"
	pstore "github.com/libp2p/go-libp2p/core/peerstore"
	ma "github.com/multiformats/go-multiaddr"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/metadata"
	grpcstatus "google.golang.org/grpc/status"
)

var (
	// DialTimeout is the max time duration to wait when dialing a peer.
	DialTimeout = time.Second * 20
	PushTimeout = time.Second * 20
	PullTimeout = time.Second * 20
)

// getLogs in a thread.
func (s *server) getLogs(ctx context.Context, id thread.ID, pid peer.ID) ([]thread.LogInfo, error) {
	sk, err := s.net.store.ServiceKey(id)
	if err != nil {
		return nil, err
	}
	if sk == nil {
		return nil, fmt.Errorf("a service-key is required to request logs")
	}

	body := &pb.GetLogsRequest_Body{
		ThreadID:   &pb.ProtoThreadID{ID: id},
		ServiceKey: &pb.ProtoKey{Key: sk},
	}
	req := &pb.GetLogsRequest{
		Body: body,
	}

	log.Debugf("getting %s logs from %s...", id, pid)

	client, err := s.dialContext(ctx, pid)
	if err != nil {
		return nil, err
	}
	cctx, cancel := context.WithTimeout(ctx, PullTimeout)
	defer cancel()
	reply, err := client.GetLogs(cctx, req)
	if err != nil {
		log.Warnf("get logs from %s failed: %s", pid, err)
		return nil, err
	}

	log.Debugf("received %d logs from %s", len(reply.Logs), pid)

	lgs := make([]thread.LogInfo, len(reply.Logs))
	for i, l := range reply.Logs {
		lgs[i] = logFromProto(l)
	}

	return lgs, nil
}

// pushLog to a peer.
func (s *server) pushLog(ctx context.Context, id thread.ID, lg thread.LogInfo, pid peer.ID, sk *sym.Key, rk *sym.Key) error {
	body := &pb.PushLogRequest_Body{
		ThreadID: &pb.ProtoThreadID{ID: id},
		Log:      logToProto(lg),
	}
	if sk != nil {
		body.ServiceKey = &pb.ProtoKey{Key: sk}
	}
	if rk != nil {
		body.ReadKey = &pb.ProtoKey{Key: rk}
	}
	lreq := &pb.PushLogRequest{
		Body: body,
	}

	log.Debugf("pushing log %s to %s...", lg.ID, pid)

	client, err := s.dialContext(ctx, pid)
	if err != nil {
		return fmt.Errorf("dial %s failed: %w", pid, err)
	}
	cctx, cancel := context.WithTimeout(ctx, PushTimeout)
	defer cancel()
	_, err = client.PushLog(cctx, lreq)
	if err != nil {
		return fmt.Errorf("push log to %s failed: %w", pid, err)
	}
	return err
}

// getRecords from specified peers.
func (s *server) getRecords(
	ctx context.Context,
	peers []peer.ID,
	tid thread.ID,
	offsets map[peer.ID]thread.Head,
	limit uint,
	targets pullTargets,
) (map[peer.ID]peerRecords, error) {
	req, sk, err := s.buildGetRecordsRequest(tid, offsets, limit, targets)
	if err != nil {
		return nil, err
	}

	var (
		collector = newRecordCollector()
		wait      sync.WaitGroup
		mutex     sync.Mutex
		failures  []error
		succeeded int
	)
	slots := make(chan struct{}, 8)
	seen := make(map[peer.ID]struct{}, len(peers))
peersLoop:
	for _, pid := range peers {
		if _, exists := seen[pid]; exists {
			continue
		}
		seen[pid] = struct{}{}
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			break peersLoop
		}
		wait.Add(1)
		go func(pid peer.ID) {
			defer wait.Done()
			defer func() { <-slots }()
			err := s.net.queueGetRecords.Call(pid, tid, func(_ context.Context, pid peer.ID, tid thread.ID) error {
				records, err := s.getRecordsFromPeer(ctx, tid, pid, req, sk, targets)
				if err != nil {
					return err
				}
				for lid, rs := range records {
					collector.UpdateHeadCounter(lid, rs.counter)
					if !rs.advertised {
						collector.markLegacy(lid)
					}
					for _, tip := range rs.tips {
						collector.expect(lid, tip)
					}
					for _, record := range rs.records {
						collector.Store(lid, record)
					}
				}
				mutex.Lock()
				succeeded++
				mutex.Unlock()
				return nil
			})
			if err != nil {
				mutex.Lock()
				failures = append(failures, err)
				mutex.Unlock()
			}
		}(pid)
	}
	wait.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if succeeded == 0 && len(failures) > 0 {
		return nil, errors.Join(failures...)
	}
	return collector.List()
}

func (s *server) buildGetRecordsRequest(
	tid thread.ID,
	offsets map[peer.ID]thread.Head,
	limit uint,
	targets pullTargets,
) (req *pb.GetRecordsRequest, serviceKey *sym.Key, err error) {
	serviceKey, err = s.net.store.ServiceKey(tid)
	if err != nil {
		err = fmt.Errorf("obtaining service key: %w", err)
		return
	} else if serviceKey == nil {
		err = errors.New("a service-key is required to request records")
		return
	}

	var pblgs = make([]*pb.GetRecordsRequest_Body_LogEntry, 0, len(offsets))
	for lid, offset := range offsets {
		// The protocol treats an omitted log or a zero limit as a request
		// for a default page. Minimize replies for logs already completed.
		pageLimit := limit
		if _, active := targets[lid]; targets != nil && !active {
			pageLimit = 1
		}
		pblgs = append(pblgs, &pb.GetRecordsRequest_Body_LogEntry{
			LogID:   &pb.ProtoPeerID{ID: lid},
			Offset:  &pb.ProtoCid{Cid: offset.ID},
			Limit:   int32(pageLimit),
			Counter: offset.Counter,
		})
	}

	body := &pb.GetRecordsRequest_Body{
		ThreadID:   &pb.ProtoThreadID{ID: tid},
		ServiceKey: &pb.ProtoKey{Key: serviceKey},
		Logs:       pblgs,
	}

	req = &pb.GetRecordsRequest{
		Body: body,
	}
	return
}

type peerRecords struct {
	records    []core.Record
	counter    int64
	tips       []cid.Cid // advertised heads still beyond this page
	advertised bool      // distinguish a complete page from legacy replies without a head
}

// Send GetRecords request to a certain peer.
func (s *server) getRecordsFromPeer(
	ctx context.Context,
	tid thread.ID,
	pid peer.ID,
	req *pb.GetRecordsRequest,
	serviceKey *sym.Key,
	targets pullTargets,
) (map[peer.ID]peerRecords, error) {
	log.Debugf("getting records from %s...", pid)
	client, err := s.dialContext(ctx, pid)
	if err != nil {
		return nil, fmt.Errorf("dial %s failed: %w", pid, err)
	}

	recs := make(map[peer.ID]peerRecords)
	cctx, cancel := context.WithTimeout(ctx, PullTimeout*5)
	defer cancel()
	cctx = metadata.AppendToOutgoingContext(cctx, offsetHeadsHeader, "full")
	var reply *pb.GetRecordsReply
	for retry := 0; ; retry++ {
		reply, err = client.GetRecords(cctx, req)
		if err == nil || retry >= 3 || grpcstatus.Code(err) != codes.ResourceExhausted || !strings.HasSuffix(grpcstatus.Convert(err).Message(), ErrRecordScanBudget.Error()) {
			break
		}
		select {
		case <-cctx.Done():
			return nil, cctx.Err()
		case <-time.After(50 * time.Millisecond << retry):
		}
	}
	if err != nil {
		log.Warnf("get records from %s failed: %s", pid, err)
		return recs, err
	}

	if err := s.net.verifyOffsetHeads(cctx, req, reply); err != nil {
		return nil, err
	}
	for _, l := range reply.Logs {
		var logID = l.LogID.ID
		if _, active := targets[logID]; targets != nil && !active {
			continue
		}
		if len(l.Records) == 0 {
			continue
		}
		log.Debugf("received %d records in log %s from %s", len(l.Records), logID, pid)

		if l.Log != nil && len(l.Log.Addrs) > 0 {
			if err = s.net.store.AddAddrs(tid, logID, addrsFromProto(l.Log.Addrs), pstore.PermanentAddrTTL); err != nil {
				return nil, err
			}
		}
		pk, err := s.net.store.PubKey(tid, logID)
		if err != nil {
			return nil, err
		}

		if pk == nil {
			if l.Log == nil || l.Log.PubKey == nil || l.Log.PubKey.PubKey == nil || !logID.MatchesPublicKey(l.Log.PubKey.PubKey) {
				return nil, errors.New("cannot verify records without a public key")
			}
			if err := s.net.store.AddPubKey(tid, logID, l.Log.PubKey); err != nil {
				return nil, err
			}
			pk = l.Log.PubKey
		}
		var more cid.Cid
		if l.Log != nil && l.Log.Head != nil {
			more = l.Log.Head.Cid
		}
		records := make([]core.Record, 0, len(l.Records))
		for _, r := range l.Records {
			if err := cctx.Err(); err != nil {
				return nil, err
			}
			if r == nil {
				return nil, errors.New("empty record in page")
			}
			rec, err := cbor.RecordFromProto(r, serviceKey)
			if err != nil {
				return nil, err
			}
			if err = rec.Verify(pk); err != nil {
				return nil, err
			}
			if more.Equals(rec.Cid()) {
				more = cid.Undef
			}
			records = append(records, rec)
		}
		counter := thread.CounterUndef
		// Old version may still send nil Logs, because of how
		// old server GetRecords method worked, now it is fixed
		// but we can still have crashes if we don't check this for backwards compatibility
		if l.Log != nil {
			counter = l.Log.Counter
		}
		// Newly discovered logs can use a smaller remote page size.
		var tips []cid.Cid
		if more.Defined() {
			tips = []cid.Cid{more}
		}
		recs[logID] = peerRecords{
			tips: tips, advertised: l.Log != nil && l.Log.Head != nil && l.Log.Head.Cid.Defined(),
			records: records,
			counter: counter,
		}
	}
	log.Debugf("getting records from %s success ...", pid)
	return recs, nil
}

// pushRecord to log addresses and thread topic.
func (s *server) pushRecord(ctx context.Context, tid thread.ID, lid peer.ID, rec core.Record, counter int64) error {
	// Collect known writers
	addrs := make([]ma.Multiaddr, 0)
	info, err := s.net.store.GetThread(tid)
	if err != nil {
		return err
	}
	for _, l := range info.Logs {
		addrs = append(addrs, l.Addrs...)
	}
	peers, err := s.net.uniquePeers(addrs)
	if err != nil {
		return err
	}
	// Get addresses from external object
	if s.net.threadExternal != nil {
		resPeers, err := s.net.threadExternal.GetPeers(ctx, tid)
		if err == nil && len(resPeers) > 0 {
			peers = resPeers
		}
	}
	pbrec, err := cbor.RecordToProto(ctx, s.net, rec)
	if err != nil {
		return err
	}
	body := &pb.PushRecordRequest_Body{
		ThreadID: &pb.ProtoThreadID{ID: tid},
		LogID:    &pb.ProtoPeerID{ID: lid},
		Record:   pbrec,
	}
	req := &pb.PushRecordRequest{
		Body:    body,
		Counter: counter,
	}

	// Push to each address
	for _, p := range peers {
		if p.String() == "" {
			continue
		}
		go func(pid peer.ID) {
			if err := s.pushRecordToPeer(req, pid, tid, lid); err != nil {
				log.Errorf("pushing record to %s (thread: %s, log: %s) failed: %v", pid, tid, lid, err)
			}
		}(p)
	}
	return nil
}

func (s *server) pushRecordToPeer(
	req *pb.PushRecordRequest,
	pid peer.ID,
	tid thread.ID,
	lid peer.ID,
) error {
	ctx, end, err := s.net.begin(s.net.ctx)
	if err != nil {
		return err
	}
	defer end()
	client, err := s.dialContext(ctx, pid)
	if err != nil {
		return fmt.Errorf("dial failed: %w", err)
	}
	return s.pushWithRecovery(ctx, client, req, tid, lid)
}

const pushHistoryRequired = "record history transfer required"

func (s *server) pushWithRecovery(parent context.Context, client pb.ServiceClient, req *pb.PushRecordRequest, tid thread.ID, lid peer.ID) error {
	ctx, cancel := context.WithTimeout(parent, PushTimeout)
	defer cancel()
	_, err := client.PushRecord(ctx, req)
	if err == nil {
		return nil
	}
	st := grpcstatus.Convert(err)
	if st.Code() != codes.NotFound && !(st.Code() == codes.FailedPrecondition && st.Message() == pushHistoryRequired) {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// A native SDK serves GetRecords over libp2p. PushLog schedules a
	// reverse pull on dcnode for existing logs too. It never confirms a CID.
	lg, err := s.net.store.GetLog(tid, lid)
	if err != nil {
		return fmt.Errorf("getting log information: %w", err)
	}
	_, err = client.PushLog(ctx, &pb.PushLogRequest{Body: &pb.PushLogRequest_Body{
		ThreadID: req.Body.ThreadID, Log: logToProto(lg),
	}})
	if err != nil {
		return fmt.Errorf("requesting record backfill: %w", err)
	}
	// The pull may still be running. Require an explicit acknowledgement
	// of the original request and leave further work to periodic exchange.
	_, err = client.PushRecord(ctx, req)
	return err
}

// exchangeEdges of specified threads with a peer.
func (s *server) exchangeEdges(ctx context.Context, pid peer.ID, tids []thread.ID) error {
	ctx, end, err := s.net.begin(ctx)
	if err != nil {
		return err
	}
	defer end()
	log.Debugf("exchanging edges of %d threads with %s...", len(tids), pid)
	var body = &pb.ExchangeEdgesRequest_Body{}

	// fill local edges
	for _, tid := range tids {
		switch addrsEdge, headsEdge, err := s.localEdges(tid); err {
		// we have lstoreds.EmptyEdgeValue for headsEdge and addrsEdge if we get errors below
		case errNoAddrsEdge, errNoHeadsEdge, nil:
			body.Threads = append(body.Threads, &pb.ExchangeEdgesRequest_Body_ThreadEntry{
				ThreadID:    &pb.ProtoThreadID{ID: tid},
				HeadsEdge:   headsEdge,
				AddressEdge: addrsEdge,
			})
		default:
			log.Errorf("getting local edges for %s failed: %v", tid, err)
		}
	}
	if len(body.Threads) == 0 {
		return nil
	}

	req := &pb.ExchangeEdgesRequest{
		Body: body,
	}

	// send request
	client, err := s.dialContext(ctx, pid)
	if err != nil {
		return fmt.Errorf("dial %s failed: %w", pid, err)
	}
	cctx, cancel := context.WithTimeout(ctx, PullTimeout)
	defer cancel()
	reply, err := client.ExchangeEdges(cctx, req)
	if err != nil {
		if st, ok := status.FromError(err); ok {
			switch st.Code() {
			case codes.Unimplemented:
				log.Debugf("%s doesn't support edge exchange, falling back to direct record pulling", pid)
				for _, tid := range tids {
					if s.net.queueGetRecords.Schedule(pid, tid, callPriorityLow, s.net.updateRecordsFromPeer) {
						log.Debugf("record update for thread %s from %s scheduled", tid, pid)
					}
				}
				return nil
			case codes.Unavailable:
				log.Debugf("%s unavailable, skip edge exchange", pid)
				return nil
			}
		}
		return err
	}

	for _, e := range reply.GetEdges() {
		tid := e.ThreadID.ID

		// get local edges potentially updated by another process
		addrsEdgeLocal, headsEdgeLocal, err := s.localEdges(tid)
		// we allow local edges to be empty, because the other peer can still have more information
		if err != nil && err != errNoHeadsEdge && err != errNoAddrsEdge {
			log.Errorf("second retrieval of local edges for %s failed: %v", tid, err)
			continue
		}

		responseEdge := e.GetAddressEdge()
		// We only update the logs if we got non empty values and different hashes for addresses
		// Note that previous versions also sent 0 (aka EmptyEdgeValue) values when the addresses
		// were non-existent, so it shouldn't break backwards compatibility
		if responseEdge != lstoreds.EmptyEdgeValue && responseEdge != addrsEdgeLocal {
			if s.net.queueGetLogs.Schedule(pid, tid, callPriorityLow, s.net.updateLogsFromPeer) {
				log.Debugf("log information update for thread %s from %s scheduled", tid, pid)
			}
		}

		responseEdge = e.GetHeadsEdge()
		// We only update the records if we got non empty values and different hashes for heads
		if responseEdge != lstoreds.EmptyEdgeValue && responseEdge != headsEdgeLocal {
			if s.net.queueGetRecords.Schedule(pid, tid, callPriorityLow, s.net.updateRecordsFromPeer) {
				log.Debugf("record update for thread %s from %s scheduled", tid, pid)
			}
		}
	}

	return nil
}

// dial attempts to open a gRPC connection over libp2p to a peer.
func (s *server) dial(peerID peer.ID) (pb.ServiceClient, error) {
	return s.dialContext(s.net.ctx, peerID)
}
func (s *server) dialContext(parent context.Context, peerID peer.ID) (pb.ServiceClient, error) {
	if err := parent.Err(); err != nil {
		return nil, err
	}
	s.Lock()
	conn, ok := s.conns[peerID]
	if ok {
		if conn.GetState() == connectivity.Shutdown {
			if err := conn.Close(); err != nil && status.Code(err) != codes.Canceled {
				log.Errorf("error closing connection: %v", err)
			}
		} else {
			s.Unlock()
			return pb.NewServiceClient(conn), nil
		}
	}
	s.Unlock()
	ctx, cancel := context.WithTimeout(parent, DialTimeout)
	defer cancel()
	conn, err := NewGrpcClientWithBlock(ctx, peerID.String(), s.opts...)
	if err != nil {
		//The connection failed. Try to use external objects to assist in processing and then connect again.
		nctx, ncancel := context.WithTimeout(parent, DialTimeout)
		defer ncancel()
		if parent.Err() == nil && s.net.threadExternal != nil && s.net.threadExternal.ConnectToPeer(nctx, s.net.host, peerID) {
			conn, err = NewGrpcClientWithBlock(nctx, peerID.String(), s.opts...)
			if err != nil {
				return nil, err
			}
		} else {
			return nil, err
		}
	}
	s.Lock()
	defer s.Unlock()
	if s.net.ctx.Err() != nil {
		_ = conn.Close()
		return nil, context.Canceled
	}
	if current := s.conns[peerID]; current != nil && current.GetState() != connectivity.Shutdown {
		_ = conn.Close()
		return pb.NewServiceClient(current), nil
	}
	s.conns[peerID] = conn
	return pb.NewServiceClient(conn), nil
}

// getLibp2pDialer returns a WithContextDialer option for libp2p dialing.
func (s *server) getLibp2pDialer() grpc.DialOption {
	return grpc.WithContextDialer(func(ctx context.Context, peerIDStr string) (nnet.Conn, error) {
		id, err := peer.Decode(peerIDStr)
		if err != nil {
			return nil, fmt.Errorf("grpc tried to dial non peerID: %w", err)
		}

		conn, err := gostream.Dial(ctx, s.net.host, id, thread.Protocol)
		if err != nil {
			return nil, fmt.Errorf("gostream dial failed: %w", err)
		}

		return conn, nil
	})
}

func withErrLog(pid peer.ID, f func(pid peer.ID) error) {
	if err := f(pid); err != nil {
		log.Error(err.Error())
	}
}

func NewGrpcClientWithBlock(ctx context.Context, target string, opts ...grpc.DialOption) (conn *grpc.ClientConn, err error) {
	conn, err = grpc.NewClient(fmt.Sprintf("passthrough:///%s", target), opts...)
	if err != nil {
		return
	}
	for {
		s := conn.GetState()
		if s == connectivity.Idle {
			conn.Connect()
		}
		if s == connectivity.Ready {
			return conn, nil
		}
		if !conn.WaitForStateChange(ctx, s) {
			if ctx.Err() == nil {
				return nil, fmt.Errorf("grpc client connection failed")
			}
			return nil, ctx.Err()
		}
	}
}
