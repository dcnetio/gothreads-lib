package net

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dcnetio/gothreads-lib/cbor"
	core "github.com/dcnetio/gothreads-lib/core/net"
	"github.com/dcnetio/gothreads-lib/core/thread"
	badger "github.com/dcnetio/gothreads-lib/go-ds-badger"
	"github.com/dcnetio/gothreads-lib/logstore/lstoreds"
	pb "github.com/dcnetio/gothreads-lib/net/pb"
	bserv "github.com/ipfs/boxo/blockservice"
	bstore "github.com/ipfs/boxo/blockstore"
	"github.com/ipfs/boxo/exchange/offline"
	dag "github.com/ipfs/boxo/ipld/merkledag"
	"github.com/ipfs/go-cid"
	cbornode "github.com/ipfs/go-ipld-cbor"
	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/peerstore"
	mh "github.com/multiformats/go-multihash"
	"google.golang.org/grpc"
)

type uploadPeers struct {
	core.ThreadExternal
	addr   peer.AddrInfo
	calls  atomic.Int32
	online atomic.Bool
}

func (p *uploadPeers) GetPeers(ctx context.Context, _ thread.ID) ([]peer.ID, error) {
	p.calls.Add(1)
	if !p.online.Load() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return []peer.ID{p.addr.ID}, nil
}
func (p *uploadPeers) ConnectToPeer(ctx context.Context, h host.Host, _ peer.ID) bool {
	return h.Connect(ctx, p.addr) == nil
}

