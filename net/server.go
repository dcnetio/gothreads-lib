package net

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"sync"

	"github.com/dcnetio/gothreads-lib/cbor"
	lstore "github.com/dcnetio/gothreads-lib/core/logstore"
	"github.com/dcnetio/gothreads-lib/core/thread"
	"github.com/dcnetio/gothreads-lib/logstore/lstoreds"
	pb "github.com/dcnetio/gothreads-lib/net/pb"
	"github.com/dcnetio/gothreads-lib/util"
	"github.com/gogo/status"
	"github.com/ipfs/go-cid"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	grpcpeer "google.golang.org/grpc/peer"
)

var (
	errNoAddrsEdge = errors.New("no addresses to compute edge")
	errNoHeadsEdge = errors.New("no heads to compute edge")
)

// server implements the net gRPC server.
type server struct {
	net   *net
	opts  []grpc.DialOption
	conns map[peer.ID]*grpc.ClientConn

	ps *pubsub.PubSub

	sync.Mutex
}

// newServer creates a new network server.
func newServer(n *net, opts ...grpc.DialOption) (*server, error) {
	var (
		s = &server{
			net:   n,
			conns: make(map[peer.ID]*grpc.ClientConn),
		}

		defaultOpts = []grpc.DialOption{
			s.getLibp2pDialer(),
			grpc.WithTransportCredentials(insecure.NewCredentials()),
		}
	)

	s.opts = append(defaultOpts, opts...)
	if n.conf.PubSub {

		var err error
		s.ps, err = pubsub.NewGossipSub(
			n.ctx,
			n.host,
			pubsub.WithPeerExchange(true),
			pubsub.WithFloodPublish(true),
		)
		if err != nil {
			return nil, err
		}

	}
	return s, nil
}

// GetLogs receives a get logs request.
func (s *server) GetLogs(ctx context.Context, req *pb.GetLogsRequest) (*pb.GetLogsReply, error) {
	pid, err := peerIDFromContext(ctx)
	if err != nil {
		return nil, err
	}
	log.Debugf("received get logs request from %s", pid)

	pblgs := &pb.GetLogsReply{}
	if err := s.checkServiceKey(req.Body.ThreadID.ID, req.Body.ServiceKey); err != nil {
		return pblgs, err
	}

	info, err := s.net.store.GetThread(req.Body.ThreadID.ID) // Safe since putRecords will change head when fully-available
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	pblgs.Logs = make([]*pb.Log, len(info.Logs))
	for i, l := range info.Logs {
		pblgs.Logs[i] = logToProto(l)

	}

	log.Debugf("sending %d logs to %s", len(info.Logs), pid)

	return pblgs, nil
}

