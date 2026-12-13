package net

import (
	"context"
	"errors"
	stdnet "net"
	"sync/atomic"
	"testing"
	"time"

	lstore "github.com/dcnetio/gothreads-lib/core/logstore"
	core "github.com/dcnetio/gothreads-lib/core/net"
	"github.com/dcnetio/gothreads-lib/core/thread"
	pb "github.com/dcnetio/gothreads-lib/net/pb"
	bs "github.com/ipfs/boxo/blockstore"
	blocks "github.com/ipfs/go-block-format"
	"github.com/ipfs/go-cid"
	cbornode "github.com/ipfs/go-ipld-cbor"
	format "github.com/ipfs/go-ipld-format"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/peerstore"
	ma "github.com/multiformats/go-multiaddr"
	mh "github.com/multiformats/go-multihash"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

type countingBlocks struct {
	bs.Blockstore
	reads atomic.Int64
}

func (b *countingBlocks) Get(ctx context.Context, id cid.Cid) (blocks.Block, error) {
	b.reads.Add(1)
	return b.Blockstore.Get(ctx, id)
}
func TestSyncIndexedPageCost(t *testing.T) {
	if testing.Short() {
		t.Skip("large log")
	}
	n := makeNetwork(t).(*net)
	defer n.Close()
	ctx := context.Background()
	info := createThread(t, ctx, n)
	body, err := cbornode.WrapObject(map[string]interface{}{"message": "page"}, mh.SHA2_256, -1)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]cid.Cid, 10115)
	var lid peer.ID
	var duplicate core.Record
	for i := 1; i < len(ids); i++ {
		r, err := n.CreateRecord(ctx, info.ID, body)
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = r.Value().Cid()
		lid = r.LogID()
		if i == 10000 {
			duplicate = r.Value()
		}
	}
	b := &countingBlocks{Blockstore: n.bstore}
	n.bstore = b
	check := func(offset int, counter int64, want int) {
		t.Helper()
		b.reads.Store(0)
		page, err := n.readRecordPage(ctx, info.ID, lid, ids[offset], 1, &counter)
		if err != nil || len(page) != 1 || !page[0].Cid().Equals(ids[want]) || counter != int64(want-1) || b.reads.Load() != 1 {
			t.Fatalf("offset=%d page=%d counter=%d reads=%d err=%v", offset, len(page), counter, b.reads.Load(), err)
		}
		t.Logf("position %d reads %d", want, b.reads.Load())
	}
	check(0, 0, 1)
	check(9999, 999999, 10000)
	check(0, 9999, 10000)
	check(10113, 10113, 10114)
	b.reads.Store(0)
	if err := n.migrateHeadsIfNeeded(ctx, n.store); err != nil || b.reads.Load() != 0 {
		t.Fatalf("warm migration reads=%d err=%v", b.reads.Load(), err)
	}
	if err := n.store.SetHead(info.ID, lid, thread.Head{ID: ids[10114]}); err != nil {
		t.Fatal(err)
	}
	if err := n.migrateHeadsIfNeeded(ctx, n.store); err != nil {
		t.Fatal(err)
	}
	if h, err := n.currentHead(info.ID, lid); err != nil || h.Counter != 10114 || b.reads.Load() != 1 {
		t.Fatalf("recovered head=%v reads=%d err=%v", h, b.reads.Load(), err)
	}
	b.reads.Store(0)
	if err := n.putRecords(ctx, info.ID, lid, []core.Record{duplicate}, 10000); err != nil || b.reads.Load() != 1 {
		t.Fatalf("duplicate reads=%d error=%v", b.reads.Load(), err)
	}
	// Pre-index logs must resume after the scan budget, even across requests.
	if err := n.store.ClearMetadata(info.ID); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		b.reads.Store(0)
		if err := n.putRecords(ctx, info.ID, lid, []core.Record{duplicate}, 10000); err != nil {
			t.Fatal(err)
		}
		if i == 0 && b.reads.Load() != 114 || i == 1 && b.reads.Load() != 0 {
			t.Fatalf("legacy retransmit %d read %d blocks", i, b.reads.Load())
		}
	}
	b.reads.Store(0)
	if _, err := n.getLocalRecords(ctx, info.ID, lid, cid.Undef, 1, 0); !errors.Is(err, ErrRecordScanBudget) || b.reads.Load() != maxScanBatches*scanBatchSize {
		t.Fatalf("legacy read: %d %v", b.reads.Load(), err)
	}
	b.reads.Store(0)
	page, err := n.getLocalRecords(ctx, info.ID, lid, cid.Undef, 1, 0)
	if err != nil || len(page) != 1 || !page[0].Cid().Equals(ids[1]) || b.reads.Load() > 3 {
		t.Fatalf("resume: %d %v", b.reads.Load(), err)
	}
	check(1, 1, 2)
}

