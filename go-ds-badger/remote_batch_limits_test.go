package badger

import (
	"errors"
	"testing"

	protocol "github.com/dcnetio/badger-rpc-protocol"
	pb "github.com/dcnetio/badger-rpc-protocol/gen/go/badgerrpc/v1"
)

func TestRemoteBatchIncrementalLimits(t *testing.T) {
	put := &pb.BatchOperation{Operation: pb.BatchOperationType_BATCH_OPERATION_TYPE_PUT, Key: []byte("/q"), Value: []byte("v")}
	del := &pb.BatchOperation{Operation: pb.BatchOperationType_BATCH_OPERATION_TYPE_DELETE, Key: []byte("/q")}
	var b batch
	for range protocol.MaxBatchOperations / 2 {
		if err := b.appendRemote(put); err != nil {
			t.Fatal(err)
		}
		if err := b.appendRemote(del); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.appendRemote(put); !errors.Is(err, protocol.ErrBatchTooManyOperations) {
		t.Fatalf("over count: %v", err)
	}
	if len(b.operations) != protocol.MaxBatchOperations || b.operationBytes != protocol.MaxBatchOperations/2*5 {
		t.Fatalf("unexpected count/bytes: %d/%d", len(b.operations), b.operationBytes)
	}

	var bytesBatch batch
	half := &pb.BatchOperation{Operation: put.Operation, Key: put.Key, Value: make([]byte, protocol.MaxBatchBytes/2-len(put.Key)-1)}
	for range 2 {
		if err := bytesBatch.appendRemote(half); err != nil {
			t.Fatal(err)
		}
	}
	if err := bytesBatch.appendRemote(put); !errors.Is(err, protocol.ErrBatchTooLarge) {
		t.Fatalf("over bytes: %v", err)
	}
	if err := bytesBatch.appendRemote(del); err != nil {
		t.Fatal(err)
	}
	if err := bytesBatch.appendRemote(del); !errors.Is(err, protocol.ErrBatchTooLarge) {
		t.Fatalf("delete over bytes: %v", err)
	}
	if bytesBatch.operationBytes != protocol.MaxBatchBytes || len(bytesBatch.operations) != 3 {
		t.Fatalf("rejected operations changed the batch")
	}
	if err := protocol.ValidateBatchOperations(bytesBatch.operations); err != nil {
		t.Fatal(err)
	}
}

func BenchmarkRemoteBatchAppend4096(b *testing.B) {
	op := &pb.BatchOperation{Operation: pb.BatchOperationType_BATCH_OPERATION_TYPE_PUT, Key: []byte("/provider/dsq-provide/0000000000000000/test")}
	for b.Loop() {
		var batch batch
		for range protocol.MaxBatchOperations {
			if err := batch.appendRemote(op); err != nil {
				b.Fatal(err)
			}
		}
	}
}

func TestRemoteBatchCannotResolveInReplacementSession(t *testing.T) {
	db, server, closeServer := newRemoteTransactionTestDatastore(t)
	defer closeServer()
	server.failBatchCommitTransport = true
	server.failBatchStatusTransport = true
	b, err := db.Batch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err = b.Commit(t.Context()); !errors.Is(err, ErrRemoteBatchCommitUncertain) {
		t.Fatalf("first commit: %v", err)
	}
	// Replacement sessions reuse sequence numbers and have their own receipts.
	db.remote.sessionID = "different-session"
	if err = b.Commit(t.Context()); !errors.Is(err, ErrRemoteBatchCommitUncertain) || !errors.Is(err, errRemoteSessionReplaced) {
		t.Fatalf("changed session: %v", err)
	}
	if err = b.(cancelableBatch).Cancel(); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if server.batchStatusCalls != 1 || server.batchCancelCalls != 0 || server.batchCommitCalls != 1 {
		t.Fatal("unexpected RPC after session replacement")
	}
}

func TestRemoteBatchCancelLostAck(t *testing.T) {
	db, server, closeServer := newRemoteTransactionTestDatastore(t)
	defer closeServer()
	server.failBatchAcknowledgeOnce = true
	b, err := db.Batch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	cancel := b.(cancelableBatch).Cancel
	if err = cancel(); !errors.Is(err, ErrRemoteBatchCancelUncertain) {
		t.Fatalf("first cancel: %v", err)
	}
	if err = b.Commit(t.Context()); !errors.Is(err, ErrClosed) {
		t.Fatalf("commit after cancel: %v", err)
	}
	if err = cancel(); err != nil {
		t.Fatalf("retry cancel: %v", err)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if server.batchCommitCalls != 0 || server.batchCancelCalls != 1 || server.batchStatusCalls != 0 || server.batchAcknowledgeCalls != 2 {
		t.Fatalf("commit/cancel/status/ack = %d/%d/%d/%d", server.batchCommitCalls, server.batchCancelCalls, server.batchStatusCalls, server.batchAcknowledgeCalls)
	}
}

func TestRemoteBatchRejectedBeforeAllocation(t *testing.T) {
	for _, first := range []string{"commit", "cancel"} {
		t.Run(first, func(t *testing.T) {
			db, server, closeServer := newRemoteTransactionTestDatastore(t)
			defer closeServer()
			server.rejectBatchOnce = true
			b, err := db.Batch(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if first == "commit" {
				err = b.Commit(t.Context())
			} else {
				err = b.(cancelableBatch).Cancel()
			}
			if err == nil || err.Error() != "batch terminal result limit reached" {
				t.Fatalf("rejection: %v", err)
			}
			for range 2 {
				next, err := db.Batch(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				if err := next.Commit(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			server.mu.Lock()
			defer server.mu.Unlock()
			if got := server.batchOperationSequences; len(got) != 3 || got[0] != 1 || got[1] != 1 || got[2] != 2 {
				t.Fatalf("sequences %v, want [1 1 2]", got)
			}
		})
	}
}

func TestRemoteBatchFailedCommitLostAck(t *testing.T) {
	db, server, closeServer := newRemoteTransactionTestDatastore(t)
	defer closeServer()
	server.failBatchApply = true
	server.failBatchAcknowledgeOnce = true
	b, err := db.Batch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Commit(t.Context()); !errors.Is(err, ErrRemoteBatchCommitUncertain) {
		t.Fatalf("lost ACK: %v", err)
	}
	if err := b.Commit(t.Context()); err == nil || err.Error() != "remote batch failed" {
		t.Fatalf("retry lost original failure: %v", err)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if server.batchCommitCalls != 1 || server.batchStatusCalls != 0 || server.batchAcknowledgeCalls != 2 {
		t.Fatal("expected only ACK to be retried")
	}
}

func TestRemoteBatchCancelAfterKnownCommit(t *testing.T) {
	db, server, closeServer := newRemoteTransactionTestDatastore(t)
	defer closeServer()
	server.failBatchAcknowledgeOnce = true
	b, err := db.Batch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Commit(t.Context()); !errors.Is(err, ErrRemoteBatchCommitUncertain) {
		t.Fatalf("lost ACK: %v", err)
	}
	if err := b.(cancelableBatch).Cancel(); !errors.Is(err, ErrClosed) {
		t.Fatalf("cancel after confirmed commit: %v", err)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if server.batchCancelCalls != 0 || server.batchAcknowledgeCalls != 2 {
		t.Fatal("expected only ACK to be retried")
	}
}

func TestRemoteBatchLostRequestDoesNotSkipSequence(t *testing.T) {
	db, server, closeServer := newRemoteTransactionTestDatastore(t)
	defer closeServer()
	server.dropBatchBeforeAdmission = true
	server.failBatchStatusTransport = true
	lost, err := db.Batch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := lost.Commit(t.Context()); !errors.Is(err, ErrRemoteBatchCommitUncertain) {
		t.Fatalf("dropped commit: %v", err)
	}
	server.mu.Lock()
	server.failBatchStatusTransport = false
	server.mu.Unlock()
	next, err := db.Batch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := next.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := lost.(cancelableBatch).Cancel(); err == nil {
		t.Fatal("stale handle sent a cancellation")
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if got := server.batchOperationSequences; len(got) != 1 || got[0] != 1 || server.batchStatusCalls != 2 || server.batchCancelCalls != 0 {
		t.Fatalf("sequences %v, status %d, cancel %d", got, server.batchStatusCalls, server.batchCancelCalls)
	}
}

func TestRemoteBatchLostResponseKeepsSequence(t *testing.T) {
	db, server, closeServer := newRemoteTransactionTestDatastore(t)
	defer closeServer()
	server.failBatchCommitTransport = true
	server.failBatchStatusTransport = true
	b, err := db.Batch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Commit(t.Context()); !errors.Is(err, ErrRemoteBatchCommitUncertain) {
		t.Fatalf("lost response: %v", err)
	}
	server.mu.Lock()
	server.failBatchCommitTransport = false
	server.failBatchStatusTransport = false
	server.mu.Unlock()
	if err := b.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	next, err := db.Batch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := next.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if got := server.batchOperationSequences; len(got) != 2 || got[0] != 1 || got[1] != 2 || server.batchStatusCalls != 2 {
		t.Fatalf("sequences %v, status %d", got, server.batchStatusCalls)
	}
}
