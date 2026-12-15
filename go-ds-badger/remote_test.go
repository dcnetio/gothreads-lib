package badger

import (
	"bytes"
	"context"
	"crypto/cipher"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dcnetio/badger"
	protocol "github.com/dcnetio/badger-rpc-protocol"
	pb "github.com/dcnetio/badger-rpc-protocol/gen/go/badgerrpc/v1"
	dsextensions "github.com/dcnetio/gothreads-lib/go-datastore-extensions"
	"github.com/ipfs/boxo/blockstore"
	blocks "github.com/ipfs/go-block-format"
	ds "github.com/ipfs/go-datastore"
	dsq "github.com/ipfs/go-datastore/query"
	ipld "github.com/ipfs/go-ipld-format"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

type cancelableBatch interface {
	Cancel() error
}

func TestConfigureRemoteIdentityRejectsPlaceholder(t *testing.T) {
	err := ConfigureRemoteIdentity("0000000000000000000000000000000000000000000000000000000000000000", []byte("signature"))
	if !errors.Is(err, ErrBadgerServiceIdentityNotConfigured) {
		t.Fatalf("expected identity configuration error, got %v", err)
	}
}

func TestTEERemoteEndpointAttemptsConnectionAfterIdentitySetup(t *testing.T) {
	remoteEndpoint.Lock()
	originalEnabled := remoteEndpoint.enabled
	originalMode := remoteEndpoint.mode
	originalSocketPath := remoteEndpoint.socketPath
	originalStorePath := remoteEndpoint.storePath
	remoteEndpoint.enabled = true
	remoteEndpoint.mode = "tee"
	remoteEndpoint.storePath = "/tmp/ipfslite"
	remoteEndpoint.socketPath = "/run/dcnetio/badger-service.sock"
	remoteEndpoint.Unlock()
	originalIdentity := remoteIdentity.serviceEnclaveID
	originalSignature := append([]byte(nil), remoteIdentity.clientSignature...)
	remoteIdentity.Lock()
	remoteIdentity.serviceEnclaveID = strings.Repeat("1", 64)
	remoteIdentity.clientSignature = []byte("test-signature")
	remoteIdentity.Unlock()
	originalDial := remoteDialAndAttestMode
	dialErr := errors.New("test dial reached")
	remoteDialAndAttestMode = func(_ context.Context, socket string, _, signature []byte, enclaveID, mode string, openTimeout time.Duration) (*remoteClient, error) {
		if socket != "/run/dcnetio/badger-service.sock" || mode != "tee" || enclaveID != strings.Repeat("1", 64) || !bytes.Equal(signature, []byte("test-signature")) {
			t.Fatalf("unexpected TEE endpoint args: socket=%s mode=%s enclaveID=%s", socket, mode, enclaveID)
		}
		if openTimeout != DefaultRemoteOpenTimeout {
			t.Fatalf("default open timeout = %s, want %s", openTimeout, DefaultRemoteOpenTimeout)
		}
		return nil, dialErr
	}
	t.Cleanup(func() {
		remoteEndpoint.Lock()
		remoteEndpoint.enabled = originalEnabled
		remoteEndpoint.mode = originalMode
		remoteEndpoint.socketPath = originalSocketPath
		remoteEndpoint.storePath = originalStorePath
		remoteEndpoint.Unlock()
		remoteIdentity.Lock()
		remoteIdentity.serviceEnclaveID = originalIdentity
		remoteIdentity.clientSignature = originalSignature
		remoteIdentity.Unlock()
		remoteDialAndAttestMode = originalDial
	})

	options := DefaultOptions
	options.EncryptionKey = make([]byte, 32)
	_, matched, err := newConfiguredRemote(context.Background(), "/tmp/ipfslite", &options)
	if !matched {
		t.Fatal("configured remote path did not match")
	}
	if !errors.Is(err, dialErr) {
		t.Fatalf("TEE endpoint was rejected before dialing service: %v", err)
	}
	_, matched, err = newConfiguredRemote(context.Background(), "/tmp/wrong-ipfslite", &options)
	if !matched || err == nil {
		t.Fatal("encrypted path mismatch allowed local fallback")
	}
	options.EncryptionKey = nil
	_, matched, err = newConfiguredRemote(context.Background(), "/tmp/logstore", &options)
	if matched || err != nil {
		t.Fatalf("unencrypted local store was intercepted: %v", err)
	}
}

func TestNativeRemoteEndpointDoesNotRequireEnclaveIdentity(t *testing.T) {
	remoteEndpoint.Lock()
	originalEnabled := remoteEndpoint.enabled
	originalAllowIncomplete := remoteEndpoint.allowIncomplete
	originalMode := remoteEndpoint.mode
	originalStorePath := remoteEndpoint.storePath
	originalSocketPath := remoteEndpoint.socketPath
	originalDial := remoteDialAndAttestMode
	remoteEndpoint.enabled = true
	remoteEndpoint.allowIncomplete = false
	remoteEndpoint.mode = "native"
	remoteEndpoint.storePath = "/tmp/ipfslite"
	remoteEndpoint.socketPath = "/run/dcnetio/badger-service.sock"
	remoteEndpoint.Unlock()
	remoteDialAndAttestMode = func(context.Context, string, []byte, []byte, string, string, time.Duration) (*remoteClient, error) {
		return nil, errors.New("test dial")
	}
	t.Cleanup(func() {
		remoteEndpoint.Lock()
		remoteEndpoint.enabled = originalEnabled
		remoteEndpoint.allowIncomplete = originalAllowIncomplete
		remoteEndpoint.mode = originalMode
		remoteEndpoint.storePath = originalStorePath
		remoteEndpoint.socketPath = originalSocketPath
		remoteDialAndAttestMode = originalDial
		remoteEndpoint.Unlock()
	})

	options := DefaultOptions
	options.EncryptionKey = make([]byte, 32)
	_, matched, err := newConfiguredRemote(context.Background(), "/tmp/ipfslite", &options)
	if !matched || !strings.Contains(err.Error(), "test dial") {
		t.Fatalf("native endpoint required identity or bypassed incomplete guard: matched=%t err=%v", matched, err)
	}
}

func TestRemoteRoutingDoesNotCreateLocalFallback(t *testing.T) {
	remoteEndpoint.RLock()
	enabled, mode, socket, storePath := remoteEndpoint.enabled, remoteEndpoint.mode, remoteEndpoint.socketPath, remoteEndpoint.storePath
	remoteEndpoint.RUnlock()
	originalDial := remoteDialAndAttestMode
	t.Cleanup(func() {
		remoteEndpoint.Lock()
		remoteEndpoint.enabled, remoteEndpoint.mode, remoteEndpoint.socketPath, remoteEndpoint.storePath = enabled, mode, socket, storePath
		remoteEndpoint.Unlock()
		remoteDialAndAttestMode = originalDial
	})
	root := t.TempDir()
	remotePath := filepath.Join(root, "ipfslite")
	ConfigureRemoteNativeEndpoint(true, "", remotePath)
	dialErr := errors.New("service unavailable")
	remoteDialAndAttestMode = func(_ context.Context, socket string, _, _ []byte, _, mode string, _ time.Duration) (*remoteClient, error) {
		if socket != defaultRemoteSocket || mode != "native" {
			t.Fatalf("unexpected endpoint: %s %s", socket, mode)
		}
		return nil, dialErr
	}
	options := DefaultOptions
	options.EncryptionKey = make([]byte, 32)
	if store, err := NewDatastore(remotePath, &options); store != nil || !errors.Is(err, dialErr) {
		t.Fatalf("remote failure was not propagated: %v", err)
	}
	if _, err := os.Stat(remotePath); !os.IsNotExist(err) {
		t.Fatalf("remote failure created local storage: %v", err)
	}
	localPath := filepath.Join(root, "ipfspeer")
	if store, err := NewDatastore(localPath, &options); store != nil || err == nil {
		t.Fatal("implicit encrypted local fallback accepted")
	}
	for i := 0; i < 2; i++ {
		local, err := NewLocalDatastore(localPath, &options)
		if err != nil {
			t.Fatal(err)
		}
		key := ds.NewKey("legacy")
		if i == 0 {
			err = local.Put(context.Background(), key, []byte("preserved"))
		} else {
			var value []byte
			value, err = local.Get(context.Background(), key)
			if string(value) != "preserved" {
				t.Error("local value changed after reopen")
			}
		}
		closeErr := local.Close()
		if err != nil || closeErr != nil {
			t.Fatalf("local operation: %v; close: %v", err, closeErr)
		}
	}
}

type queryTestServer struct {
	pb.UnimplementedDatastoreServer
	aead interface {
		NonceSize() int
		Overhead() int
		Seal([]byte, []byte, []byte, []byte) []byte
		Open([]byte, []byte, []byte, []byte) ([]byte, error)
	}
	canceled chan struct{}
}

func (s *queryTestServer) Query(request *pb.SecureRequest, stream pb.Datastore_QueryServer) error {
	aad := protocol.SecureAAD(request.GetSessionId(), request.GetSequence(), request.GetRequestId(), "Query")
	plain, err := protocol.Open(s.aead, request.GetNonce(), request.GetCiphertext(), aad)
	if err != nil {
		return err
	}
	query := new(pb.QueryRequest)
	if err := proto.Unmarshal(plain, query); err != nil {
		return err
	}
	entries := []*pb.QueryEntry{
		{Key: "/items/a", Value: []byte("2"), Size: 1},
		{Key: "/items/b", Value: []byte("1"), Size: 1},
		{Key: "/items/c", Value: []byte("3"), Size: 1},
	}
	if query.GetReverse() {
		entries[0], entries[2] = entries[2], entries[0]
	}
	if err := s.sendQueryBatch(request, aad, &pb.QueryBatch{BatchIndex: 1, Entries: entries}, stream); err != nil {
		return err
	}
	if query.GetPrefix() == "/block" {
		<-stream.Context().Done()
		close(s.canceled)
		return stream.Context().Err()
	}
	return s.sendQueryBatch(request, aad, &pb.QueryBatch{BatchIndex: 2, Done: true}, stream)
}

func (s *queryTestServer) sendQueryBatch(request *pb.SecureRequest, aad []byte, batch *pb.QueryBatch, stream pb.Datastore_QueryServer) error {
	payload, err := proto.Marshal(batch)
	if err != nil {
		return err
	}
	resultBytes, err := proto.Marshal(&pb.OperationResult{ErrorCode: pb.ErrorCode_ERROR_CODE_OK, Payload: payload})
	if err != nil {
		return err
	}
	nonce, ciphertext, err := protocol.Seal(s.aead, resultBytes, aad)
	if err != nil {
		return err
	}
	return stream.Send(&pb.SecureReply{Sequence: request.GetSequence(), RequestId: request.GetRequestId(), Nonce: nonce, Ciphertext: ciphertext})
}

func TestRemoteQueryAppliesFiltersBeforeOffsetAndLimit(t *testing.T) {
	remote, _, closeServer := newRemoteQueryTestClient(t)
	defer closeServer()
	results := remote.query(context.Background(), dsextensions.QueryExt{Query: dsq.Query{
		Prefix: "/items", Orders: []dsq.Order{dsq.OrderByKeyDescending{}},
		Filters: []dsq.Filter{dsq.FilterValueCompare{Op: dsq.GreaterThanOrEqual, Value: []byte("2")}},
		Offset:  1, Limit: 1,
	}})
	entries, err := results.Rest()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Key != "/items/a" {
		t.Fatalf("unexpected filtered page: %#v", entries)
	}
}

func TestRemoteQueryAppliesUnsupportedOrderLocally(t *testing.T) {
	remote, _, closeServer := newRemoteQueryTestClient(t)
	defer closeServer()
	results := remote.query(context.Background(), dsextensions.QueryExt{Query: dsq.Query{
		Prefix: "/items", Orders: []dsq.Order{dsq.OrderByValue{}},
	}})
	entries, err := results.Rest()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/items/b", "/items/a", "/items/c"}
	if len(entries) != len(want) {
		t.Fatalf("got %d entries, want %d", len(entries), len(want))
	}
	for index := range want {
		if entries[index].Key != want[index] {
			t.Fatalf("entry %d = %q, want %q", index, entries[index].Key, want[index])
		}
	}
}

func TestRemoteQueryCloseCancelsStream(t *testing.T) {
	remote, server, closeServer := newRemoteQueryTestClient(t)
	defer closeServer()
	results := remote.query(context.Background(), dsextensions.QueryExt{Query: dsq.Query{Prefix: "/block"}})
	if result, ok := results.NextSync(); !ok || result.Error != nil {
		t.Fatalf("first result unavailable: ok=%v error=%v", ok, result.Error)
	}
	if err := results.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-server.canceled:
	case <-time.After(time.Second):
		t.Fatal("closing query results did not cancel server stream")
	}
}

