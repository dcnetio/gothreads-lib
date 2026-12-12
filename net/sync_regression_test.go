package net

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	core "github.com/dcnetio/gothreads-lib/core/net"
	"github.com/dcnetio/gothreads-lib/core/thread"
	"github.com/ipfs/go-cid"
	cbornode "github.com/ipfs/go-ipld-cbor"
	format "github.com/ipfs/go-ipld-format"
	"github.com/libp2p/go-libp2p/core/peer"
	mh "github.com/multiformats/go-multihash"
)

func TestSyncConcurrentAppend(t *testing.T) {
	n := makeNetwork(t).(*net)
	defer n.Close()
	ctx := context.Background()
	info := createThread(t, ctx, n)
	body, err := cbornode.WrapObject(map[string]interface{}{"message": "concurrent"}, mh.SHA2_256, -1)
	if err != nil {
		t.Fatal(err)
	}
	const count = 64
	var wait sync.WaitGroup
	records := make(chan core.ThreadRecord, count)
	failures := make(chan error, count)
	for i := 0; i < count; i++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			rec, err := n.CreateRecord(ctx, info.ID, body)
			if err != nil {
				failures <- err
				return
			}
			records <- rec
		}()
	}
	wait.Wait()
	close(records)
	close(failures)
	for err := range failures {
		t.Error(err)
	}
	if t.Failed() {
		return
	}
	var lid peer.ID
	returned := make(map[cid.Cid]bool)
	for rec := range records {
		lid = rec.LogID()
		returned[rec.Value().Cid()] = true
	}
	head, err := n.currentHead(info.ID, lid)
	if err != nil {
		t.Fatal(err)
	}
	if head.Counter != count || len(returned) != count {
		t.Fatalf("head=%v unique=%d", head, len(returned))
	}
	chain, err := n.getLocalRecords(ctx, info.ID, lid, cid.Undef, count+1, 1000000)
	if err != nil {
		t.Fatal(err)
	}
	if len(chain) != count {
		t.Fatalf("expected %d reachable records, got %d", count, len(chain))
	}
	for _, rec := range chain {
		if !returned[rec.Cid()] {
			t.Fatalf("unreturned record in chain: %s", rec.Cid())
		}
	}
}

func TestSyncPhysicalChainAndFork(t *testing.T) {
	n := makeNetwork(t).(*net)
	defer n.Close()
	ctx := context.Background()
	info := createThread(t, ctx, n)
	body, err := cbornode.WrapObject(map[string]interface{}{"message": "chain"}, mh.SHA2_256, -1)
	if err != nil {
		t.Fatal(err)
	}
	records := make([]core.ThreadRecord, 7)
	for i := range records {
		records[i], err = n.CreateRecord(ctx, info.ID, body)
		if err != nil {
			t.Fatal(err)
		}
	}
	lid := records[0].LogID()
	// Simulate an acknowledged head whose old counter is greater than the peer's.
	if err := n.store.SetHead(info.ID, lid, thread.Head{ID: records[0].Value().Cid(), Counter: 9999}); err != nil {
		t.Fatal(err)
	}
	if err := n.putRecords(ctx, info.ID, lid, []core.Record{records[6].Value()}, 1); err != nil {
		t.Fatal(err)
	}
	head, err := n.currentHead(info.ID, lid)
	if err != nil || !head.ID.Equals(records[6].Value().Cid()) {
		t.Fatalf("descendants skipped: %v %v", head, err)
	}
	page, err := n.getLocalRecords(ctx, info.ID, lid, records[0].Value().Cid(), 2, 100000)
	if err != nil || len(page) != 2 || !page[0].Cid().Equals(records[1].Value().Cid()) || !page[1].Cid().Equals(records[2].Value().Cid()) {
		t.Fatalf("wrong physical page: %v %v", page, err)
	}
	if err := n.putRecords(ctx, info.ID, lid, []core.Record{records[0].Value()}, 100000); err != nil {
		t.Fatalf("ancestor retransmission failed: %v", err)
	}
	lg, err := n.store.GetLog(info.ID, lid)
	if err != nil {
		t.Fatal(err)
	}
	lg.Head = thread.HeadUndef
	fork, err := n.newRecord(ctx, info.ID, lg, body, thread.NewLibp2pPubKey(n.getPrivKey().GetPublic()))
	if err != nil {
		t.Fatal(err)
	}
	if err := n.putRecords(ctx, info.ID, lid, []core.Record{fork}, 100000); err == nil {
		t.Fatal("sibling fork acknowledged")
	}
	after, _ := n.currentHead(info.ID, lid)
	if !after.ID.Equals(head.ID) {
		t.Fatal("fork replaced acknowledged head")
	}
}

type syncFailingApp struct {
	fail  atomic.Bool
	calls atomic.Int64
}

func (a *syncFailingApp) ValidateNetRecordBody(context.Context, format.Node, thread.PubKey) error {
	return nil
}
func (a *syncFailingApp) HandleNetRecord(context.Context, core.ThreadRecord, thread.Key) error {
	a.calls.Add(1)
	if a.fail.Load() {
		return errors.New("injected reducer failure")
	}
	return nil
}
func (a *syncFailingApp) GetNetRecordCreateTime(context.Context, core.ThreadRecord, thread.Key) (int64, error) {
	return 0, nil
}