func TestSyncIndexResume(t *testing.T) {
	n := makeNetwork(t).(*net)
	defer n.Close()
	info := createThread(t, context.Background(), n)
	for _, tc := range []struct {
		name        string
		msg         string
		code        codes.Code
		fails, want int
	}{
		{"resume", ErrRecordScanBudget.Error(), codes.ResourceExhausted, 2, 3},
		{"budget", ErrRecordScanBudget.Error(), codes.ResourceExhausted, 6, 4},
		{"unrelated", "too large", codes.ResourceExhausted, 1, 1},
		{"different code", ErrRecordScanBudget.Error(), codes.FailedPrecondition, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			l := bufconn.Listen(1 << 20)
			rpc := grpc.NewServer(grpc.UnaryInterceptor(func(_ context.Context, in any, _ *grpc.UnaryServerInfo, _ grpc.UnaryHandler) (any, error) {
				logs := in.(*pb.GetRecordsRequest).Body.Logs
				if len(logs) != 1 || logs[0].Counter != 42 || logs[0].Limit != 1 {
					return nil, status.Error(codes.InvalidArgument, "cursor changed")
				}
				if int(calls.Add(1)) <= tc.fails {
					return nil, status.Error(tc.code, "reading records: "+tc.msg)
				}
				return &pb.GetRecordsReply{}, nil
			}))
			pb.RegisterServiceServer(rpc, &server{})
			go rpc.Serve(l)
			defer rpc.Stop()
			c, err := grpc.NewClient("passthrough:///retry", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(context.Context, string) (stdnet.Conn, error) { return l.Dial() }))
			if err != nil {
				t.Fatal(err)
			}
			pid := n.host.ID()
			s := &server{net: n, conns: map[peer.ID]*grpc.ClientConn{pid: c}}
			defer c.Close()
			_, err = s.getRecords(context.Background(), []peer.ID{pid}, info.ID, map[peer.ID]thread.Head{pid: {Counter: 42}}, 1, nil)
			if int(calls.Load()) != tc.want || (err == nil) != (tc.fails < tc.want) {
				t.Fatalf("calls=%d err=%v", calls.Load(), err)
			}
		})
	}
}

type blockedPreload struct {
	core.ThreadExternal
	entered chan struct{}
}

func (b blockedPreload) PreloadThread(ctx context.Context, _ thread.ID) (bool, error) {
	close(b.entered)
	<-ctx.Done()
	return false, ctx.Err()
}
func (b blockedPreload) GetPeers(context.Context, thread.ID) ([]peer.ID, error) { return nil, nil }