func TestRemoteDatastoreCloseCancelsUnconsumedQuery(t *testing.T) {
	remote, _, closeServer := newRemoteQueryTestClient(t)
	defer closeServer()
	datastore := &Datastore{remote: remote, closing: make(chan struct{})}
	if _, err := datastore.Query(context.Background(), dsq.Query{Prefix: "/block"}); err != nil {
		t.Fatal(err)
	}
	closed := make(chan error, 1)
	go func() { closed <- datastore.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("datastore close deadlocked on unconsumed query")
	}
	if _, err := datastore.Query(context.Background(), dsq.Query{}); !errors.Is(err, ErrClosed) {
		t.Fatalf("query after close = %v, want ErrClosed", err)
	}
	if _, err := datastore.QueryExtended(context.Background(), dsextensions.QueryExt{}); !errors.Is(err, ErrClosed) {
		t.Fatalf("extended query after close = %v, want ErrClosed", err)
	}
}

type failingQueryCloseServer struct {
	pb.UnimplementedDatastoreServer
	called chan struct{}
}

func (server *failingQueryCloseServer) Query(_ *pb.SecureRequest, _ pb.Datastore_QueryServer) error {
	close(server.called)
	return status.Error(codes.Internal, "query failure")
}

func TestRemoteCloseCancelsUnconsumedQueryError(t *testing.T) {
	server := &failingQueryCloseServer{called: make(chan struct{})}
	conn, cleanup := newRemoteTestConnection(t, server)
	defer cleanup()
	aead, err := protocol.NewAEAD(make([]byte, protocol.SessionKeySize))
	if err != nil {
		t.Fatal(err)
	}
	remote := &remoteClient{conn: conn, client: pb.NewDatastoreClient(conn), sessionID: "test", aead: aead}
	resultsContext, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		remote.queryStream(context.Background(), resultsContext, "", &pb.QueryRequest{}, make(chan dsq.Result), nil, nil)
	}()
	select {
	case <-server.called:
	case <-time.After(time.Second):
		t.Fatal("query did not reach server")
	}
	closed := make(chan error, 1)
	go func() { closed <- remote.close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("close deadlocked delivering query error without a consumer")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("query goroutine did not exit")
	}
}

func TestRemoteGateWaitHonorsContextWithoutSequenceGap(t *testing.T) {
	remote := new(remoteClient)
	if err := remote.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := remote.callContext(ctx, "Sync", &pb.Empty{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("waiting call error = %v, want context canceled", err)
	}
	if sequence := remote.sequence.Load(); sequence != 0 {
		t.Fatalf("canceled waiter consumed sequence %d", sequence)
	}
	remote.release()
}

type sessionLossTestServer struct {
	pb.UnimplementedDatastoreServer
	mutateCalls         atomic.Int32
	mutationStatusCalls atomic.Int32
}

func (s *sessionLossTestServer) Get(context.Context, *pb.SecureRequest) (*pb.SecureReply, error) {
	return nil, status.Error(codes.Unauthenticated, "unknown attested session")
}

func (s *sessionLossTestServer) Mutate(context.Context, *pb.SecureRequest) (*pb.SecureReply, error) {
	s.mutateCalls.Add(1)
	return nil, status.Error(codes.Unauthenticated, "unknown attested session")
}

func (s *sessionLossTestServer) MutationStatus(context.Context, *pb.SecureRequest) (*pb.SecureReply, error) {
	s.mutationStatusCalls.Add(1)
	return nil, status.Error(codes.Unauthenticated, "unknown attested session")
}

type reattestedTestServer struct {
	pb.UnimplementedDatastoreServer
	aead        cipher.AEAD
	getCalls    atomic.Int32
	mutateCalls atomic.Int32
	statusCalls atomic.Int32
}

func (s *reattestedTestServer) Get(_ context.Context, request *pb.SecureRequest) (*pb.SecureReply, error) {
	s.getCalls.Add(1)
	return secureTestReply(request, "Get", s.aead, &pb.ValueReply{Value: []byte("recovered")})
}

func (s *reattestedTestServer) Mutate(_ context.Context, request *pb.SecureRequest) (*pb.SecureReply, error) {
	s.mutateCalls.Add(1)
	return secureTestReply(request, "Mutate", s.aead, &pb.MutationReply{State: pb.CommitState_COMMIT_STATE_COMMITTED})
}

func (s *reattestedTestServer) MutationStatus(_ context.Context, request *pb.SecureRequest) (*pb.SecureReply, error) {
	s.statusCalls.Add(1)
	return secureTestReply(request, "MutationStatus", s.aead, &pb.MutationReply{State: pb.CommitState_COMMIT_STATE_UNKNOWN})
}

func secureTestReply(request *pb.SecureRequest, method string, aead cipher.AEAD, message proto.Message) (*pb.SecureReply, error) {
	aad := protocol.SecureAAD(request.GetSessionId(), request.GetSequence(), request.GetRequestId(), method)
	if _, err := protocol.Open(aead, request.GetNonce(), request.GetCiphertext(), aad); err != nil {
		return nil, err
	}
	payload, err := proto.Marshal(message)
	if err != nil {
		return nil, err
	}
	resultBytes, err := proto.Marshal(&pb.OperationResult{ErrorCode: pb.ErrorCode_ERROR_CODE_OK, Payload: payload})
	if err != nil {
		return nil, err
	}
	nonce, ciphertext, err := protocol.Seal(aead, resultBytes, aad)
	if err != nil {
		return nil, err
	}
	return &pb.SecureReply{Sequence: request.GetSequence(), RequestId: request.GetRequestId(), Nonce: nonce, Ciphertext: ciphertext}, nil
}

func TestRemoteReattestationSingleflightRetriesReads(t *testing.T) {
	aead, err := protocol.NewAEAD(bytes.Repeat([]byte{7}, protocol.SessionKeySize))
	if err != nil {
		t.Fatal(err)
	}
	stale := &sessionLossTestServer{}
	staleConn, closeStale := newRemoteTestConnection(t, stale)
	defer closeStale()
	recovered := &reattestedTestServer{aead: aead}
	recoveredConn, closeRecovered := newRemoteTestConnection(t, recovered)
	defer closeRecovered()

	originalDial := remoteDialAndAttestMode
	defer func() { remoteDialAndAttestMode = originalDial }()
	var attestations atomic.Int32
	remoteDialAndAttestMode = func(context.Context, string, []byte, []byte, string, string, time.Duration) (*remoteClient, error) {
		attestations.Add(1)
		return &remoteClient{conn: recoveredConn, client: pb.NewDatastoreClient(recoveredConn), sessionID: "new-session", aead: aead, engineKey: make([]byte, 32)}, nil
	}
	remote := &remoteClient{
		conn: staleConn, client: pb.NewDatastoreClient(staleConn), sessionID: "old-session", aead: aead,
		socketPath: "/test.sock", engineKey: bytes.Repeat([]byte{1}, 32), clientSignature: []byte("signature"), serviceEnclaveID: strings.Repeat("a", 64),
	}

	const callers = 8
	var wait sync.WaitGroup
	errorsByCall := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			value, err := remote.get(context.Background(), []byte("/key"))
			if err == nil && string(value) != "recovered" {
				err = fmt.Errorf("value = %q", value)
			}
			errorsByCall <- err
		}()
	}
	wait.Wait()
	close(errorsByCall)
	for err := range errorsByCall {
		if err != nil {
			t.Fatal(err)
		}
	}
	if attestations.Load() != 1 || recovered.getCalls.Load() != callers {
		t.Fatalf("attestations = %d, recovered reads = %d", attestations.Load(), recovered.getCalls.Load())
	}
}

func TestRemoteMutationReattestationUsesStatusWithoutReplay(t *testing.T) {
	aead, err := protocol.NewAEAD(bytes.Repeat([]byte{8}, protocol.SessionKeySize))
	if err != nil {
		t.Fatal(err)
	}
	stale := &sessionLossTestServer{}
	staleConn, closeStale := newRemoteTestConnection(t, stale)
	defer closeStale()
	recovered := &reattestedTestServer{aead: aead}
	recoveredConn, closeRecovered := newRemoteTestConnection(t, recovered)
	defer closeRecovered()

	originalDial := remoteDialAndAttestMode
	defer func() { remoteDialAndAttestMode = originalDial }()
	remoteDialAndAttestMode = func(context.Context, string, []byte, []byte, string, string, time.Duration) (*remoteClient, error) {
		return &remoteClient{conn: recoveredConn, client: pb.NewDatastoreClient(recoveredConn), sessionID: "new-session", aead: aead, engineKey: make([]byte, 32)}, nil
	}
	remote := &remoteClient{
		conn: staleConn, client: pb.NewDatastoreClient(staleConn), sessionID: "old-session", aead: aead,
		socketPath: "/test.sock", engineKey: bytes.Repeat([]byte{2}, 32), clientSignature: []byte("signature"), serviceEnclaveID: strings.Repeat("b", 64),
	}
	err = remote.put(context.Background(), []byte("/key"), []byte("value"))
	if !errors.Is(err, ErrRemoteWriteUncertain) {
		t.Fatalf("mutation error = %v, want uncertainty", err)
	}
	if stale.mutateCalls.Load() != 1 || recovered.mutateCalls.Load() != 0 || recovered.statusCalls.Load() != 1 {
		t.Fatalf("stale/replayed/status calls = %d/%d/%d", stale.mutateCalls.Load(), recovered.mutateCalls.Load(), recovered.statusCalls.Load())
	}
}

