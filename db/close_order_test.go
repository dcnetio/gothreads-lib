package db

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestSyncCloseWaitsWithoutBlockingIndexLookup(t *testing.T) {
	m, clean := createTestManager(t)
	defer clean()
	db := createDBAndAddData(t, context.Background(), m)
	c := db.GetCollection("Person")
	db.txnlock.Lock()
	closed := make(chan error, 1)
	go func() { closed <- db.Close() }()
	// An in-flight transaction needs the collection map to update indexes.
	lookup := make(chan *Collection, 1)
	go func() { lookup <- db.GetCollection("Person") }()
	select {
	case got := <-lookup:
		db.txnlock.Unlock()
		if got != c {
			t.Fatal("missing collection")
		}
	case <-time.After(2 * time.Second):
		db.txnlock.Unlock()
		t.Fatal("close held collection lock while waiting for transaction")
	}
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	if err := c.WriteTxn(func(*Txn) error { t.Fatal("closed write executed"); return nil }); !errors.Is(err, ErrDBClosed) {
		t.Fatal(err)
	}
}