func TestSyncReducerFailureAndEnvelopeRetry(t *testing.T) {
	n := makeNetwork(t).(*net)
	defer n.Close()
	ctx := context.Background()
	info := createThread(t, ctx, n)
	body, err := cbornode.WrapObject(map[string]interface{}{"message": "retry"}, mh.SHA2_256, -1)
	if err != nil {
		t.Fatal(err)
	}
	lg, err := n.getOrCreateLog(info.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := n.newRecord(ctx, info.ID, lg, body, thread.NewLibp2pPubKey(n.getPrivKey().GetPublic()))
	if err != nil {
		t.Fatal(err)
	}
	app := &syncFailingApp{}
	app.fail.Store(true)
	if _, err := n.ConnectApp(app, info.ID); err != nil {
		t.Fatal(err)
	}
	if err := n.AddRecord(ctx, info.ID, lg.ID, rec); err == nil {
		t.Fatal("reducer error swallowed")
	}
	head, _ := n.currentHead(info.ID, lg.ID)
	if head.ID.Defined() {
		t.Fatal("head advanced before reducer success")
	}
	app.fail.Store(false)
	if err := n.AddRecord(ctx, info.ID, lg.ID, rec); err != nil {
		t.Fatal(err)
	}
	head, _ = n.currentHead(info.ID, lg.ID)
	if !head.ID.Equals(rec.Cid()) || app.calls.Load() != 2 {
		t.Fatalf("retry skipped cached envelope: %v %d", head, app.calls.Load())
	}
}

func TestSyncLocalApplyFailure(t *testing.T) {
	n := makeNetwork(t).(*net)
	defer n.Close()
	ctx := context.Background()
	info := createThread(t, ctx, n)
	body, err := cbornode.WrapObject(map[string]interface{}{"message": "local"}, mh.SHA2_256, -1)
	if err != nil {
		t.Fatal(err)
	}
	lg, err := n.getOrCreateLog(info.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	fail := func(args *core.ThreadOptions) {
		args.ApplyRecord = func() error { return errors.New("injected local apply failure") }
	}
	if _, err := n.CreateRecord(ctx, info.ID, body, fail); err == nil {
		t.Fatal("local apply error swallowed")
	}
	head, _ := n.currentHead(info.ID, lg.ID)
	if head.ID.Defined() {
		t.Fatal("failed local reducer advanced head")
	}
	if _, err := n.CreateRecord(ctx, info.ID, body); err != nil {
		t.Fatal(err)
	}
	head, _ = n.currentHead(info.ID, lg.ID)
	if head.Counter != 1 {
		t.Fatalf("failed append counted: %v", head)
	}
}

type syncPausingApp struct {
	syncFailingApp
	started chan struct{}
	resume  chan struct{}
}

func (a *syncPausingApp) HandleNetRecordWithCommit(ctx context.Context, rec core.ThreadRecord, key thread.Key, commit func(func() error) error) error {
	close(a.started)
	select {
	case <-a.resume:
	case <-ctx.Done():
		return ctx.Err()
	}
	return commit(func() error { return a.HandleNetRecord(ctx, rec, key) })
}

func TestSyncConcurrentInboundAndLocalAppend(t *testing.T) {
	n := makeNetwork(t).(*net)
	defer n.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	info := createThread(t, ctx, n)
	remoteBody, err := cbornode.WrapObject(map[string]interface{}{"message": "remote"}, mh.SHA2_256, -1)
	if err != nil {
		t.Fatal(err)
	}
	localBody, err := cbornode.WrapObject(map[string]interface{}{"message": "local"}, mh.SHA2_256, -1)
	if err != nil {
		t.Fatal(err)
	}
	lg, err := n.getOrCreateLog(info.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	remote, err := n.newRecord(ctx, info.ID, lg, remoteBody, thread.NewLibp2pPubKey(n.getPrivKey().GetPublic()))
	if err != nil {
		t.Fatal(err)
	}
	app := &syncPausingApp{started: make(chan struct{}), resume: make(chan struct{})}
	connector, err := n.ConnectApp(app, info.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer close(app.resume)
	done := make(chan error, 1)
	go func() { done <- n.AddRecord(ctx, info.ID, lg.ID, remote) }()
	select {
	case <-app.started:
	case <-ctx.Done():
		t.Fatal("inbound application did not start")
	}
	local, err := connector.CreateNetRecord(ctx, localBody, thread.Token(""))
	if err != nil {
		t.Fatal(err)
	}
	app.resume <- struct{}{}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("concurrent sibling acknowledged")
		}
	case <-ctx.Done():
		t.Fatal("concurrent inbound/local write deadlocked")
	}
	if app.calls.Load() != 0 {
		t.Fatal("stale branch applied before parent recheck")
	}
	head, err := n.currentHead(info.ID, lg.ID)
	if err != nil || !head.ID.Equals(local.Value().Cid()) {
		t.Fatalf("local head lost: %v %v", head, err)
	}
}