func TestRemotePendingMutationReattestationRetriesDurableStatus(t *testing.T) {
	aead, err := protocol.NewAEAD(bytes.Repeat([]byte{10}, protocol.SessionKeySize))
	if err != nil {
		t.Fatal(err)
	}
	stale := &sessionLossTestServer{}
	staleConn, closeStale := newRemoteTestConnection(t, stale)
	defer closeStale()
	recovered := &reattestedTestServer{aead: aead}
	recoveredConn, closeRecovered := newRemoteTestConnection(t, recovered)
	defer closeRecovered()

	originalDial := remoteDialAndAttestMode
	defer func() { remoteDialAndAttestMode = originalDial }()
	remoteDialAndAttestMode = func(context.Context, string, []byte, []byte, string, string, time.Duration) (*remoteClient, error) {
		return &remoteClient{conn: recoveredConn, client: pb.NewDatastoreClient(recoveredConn), sessionID: "new-session", aead: aead, engineKey: make([]byte, 32)}, nil
	}
	digest, err := protocol.MutationPayloadDigest(pb.MutationKind_MUTATION_KIND_PUT, []byte("/key"), []byte("value"), 0)
	if err != nil {
		t.Fatal(err)
	}
	pending := &pendingMutation{
		operationID: "pending-operation", sequence: 1, kind: pb.MutationKind_MUTATION_KIND_PUT,
		key: []byte("/key"), digest: digest, requestKey: mutationRequestKey(pb.MutationKind_MUTATION_KIND_PUT, digest),
	}
	remote := &remoteClient{
		conn: staleConn, client: pb.NewDatastoreClient(staleConn), sessionID: "old-session", aead: aead,
		socketPath: "/test.sock", engineKey: bytes.Repeat([]byte{3}, 32), clientSignature: []byte("signature"), serviceEnclaveID: strings.Repeat("c", 64),
		pendingMutation: pending,
	}
	err = remote.put(context.Background(), []byte("/key"), []byte("value"))
	if !errors.Is(err, ErrRemoteWriteUncertain) {
		t.Fatalf("pending mutation error = %v, want uncertainty", err)
	}
	if stale.mutationStatusCalls.Load() != 1 || recovered.statusCalls.Load() != 1 || recovered.mutateCalls.Load() != 0 {
		t.Fatalf("stale/recovered status and replayed mutate = %d/%d/%d", stale.mutationStatusCalls.Load(), recovered.statusCalls.Load(), recovered.mutateCalls.Load())
	}
}

func TestRemoteCloseZerosEngineKey(t *testing.T) {
	connection, closeServer := newRemoteTestConnection(t, &sessionLossTestServer{})
	defer closeServer()
	remote := &remoteClient{conn: connection, engineKey: bytes.Repeat([]byte{9}, 32)}
	if err := remote.close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(remote.engineKey, make([]byte, 32)) {
		t.Fatalf("engine key was not zeroed: %x", remote.engineKey)
	}
}

func newRemoteTestConnection(t *testing.T, server pb.DatastoreServer) (*grpc.ClientConn, func()) {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	grpcServer := grpc.NewServer()
	pb.RegisterDatastoreServer(grpcServer, server)
	go func() { _ = grpcServer.Serve(listener) }()
	connection, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }),
	)
	if err != nil {
		grpcServer.Stop()
		listener.Close()
		t.Fatal(err)
	}
	return connection, func() {
		connection.Close()
		grpcServer.Stop()
		listener.Close()
	}
}

func TestMapRemoteErrorSentinels(t *testing.T) {
	tests := []struct {
		code pb.ErrorCode
		want error
	}{
		{pb.ErrorCode_ERROR_CODE_GC_RUNNING, badger.ErrRejected},
		{pb.ErrorCode_ERROR_CODE_GC_INCOMPLETE, ErrRemoteGarbageCollectionIncomplete},
		{pb.ErrorCode_ERROR_CODE_READ_ONLY_TXN, badger.ErrReadOnlyTxn},
	}
	for _, test := range tests {
		if err := mapRemoteError(test.code, "sentinel"); !errors.Is(err, test.want) {
			t.Errorf("mapRemoteError(%s) = %v, want %v", test.code, err, test.want)
		}
	}
	generic := mapRemoteError(pb.ErrorCode_ERROR_CODE_RESOURCE_EXHAUSTED, "transaction limit reached")
	if generic == nil || generic.Error() != "transaction limit reached" || errors.Is(generic, ErrRemoteGarbageCollectionIncomplete) {
		t.Fatalf("generic resource mapping = %v", generic)
	}
}

type notFoundGetSizeServer struct {
	pb.UnimplementedDatastoreServer
}

func (notFoundGetSizeServer) GetSize(_ context.Context, request *pb.SecureRequest) (*pb.SecureReply, error) {
	return secureTestErrorReply(request, "GetSize", ds.ErrNotFound)
}

func (notFoundGetSizeServer) Get(_ context.Context, request *pb.SecureRequest) (*pb.SecureReply, error) {
	return secureTestErrorReply(request, "Get", ds.ErrNotFound)
}

func TestRemoteGetSizeNotFoundPreservesDatastoreSentinel(t *testing.T) {
	connection, cleanup := newRemoteTestConnection(t, notFoundGetSizeServer{})
	defer cleanup()
	aead, err := protocol.NewAEAD(bytes.Repeat([]byte{8}, protocol.SessionKeySize))
	if err != nil {
		t.Fatal(err)
	}
	datastore := &Datastore{
		remote:  &remoteClient{conn: connection, client: pb.NewDatastoreClient(connection), sessionID: "not-found-session", aead: aead},
		closing: make(chan struct{}),
	}
	size, err := datastore.GetSize(context.Background(), ds.NewKey("/missing"))
	if size != -1 || err != ds.ErrNotFound {
		t.Fatalf("remote GetSize = (%d, %v), want (-1, exact datastore.ErrNotFound)", size, err)
	}
	bs := blockstore.NewBlockstore(datastore)
	cid := blocks.NewBlock([]byte("missing-block")).Cid()
	if _, err := bs.GetSize(context.Background(), cid); !ipld.IsNotFound(err) {
		t.Fatalf("Bitswap-facing GetSize did not recognize missing block: %v", err)
	}
	if _, err := bs.Get(context.Background(), cid); !ipld.IsNotFound(err) {
		t.Fatalf("blockstore Get did not recognize missing block: %v", err)
	}
}

func secureTestErrorReply(request *pb.SecureRequest, method string, operationErr error) (*pb.SecureReply, error) {
	plain, err := proto.Marshal(&pb.OperationResult{ErrorCode: pb.ErrorCode_ERROR_CODE_NOT_FOUND, ErrorMessage: operationErr.Error()})
	if err != nil {
		return nil, err
	}
	key := bytes.Repeat([]byte{8}, protocol.SessionKeySize)
	aead, err := protocol.NewAEAD(key)
	if err != nil {
		return nil, err
	}
	sequence := request.GetSequence()
	requestID := request.GetRequestId()
	aad := protocol.SecureAAD(request.GetSessionId(), sequence, requestID, method)
	nonce, ciphertext, err := protocol.Seal(aead, plain, aad)
	if err != nil {
		return nil, err
	}
	return &pb.SecureReply{Sequence: sequence, RequestId: requestID, Nonce: nonce, Ciphertext: ciphertext}, nil
}

func newRemoteQueryTestClient(t *testing.T) (*remoteClient, *queryTestServer, func()) {
	t.Helper()
	aead, err := protocol.NewAEAD(bytes.Repeat([]byte{4}, protocol.SessionKeySize))
	if err != nil {
		t.Fatal(err)
	}
	server := &queryTestServer{aead: aead, canceled: make(chan struct{})}
	listener := bufconn.Listen(1 << 20)
	grpcServer := grpc.NewServer()
	pb.RegisterDatastoreServer(grpcServer, server)
	go func() { _ = grpcServer.Serve(listener) }()
	connection, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }),
	)
	if err != nil {
		grpcServer.Stop()
		listener.Close()
		t.Fatal(err)
	}
	remote := &remoteClient{conn: connection, client: pb.NewDatastoreClient(connection), sessionID: "query-session", aead: aead}
	return remote, server, func() {
		connection.Close()
		grpcServer.Stop()
		listener.Close()
	}
}

type transactionTestServer struct {
	pb.UnimplementedDatastoreServer
	aead                        cipher.AEAD
	mu                          sync.Mutex
	rpcCalls                    int
	transactionID               string
	values                      map[string][]byte
	expirations                 map[string]int64
	committed                   bool
	commitState                 pb.CommitState
	commitErrorCode             pb.ErrorCode
	commitHasError              bool
	discarded                   bool
	commitCalls                 int
	statusCalls                 int
	commitAcknowledgeCalls      int
	commitOperationIDs          []string
	failCommitTransport         bool
	failCommitStatusTransport   bool
	failCommitAcknowledge       bool
	batchOperations             []*pb.BatchOperation
	batchOperationID            string
	batchDigest                 []byte
	batchState                  pb.CommitState
	batchCommitCalls            int
	batchStatusCalls            int
	batchCancelCalls            int
	batchAcknowledgeCalls       int
	batchOperationSequences     []uint64
	failBatchCommitTransport    bool
	dropBatchBeforeAdmission    bool
	rejectBatchOnce             bool
	failBatchApply              bool
	failBatchCancelTransport    bool
	failBatchStatusTransport    bool
	failBatchAcknowledgeOnce    bool
	mutationRequest             *pb.MutationRequest
	mutationState               pb.CommitState
	mutationErrorCode           pb.ErrorCode
	mutationErrorMessage        string
	mutationCalls               int
	mutationStatusCalls         int
	mutationAcknowledgeCalls    int
	mutationExpiration          int64
	failMutationTransport       bool
	failMutationAcknowledgeOnce bool
	mutationRetired             bool
	rejectNextMutation          bool
}

func (s *transactionTestServer) BeginTransaction(_ context.Context, request *pb.SecureRequest) (*pb.SecureReply, error) {
	return s.unary(request, "BeginTransaction", func([]byte) (proto.Message, error) {
		return &pb.BeginTransactionReply{TransactionId: s.transactionID}, nil
	})
}