func openUploadStore(t *testing.T, dir string, p *uploadPeers) (*net, func()) {
	t.Helper()
	ctx := context.Background()
	db, err := badger.NewLocalDatastore(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	ls, err := lstoreds.NewLogstore(ctx, db, lstoreds.Options{})
	if err != nil {
		t.Fatal(err)
	}
	h, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
	if err != nil {
		t.Fatal(err)
	}
	h.Peerstore().AddAddrs(p.addr.ID, p.addr.Addrs, peerstore.PermanentAddrTTL)
	bs := bstore.NewBlockstore(db)
	svc := dag.NewDAGService(bserv.New(bs, offline.Exchange(bs)))
	api, err := NewNetwork(ctx, h, bs, svc, ls, Config{RetryLocalWrites: true, NetPullingLimit: 2000, NetPullingStartAfter: time.Second, NetPullingInterval: time.Second, NetPullingInitialInterval: time.Second}, nil, nil, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	return api.(*net), func() {
		if err := api.Close(); err != nil {
			t.Error(err)
		}
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	}
}

func waitUpload(t *testing.T, ready func() bool) {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for !ready() {
		select {
		case <-timeout:
			t.Fatal("upload did not finish")
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func TestSyncSDKUploadRestart(t *testing.T) {
	target := makeNetwork(t).(*net)
	defer target.Close()
	p := &uploadPeers{addr: peer.AddrInfo{ID: target.Host().ID(), Addrs: target.Host().Addrs()}}
	dir := t.TempDir()
	src, stop := openUploadStore(t, dir, p)
	ctx := context.Background()
	info := createThread(t, ctx, src)
	if _, err := target.CreateThread(ctx, info.ID, core.WithThreadKey(info.Key)); err != nil {
		t.Fatal(err)
	}
	body, err := cbornode.WrapObject(map[string]interface{}{"v": "offline"}, mh.SHA2_256, -1)
	if err != nil {
		t.Fatal(err)
	}
	k := uploadKey{info.ID, info.Logs[0].ID}
	var ids []cid.Cid
	for range 2*uploadPageSize + 1 {
		r, err := src.CreateRecord(ctx, info.ID, body)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, r.Value().Cid())
	}
	waitUpload(t, func() bool { return p.calls.Load() > 0 })
	if p.calls.Load() != 1 {
		t.Fatal("concurrent sends on one log")
	}
	start := time.Now()
	stop()
	if time.Since(start) > 3*time.Second {
		t.Fatal("shutdown waited for offline transport")
	}
	p.online.Store(true)
	src, stop = openUploadStore(t, dir, p)
	waitUpload(t, func() bool {
		a, err := src.store.GetBytes(k.tid, k.ackKey())
		return err == nil && a != nil && bytes.Equal(*a, ids[len(ids)-1].Bytes())
	})
	all, err := target.getLocalRecords(ctx, k.tid, k.lid, cid.Undef, 100, 0)
	if err != nil || len(all) != len(ids) {
		t.Fatalf("got %d records: %v", len(all), err)
	}
	for i, r := range all {
		if !r.Cid().Equals(ids[i]) {
			t.Fatalf("wrong record at %d", i)
		}
	}
	stop()
	calls := p.calls.Load()
	src, stop = openUploadStore(t, dir, p)
	defer stop()
	if err := src.restoreUploads(); err != nil {
		t.Fatal(err)
	}
	waitUpload(t, func() bool {
		src.uploads.mu.Lock()
		defer src.uploads.mu.Unlock()
		return len(src.uploads.pending) == 0
	})
	if p.calls.Load() != calls {
		t.Fatal("reopened confirmed log requested network")
	}
}

type uploadRPC struct {
	pb.ServiceClient
	head     thread.Head
	lid      peer.ID
	accepted []cid.Cid
	failAt   int
	stale    bool
	key      thread.Key
}

func (c *uploadRPC) GetLogs(context.Context, *pb.GetLogsRequest, ...grpc.CallOption) (*pb.GetLogsReply, error) {
	return &pb.GetLogsReply{Logs: []*pb.Log{logToProto(thread.LogInfo{ID: c.lid, Head: c.head})}}, nil
}
func (c *uploadRPC) PushRecord(_ context.Context, req *pb.PushRecordRequest, _ ...grpc.CallOption) (*pb.PushRecordReply, error) {
	if c.failAt == len(c.accepted)+1 {
		return nil, errors.New("connection dropped")
	}
	r, err := cbor.RecordFromProto(req.Body.Record, c.key.Service())
	if err != nil {
		return nil, err
	}
	if !r.PrevID().Equals(c.head.ID) {
		return nil, errors.New("out of order")
	}
	if !c.stale {
		c.head = thread.Head{ID: r.Cid(), Counter: req.Counter}
		c.accepted = append(c.accepted, r.Cid())
	}
	return &pb.PushRecordReply{}, nil
}
func TestSyncSDKUploadInterrupted(t *testing.T) {
	n := makeNetwork(t).(*net)
	defer n.Close()
	ctx := context.Background()
	info := createThread(t, ctx, n)
	k := uploadKey{info.ID, info.Logs[0].ID}
	c := &uploadRPC{lid: k.lid, key: info.Key, stale: true}
	body, err := cbornode.WrapObject(map[string]interface{}{"v": "write"}, mh.SHA2_256, -1)
	if err != nil {
		t.Fatal(err)
	}
	var ids []cid.Cid
	send := func() (bool, error) {
		lg, err := n.store.GetLog(k.tid, k.lid)
		if err != nil {
			t.Fatal(err)
		}
		return n.sendUploadPage(ctx, c, k, lg, &pb.GetLogsRequest{Body: &pb.GetLogsRequest_Body{ThreadID: &pb.ProtoThreadID{ID: k.tid}}})
	}
	for i := range 9 {
		r, err := n.CreateRecord(ctx, info.ID, body)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, r.Value().Cid())
		if i == 0 {
			if _, err := send(); err == nil {
				t.Fatal("enqueue counted as commit")
			}
		}
	}
	c.stale = false
	c.failAt = 5
	if _, err := send(); err == nil || len(c.accepted) != 4 {
		t.Fatal("missing interrupted page")
	}
	c.failAt = 0
	if more, err := send(); err != nil || more {
		t.Fatalf("retry: %v", err)
	}
	if len(c.accepted) != len(ids) {
		t.Fatal("lost or duplicated records")
	}
	for i, id := range c.accepted {
		if !id.Equals(ids[i]) {
			t.Fatal("wrong CID")
		}
	}
}

// Fail once without another local write. A retry must run on its own timer
// and a concurrent append must survive completion of the older turn.
func TestSyncSDKUploadRetry(t *testing.T) {
	target := makeNetwork(t).(*net)
	defer target.Close()
	p := &retryUploadPeers{uploadPeers: &uploadPeers{addr: peer.AddrInfo{ID: target.Host().ID(), Addrs: target.Host().Addrs()}}, resume: make(chan struct{})}
	src := makeNetwork(t).(*net)
	defer src.Close()
	src.Host().Peerstore().AddAddrs(p.addr.ID, p.addr.Addrs, peerstore.PermanentAddrTTL)
	src.threadExternal = p
	src.startUploads()
	ctx := context.Background()
	info := createThread(t, ctx, src)
	if _, err := target.CreateThread(ctx, info.ID, core.WithThreadKey(info.Key)); err != nil {
		t.Fatal(err)
	}
	body, err := cbornode.WrapObject(map[string]interface{}{"v": "retry"}, mh.SHA2_256, -1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.CreateRecord(ctx, info.ID, body); err != nil {
		t.Fatal(err)
	}
	waitUpload(t, func() bool { return p.calls.Load() == 2 })
	second, err := src.CreateRecord(ctx, info.ID, body)
	if err != nil {
		t.Fatal(err)
	}
	close(p.resume)
	k := uploadKey{info.ID, second.LogID()}
	waitUpload(t, func() bool {
		a, err := src.store.GetBytes(k.tid, k.ackKey())
		return err == nil && a != nil && bytes.Equal(*a, second.Value().Cid().Bytes())
	})
	if h, err := target.currentHead(k.tid, k.lid); err != nil || !h.ID.Equals(second.Value().Cid()) || h.Counter != 2 {
		t.Fatalf("remote head %v: %v", h, err)
	}
}

type retryUploadPeers struct {
	*uploadPeers
	resume chan struct{}
}

func (p *retryUploadPeers) GetPeers(ctx context.Context, _ thread.ID) ([]peer.ID, error) {
	switch p.calls.Add(1) {
	case 1:
		return nil, errors.New("offline")
	case 2:
		select {
		case <-p.resume:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return []peer.ID{p.addr.ID}, nil
}

func TestSyncSDKUploadCapacity(t *testing.T) {
	n := makeNetwork(t).(*net)
	defer n.Close()
	p := &uploadPeers{}
	n.threadExternal = p
	n.startUploads()
	ctx := context.Background()
	body, err := cbornode.WrapObject(map[string]interface{}{"v": "capacity"}, mh.SHA2_256, -1)
	if err != nil {
		t.Fatal(err)
	}
	for range 55 {
		info := createThread(t, ctx, n)
		if _, err := n.CreateRecord(ctx, info.ID, body); err != nil {
			t.Fatal(err)
		}
	}
	waitUpload(t, func() bool { return p.calls.Load() >= 50 })
	n.uploads.mu.Lock()
	queued, pending := len(n.uploads.ready), len(n.uploads.pending)
	n.uploads.mu.Unlock()
	if queued != 5 || pending != 55 || p.calls.Load() != 50 {
		t.Fatalf("queued=%d pending=%d active=%d", queued, pending, p.calls.Load())
	}
}