func TestSyncPullDoesNotBlockWriterOrClose(t *testing.T) {
	n := makeNetwork(t).(*net)
	defer n.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	info := createThread(t, ctx, n)
	entered := make(chan struct{})
	n.threadExternal = blockedPreload{entered: entered}
	done := make(chan error, 1)
	go func() { done <- n.PullThread(ctx, info.ID) }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	short, stop := context.WithTimeout(ctx, 30*time.Millisecond)
	defer stop()
	if err := n.PullThread(short, info.ID); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	body, err := cbornode.WrapObject(map[string]interface{}{"message": "local"}, mh.SHA2_256, -1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = n.CreateRecord(ctx, info.ID, body); err != nil {
		t.Fatal(err)
	}
	if err = n.Close(); err != nil {
		t.Fatal(err)
	}
	if err = <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if ctx.Err() != nil {
		t.Fatal("shutdown waited for original deadline")
	}
}

type countingDAG struct {
	format.DAGService
	submitted atomic.Int64
}

func (d *countingDAG) Add(ctx context.Context, node format.Node) error {
	d.submitted.Add(1)
	return d.DAGService.Add(ctx, node)
}
func (d *countingDAG) AddMany(ctx context.Context, nodes []format.Node) error {
	d.submitted.Add(int64(len(nodes)))
	return d.DAGService.AddMany(ctx, nodes)
}

func TestSyncPagedReducer(t *testing.T) {
	source, target := makeNetwork(t).(*net), makeNetwork(t).(*net)
	defer source.Close()
	defer target.Close()
	dag := &countingDAG{DAGService: target.DAGService}
	target.DAGService = dag
	target.conf.NetPullingLimit = 2
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	info := createThread(t, ctx, source)
	body, err := cbornode.WrapObject(map[string]interface{}{"message": "page"}, mh.SHA2_256, -1)
	if err != nil {
		t.Fatal(err)
	}
	var last core.ThreadRecord
	for i := 0; i < 7; i++ {
		last, err = source.CreateRecord(ctx, info.ID, body)
		if err != nil {
			t.Fatal(err)
		}
	}
	target.Host().Peerstore().AddAddrs(source.Host().ID(), source.Host().Addrs(), peerstore.PermanentAddrTTL)
	addr, err := ma.NewMultiaddr("/p2p/" + source.Host().ID().String() + "/thread/" + info.ID.String())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = target.AddThread(ctx, addr, core.WithThreadKey(info.Key)); err != nil {
		t.Fatal(err)
	}
	app := &syncFailingApp{}
	if _, err = target.ConnectApp(app, info.ID); err != nil {
		t.Fatal(err)
	}
	app.fail.Store(true)
	if err = target.PullThread(ctx, info.ID); err == nil {
		t.Fatal("reducer error hidden")
	}
	app.fail.Store(false)
	dag.submitted.Store(0)
	for i := 0; i < 2; i++ {
		if err = target.PullThread(ctx, info.ID); err != nil {
			t.Fatal(err)
		}
	}
	if got := dag.submitted.Load(); got != 7*4 {
		t.Errorf("DAG nodes submitted=%d, want 28", got)
	}
	h, err := target.currentHead(info.ID, last.LogID())
	if err != nil || !h.ID.Equals(last.Value().Cid()) || h.Counter != 7 || app.calls.Load() != 8 {
		t.Fatalf("head=%v calls=%d err=%v", h, app.calls.Load(), err)
	}
}

type syncSinglePeer struct {
	core.ThreadExternal
	id peer.ID
}

func (p syncSinglePeer) GetPeers(context.Context, thread.ID) ([]peer.ID, error) {
	return []peer.ID{p.id}, nil
}
func (p syncSinglePeer) PreloadThread(context.Context, thread.ID) (bool, error) { return false, nil }

func TestSyncNewLogShortFirstPage(t *testing.T) {
	for _, bg := range []bool{false, true} {
		name := "foreground"
		if bg {
			name = "background"
		}
		t.Run(name, func(t *testing.T) {
			source, target := makeNetwork(t).(*net), makeNetwork(t).(*net)
			defer source.Close()
			defer target.Close()
			source.conf.NetPullingLimit = 2
			target.conf.NetPullingLimit = 6
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			info := createThread(t, ctx, source)
			body, err := cbornode.WrapObject(map[string]interface{}{"message": "short"}, mh.SHA2_256, -1)
			if err != nil {
				t.Fatal(err)
			}
			var last core.ThreadRecord
			for i := 0; i < 7; i++ {
				last, err = source.CreateRecord(ctx, info.ID, body)
				if err != nil {
					t.Fatal(err)
				}
			}
			target.host.Peerstore().AddAddrs(source.host.ID(), source.host.Addrs(), peerstore.PermanentAddrTTL)
			// Model a client that has the thread key but hasn't discovered this log.
			if _, err = target.CreateThread(ctx, info.ID, core.WithThreadKey(info.Key)); err != nil {
				t.Fatal(err)
			}
			target.threadExternal = syncSinglePeer{id: source.host.ID()}
			if bg {
				err = target.updateRecordsFromPeer(ctx, source.host.ID(), info.ID)
			} else {
				err = target.PullThread(ctx, info.ID)
			}
			if err != nil {
				t.Fatal(err)
			}
			h, err := target.currentHead(info.ID, last.LogID())
			if err != nil || !h.ID.Equals(last.Value().Cid()) || h.Counter != 7 {
				t.Fatalf("incomplete head: counter=%d err=%v", h.Counter, err)
			}
		})
	}
}

func TestSyncMissingContinuation(t *testing.T) {
	n := makeNetwork(t).(*net)
	defer n.Close()
	ctx := context.Background()
	info := createThread(t, ctx, n)
	body, err := cbornode.WrapObject(map[string]interface{}{"message": "continuation"}, mh.SHA2_256, -1)
	if err != nil {
		t.Fatal(err)
	}
	a, err := n.CreateRecord(ctx, info.ID, body)
	if err != nil {
		t.Fatal(err)
	}
	b, err := n.CreateRecord(ctx, info.ID, body)
	if err != nil {
		t.Fatal(err)
	}
	lid := a.LogID()
	want := pullTargets{lid: {b.Value().Cid(): {}}}
	if _, err := want.advance(nil, 2); err == nil {
		t.Fatal("missing page accepted")
	}
	if _, err := want.advance(map[peer.ID]peerRecords{lid: {records: []core.Record{a.Value()}}}, 2); err == nil {
		t.Fatal("incomplete page accepted")
	}
	if _, err := want.advance(map[peer.ID]peerRecords{lid: {records: []core.Record{b.Value()}}}, 2); err != nil || len(want) != 0 {
		t.Fatal("complete page rejected")
	}
}

func TestSyncPinnedTips(t *testing.T) {
	n := makeNetwork(t).(*net)
	defer n.Close()
	ctx := context.Background()
	info := createThread(t, ctx, n)
	body, err := cbornode.WrapObject(map[string]interface{}{"message": "tips"}, mh.SHA2_256, -1)
	if err != nil {
		t.Fatal(err)
	}
	var lid peer.ID
	var records []core.Record
	for i := 0; i < 7; i++ {
		r, err := n.CreateRecord(ctx, info.ID, body)
		if err != nil {
			t.Fatal(err)
		}
		lid = r.LogID()
		records = append(records, r.Value())
	}
	page := func(from, to int, tips ...int) map[peer.ID]peerRecords {
		c := newRecordCollector()
		for _, r := range records[from:to] {
			c.Store(lid, r)
		}
		c.UpdateHeadCounter(lid, int64(to))
		for _, tip := range tips {
			c.expect(lid, records[tip-1].Cid())
		}
		out, err := c.List()
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	for _, tips := range [][]int{{4, 7, 4}, {7, 4, 7}} {
		var want pullTargets
		if _, err := want.advance(page(0, 2, tips...), 2); err != nil {
			t.Fatal(err)
		}
		if _, err := want.advance(page(2, 4, 4), 2); err == nil {
			t.Error("lost longer peer without error")
		}
	}
	var want pullTargets
	if _, err := want.advance(page(0, 2, 4), 2); err != nil {
		t.Fatal(err)
	}
	if _, err := want.advance(page(2, 4, 7), 2); err != nil || len(want) != 0 {
		t.Errorf("kept chasing moving head: %v %v", want, err)
	}
	want = nil
	if _, err := want.advance(page(0, 2, 4), 4); err != nil {
		t.Fatal(err)
	}
	final := page(2, 6, 7)
	if more, err := want.advance(final, 4); err != nil || more || len(final[lid].records) != 2 || final[lid].counter != 4 {
		t.Errorf("crossed pinned tip: len=%d counter=%d more=%v err=%v", len(final[lid].records), final[lid].counter, more, err)
	}
	// Both initial targets must be observed, even across different pages.
	want = nil
	for i, p := range []map[peer.ID]peerRecords{page(0, 2, 4, 7), page(2, 4, 7), page(4, 7, 7)} {
		more, err := want.advance(p, 3)
		if err != nil || more != (i < 2) {
			t.Fatalf("page %d more=%v err=%v", i, more, err)
		}
	}
	want = nil
	legacy := page(0, 2)
	rs := legacy[lid]
	rs.advertised = false
	legacy[lid] = rs
	if more, err := want.advance(legacy, 2); err != nil || !more {
		t.Fatal("legacy full page stopped early")
	}
	if more, err := want.advance(nil, 2); err != nil || more {
		t.Fatal("legacy EOF rejected")
	}
	gate := n.semaphores.Get(semaThreadUpdate(info.ID))
	gate.Acquire()
	err = n.Store().SetHead(info.ID, lid, thread.Head{ID: records[0].Cid(), Counter: 1})
	gate.Release()
	if !errors.Is(err, lstore.ErrHeadConflict) {
		t.Fatalf("busy reset: %v", err)
	}
	if err := n.store.SetHead(info.ID, lid, thread.Head{ID: records[0].Cid(), Counter: 9999}); err != nil {
		t.Fatal(err)
	}
	if err := n.putRecords(ctx, info.ID, lid, records[4:5], 5); err != nil {
		t.Fatal(err)
	}
	head, err := n.currentHead(info.ID, lid)
	if err != nil || !head.ID.Equals(records[4].Cid()) {
		t.Errorf("old index suppressed descendant: %v %v", head, err)
	}

	// Rewind and append a sibling, then query an abandoned offset.
	if err := n.Store().SetHead(info.ID, lid, thread.Head{ID: records[0].Cid(), Counter: 1}); err != nil {
		t.Fatal(err)
	}
	sibling, err := n.CreateRecord(ctx, info.ID, body)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.getLocalRecords(ctx, info.ID, lid, records[2].Cid(), 1, 3); !errors.Is(err, ErrRecordOffset) {
		t.Fatalf("orphan offset: %v", err)
	}
	if err := n.putRecords(ctx, info.ID, lid, records[3:4], 4); err == nil {
		t.Fatal("orphan acknowledged")
	}
	chain, err := n.getLocalRecords(ctx, info.ID, lid, cid.Undef, 4, 0)
	if err != nil || len(chain) != 2 || chain[1].Cid() != sibling.Value().Cid() {
		t.Fatalf("wrong branch: %v %v", chain, err)
	}
}

func TestSyncInactivePageLimits(t *testing.T) {
	n := makeNetwork(t).(*net)
	defer n.Close()
	info := createThread(t, context.Background(), n)
	offsets := map[peer.ID]thread.Head{"done": {Counter: 4}, "pending": {Counter: 2}}
	for _, targets := range []pullTargets{nil, {"pending": nil}} {
		req, _, err := n.server.buildGetRecordsRequest(info.ID, offsets, 5000, targets)
		if err != nil {
			t.Fatal(err)
		}
		if len(req.Body.Logs) != 2 {
			t.Fatal("log omitted")
		}
		for _, l := range req.Body.Logs {
			want := int32(5000)
			if targets != nil && l.LogID.ID == "done" {
				want = 1
			}
			if l.Limit != want || l.Counter != offsets[l.LogID.ID].Counter {
				t.Fatalf("wrong limit or cursor: %v", l)
			}
		}
	}
}