func (s *transactionTestServer) TransactionOperation(_ context.Context, request *pb.SecureRequest) (*pb.SecureReply, error) {
	return s.unary(request, "TransactionOperation", func(plain []byte) (proto.Message, error) {
		input := new(pb.TransactionOperationRequest)
		if err := proto.Unmarshal(plain, input); err != nil {
			return nil, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		switch input.GetOperation() {
		case pb.TransactionOperation_TRANSACTION_OPERATION_PUT:
			s.values[string(input.GetKey())] = append([]byte(nil), input.GetValue()...)
		case pb.TransactionOperation_TRANSACTION_OPERATION_DELETE:
			delete(s.values, string(input.GetKey()))
		case pb.TransactionOperation_TRANSACTION_OPERATION_PUT_WITH_TTL:
			s.values[string(input.GetKey())] = append([]byte(nil), input.GetValue()...)
			s.expirations[string(input.GetKey())] = time.Now().Add(time.Duration(input.GetTtlNanoseconds())).Unix()
		case pb.TransactionOperation_TRANSACTION_OPERATION_SET_TTL:
			s.expirations[string(input.GetKey())] = time.Now().Add(time.Duration(input.GetTtlNanoseconds())).Unix()
		case pb.TransactionOperation_TRANSACTION_OPERATION_GET:
			return &pb.ValueReply{Value: append([]byte(nil), s.values[string(input.GetKey())]...)}, nil
		case pb.TransactionOperation_TRANSACTION_OPERATION_HAS:
			_, ok := s.values[string(input.GetKey())]
			return &pb.BoolReply{Value: ok}, nil
		case pb.TransactionOperation_TRANSACTION_OPERATION_GET_SIZE:
			return &pb.IntReply{Value: int64(len(s.values[string(input.GetKey())]))}, nil
		case pb.TransactionOperation_TRANSACTION_OPERATION_GET_EXPIRATION:
			return &pb.IntReply{Value: s.expirations[string(input.GetKey())]}, nil
		case pb.TransactionOperation_TRANSACTION_OPERATION_SYNC:
		}
		return &pb.Empty{}, nil
	})
}

func (s *transactionTestServer) TransactionQuery(request *pb.SecureRequest, stream pb.Datastore_TransactionQueryServer) error {
	aad := protocol.SecureAAD(request.GetSessionId(), request.GetSequence(), request.GetRequestId(), "TransactionQuery")
	plain, err := protocol.Open(s.aead, request.GetNonce(), request.GetCiphertext(), aad)
	if err != nil {
		return err
	}
	input := new(pb.TransactionQueryRequest)
	if err := proto.Unmarshal(plain, input); err != nil {
		return err
	}
	s.mu.Lock()
	entries := make([]*pb.QueryEntry, 0, len(s.values))
	for key, value := range s.values {
		entries = append(entries, &pb.QueryEntry{Key: key, Value: append([]byte(nil), value...), Size: int64(len(value)), ExpirationUnixSeconds: s.expirations[key]})
	}
	s.mu.Unlock()
	return s.sendTransactionBatch(request, aad, &pb.QueryBatch{BatchIndex: 1, Entries: entries, Done: true}, stream)
}

func (s *transactionTestServer) CommitTransaction(_ context.Context, request *pb.SecureRequest) (*pb.SecureReply, error) {
	reply, err := s.unary(request, "CommitTransaction", func(plain []byte) (proto.Message, error) {
		input := new(pb.CommitTransactionRequest)
		if err := proto.Unmarshal(plain, input); err != nil {
			return nil, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.commitCalls++
		s.commitOperationIDs = append(s.commitOperationIDs, input.GetOperationId())
		s.committed = true
		state := s.commitState
		if state == pb.CommitState_COMMIT_STATE_UNSPECIFIED {
			state = pb.CommitState_COMMIT_STATE_COMMITTED
		}
		return &pb.CommitTransactionReply{State: state}, nil
	})
	if err == nil && s.failCommitTransport {
		return nil, status.Error(codes.DeadlineExceeded, "ambiguous commit transport failure")
	}
	return reply, err
}

func (s *transactionTestServer) CommitStatus(_ context.Context, request *pb.SecureRequest) (*pb.SecureReply, error) {
	reply, err := s.unary(request, "CommitStatus", func(plain []byte) (proto.Message, error) {
		input := new(pb.CommitTransactionRequest)
		if err := proto.Unmarshal(plain, input); err != nil {
			return nil, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.statusCalls++
		s.commitOperationIDs = append(s.commitOperationIDs, input.GetOperationId())
		state := pb.CommitState_COMMIT_STATE_UNKNOWN
		if s.committed {
			state = pb.CommitState_COMMIT_STATE_COMMITTED
		}
		return &pb.CommitTransactionReply{State: state}, nil
	})
	if err == nil && s.failCommitStatusTransport {
		return nil, status.Error(codes.Unauthenticated, "test session unavailable")
	}
	return reply, err
}

func (s *transactionTestServer) CommitAcknowledge(_ context.Context, request *pb.SecureRequest) (*pb.SecureReply, error) {
	reply, err := s.unary(request, "CommitAcknowledge", func(plain []byte) (proto.Message, error) {
		input := new(pb.CommitTransactionRequest)
		if err := proto.Unmarshal(plain, input); err != nil {
			return nil, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.commitAcknowledgeCalls++
		return &pb.CommitTransactionReply{State: pb.CommitState_COMMIT_STATE_RETIRED}, nil
	})
	if err == nil && s.failCommitAcknowledge {
		return nil, status.Error(codes.DeadlineExceeded, "lost commit acknowledgement response")
	}
	return reply, err
}

func (s *transactionTestServer) DiscardTransaction(_ context.Context, request *pb.SecureRequest) (*pb.SecureReply, error) {
	return s.unary(request, "DiscardTransaction", func([]byte) (proto.Message, error) {
		s.mu.Lock()
		s.discarded = true
		s.mu.Unlock()
		return &pb.Empty{}, nil
	})
}

func (s *transactionTestServer) Mutate(_ context.Context, request *pb.SecureRequest) (*pb.SecureReply, error) {
	reply, err := s.unary(request, "Mutate", func(plain []byte) (proto.Message, error) {
		input := new(pb.MutationRequest)
		if err := proto.Unmarshal(plain, input); err != nil {
			return nil, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.mutationCalls++
		if s.rejectNextMutation {
			s.rejectNextMutation = false
			return nil, errors.New("deterministic mutation rejection")
		}
		s.mutationRequest = proto.Clone(input).(*pb.MutationRequest)
		state := s.mutationState
		if state == pb.CommitState_COMMIT_STATE_UNSPECIFIED {
			state = pb.CommitState_COMMIT_STATE_COMMITTED
		}
		if state == pb.CommitState_COMMIT_STATE_COMMITTED {
			switch input.GetKind() {
			case pb.MutationKind_MUTATION_KIND_PUT:
				s.values[string(input.GetKey())] = append([]byte(nil), input.GetValue()...)
			case pb.MutationKind_MUTATION_KIND_DELETE:
				delete(s.values, string(input.GetKey()))
			case pb.MutationKind_MUTATION_KIND_PUT_WITH_TTL:
				s.values[string(input.GetKey())] = append([]byte(nil), input.GetValue()...)
				s.mutationExpiration = time.Now().Add(time.Duration(input.GetTtlNanoseconds())).UnixNano()
			case pb.MutationKind_MUTATION_KIND_SET_TTL:
				s.mutationExpiration = time.Now().Add(time.Duration(input.GetTtlNanoseconds())).UnixNano()
			}
		}
		return &pb.MutationReply{State: state, ErrorCode: s.mutationErrorCode, ErrorMessage: s.mutationErrorMessage}, nil
	})
	if err == nil && s.failMutationTransport {
		return nil, status.Error(codes.DeadlineExceeded, "mutation applied but reply lost")
	}
	return reply, err
}

func (s *transactionTestServer) MutationStatus(_ context.Context, request *pb.SecureRequest) (*pb.SecureReply, error) {
	return s.unary(request, "MutationStatus", func(plain []byte) (proto.Message, error) {
		input := new(pb.MutationStatusRequest)
		if err := proto.Unmarshal(plain, input); err != nil {
			return nil, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.mutationStatusCalls++
		if s.mutationRetired {
			return &pb.MutationReply{State: pb.CommitState_COMMIT_STATE_UNKNOWN}, nil
		}
		state := s.mutationState
		if state == pb.CommitState_COMMIT_STATE_UNSPECIFIED {
			state = pb.CommitState_COMMIT_STATE_COMMITTED
		}
		if s.mutationRequest == nil || input.GetOperationId() != s.mutationRequest.GetOperationId() ||
			input.GetKind() != s.mutationRequest.GetKind() || !bytes.Equal(input.GetKey(), s.mutationRequest.GetKey()) ||
			!bytes.Equal(input.GetPayloadDigest(), s.mutationRequest.GetPayloadDigest()) {
			state = pb.CommitState_COMMIT_STATE_UNKNOWN
		}
		return &pb.MutationReply{State: state, ErrorCode: s.mutationErrorCode, ErrorMessage: s.mutationErrorMessage}, nil
	})
}

func (s *transactionTestServer) MutationAcknowledge(_ context.Context, request *pb.SecureRequest) (*pb.SecureReply, error) {
	reply, err := s.unary(request, "MutationAcknowledge", func([]byte) (proto.Message, error) {
		s.mu.Lock()
		s.mutationAcknowledgeCalls++
		s.mutationRetired = true
		s.mu.Unlock()
		return &pb.MutationReply{State: pb.CommitState_COMMIT_STATE_RETIRED}, nil
	})
	s.mu.Lock()
	fail := s.failMutationAcknowledgeOnce
	s.failMutationAcknowledgeOnce = false
	s.mu.Unlock()
	if err == nil && fail {
		return nil, status.Error(codes.DeadlineExceeded, "lost mutation acknowledgement response")
	}
	return reply, err
}

func (s *transactionTestServer) BatchCommit(_ context.Context, request *pb.SecureRequest) (*pb.SecureReply, error) {
	s.mu.Lock()
	drop := s.dropBatchBeforeAdmission
	s.dropBatchBeforeAdmission = false
	s.mu.Unlock()
	if drop {
		return nil, status.Error(codes.DeadlineExceeded, "request lost before admission")
	}
	return s.batchUnary(request, "BatchCommit", func(plain []byte) (proto.Message, bool, error) {
		input := new(pb.BatchCommitRequest)
		if err := proto.Unmarshal(plain, input); err != nil {
			return nil, false, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.batchCommitCalls++
		s.batchOperationID = input.GetOperationId()
		s.batchOperationSequences = append(s.batchOperationSequences, input.GetOperationSequence())
		s.batchDigest = append([]byte(nil), input.GetPayloadDigest()...)
		s.batchOperations = input.GetOperations()
		s.batchState = pb.CommitState_COMMIT_STATE_COMMITTED
		if s.failBatchApply {
			s.batchState = pb.CommitState_COMMIT_STATE_FAILED
		}
		return &pb.BatchReply{State: s.batchState}, s.failBatchCommitTransport, nil
	})
}

func (s *transactionTestServer) BatchStatus(_ context.Context, request *pb.SecureRequest) (*pb.SecureReply, error) {
	reply, err := s.batchUnary(request, "BatchStatus", func(plain []byte) (proto.Message, bool, error) {
		input := new(pb.BatchStatusRequest)
		if err := proto.Unmarshal(plain, input); err != nil {
			return nil, false, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.batchStatusCalls++
		if s.failBatchStatusTransport {
			return nil, true, nil
		}
		if input.GetOperationId() != s.batchOperationID || !bytes.Equal(input.GetPayloadDigest(), s.batchDigest) {
			return &pb.BatchReply{State: pb.CommitState_COMMIT_STATE_UNKNOWN}, false, nil
		}
		return &pb.BatchReply{State: s.batchState}, false, nil
	})
	return reply, err
}

func (s *transactionTestServer) BatchCancel(_ context.Context, request *pb.SecureRequest) (*pb.SecureReply, error) {
	return s.batchUnary(request, "BatchCancel", func(plain []byte) (proto.Message, bool, error) {
		input := new(pb.BatchCancelRequest)
		if err := proto.Unmarshal(plain, input); err != nil {
			return nil, false, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.batchCancelCalls++
		s.batchOperationID = input.GetOperationId()
		s.batchOperationSequences = append(s.batchOperationSequences, input.GetOperationSequence())
		s.batchDigest = append([]byte(nil), input.GetPayloadDigest()...)
		s.batchState = pb.CommitState_COMMIT_STATE_CANCELED
		return &pb.BatchReply{State: s.batchState}, s.failBatchCancelTransport, nil
	})
}

func (s *transactionTestServer) BatchAcknowledge(_ context.Context, request *pb.SecureRequest) (*pb.SecureReply, error) {
	return s.batchUnary(request, "BatchAcknowledge", func(plain []byte) (proto.Message, bool, error) {
		input := new(pb.BatchAcknowledgeRequest)
		if err := proto.Unmarshal(plain, input); err != nil {
			return nil, false, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.batchAcknowledgeCalls++
		// Real service forgets acknowledged results even when the ACK reply is lost.
		s.batchState = pb.CommitState_COMMIT_STATE_UNKNOWN
		fail := s.failBatchAcknowledgeOnce
		s.failBatchAcknowledgeOnce = false
		return &pb.BatchReply{State: pb.CommitState_COMMIT_STATE_RETIRED}, fail, nil
	})
}

func (s *transactionTestServer) batchUnary(request *pb.SecureRequest, method string, operation func([]byte) (proto.Message, bool, error)) (*pb.SecureReply, error) {
	aad := protocol.SecureAAD(request.GetSessionId(), request.GetSequence(), request.GetRequestId(), method)
	plain, err := protocol.Open(s.aead, request.GetNonce(), request.GetCiphertext(), aad)
	if err != nil {
		return nil, err
	}
	message, failTransport, err := operation(plain)
	if err != nil {
		return nil, err
	}
	if failTransport {
		return nil, status.Error(codes.DeadlineExceeded, "ambiguous test transport failure")
	}
	payload, err := proto.Marshal(message)
	if err != nil {
		return nil, err
	}
	result := &pb.OperationResult{ErrorCode: pb.ErrorCode_ERROR_CODE_OK, Payload: payload}
	s.mu.Lock()
	if s.rejectBatchOnce && (method == "BatchCommit" || method == "BatchCancel") {
		s.rejectBatchOnce = false
		s.batchState = pb.CommitState_COMMIT_STATE_UNKNOWN
		result = &pb.OperationResult{ErrorCode: pb.ErrorCode_ERROR_CODE_RESOURCE_EXHAUSTED, ErrorMessage: "batch terminal result limit reached"}
	}
	s.mu.Unlock()
	resultBytes, err := proto.Marshal(result)
	if err != nil {
		return nil, err
	}
	nonce, ciphertext, err := protocol.Seal(s.aead, resultBytes, aad)
	if err != nil {
		return nil, err
	}
	return &pb.SecureReply{Sequence: request.GetSequence(), RequestId: request.GetRequestId(), Nonce: nonce, Ciphertext: ciphertext}, nil
}

func (s *transactionTestServer) unary(request *pb.SecureRequest, method string, operation func([]byte) (proto.Message, error)) (*pb.SecureReply, error) {
	aad := protocol.SecureAAD(request.GetSessionId(), request.GetSequence(), request.GetRequestId(), method)
	plain, err := protocol.Open(s.aead, request.GetNonce(), request.GetCiphertext(), aad)
	if err != nil {
		return nil, err
	}
	message, operationErr := operation(plain)
	result := &pb.OperationResult{ErrorCode: pb.ErrorCode_ERROR_CODE_OK}
	if operationErr != nil {
		result.ErrorCode = pb.ErrorCode_ERROR_CODE_INTERNAL
		result.ErrorMessage = operationErr.Error()
	}
	if message != nil {
		result.Payload, err = proto.Marshal(message)
		if err != nil {
			return nil, err
		}
	}
	if method == "CommitTransaction" {
		s.mu.Lock()
		if s.commitHasError {
			result.ErrorCode = s.commitErrorCode
			result.ErrorMessage = "commit failed"
		}
		s.mu.Unlock()
	}
	resultBytes, err := proto.Marshal(result)
	if err != nil {
		return nil, err
	}
	nonce, ciphertext, err := protocol.Seal(s.aead, resultBytes, aad)
	if err != nil {
		return nil, err
	}
	return &pb.SecureReply{Sequence: request.GetSequence(), RequestId: request.GetRequestId(), Nonce: nonce, Ciphertext: ciphertext}, nil
}

func (s *transactionTestServer) sendTransactionBatch(request *pb.SecureRequest, aad []byte, batch *pb.QueryBatch, stream pb.Datastore_TransactionQueryServer) error {
	payload, err := proto.Marshal(batch)
	if err != nil {
		return err
	}
	resultBytes, err := proto.Marshal(&pb.OperationResult{ErrorCode: pb.ErrorCode_ERROR_CODE_OK, Payload: payload})
	if err != nil {
		return err
	}
	nonce, ciphertext, err := protocol.Seal(s.aead, resultBytes, aad)
	if err != nil {
		return err
	}
	return stream.Send(&pb.SecureReply{Sequence: request.GetSequence(), RequestId: request.GetRequestId(), Nonce: nonce, Ciphertext: ciphertext})
}

func TestRemoteTransactionClientCompatibility(t *testing.T) {
	datastore, server, closeServer := newRemoteTransactionTestDatastore(t)
	defer closeServer()
	ctx := context.Background()
	transaction, err := datastore.NewTransaction(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	ttlTransaction := transaction.(ds.TTL)
	key := ds.NewKey("/items/a")
	if err := ttlTransaction.PutWithTTL(ctx, key, []byte("value"), time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := transaction.(ds.Datastore).Sync(ctx, key); err != nil {
		t.Fatal(err)
	}
	value, err := transaction.Get(ctx, key)
	if err != nil || string(value) != "value" {
		t.Fatalf("get = %q, %v", value, err)
	}
	if exists, err := transaction.Has(ctx, key); err != nil || !exists {
		t.Fatalf("has = %v, %v", exists, err)
	}
	if size, err := transaction.GetSize(ctx, key); err != nil || size != len("value") {
		t.Fatalf("size = %d, %v", size, err)
	}
	if expiration, err := ttlTransaction.GetExpiration(ctx, key); err != nil || expiration.Before(time.Now()) {
		t.Fatalf("expiration = %v, %v", expiration, err)
	}
	results, err := transaction.Query(ctx, dsq.Query{Prefix: "/items", Filters: []dsq.Filter{dsq.FilterKeyCompare{Op: dsq.Equal, Key: "/items/a"}}})
	if err != nil {
		t.Fatal(err)
	}
	entries, err := results.Rest()
	if err != nil || len(entries) != 1 || entries[0].Key != "/items/a" {
		t.Fatalf("query entries = %#v, %v", entries, err)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Get(ctx, key); !errors.Is(err, ErrClosed) {
		t.Fatalf("use after commit = %v, want ErrClosed", err)
	}
	server.mu.Lock()
	commitCalls := server.commitCalls
	statusCalls := server.statusCalls
	acknowledgeCalls := server.commitAcknowledgeCalls
	server.mu.Unlock()
	if commitCalls != 1 || statusCalls != 0 || acknowledgeCalls != 1 {
		t.Fatalf("commit calls = %d, status calls = %d, ACK calls = %d", commitCalls, statusCalls, acknowledgeCalls)
	}

	discarded, err := datastore.NewTransaction(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	discarded.Discard(ctx)
	if err := discarded.Put(ctx, ds.NewKey("/discarded"), []byte("no")); !errors.Is(err, ErrClosed) {
		t.Fatalf("use after discard = %v, want ErrClosed", err)
	}
	server.mu.Lock()
	wasDiscarded := server.discarded
	server.mu.Unlock()
	if !wasDiscarded {
		t.Fatal("remote discard was not sent")
	}
}

func TestRemoteDatastoreCloseCancelsUnconsumedTransactionQuery(t *testing.T) {
	datastore, _, closeServer := newRemoteTransactionTestDatastore(t)
	defer closeServer()
	transaction, err := datastore.NewTransaction(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if err := transaction.Put(context.Background(), ds.NewKey("/items/a"), []byte("value")); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Query(context.Background(), dsq.Query{Prefix: "/items"}); err != nil {
		t.Fatal(err)
	}
	closed := make(chan error, 1)
	go func() { closed <- datastore.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("datastore close deadlocked on unconsumed transaction query")
	}
	if _, err := transaction.Query(context.Background(), dsq.Query{}); !errors.Is(err, ErrClosed) {
		t.Fatalf("transaction query after close = %v, want ErrClosed", err)
	}
	if _, err := transaction.(dsextensions.TxnExt).QueryExtended(context.Background(), dsextensions.QueryExt{}); !errors.Is(err, ErrClosed) {
		t.Fatalf("transaction extended query after close = %v, want ErrClosed", err)
	}
}

func TestRemoteBatchClientOrderingCopiesAndCloses(t *testing.T) {
	datastore, server, closeServer := newRemoteTransactionTestDatastore(t)
	defer closeServer()
	ctx := context.Background()
	remoteBatch, err := datastore.Batch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	value := []byte("first")
	if err := remoteBatch.Put(ctx, ds.NewKey("/same"), value); err != nil {
		t.Fatal(err)
	}
	value[0] = 'X'
	if err := remoteBatch.Delete(ctx, ds.NewKey("/same")); err != nil {
		t.Fatal(err)
	}
	if err := remoteBatch.Put(ctx, ds.NewKey("/same"), []byte("last")); err != nil {
		t.Fatal(err)
	}
	if err := remoteBatch.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := remoteBatch.Put(ctx, ds.NewKey("/closed"), nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("put after commit = %v, want ErrClosed", err)
	}
	if err := remoteBatch.(cancelableBatch).Cancel(); !errors.Is(err, ErrClosed) {
		t.Fatalf("cancel after commit = %v, want ErrClosed", err)
	}
	server.mu.Lock()
	operations := server.batchOperations
	commitCalls := server.batchCommitCalls
	server.mu.Unlock()
	if commitCalls != 1 || len(operations) != 3 {
		t.Fatalf("commit calls = %d, operations = %d", commitCalls, len(operations))
	}
	if string(operations[0].GetValue()) != "first" || operations[1].GetOperation() != pb.BatchOperationType_BATCH_OPERATION_TYPE_DELETE || string(operations[2].GetValue()) != "last" {
		t.Fatalf("unexpected ordered operations: %#v", operations)
	}
}

func TestRemoteBatchSequenceFollowsCommitArrivalNotCreation(t *testing.T) {
	datastore, server, closeServer := newRemoteTransactionTestDatastore(t)
	defer closeServer()
	firstCreated, err := datastore.Batch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	secondCreated, err := datastore.Batch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := secondCreated.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := firstCreated.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	server.mu.Lock()
	sequences := append([]uint64(nil), server.batchOperationSequences...)
	server.mu.Unlock()
	if len(sequences) != 2 || sequences[0] != 1 || sequences[1] != 2 {
		t.Fatalf("commit arrival sequences = %v, want [1 2]", sequences)
	}
}

func TestRemoteBatchLostAcknowledgeRetriesIdempotently(t *testing.T) {
	datastore, server, closeServer := newRemoteTransactionTestDatastore(t)
	defer closeServer()
	server.failBatchAcknowledgeOnce = true
	batch, err := datastore.Batch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := batch.Commit(context.Background()); !errors.Is(err, ErrRemoteBatchCommitUncertain) {
		t.Fatalf("commit with lost ACK = %v, want uncertainty", err)
	}
	if err := batch.Commit(context.Background()); err != nil {
		t.Fatalf("ACK retry: %v", err)
	}
	server.mu.Lock()
	commitCalls := server.batchCommitCalls
	statusCalls := server.batchStatusCalls
	acknowledgeCalls := server.batchAcknowledgeCalls
	sequences := append([]uint64(nil), server.batchOperationSequences...)
	server.mu.Unlock()
	if commitCalls != 1 || statusCalls != 0 || acknowledgeCalls != 2 {
		t.Fatalf("commit calls = %d, status calls = %d, ACK calls = %d", commitCalls, statusCalls, acknowledgeCalls)
	}
	if len(sequences) != 1 || sequences[0] != 1 {
		t.Fatalf("operation sequence changed across ACK retry: %v", sequences)
	}
}

func TestRemoteBatchAmbiguousCommitUsesStatusWithoutReapply(t *testing.T) {
	datastore, server, closeServer := newRemoteTransactionTestDatastore(t)
	defer closeServer()
	server.failBatchCommitTransport = true
	batch, err := datastore.Batch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := batch.Put(context.Background(), ds.NewKey("/a"), []byte("value")); err != nil {
		t.Fatal(err)
	}
	if err := batch.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	server.mu.Lock()
	commitCalls := server.batchCommitCalls
	statusCalls := server.batchStatusCalls
	operationID := server.batchOperationID
	server.mu.Unlock()
	if commitCalls != 1 || statusCalls != 1 || operationID == "" {
		t.Fatalf("commit calls = %d, status calls = %d, operation ID = %q", commitCalls, statusCalls, operationID)
	}
}

func TestRemoteBatchUnknownStatusRemainsUncertain(t *testing.T) {
	datastore, server, closeServer := newRemoteTransactionTestDatastore(t)
	defer closeServer()
	acquiredBatch, err := datastore.Batch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	remoteBatch := acquiredBatch.(*batch)
	digest, err := protocol.BatchPayloadDigest(remoteBatch.operations)
	if err != nil {
		t.Fatal(err)
	}
	remoteBatch.sessionID = datastore.remote.sessionID
	remoteBatch.operationSequence = 1
	server.batchOperationID = remoteBatch.operationID
	server.batchDigest = append([]byte(nil), digest...)
	server.batchState = pb.CommitState_COMMIT_STATE_UNKNOWN
	if err := datastore.remote.resolveBatchStatus(context.Background(), remoteBatch, digest, ErrRemoteBatchCommitUncertain, ErrRemoteBatchCommitUncertain); !errors.Is(err, ErrRemoteBatchCommitUncertain) {
		t.Fatalf("UNKNOWN status = %v, want commit uncertainty", err)
	}
	server.mu.Lock()
	acknowledgeCalls := server.batchAcknowledgeCalls
	server.mu.Unlock()
	if acknowledgeCalls != 0 {
		t.Fatalf("UNKNOWN status sent %d acknowledgements", acknowledgeCalls)
	}
}

func TestRemoteBatchUncertainCommitCanceledStatusRetryRemainsUsable(t *testing.T) {
	datastore, server, closeServer := newRemoteTransactionTestDatastore(t)
	defer closeServer()
	server.failBatchCommitTransport = true
	server.failBatchStatusTransport = true
	batch, err := datastore.Batch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := batch.Commit(context.Background()); !errors.Is(err, ErrRemoteBatchCommitUncertain) {
		t.Fatalf("commit error = %v, want uncertainty", err)
	}
	server.mu.Lock()
	rpcCalls := server.rpcCalls
	server.mu.Unlock()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := batch.Commit(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled status retry = %v, want context.Canceled", err)
	}
	server.mu.Lock()
	if server.rpcCalls != rpcCalls {
		t.Fatalf("canceled status retry dispatched %d RPCs", server.rpcCalls-rpcCalls)
	}
	server.mu.Unlock()
	server.failBatchStatusTransport = false
	if err := batch.Commit(context.Background()); err != nil {
		t.Fatalf("live status retry after cancellation: %v", err)
	}
	server.mu.Lock()
	commitCalls := server.batchCommitCalls
	statusCalls := server.batchStatusCalls
	server.mu.Unlock()
	if commitCalls != 1 || statusCalls != 2 {
		t.Fatalf("commit calls = %d, status calls = %d", commitCalls, statusCalls)
	}
}

func TestRemoteBatchCancelRecoveryAndLocalLimits(t *testing.T) {
	datastore, server, closeServer := newRemoteTransactionTestDatastore(t)
	defer closeServer()
	server.failBatchCancelTransport = true
	batch, err := datastore.Batch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := batch.(cancelableBatch).Cancel(); err != nil {
		t.Fatal(err)
	}
	if err := batch.Commit(context.Background()); !errors.Is(err, ErrClosed) {
		t.Fatalf("commit after cancel = %v, want ErrClosed", err)
	}
	server.mu.Lock()
	cancelCalls := server.batchCancelCalls
	statusCalls := server.batchStatusCalls
	server.mu.Unlock()
	if cancelCalls != 1 || statusCalls != 1 {
		t.Fatalf("cancel calls = %d, status calls = %d", cancelCalls, statusCalls)
	}

	limited, err := datastore.Batch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	tooLarge := make([]byte, protocol.MaxBatchValueBytes+1)
	if err := limited.Put(context.Background(), ds.NewKey("/large"), tooLarge); !errors.Is(err, protocol.ErrBatchValueTooLarge) {
		t.Fatalf("large value error = %v", err)
	}
	if err := limited.(cancelableBatch).Cancel(); err != nil {
		t.Fatal(err)
	}
}

func TestRemoteBatchUncertainCancelFreezesPayload(t *testing.T) {
	datastore, server, closeServer := newRemoteTransactionTestDatastore(t)
	defer closeServer()
	server.failBatchCancelTransport = true
	server.failBatchStatusTransport = true
	batch, err := datastore.Batch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := batch.Put(context.Background(), ds.NewKey("/frozen"), []byte("value")); err != nil {
		t.Fatal(err)
	}
	if err := batch.(cancelableBatch).Cancel(); !errors.Is(err, ErrRemoteBatchCancelUncertain) {
		t.Fatalf("cancel error = %v, want uncertainty", err)
	}
	server.mu.Lock()
	digest := append([]byte(nil), server.batchDigest...)
	server.mu.Unlock()
	if err := batch.Put(context.Background(), ds.NewKey("/late"), []byte("change")); !errors.Is(err, ErrClosed) {
		t.Fatalf("put after uncertain cancel = %v, want ErrClosed", err)
	}
	if err := batch.Delete(context.Background(), ds.NewKey("/frozen")); !errors.Is(err, ErrClosed) {
		t.Fatalf("delete after uncertain cancel = %v, want ErrClosed", err)
	}
	server.failBatchStatusTransport = false
	if err := batch.(cancelableBatch).Cancel(); err != nil {
		t.Fatal(err)
	}
	server.mu.Lock()
	cancelCalls := server.batchCancelCalls
	statusCalls := server.batchStatusCalls
	gotDigest := append([]byte(nil), server.batchDigest...)
	server.mu.Unlock()
	if cancelCalls != 1 || statusCalls != 2 || !bytes.Equal(gotDigest, digest) {
		t.Fatalf("cancel calls = %d, status calls = %d, digest changed = %v", cancelCalls, statusCalls, !bytes.Equal(gotDigest, digest))
	}
}

func TestRemoteTransactionUncertainCommitRetriesStatusOnly(t *testing.T) {
	datastore, server, closeServer := newRemoteTransactionTestDatastore(t)
	defer closeServer()
	server.failCommitTransport = true
	server.failCommitStatusTransport = true
	transaction, err := datastore.NewTransaction(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if err := transaction.Commit(context.Background()); !errors.Is(err, ErrRemoteCommitUncertain) {
		t.Fatalf("commit error = %v, want uncertainty", err)
	}
	if err := transaction.Put(context.Background(), ds.NewKey("/late"), []byte("change")); !errors.Is(err, ErrClosed) {
		t.Fatalf("put after uncertain commit = %v, want ErrClosed", err)
	}
	transaction.Discard(context.Background())
	server.mu.Lock()
	rpcCalls := server.rpcCalls
	server.mu.Unlock()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := transaction.Commit(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled status retry = %v, want context.Canceled", err)
	}
	server.mu.Lock()
	if server.rpcCalls != rpcCalls {
		t.Fatalf("canceled status retry dispatched %d RPCs", server.rpcCalls-rpcCalls)
	}
	server.mu.Unlock()
	server.failCommitStatusTransport = false
	if err := transaction.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	server.mu.Lock()
	commitCalls := server.commitCalls
	statusCalls := server.statusCalls
	acknowledgeCalls := server.commitAcknowledgeCalls
	operationIDs := append([]string(nil), server.commitOperationIDs...)
	discarded := server.discarded
	server.mu.Unlock()
	if commitCalls != 1 || statusCalls != 2 || acknowledgeCalls != 1 || len(operationIDs) != 3 {
		t.Fatalf("commit calls = %d, status calls = %d, ACK calls = %d, operation IDs = %v", commitCalls, statusCalls, acknowledgeCalls, operationIDs)
	}
	if operationIDs[0] == "" || operationIDs[0] != operationIDs[1] || operationIDs[0] != operationIDs[2] {
		t.Fatalf("commit operation ID was not stable: %v", operationIDs)
	}
	if discarded {
		t.Fatal("uncertain transaction was discarded")
	}
}

type mutationRecoveryTestServer struct {
	*transactionTestServer
	stale          bool
	loseAck        bool
	recoveredState pb.CommitState
	statusSequence uint64
	highwater      uint64
	ackCalls       int
}

func (s *mutationRecoveryTestServer) Mutate(ctx context.Context, request *pb.SecureRequest) (*pb.SecureReply, error) {
	if !s.stale {
		aad := protocol.SecureAAD(request.GetSessionId(), request.GetSequence(), request.GetRequestId(), "Mutate")
		plain, err := protocol.Open(s.aead, request.GetNonce(), request.GetCiphertext(), aad)
		if err != nil {
			return nil, err
		}
		input := new(pb.MutationRequest)
		if err := proto.Unmarshal(plain, input); err != nil {
			return nil, err
		}
		s.mu.Lock()
		if input.GetOperationSequence() != s.highwater+1 {
			s.mu.Unlock()
			return nil, status.Error(codes.InvalidArgument, "mutation sequence out of order")
		}
		s.highwater = input.GetOperationSequence()
		s.mu.Unlock()
	}
	return s.transactionTestServer.Mutate(ctx, request)
}

func (s *mutationRecoveryTestServer) MutationStatus(_ context.Context, request *pb.SecureRequest) (*pb.SecureReply, error) {
	if s.stale {
		return nil, status.Error(codes.Unauthenticated, "expired session")
	}
	return s.unary(request, "MutationStatus", func(plain []byte) (proto.Message, error) {
		input := new(pb.MutationStatusRequest)
		if err := proto.Unmarshal(plain, input); err != nil {
			return nil, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.mutationStatusCalls++
		s.statusSequence = input.GetOperationSequence()
		return &pb.MutationReply{State: s.recoveredState}, nil
	})
}

func (s *mutationRecoveryTestServer) MutationAcknowledge(ctx context.Context, request *pb.SecureRequest) (*pb.SecureReply, error) {
	s.mu.Lock()
	s.ackCalls++
	lose := s.loseAck && s.ackCalls == 1
	s.mu.Unlock()
	if s.stale {
		if lose {
			return nil, status.Error(codes.DeadlineExceeded, "ACK lost")
		}
		return nil, status.Error(codes.Unauthenticated, "expired session")
	}
	return s.unary(request, "MutationAcknowledge", func(plain []byte) (proto.Message, error) {
		input := new(pb.MutationStatusRequest)
		if err := proto.Unmarshal(plain, input); err != nil {
			return nil, err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.mutationRequest == nil || input.GetOperationId() != s.mutationRequest.GetOperationId() {
			return nil, ds.ErrNotFound
		}
		return &pb.MutationReply{State: pb.CommitState_COMMIT_STATE_RETIRED}, nil
	})
}

func TestRemoteUnaryMutationSessionReplacementRecovery(t *testing.T) {
	for _, scenario := range []struct {
		name    string
		failed  bool
		loseAck bool
		unknown bool
	}{
		{name: "failed TTL ACK unauthenticated", failed: true},
		{name: "failed TTL ACK lost then unauthenticated", failed: true, loseAck: true},
		{name: "committed receipt old sequence"},
		{name: "unknown remains blocked", unknown: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			aead, err := protocol.NewAEAD(bytes.Repeat([]byte{11}, protocol.SessionKeySize))
			if err != nil {
				t.Fatal(err)
			}
			old := &mutationRecoveryTestServer{transactionTestServer: &transactionTestServer{aead: aead, values: make(map[string][]byte)}, stale: true, loseAck: scenario.loseAck}
			if scenario.failed {
				old.mutationState = pb.CommitState_COMMIT_STATE_FAILED
				old.mutationErrorCode = pb.ErrorCode_ERROR_CODE_NOT_FOUND
			} else {
				old.failMutationTransport = true
			}
			replacement := &mutationRecoveryTestServer{transactionTestServer: &transactionTestServer{aead: aead, values: make(map[string][]byte)}, recoveredState: pb.CommitState_COMMIT_STATE_COMMITTED}
			if scenario.unknown {
				replacement.recoveredState = pb.CommitState_COMMIT_STATE_UNKNOWN
			}
			oldConn, closeOld := newRemoteTestConnection(t, old)
			defer closeOld()
			newConn, closeNew := newRemoteTestConnection(t, replacement)
			defer closeNew()
			originalDial := remoteDialAndAttestMode
			defer func() { remoteDialAndAttestMode = originalDial }()
			remoteDialAndAttestMode = func(context.Context, string, []byte, []byte, string, string, time.Duration) (*remoteClient, error) {
				return &remoteClient{conn: newConn, client: pb.NewDatastoreClient(newConn), sessionID: "new-session", aead: aead, engineKey: make([]byte, 32)}, nil
			}
			remote := &remoteClient{conn: oldConn, client: pb.NewDatastoreClient(oldConn), sessionID: "old-session", aead: aead,
				socketPath: "/test.sock", engineKey: make([]byte, 32), clientSignature: []byte("signature"), serviceEnclaveID: strings.Repeat("a", 64)}
			remote.mutationSequence.Store(4)
			if scenario.failed {
				if err := remote.setTTL(context.Background(), []byte("/missing"), time.Hour); !errors.Is(err, ds.ErrNotFound) {
					t.Fatalf("SetTTL = %v", err)
				}
			} else {
				if err := remote.put(context.Background(), []byte("/old"), []byte("value")); !errors.Is(err, ErrRemoteWriteUncertain) {
					t.Fatalf("initial Put = %v", err)
				}
			}
			err = remote.put(context.Background(), []byte("/new"), []byte("new value"))
			if scenario.unknown {
				if !errors.Is(err, ErrRemoteWriteUncertain) || remote.pendingMutation == nil {
					t.Fatalf("unknown pending result = %v", err)
				}
				if err := remote.put(context.Background(), []byte("/another"), []byte("value")); !errors.Is(err, ErrRemoteWriteUncertain) {
					t.Fatalf("second blocked Put = %v", err)
				}
			} else if err != nil {
				t.Fatalf("new Put after recovery = %v", err)
			}
			old.mu.Lock()
			oldCalls := old.mutationCalls
			old.mu.Unlock()
			replacement.mu.Lock()
			defer replacement.mu.Unlock()
			if oldCalls != 1 {
				t.Fatalf("old mutation calls = %d, want 1", oldCalls)
			}
			if scenario.unknown {
				if replacement.mutationCalls != 0 || replacement.ackCalls != 0 {
					t.Fatal("unknown mutation replayed or acknowledged")
				}
			} else if replacement.mutationCalls != 1 || replacement.highwater != 1 || replacement.ackCalls != 1 {
				t.Fatalf("new mutation calls/highwater/ACK = %d/%d/%d", replacement.mutationCalls, replacement.highwater, replacement.ackCalls)
			}
			if !scenario.failed && replacement.statusSequence != 5 {
				t.Fatalf("receipt lookup sequence = %d, want original 5", replacement.statusSequence)
			}
		})
	}
}

func TestRemoteUnaryMutationApplyThenDropReplyRetriesStatusOnly(t *testing.T) {
	datastore, server, closeServer := newRemoteTransactionTestDatastore(t)
	defer closeServer()
	server.failMutationTransport = true
	key := ds.NewKey("/unary-recovery")
	if err := datastore.Put(context.Background(), key, []byte("value")); !errors.Is(err, ErrRemoteWriteUncertain) {
		t.Fatalf("first put = %v, want uncertainty", err)
	}
	if err := datastore.Put(context.Background(), key, []byte("value")); err != nil {
		t.Fatalf("identical retry: %v", err)
	}
	server.mu.Lock()
	mutationCalls := server.mutationCalls
	statusCalls := server.mutationStatusCalls
	acknowledgeCalls := server.mutationAcknowledgeCalls
	operationID := server.mutationRequest.GetOperationId()
	value := append([]byte(nil), server.values[key.String()]...)
	server.mu.Unlock()
	if mutationCalls != 1 || statusCalls != 1 || acknowledgeCalls != 1 || operationID == "" || string(value) != "value" {
		t.Fatalf("mutate/status/ACK = %d/%d/%d, operation ID = %q, value = %q", mutationCalls, statusCalls, acknowledgeCalls, operationID, value)
	}
}

func TestRemoteUnaryMutationFailedLostAcknowledgeRetry(t *testing.T) {
	for _, identical := range []bool{true, false} {
		t.Run(fmt.Sprintf("identical=%v", identical), func(t *testing.T) {
			datastore, server, closeServer := newRemoteTransactionTestDatastore(t)
			defer closeServer()
			server.mutationState = pb.CommitState_COMMIT_STATE_FAILED
			server.mutationErrorCode = pb.ErrorCode_ERROR_CODE_NOT_FOUND
			server.failMutationAcknowledgeOnce = true
			key := ds.NewKey("/missing")
			if err := datastore.SetTTL(context.Background(), key, time.Hour); !errors.Is(err, ds.ErrNotFound) {
				t.Fatalf("initial SetTTL = %v", err)
			}
			if identical {
				if err := datastore.SetTTL(context.Background(), key, time.Hour); !errors.Is(err, ds.ErrNotFound) {
					t.Fatalf("identical SetTTL = %v", err)
				}
			} else {
				server.mu.Lock()
				server.mutationState = pb.CommitState_COMMIT_STATE_COMMITTED
				server.mutationErrorCode = pb.ErrorCode_ERROR_CODE_OK
				server.mu.Unlock()
				if err := datastore.Put(context.Background(), ds.NewKey("/new"), []byte("value")); err != nil {
					t.Fatalf("different Put = %v", err)
				}
			}
			server.mu.Lock()
			defer server.mu.Unlock()
			wantCalls := 2
			if identical {
				wantCalls = 1
			}
			if server.mutationCalls != wantCalls {
				t.Fatalf("mutation calls = %d, want %d", server.mutationCalls, wantCalls)
			}
		})
	}
}

func TestRemoteUnaryMutationLostAcknowledgeRetriesAcknowledge(t *testing.T) {
	datastore, server, closeServer := newRemoteTransactionTestDatastore(t)
	defer closeServer()
	server.failMutationAcknowledgeOnce = true
	if err := datastore.Put(context.Background(), ds.NewKey("/ack-lost"), []byte("first")); err != nil {
		t.Fatalf("put with lost ACK response: %v", err)
	}
	if err := datastore.Put(context.Background(), ds.NewKey("/after-ack"), []byte("second")); err != nil {
		t.Fatalf("write after lost ACK response: %v", err)
	}
	server.mu.Lock()
	mutationCalls := server.mutationCalls
	statusCalls := server.mutationStatusCalls
	acknowledgeCalls := server.mutationAcknowledgeCalls
	server.mu.Unlock()
	if mutationCalls != 2 || statusCalls != 0 || acknowledgeCalls != 3 {
		t.Fatalf("mutate/status/ACK calls = %d/%d/%d", mutationCalls, statusCalls, acknowledgeCalls)
	}
}

func TestRemoteUnaryMutationDifferentPayloadBlockedByUnknownSameKey(t *testing.T) {
	datastore, server, closeServer := newRemoteTransactionTestDatastore(t)
	defer closeServer()
	server.failMutationTransport = true
	key := ds.NewKey("/ordered")
	if err := datastore.Put(context.Background(), key, []byte("first")); !errors.Is(err, ErrRemoteWriteUncertain) {
		t.Fatalf("first put = %v, want uncertainty", err)
	}
	server.mutationState = pb.CommitState_COMMIT_STATE_UNKNOWN
	if err := datastore.Put(context.Background(), key, []byte("second")); !errors.Is(err, ErrRemoteWriteUncertain) {
		t.Fatalf("different put = %v, want prior uncertainty", err)
	}
	server.mu.Lock()
	mutationCalls := server.mutationCalls
	statusCalls := server.mutationStatusCalls
	server.mu.Unlock()
	if mutationCalls != 1 || statusCalls != 1 {
		t.Fatalf("mutate/status calls = %d/%d, later mutation was dispatched", mutationCalls, statusCalls)
	}
}

func TestRemoteUnaryMutationDifferentKeyBlockedByUnknownSequence(t *testing.T) {
	datastore, server, closeServer := newRemoteTransactionTestDatastore(t)
	defer closeServer()
	server.failMutationTransport = true
	if err := datastore.Put(context.Background(), ds.NewKey("/first-key"), []byte("first")); !errors.Is(err, ErrRemoteWriteUncertain) {
		t.Fatalf("first put = %v, want uncertainty", err)
	}
	server.mutationState = pb.CommitState_COMMIT_STATE_UNKNOWN
	if err := datastore.Put(context.Background(), ds.NewKey("/second-key"), []byte("second")); !errors.Is(err, ErrRemoteWriteUncertain) {
		t.Fatalf("second-key put = %v, want prior uncertainty", err)
	}
	server.mu.Lock()
	mutationCalls := server.mutationCalls
	statusCalls := server.mutationStatusCalls
	server.mu.Unlock()
	if mutationCalls != 1 || statusCalls != 1 {
		t.Fatalf("mutate/status calls = %d/%d, later sequence was dispatched", mutationCalls, statusCalls)
	}
}

func TestRemoteUnaryMutationDeterministicRejectionDoesNotConsumeSequence(t *testing.T) {
	datastore, server, closeServer := newRemoteTransactionTestDatastore(t)
	defer closeServer()
	server.rejectNextMutation = true
	if err := datastore.Put(context.Background(), ds.NewKey("/rejected"), []byte("blocked")); err == nil {
		t.Fatal("reserved key mutation was accepted")
	}
	if err := datastore.Put(context.Background(), ds.NewKey("/after-rejection"), []byte("value")); err != nil {
		t.Fatalf("write after deterministic rejection: %v", err)
	}
	server.mu.Lock()
	sequence := server.mutationRequest.GetOperationSequence()
	server.mu.Unlock()
	if sequence != 1 {
		t.Fatalf("accepted mutation sequence = %d, want 1", sequence)
	}
}

func TestRemoteUnaryMutationRetryDoesNotExtendTTL(t *testing.T) {
	datastore, server, closeServer := newRemoteTransactionTestDatastore(t)
	defer closeServer()
	server.failMutationTransport = true
	key := ds.NewKey("/ttl-recovery")
	if err := datastore.PutWithTTL(context.Background(), key, []byte("value"), time.Hour); !errors.Is(err, ErrRemoteWriteUncertain) {
		t.Fatalf("first PutWithTTL = %v, want uncertainty", err)
	}
	server.mu.Lock()
	firstExpiration := server.mutationExpiration
	server.mu.Unlock()
	time.Sleep(10 * time.Millisecond)
	if err := datastore.PutWithTTL(context.Background(), key, []byte("value"), time.Hour); err != nil {
		t.Fatalf("PutWithTTL retry: %v", err)
	}
	server.mu.Lock()
	secondExpiration := server.mutationExpiration
	mutationCalls := server.mutationCalls
	server.mu.Unlock()
	if mutationCalls != 1 || firstExpiration != secondExpiration {
		t.Fatalf("mutation calls = %d, expiration changed from %d to %d", mutationCalls, firstExpiration, secondExpiration)
	}
}

func TestRemoteUnaryMutationFailedStatusReturnsMappedError(t *testing.T) {
	datastore, server, closeServer := newRemoteTransactionTestDatastore(t)
	defer closeServer()
	server.failMutationTransport = true
	server.mutationState = pb.CommitState_COMMIT_STATE_FAILED
	server.mutationErrorCode = pb.ErrorCode_ERROR_CODE_NOT_FOUND
	server.mutationErrorMessage = "key not found"
	key := ds.NewKey("/missing")
	if err := datastore.SetTTL(context.Background(), key, time.Hour); !errors.Is(err, ErrRemoteWriteUncertain) {
		t.Fatalf("first SetTTL = %v, want uncertainty", err)
	}
	if err := datastore.SetTTL(context.Background(), key, time.Hour); !errors.Is(err, ds.ErrNotFound) {
		t.Fatalf("status retry = %v, want not found", err)
	}
}

func TestRemoteTransactionLostAcknowledgePreservesCommitResult(t *testing.T) {
	datastore, server, closeServer := newRemoteTransactionTestDatastore(t)
	defer closeServer()
	server.failCommitAcknowledge = true
	transaction, err := datastore.NewTransaction(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if err := transaction.Commit(context.Background()); err != nil {
		t.Fatalf("commit with lost acknowledgement response = %v", err)
	}
	server.mu.Lock()
	commitCalls := server.commitCalls
	acknowledgeCalls := server.commitAcknowledgeCalls
	server.mu.Unlock()
	if commitCalls != 1 || acknowledgeCalls != 1 {
		t.Fatalf("commit calls = %d, ACK calls = %d", commitCalls, acknowledgeCalls)
	}
}

func TestRemoteTransactionFailedCommitIsAcknowledged(t *testing.T) {
	datastore, server, closeServer := newRemoteTransactionTestDatastore(t)
	defer closeServer()
	server.commitState = pb.CommitState_COMMIT_STATE_FAILED
	server.commitErrorCode = pb.ErrorCode_ERROR_CODE_CONFLICT
	server.commitHasError = true
	transaction, err := datastore.NewTransaction(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if err := transaction.Commit(context.Background()); !errors.Is(err, badger.ErrConflict) {
		t.Fatalf("failed commit = %v, want conflict", err)
	}
	server.mu.Lock()
	acknowledgeCalls := server.commitAcknowledgeCalls
	server.mu.Unlock()
	if acknowledgeCalls != 1 {
		t.Fatalf("failed commit ACK calls = %d", acknowledgeCalls)
	}
}

func TestRemoteCallerContextCanceledBeforeRequest(t *testing.T) {
	datastore, server, closeServer := newRemoteTransactionTestDatastore(t)
	defer closeServer()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	key := ds.NewKey("/canceled")

	assertNoRPC := func(name string, operation func()) {
		t.Helper()
		server.mu.Lock()
		before := server.rpcCalls
		server.mu.Unlock()
		operation()
		server.mu.Lock()
		after := server.rpcCalls
		server.mu.Unlock()
		if after != before {
			t.Fatalf("%s dispatched %d RPCs with a pre-canceled context", name, after-before)
		}
	}
	assertCanceled := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("%s error = %v, want context.Canceled", name, err)
		}
	}

	datastoreOperations := []struct {
		name string
		run  func() error
	}{
		{"Put", func() error { return datastore.Put(canceled, key, []byte("value")) }},
		{"Sync", func() error { return datastore.Sync(canceled, key) }},
		{"PutWithTTL", func() error { return datastore.PutWithTTL(canceled, key, []byte("value"), time.Hour) }},
		{"SetTTL", func() error { return datastore.SetTTL(canceled, key, time.Hour) }},
		{"GetExpiration", func() error { _, err := datastore.GetExpiration(canceled, key); return err }},
		{"Get", func() error { _, err := datastore.Get(canceled, key); return err }},
		{"Has", func() error { _, err := datastore.Has(canceled, key); return err }},
		{"GetSize", func() error { _, err := datastore.GetSize(canceled, key); return err }},
		{"Delete", func() error { return datastore.Delete(canceled, key) }},
		{"DiskUsage", func() error { _, err := datastore.DiskUsage(canceled); return err }},
		{"CollectGarbage", func() error { return datastore.CollectGarbage(canceled) }},
		{"NewTransaction", func() error { _, err := datastore.NewTransaction(canceled, false); return err }},
		{"NewTransactionExtended", func() error { _, err := datastore.NewTransactionExtended(canceled, false); return err }},
	}
	for _, operation := range datastoreOperations {
		assertNoRPC(operation.name, func() { assertCanceled(operation.name, operation.run()) })
	}
	for _, query := range []struct {
		name string
		run  func() (dsq.Results, error)
	}{
		{"Query", func() (dsq.Results, error) { return datastore.Query(canceled, dsq.Query{}) }},
		{"QueryExtended", func() (dsq.Results, error) { return datastore.QueryExtended(canceled, dsextensions.QueryExt{}) }},
	} {
		assertNoRPC(query.name, func() {
			results, err := query.run()
			if err != nil {
				assertCanceled(query.name, err)
				return
			}
			_, err = results.Rest()
			assertCanceled(query.name, err)
		})
	}
	assertNoRPC("Batch", func() {
		_, err := datastore.Batch(canceled)
		assertCanceled("Batch", err)
	})

	transaction, err := datastore.NewTransaction(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	ttlTransaction := transaction.(ds.TTL)
	transactionOperations := []struct {
		name string
		run  func() error
	}{
		{"transaction Put", func() error { return transaction.Put(canceled, key, []byte("value")) }},
		{"transaction Sync", func() error { return transaction.(ds.Datastore).Sync(canceled, key) }},
		{"transaction PutWithTTL", func() error { return ttlTransaction.PutWithTTL(canceled, key, []byte("value"), time.Hour) }},
		{"transaction SetTTL", func() error { return ttlTransaction.SetTTL(canceled, key, time.Hour) }},
		{"transaction GetExpiration", func() error { _, err := ttlTransaction.GetExpiration(canceled, key); return err }},
		{"transaction Get", func() error { _, err := transaction.Get(canceled, key); return err }},
		{"transaction Has", func() error { _, err := transaction.Has(canceled, key); return err }},
		{"transaction GetSize", func() error { _, err := transaction.GetSize(canceled, key); return err }},
		{"transaction Delete", func() error { return transaction.Delete(canceled, key) }},
	}
	for _, operation := range transactionOperations {
		assertNoRPC(operation.name, func() { assertCanceled(operation.name, operation.run()) })
	}
	for _, query := range []struct {
		name string
		run  func() (dsq.Results, error)
	}{
		{"transaction Query", func() (dsq.Results, error) { return transaction.Query(canceled, dsq.Query{}) }},
		{"transaction QueryExtended", func() (dsq.Results, error) {
			return transaction.(dsextensions.TxnExt).QueryExtended(canceled, dsextensions.QueryExt{})
		}},
	} {
		assertNoRPC(query.name, func() {
			results, err := query.run()
			if err != nil {
				assertCanceled(query.name, err)
				return
			}
			_, err = results.Rest()
			assertCanceled(query.name, err)
		})
	}
	assertNoRPC("transaction Commit", func() { assertCanceled("transaction Commit", transaction.Commit(canceled)) })
	if err := transaction.Commit(context.Background()); err != nil {
		t.Fatalf("live commit after canceled commit: %v", err)
	}

	discarded, err := datastore.NewTransaction(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	assertNoRPC("transaction Discard", func() { discarded.Discard(canceled) })
	if err := discarded.Commit(context.Background()); err != nil {
		t.Fatalf("live commit after canceled discard: %v", err)
	}

	batch, err := datastore.Batch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	assertNoRPC("batch Put", func() { assertCanceled("batch Put", batch.Put(canceled, key, []byte("value"))) })
	assertNoRPC("batch Delete", func() { assertCanceled("batch Delete", batch.Delete(canceled, key)) })
	assertNoRPC("batch Commit", func() { assertCanceled("batch Commit", batch.Commit(canceled)) })
	if err := batch.Commit(context.Background()); err != nil {
		t.Fatalf("live batch commit after canceled operations: %v", err)
	}
	server.mu.Lock()
	operations := append([]*pb.BatchOperation(nil), server.batchOperations...)
	server.mu.Unlock()
	if len(operations) != 0 {
		t.Fatalf("canceled batch mutations were committed: %#v", operations)
	}
}

func newRemoteTransactionTestDatastore(t *testing.T) (*Datastore, *transactionTestServer, func()) {
	t.Helper()
	aead, err := protocol.NewAEAD(bytes.Repeat([]byte{6}, protocol.SessionKeySize))
	if err != nil {
		t.Fatal(err)
	}
	server := &transactionTestServer{
		aead: aead, transactionID: "opaque-transaction-id",
		values: make(map[string][]byte), expirations: make(map[string]int64),
	}
	listener := bufconn.Listen(1 << 20)
	grpcServer := grpc.NewServer(
		grpc.UnaryInterceptor(func(ctx context.Context, request any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
			server.mu.Lock()
			server.rpcCalls++
			server.mu.Unlock()
			return handler(ctx, request)
		}),
		grpc.StreamInterceptor(func(service any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
			server.mu.Lock()
			server.rpcCalls++
			server.mu.Unlock()
			return handler(service, stream)
		}),
	)
	pb.RegisterDatastoreServer(grpcServer, server)
	go func() { _ = grpcServer.Serve(listener) }()
	connection, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }),
	)
	if err != nil {
		grpcServer.Stop()
		listener.Close()
		t.Fatal(err)
	}
	remote := &remoteClient{conn: connection, client: pb.NewDatastoreClient(connection), sessionID: "transaction-session", aead: aead}
	datastore := &Datastore{remote: remote, closing: make(chan struct{})}
	return datastore, server, func() {
		if !datastore.closed {
			_ = datastore.Close()
		}
		grpcServer.Stop()
		listener.Close()
	}
}