// PushLog receives a push log request.
func (s *server) PushLog(ctx context.Context, req *pb.PushLogRequest) (*pb.PushLogReply, error) {
	pid, err := peerIDFromContext(ctx)
	if err != nil {
		return nil, err
	}
	log.Debugf("received push log request from %s", pid)

	// Pick up missing keys
	info, err := s.net.store.GetThread(req.Body.ThreadID.ID)
	if err != nil && !errors.Is(err, lstore.ErrThreadNotFound) {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if !info.Key.Defined() {
		if req.Body.ServiceKey != nil && req.Body.ServiceKey.Key != nil {
			if err = s.net.store.AddServiceKey(req.Body.ThreadID.ID, req.Body.ServiceKey.Key); err != nil {
				return nil, status.Error(codes.Internal, err.Error())
			}
		} else {
			return nil, status.Error(codes.NotFound, lstore.ErrThreadNotFound.Error())
		}
	} else if !info.Key.CanRead() {
		if req.Body.ReadKey != nil && req.Body.ReadKey.Key != nil {
			if err = s.net.store.AddReadKey(req.Body.ThreadID.ID, req.Body.ReadKey.Key); err != nil {
				return nil, status.Error(codes.Internal, err.Error())
			}
		}
	}

	lg := logFromProto(req.Body.Log)
	if err = s.net.createExternalLogsIfNotExist(req.Body.ThreadID.ID, []thread.LogInfo{lg}); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	if s.net.queueGetRecords.Schedule(pid, req.Body.ThreadID.ID, callPriorityLow, s.net.updateRecordsFromPeer) {
		log.Debugf("record update for thread %s from %s scheduled", req.Body.ThreadID.ID, pid)
	}
	return &pb.PushLogReply{}, nil
}

// GetRecords receives a get records request.
func (s *server) GetRecords(ctx context.Context, req *pb.GetRecordsRequest) (*pb.GetRecordsReply, error) {
	pid, err := peerIDFromContext(ctx)
	if err != nil {
		return nil, err
	}
	log.Debugf("received get records request from %s", pid)

	var pbrecs = &pb.GetRecordsReply{}
	opts := metadata.ValueFromIncomingContext(ctx, offsetHeadsHeader)
	allowHeads := len(opts) == 1 && (opts[0] == "full" || opts[0] == "probe")
	if err := s.checkServiceKey(req.Body.ThreadID.ID, req.Body.ServiceKey); err != nil {
		return pbrecs, err
	}

	// fast check if requested offsets are equal with thread heads
	if changed, err := s.headsChanged(req); err != nil {
		return nil, err
	} else if !changed {
		return pbrecs, nil
	}

	reqd := make(map[peer.ID]*pb.GetRecordsRequest_Body_LogEntry)
	for _, l := range req.Body.Logs {
		if l == nil || l.LogID == nil {
			return nil, status.Error(codes.InvalidArgument, "invalid log entry")
		}
		reqd[l.LogID.ID] = l
	}
	info, err := s.net.store.GetThread(req.Body.ThreadID.ID)
	if err != nil {
		return nil, err
	} else if len(info.Logs) == 0 {
		return pbrecs, nil
	}
	pbrecs.Logs = make([]*pb.GetRecordsReply_LogEntry, 0, len(info.Logs))

	var mx sync.Mutex
	group, work := errgroup.WithContext(ctx)
	group.SetLimit(8)
	for _, lg := range info.Logs {
		if work.Err() != nil {
			break
		}
		if !lg.Head.ID.Defined() {
			continue
		}
		var offset cid.Cid
		var counter int64
		limit := int(s.net.conf.NetPullingLimit)
		if entry := reqd[lg.ID]; entry != nil {
			if entry.Offset != nil {
				offset = entry.Offset.Cid
			}
			counter = entry.Counter
			if entry.Limit != 0 {
				limit = int(entry.Limit)
			}
		}
		if offset.Equals(lg.Head.ID) {
			continue
		}
		group.Go(func() error {
			select {
			case s.net.readers <- struct{}{}:
			case <-work.Done():
				return work.Err()
			}
			recs, err := s.net.readRecordPage(work, info.ID, lg.ID, offset, limit, &counter)
			<-s.net.readers
			if err == ErrRecordOffset && allowHeads && offset.Defined() {
				// A completed lookup may return a head hint to upgraded peers.
				// Never advertise a concurrently replaced log as the failed snapshot.
				head, readErr := s.net.currentHead(info.ID, lg.ID)
				if readErr != nil || !head.ID.Equals(lg.Head.ID) {
					return err
				}
				hint := &pb.Log{ID: &pb.ProtoPeerID{ID: lg.ID}, Head: &pb.ProtoCid{Cid: head.ID}, Counter: head.Counter}
				mx.Lock()
				pbrecs.Logs = append(pbrecs.Logs, &pb.GetRecordsReply_LogEntry{LogID: hint.ID, Log: hint})
				mx.Unlock()
				return nil
			}
			if err != nil || len(recs) == 0 {
				return err
			}
			if counter < 0 || counter > math.MaxInt64-int64(len(recs)) {
				return errors.New("invalid page counter")
			}
			wire := logToProto(lg)
			wire.Counter = counter + int64(len(recs))
			prs := make([]*pb.Log_Record, 0, len(recs))
			for _, r := range recs {
				if err := work.Err(); err != nil {
					return err
				}
				pr, err := cbor.RecordToProto(work, s.net, r)
				if err != nil {
					return err
				}
				prs = append(prs, pr)
			}
			mx.Lock()
			pbrecs.Logs = append(pbrecs.Logs, &pb.GetRecordsReply_LogEntry{LogID: wire.ID, Records: prs, Log: wire})
			mx.Unlock()
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		if errors.Is(err, ErrRecordScanBudget) {
			return nil, status.Error(codes.ResourceExhausted, err.Error())
		}
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return pbrecs, nil
}

// PushRecord receives a push record request.
func (s *server) PushRecord(ctx context.Context, req *pb.PushRecordRequest) (*pb.PushRecordReply, error) {
	pid, err := peerIDFromContext(ctx)
	if err != nil {
		return nil, err
	}
	log.Debugf("received push record request from %s", pid)

	// A log is required to accept new records
	logpk, err := s.net.store.PubKey(req.Body.ThreadID.ID, req.Body.LogID.ID)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if logpk == nil {
		return nil, status.Error(codes.NotFound, "log not found")
	}

	key, err := s.net.store.ServiceKey(req.Body.ThreadID.ID)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	rec, err := cbor.RecordFromProto(req.Body.Record, key)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	if err = rec.Verify(logpk); err != nil {
		return nil, status.Error(codes.Unauthenticated, err.Error())
	}
	if err = s.net.PutRecord(ctx, req.Body.ThreadID.ID, req.Body.LogID.ID, rec, req.Counter); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &pb.PushRecordReply{}, nil
}

// ExchangeEdges receives an exchange edges request.
func (s *server) ExchangeEdges(ctx context.Context, req *pb.ExchangeEdgesRequest) (*pb.ExchangeEdgesReply, error) {
	pid, err := peerIDFromContext(ctx)
	if err != nil {
		return nil, err
	}
	log.Debugf("received exchange edges request from %s", pid)

	var reply pb.ExchangeEdgesReply
	for _, entry := range req.Body.Threads {
		var tid = entry.ThreadID.ID
		switch addrsEdgeLocal, headsEdgeLocal, err := s.localEdges(tid); err {
		case errNoAddrsEdge, errNoHeadsEdge, nil:
			var (
				addrsEdgeRemote = entry.AddressEdge
				headsEdgeRemote = entry.HeadsEdge
			)

			// need to get new logs only if we have non empty addresses on remote and the hashes are different
			if addrsEdgeRemote != lstoreds.EmptyEdgeValue && addrsEdgeLocal != addrsEdgeRemote {
				prt := callPriorityLow
				updateLogs := s.net.updateLogsFromPeer
				// if we don't have the thread locally
				if addrsEdgeLocal == lstoreds.EmptyEdgeValue {
					prt = callPriorityHigh // we have to add thread in pubsub, not just update its logs
					updateLogs = func(ctx context.Context, p peer.ID, t thread.ID) error {
						return s.net.updateLogsFromPeer(ctx, p, t)
					}
				}
				if s.net.queueGetLogs.Schedule(pid, tid, prt, updateLogs) {
					log.Debugf("log information update for thread %s from %s scheduled", tid, pid)
				}
			}

			// need to get new records only if we have non empty heads on remote and the hashes are different
			if headsEdgeRemote != lstoreds.EmptyEdgeValue && headsEdgeLocal != headsEdgeRemote {
				if s.net.queueGetRecords.Schedule(pid, tid, callPriorityLow, s.net.updateRecordsFromPeer) {
					log.Debugf("record update for thread %s from %s scheduled", tid, pid)
				}
			}

			// setting "exists" for backwards compatibility with older versions
			// to get exactly same behaviour as was before
			exists := true
			if addrsEdgeLocal == lstoreds.EmptyEdgeValue || headsEdgeLocal == lstoreds.EmptyEdgeValue {
				exists = false
			}

			reply.Edges = append(reply.Edges, &pb.ExchangeEdgesReply_ThreadEdges{
				ThreadID:    &pb.ProtoThreadID{ID: tid},
				Exists:      exists,
				AddressEdge: addrsEdgeLocal,
				HeadsEdge:   headsEdgeLocal,
			})

		default:
			return nil, fmt.Errorf("getting edges for %s: %w", tid, err)
		}
	}

	return &reply, nil
}

// checkServiceKey compares a key with the one stored under thread.
func (s *server) checkServiceKey(id thread.ID, k *pb.ProtoKey) error {
	if k == nil || k.Key == nil {
		return status.Error(codes.Unauthenticated, "a service-key is required to get logs")
	}
	sk, err := s.net.store.ServiceKey(id)
	if err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	if sk == nil {
		return status.Error(codes.NotFound, lstore.ErrThreadNotFound.Error())
	}
	if !bytes.Equal(k.Key.Bytes(), sk.Bytes()) {
		return status.Error(codes.Unauthenticated, "invalid service-key")
	}
	return nil
}

// headsChanged determines if thread heads are different from the requested offsets.
func (s *server) headsChanged(req *pb.GetRecordsRequest) (bool, error) {
	var reqHeads = make([]util.LogHead, len(req.Body.Logs))
	for i, l := range req.Body.GetLogs() {
		if l == nil || l.LogID == nil {
			return false, status.Error(codes.InvalidArgument, "invalid log entry")
		}
		if l.Offset == nil || l.Counter == 0 && l.Offset.Cid.Defined() {
			return true, nil
		}
		reqHeads[i] = util.LogHead{
			Head: thread.Head{
				ID:      l.Offset.Cid,
				Counter: l.Counter,
			},
			LogID: l.LogID.ID,
		}
	}
	var currEdge, err = s.net.store.HeadsEdge(req.Body.ThreadID.ID)
	switch {
	case err == nil:
		return util.ComputeHeadsEdge(reqHeads) != currEdge, nil
	case errors.Is(err, lstore.ErrThreadNotFound):
		// no local heads, but there could be missing logs info in reply
		return true, nil
	default:
		return false, err
	}
}

// localEdges returns values of local addresses/heads edges for the thread.
func (s *server) localEdges(tid thread.ID) (addrsEdge, headsEdge uint64, err error) {
	headsEdge = lstoreds.EmptyEdgeValue
	addrsEdge, err = s.net.store.AddrsEdge(tid)
	if err != nil {
		if errors.Is(err, lstore.ErrThreadNotFound) {
			err = errNoAddrsEdge
		} else {
			err = fmt.Errorf("address edge: %w", err)
		}
		return
	}
	headsEdge, err = s.net.store.HeadsEdge(tid)
	if err != nil {
		if errors.Is(err, lstore.ErrThreadNotFound) {
			err = errNoHeadsEdge
		} else {
			err = fmt.Errorf("heads edge: %w", err)
		}
	}
	return
}

// peerIDFromContext returns peer ID from the GRPC context
func peerIDFromContext(ctx context.Context) (peer.ID, error) {
	ctxPeer, ok := grpcpeer.FromContext(ctx)
	if !ok {
		return "", errors.New("unable to identify stream peer")
	}
	pid, err := peer.Decode(ctxPeer.Addr.String())
	if err != nil {
		return "", fmt.Errorf("parsing stream peer id: %v", err)
	}
	return pid, nil
}

// logToProto returns a proto log from a thread log.
func logToProto(l thread.LogInfo) *pb.Log {
	return &pb.Log{
		ID:      &pb.ProtoPeerID{ID: l.ID},
		PubKey:  &pb.ProtoPubKey{PubKey: l.PubKey},
		Addrs:   addrsToProto(l.Addrs),
		Head:    &pb.ProtoCid{Cid: l.Head.ID},
		Counter: l.Head.Counter,
	}
}

// logFromProto returns a thread log from a proto log.
func logFromProto(l *pb.Log) thread.LogInfo {
	return thread.LogInfo{
		ID:     l.ID.ID,
		PubKey: l.PubKey.PubKey,
		Addrs:  addrsFromProto(l.Addrs),
		Head: thread.Head{
			ID:      l.Head.Cid,
			Counter: l.Counter,
		},
	}
}

func addrsToProto(mas []ma.Multiaddr) []pb.ProtoAddr {
	pas := make([]pb.ProtoAddr, len(mas))
	for i, a := range mas {
		pas[i] = pb.ProtoAddr{Multiaddr: a}
	}
	return pas
}

func addrsFromProto(pa []pb.ProtoAddr) []ma.Multiaddr {
	mas := make([]ma.Multiaddr, len(pa))
	for i, a := range pa {
		mas[i] = a.Multiaddr
	}
	return mas
}
