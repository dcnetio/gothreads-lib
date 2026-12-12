package jsonpatcher

import (
	"context"
	"errors"
	core "github.com/dcnetio/gothreads-lib/core/db"
	"github.com/dcnetio/gothreads-lib/util"
	ds "github.com/ipfs/go-datastore"
	"testing"
)

func TestSyncReplayAndTombstone(t *testing.T) {
	store, err := util.NewBadgerDatastore(t.TempDir(), "events", false)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	codec := New()
	indexCalls := 0
	index := func(string, ds.Key, []byte, []byte, ds.Txn) error { indexCalls++; return nil }
	events := []core.Event{
		patchEvent{Timestamp: int64(1), ID: "one", CollectionName: "apps", Patch: operation{Type: create, InstanceID: "one", JSONPatch: []byte(`{"_id":"one","name":"first"}`)}},
		patchEvent{Timestamp: int64(2), ID: "one", CollectionName: "apps", Patch: operation{Type: save, InstanceID: "one", JSONPatch: []byte(`{"name":"latest"}`)}},
		patchEvent{Timestamp: int64(3), ID: "one", CollectionName: "apps", Patch: operation{Type: del, InstanceID: "one"}},
	}
	base := ds.NewKey("/db/collection")
	for _, event := range events {
		if _, err := codec.Reduce([]core.Event{event}, store, base, index); err != nil {
			t.Fatal(err)
		}
	}
	// Replaying all earlier operations must preserve the deletion.
	actions, err := codec.Reduce(events, store, base, index)
	if err != nil || len(actions) != 0 || indexCalls != 3 {
		t.Fatalf("replay was not idempotent: %v %v calls=%d", actions, err, indexCalls)
	}
	exists, err := store.Has(context.Background(), base.ChildString("apps/one"))
	if err != nil || exists {
		t.Fatalf("deleted document resurrected: %v %v", exists, err)
	}
	marker, err := store.Has(context.Background(), RevisionKey(base.ChildString("apps/one")))
	if err != nil || !marker {
		t.Fatal("deletion marker missing")
	}
}

func TestSyncIndexFailureRollsBackDocumentAndMarker(t *testing.T) {
	store, err := util.NewBadgerDatastore(t.TempDir(), "events", false)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	codec := New()
	base := ds.NewKey("/db/collection")
	event := patchEvent{Timestamp: int64(1), ID: "one", CollectionName: "apps", Patch: operation{Type: create, InstanceID: "one", JSONPatch: []byte(`{"_id":"one"}`)}}
	failure := func(string, ds.Key, []byte, []byte, ds.Txn) error { return errors.New("injected index failure") }
	if _, err := codec.Reduce([]core.Event{event}, store, base, failure); err == nil {
		t.Fatal("index failure swallowed")
	}
	exists, _ := store.Has(context.Background(), base.ChildString("apps/one"))
	marker, _ := store.Has(context.Background(), RevisionKey(base.ChildString("apps/one")))
	if exists || marker {
		t.Fatal("failed transaction left document or marker")
	}
	ok := func(string, ds.Key, []byte, []byte, ds.Txn) error { return nil }
	actions, err := codec.Reduce([]core.Event{event}, store, base, ok)
	if err != nil || len(actions) != 1 {
		t.Fatalf("retry failed: %v %v", actions, err)
	}
}

func TestSyncEventTimeNumericTypes(t *testing.T) {
	signed := patchEvent{Timestamp: int64(123)}
	unsigned := patchEvent{Timestamp: uint64(123)}
	if string(signed.Time()) != string(unsigned.Time()) {
		t.Fatal("CBOR numeric conversion changed event key")
	}
}
