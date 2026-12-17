package db

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	lstore "github.com/dcnetio/gothreads-lib/core/logstore"
	core "github.com/dcnetio/gothreads-lib/core/net"
	"github.com/dcnetio/gothreads-lib/core/thread"
	badger "github.com/dcnetio/gothreads-lib/go-ds-badger"
	"github.com/dcnetio/gothreads-lib/logstore/lstoreds"
	"github.com/dcnetio/gothreads-lib/net"
	"github.com/dcnetio/gothreads-lib/util"
	bserv "github.com/ipfs/boxo/blockservice"
	bstore "github.com/ipfs/boxo/blockstore"
	"github.com/ipfs/boxo/exchange/offline"
	dag "github.com/ipfs/boxo/ipld/merkledag"
	"github.com/ipfs/go-cid"
	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/peer"
)

type journalFaultStore struct {
	lstore.Logstore
	failures atomic.Int32
}

func (s *journalFaultStore) CompareAndSwapHead(tid thread.ID, lid peer.ID, old, next thread.Head) error {
	if s.failures.Add(-1) >= 0 {
		return lstore.ErrHeadConflict
	}
	return lstore.CompareAndSwapHead(s.Logstore, tid, lid, old, next)
}

type journalPeers struct {
	core.ThreadExternal
	calls atomic.Int32
}

func (p *journalPeers) GetPeers(ctx context.Context, _ thread.ID) ([]peer.ID, error) {
	p.calls.Add(1)
	return nil, errors.New("offline")
}

func openJournalManager(t *testing.T, dir string, p *journalPeers) (*Manager, *journalFaultStore, func()) {
	t.Helper()
	ctx := context.Background()
	store, err := badger.NewLocalDatastore(filepath.Join(dir, "network"), nil)
	checkErr(t, err)
	events, err := badger.NewLocalDatastore(filepath.Join(dir, "events"), nil)
	checkErr(t, err)
	ls, err := lstoreds.NewLogstore(ctx, store, lstoreds.Options{})
	checkErr(t, err)
	fault := &journalFaultStore{Logstore: ls}
	h, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
	checkErr(t, err)
	blocks := bstore.NewBlockstore(store)
	svc := dag.NewDAGService(bserv.New(blocks, offline.Exchange(blocks)))
	api, err := net.NewNetwork(ctx, h, blocks, svc, fault, net.Config{RetryLocalWrites: true, NetPullingLimit: 100, NetPullingStartAfter: time.Second, NetPullingInitialInterval: time.Second, NetPullingInterval: time.Second}, nil, nil, p, nil)
	checkErr(t, err)
	manager, err := NewManager(events, api)
	checkErr(t, err)
	return manager, fault, func() {
		checkErr(t, manager.Close())
		checkErr(t, api.Close())
		checkErr(t, events.Close())
		checkErr(t, store.Close())
	}
}

func TestSyncLocalCommitRestart(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	m, fault, stop := openJournalManager(t, dir, &journalPeers{})
	tid := thread.NewIDV1(thread.Raw, 32)
	db, err := m.NewDB(ctx, tid)
	checkErr(t, err)
	collection, err := db.NewCollection(CollectionConfig{Name: "Person", Schema: util.SchemaFromSchemaString(jsonSchema)})
	checkErr(t, err)
	fault.failures.Store(10)
	_, err = collection.Create([]byte(`{"_id":"one","name":"foo","age":21}`))
	if !errors.Is(err, ErrLocalCommitPending) {
		t.Fatalf("unreported pending transaction: %v", err)
	}
	marker, err := db.datastore.Get(ctx, localCommitKey)
	checkErr(t, err)
	var pending localCommit
	checkErr(t, json.Unmarshal(marker, &pending))
	want, err := cid.Decode(pending.Record)
	checkErr(t, err)
	lid, err := peer.Decode(pending.Log)
	checkErr(t, err)
	// The signed envelope alone cannot recover a missing event block.
	rec, err := m.network.GetRecord(ctx, tid, want)
	checkErr(t, err)
	event, err := m.network.Get(ctx, rec.BlockID())
	checkErr(t, err)
	checkErr(t, m.network.Remove(ctx, rec.BlockID()))
	fault.failures.Store(0)
	if err := db.CheckSyncReady(); !errors.Is(err, ErrLocalCommitPending) {
		t.Fatalf("missing event accepted: %v", err)
	}
	local, err := fault.GetLog(tid, lid)
	checkErr(t, err)
	if local.Head.ID.Defined() {
		t.Fatal("missing block advanced the head")
	}
	if found, err := db.datastore.Has(ctx, localCommitKey); err != nil || !found {
		t.Fatalf("recovery marker lost: %v", err)
	}
	checkErr(t, m.network.Add(ctx, event))
	fault.failures.Store(10)
	if _, err := m.ExportDBToFile(ctx, tid, filepath.Join(dir, "snapshot"), nil); !errors.Is(err, ErrLocalCommitPending) {
		t.Fatalf("snapshot while pending: %v", err)
	}
	if _, err := collection.Create([]byte(`{"_id":"two","name":"bar","age":22}`)); !errors.Is(err, ErrLocalCommitPending) {
		t.Fatalf("overwrote pending transaction: %v", err)
	}
	stop()

	p := &journalPeers{}
	m, fault, stop = openJournalManager(t, dir, p)
	defer stop()
	db, err = m.GetDB(ctx, tid)
	checkErr(t, err)
	lg, err := fault.GetLog(tid, lid)
	checkErr(t, err)
	if lg.Head.Counter != 1 || !lg.Head.ID.Equals(want) {
		t.Fatalf("recovered wrong head %v", lg.Head)
	}
	rows, err := db.GetCollection("Person").Find(&Query{})
	checkErr(t, err)
	if len(rows) != 1 {
		t.Fatalf("expected one document, got %d", len(rows))
	}
	found, err := db.datastore.Has(ctx, localCommitKey)
	checkErr(t, err)
	if found {
		t.Fatal("marker not acknowledged")
	}
	deadline := time.Now().Add(2 * time.Second)
	for p.calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if p.calls.Load() == 0 {
		t.Fatal("recovered record not scheduled for upload")
	}

	// Simulate a crash after Head CAS but before marker deletion.
	checkErr(t, db.datastore.Put(ctx, localCommitKey, marker))
	db.localPending.Store(true)
	checkErr(t, db.CheckSyncReady())
	again, err := fault.GetLog(tid, lid)
	checkErr(t, err)
	if again.Head != lg.Head {
		t.Fatal("recovery applied the record twice")
	}
	prior, err := m.network.GetThread(ctx, tid)
	checkErr(t, err)
	if !db.MatchesCommittedHeads(ctx, prior) {
		t.Fatal("valid head rejected")
	}
	db.txnlock.Lock()
	if db.MatchesCommittedHeads(ctx, prior) {
		t.Error("reported success during write")
	}
	db.txnlock.Unlock()
	// A single failed Head CAS is recoverable without asking the caller
	// to repeat a create or generating a new signed record.
	fault.failures.Store(1)
	_, err = db.GetCollection("Person").Create([]byte(`{"_id":"two","name":"bar","age":22}`))
	checkErr(t, err)
	latest, err := fault.GetLog(tid, lid)
	checkErr(t, err)
	if db.MatchesCommittedHeads(ctx, prior) {
		t.Fatal("confirmed a stale local snapshot")
	}
	if latest.Head.Counter != 2 {
		t.Fatal("subsequent write did not extend recovered log")
	}
	checkErr(t, db.datastore.Put(ctx, localCommitKey, marker))
	db.localPending.Store(true)
	if !errors.Is(db.CheckSyncReady(), lstore.ErrHeadConflict) {
		t.Fatal("stale marker rewound head")
	}
	current, err := fault.GetLog(tid, lid)
	checkErr(t, err)
	if current.Head != latest.Head {
		t.Fatal("overwrote newer head")
	}
}
