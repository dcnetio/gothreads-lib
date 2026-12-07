package badger

import (
	"bytes"
	"context"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dcnetio/badger"
	protocol "github.com/dcnetio/badger-rpc-protocol"
	pb "github.com/dcnetio/badger-rpc-protocol/gen/go/badgerrpc/v1"
	dsextensions "github.com/dcnetio/gothreads-lib/go-datastore-extensions"
	"github.com/edgelesssys/ego/enclave"
	ds "github.com/ipfs/go-datastore"
	dsq "github.com/ipfs/go-datastore/query"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const defaultRemoteSocket = "/run/dcnetio/badger-service.sock"
const remoteCleanupTimeout = 5 * time.Second

var (
	ErrBadgerServiceIdentityNotConfigured = errors.New("Badger Service enclave ID is not configured")
	ErrRemoteBackendIncomplete            = errors.New("remote Badger backend is not fully enabled")
	ErrRemoteCommitUncertain              = errors.New("remote transaction commit outcome is unknown")
	ErrRemoteBatchCommitUncertain         = errors.New("remote batch commit outcome is unknown")
	ErrRemoteBatchCancelUncertain         = errors.New("remote batch cancel outcome is unknown")
	ErrRemoteBatchCanceled                = errors.New("remote batch was canceled")
	ErrRemoteWriteUncertain               = errors.New("remote unary mutation outcome is unknown")
	ErrRemoteGarbageCollectionIncomplete  = errors.New("remote garbage collection stopped before completion")
)

var remoteIdentity struct {
	sync.RWMutex
	serviceEnclaveID string
	clientSignature  []byte
}

var remoteEndpoint struct {
	sync.RWMutex
	enabled         bool
	allowIncomplete bool
	mode            string
	socketPath      string
	storePath       string
}

var remoteDialAndAttest = dialAndAttestContext
var remoteDialAndAttestMode = dialAndAttestModeContext

var errRemoteSessionReplaced = errors.New("remote Badger session was replaced")

func ConfigureRemoteEndpoint(enabled bool, socketPath, storePath string) {
	remoteEndpoint.Lock()
	remoteEndpoint.enabled = enabled
	remoteEndpoint.mode = "tee"
	remoteEndpoint.socketPath = socketPath
	remoteEndpoint.storePath = storePath
	remoteEndpoint.Unlock()
}

// ConfigureRemoteNativeEndpoint enables the same-host Unix-socket backend.
// The socket filesystem permissions are its authentication boundary; this mode
// must never be exposed over TCP or used across hosts.
func ConfigureRemoteNativeEndpoint(enabled bool, socketPath, storePath string) {
	remoteEndpoint.Lock()
	remoteEndpoint.enabled = enabled
	remoteEndpoint.mode = "native"
	remoteEndpoint.socketPath = socketPath
	remoteEndpoint.storePath = storePath
	remoteEndpoint.Unlock()
}

// AllowIncompleteRemoteBackendForDevelopment enables the currently incomplete
// RPC backend. Production callers must not call this until DiskUsage and GC
// compatibility has been implemented and the full backend has been validated.
func AllowIncompleteRemoteBackendForDevelopment() {
	remoteEndpoint.Lock()
	remoteEndpoint.allowIncomplete = true
	remoteEndpoint.Unlock()
}

// ConfigureRemoteIdentity must be called by trusted dcnode bootstrap code
// before NewDatastore. Identity material is never read from the environment.
func ConfigureRemoteIdentity(serviceEnclaveID string, clientEnclaveSignature []byte) error {
	if len(serviceEnclaveID) != 64 || strings.Trim(serviceEnclaveID, "0") == "" {
		return ErrBadgerServiceIdentityNotConfigured
	}
	if _, err := hex.DecodeString(serviceEnclaveID); err != nil {
		return ErrBadgerServiceIdentityNotConfigured
	}
	if len(clientEnclaveSignature) == 0 {
		return errors.New("dcnode enclave signature is required")
	}
	remoteIdentity.Lock()
	remoteIdentity.serviceEnclaveID = strings.ToLower(serviceEnclaveID)
	remoteIdentity.clientSignature = append([]byte(nil), clientEnclaveSignature...)
	remoteIdentity.Unlock()
	return nil
}

type remoteClient struct {
	conn      *grpc.ClientConn
	client    pb.DatastoreClient
	sessionID string
	aead      cipher.AEAD

	socketPath       string
	engineKey        []byte
	clientSignature  []byte
	serviceEnclaveID string
	native           bool

	gate                      chan struct{}
	gateOnce                  sync.Once
	lifeOnce                  sync.Once
	lifetime                  context.Context
	cancel                    context.CancelFunc
	sequence                  atomic.Uint64
	batchSequence             atomic.Uint64
	mutationSequence          atomic.Uint64
	pendingMutation           *pendingMutation
	pendingMutationsByRequest map[string]*pendingMutation
	pendingMutationsByKey     map[string]*pendingMutation
}

type pendingMutation struct {
	operationID  string
	sessionID    string
	sequence     uint64
	acknowledged bool
	terminal     *pb.MutationReply
	kind         pb.MutationKind
	key          []byte
	digest       []byte
	requestKey   string
}

type remoteResultError struct {
	err     error
	payload []byte
}

func (e *remoteResultError) Error() string { return e.err.Error() }
func (e *remoteResultError) Unwrap() error { return e.err }

func newConfiguredRemote(path string, options *Options) (*remoteClient, bool, error) {
	remoteEndpoint.RLock()
	enabled := remoteEndpoint.enabled
	allowIncomplete := remoteEndpoint.allowIncomplete
	mode := remoteEndpoint.mode
	configuredPath := remoteEndpoint.storePath
	socketPath := remoteEndpoint.socketPath
	remoteEndpoint.RUnlock()
	if !enabled {
		return nil, false, nil
	}
	if configuredPath == "" {
		return nil, true, errors.New("remote Badger store path is required")
	}
	absolutePath, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return nil, true, err
	}
	absoluteConfiguredPath, err := filepath.Abs(filepath.Clean(configuredPath))
	if err != nil {
		return nil, true, err
	}
	if absolutePath != absoluteConfiguredPath {
		if options != nil && len(options.EncryptionKey) != 0 {
			return nil, true, errors.New("encrypted Badger store path does not match configured remote path")
		}
		return nil, false, nil
	}
	if options == nil || len(options.EncryptionKey) != 32 {
		return nil, true, errors.New("remote ipfslite requires a 32-byte Badger EncryptionKey")
	}
	if mode == "" {
		mode = "tee"
	}
	if mode != "native" && !allowIncomplete {
		return nil, true, ErrRemoteBackendIncomplete
	}
	serviceEnclaveID := ""
	var clientSignature []byte
	if mode == "tee" {
		remoteIdentity.RLock()
		serviceEnclaveID = remoteIdentity.serviceEnclaveID
		clientSignature = append([]byte(nil), remoteIdentity.clientSignature...)
		remoteIdentity.RUnlock()
		if serviceEnclaveID == "" {
			return nil, true, ErrBadgerServiceIdentityNotConfigured
		}
	} else if mode != "native" {
		return nil, true, errors.New("unsupported Badger RPC mode")
	}
	if socketPath == "" {
		socketPath = defaultRemoteSocket
	}
	if !filepath.IsAbs(socketPath) {
		return nil, true, errors.New("Badger RPC socket must be an absolute path")
	}
	dialContext, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	remote, err := remoteDialAndAttestMode(dialContext, socketPath, options.EncryptionKey, clientSignature, serviceEnclaveID, mode)
	return remote, true, err
}

func dialAndAttest(socketPath string, engineKey, clientSignature []byte, serviceEnclaveID string) (*remoteClient, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return dialAndAttestContext(ctx, socketPath, engineKey, clientSignature, serviceEnclaveID)
}

func dialAndAttestContext(ctx context.Context, socketPath string, engineKey, clientSignature []byte, serviceEnclaveID string) (*remoteClient, error) {
	return dialAndAttestModeContext(ctx, socketPath, engineKey, clientSignature, serviceEnclaveID, "tee")
}

func dialAndAttestMode(socketPath string, engineKey, clientSignature []byte, serviceEnclaveID, mode string) (*remoteClient, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return dialAndAttestModeContext(ctx, socketPath, engineKey, clientSignature, serviceEnclaveID, mode)
}

func dialAndAttestModeContext(ctx context.Context, socketPath string, engineKey, clientSignature []byte, serviceEnclaveID, mode string) (*remoteClient, error) {
	dialer := func(ctx context.Context, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
	}
	conn, err := grpc.DialContext(ctx, "passthrough:///badger-service",
		grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(dialer), grpc.WithBlock(),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(64<<20), grpc.MaxCallSendMsgSize(64<<20)))
	if err != nil {
		return nil, fmt.Errorf("dial local Badger Service: %w", err)
	}
	closeOnError := true
	defer func() {
		if closeOnError {
			_ = conn.Close()
		}
	}()

	attestationClient := pb.NewAttestationClient(conn)
	clientNonce, err := protocol.RandomNonce()
	if err != nil {
		return nil, err
	}
	var clientTargetReport []byte
	if mode == "tee" {
		clientTargetReport, err = enclave.GetLocalReport(nil, nil)
		if err != nil {
			return nil, fmt.Errorf("create client target local report: %w", err)
		}
	} else if mode != "native" {
		return nil, errors.New("unsupported Badger RPC mode")
	}
	begin, err := attestationClient.Begin(ctx, &pb.BeginRequest{
		ProtocolVersion: protocol.ProtocolVersion, StoreId: "ipfslite", ClientNonce: clientNonce,
		ClientTargetReport: clientTargetReport, ClientEnclaveSignature: clientSignature,
		Mode: mode,
	})
	if err != nil {
		return nil, fmt.Errorf("begin Badger Service attestation: %w", err)
	}
	if begin.GetProtocolVersion() != protocol.ProtocolVersion || begin.GetStoreId() != "ipfslite" ||
		!bytes.Equal(begin.GetClientNonce(), clientNonce) || begin.GetMode() != mode || len(begin.GetServerNonce()) != protocol.NonceSize ||
		len(begin.GetServerEphemeralPublicKey()) != protocol.X25519PublicKeySize {
		return nil, errors.New("invalid Badger Service attestation reply")
	}
	if mode == "tee" {
		serverReport, err := enclave.VerifyLocalReport(begin.GetServerLocalReport())
		if err != nil {
			return nil, fmt.Errorf("verify Badger Service local report: %w", err)
		}
		if !protocol.ConstantTimeEnclaveIDEqual(serviceEnclaveID, serverReport.UniqueID) {
			return nil, errors.New("Badger Service enclave ID mismatch")
		}
		if serverReport.Debug {
			return nil, errors.New("debug Badger Service enclave rejected")
		}
		expectedServerData := protocol.ServerReportData("ipfslite", protocol.ProtocolVersion, clientNonce, begin.GetServerNonce(), begin.GetServerEphemeralPublicKey())
		if !protocol.ReportDataMatches(serverReport.Data, expectedServerData) {
			return nil, errors.New("Badger Service local report is not bound to this handshake")
		}
	}

	clientKey, err := protocol.NewEphemeralKey()
	if err != nil {
		return nil, err
	}
	sessionKey, err := clientKey.SessionKey(begin.GetServerEphemeralPublicKey(), clientNonce, begin.GetServerNonce())
	if err != nil {
		return nil, err
	}
	defer zeroRemote(sessionKey)
	aead, err := protocol.NewAEAD(sessionKey)
	if err != nil {
		return nil, err
	}
	var clientReport []byte
	if mode == "tee" {
		clientReportData := protocol.ClientReportData("ipfslite", protocol.ProtocolVersion, clientNonce, begin.GetServerNonce(), begin.GetServerEphemeralPublicKey(), clientKey.PublicKey())
		clientReport, err = enclave.GetLocalReport(clientReportData, begin.GetServerLocalReport())
		if err != nil {
			return nil, fmt.Errorf("create targeted client local report: %w", err)
		}
	}
	payloadBytes, err := proto.Marshal(&pb.ProvisioningPayload{
		StoreId: "ipfslite", KeyVersion: protocol.EngineKeyVersion,
		EncryptionKey: append([]byte(nil), engineKey...), ClientNonce: clientNonce, ServerNonce: begin.GetServerNonce(),
	})
	if err != nil {
		return nil, err
	}
	defer zeroRemote(payloadBytes)
	aad := provisioningAAD(begin.GetHandshakeId(), "ipfslite", clientNonce, begin.GetServerNonce())
	nonce, encryptedPayload, err := protocol.Seal(aead, payloadBytes, aad)
	if err != nil {
		return nil, err
	}
	finish, err := attestationClient.Finish(ctx, &pb.FinishRequest{
		HandshakeId: begin.GetHandshakeId(), StoreId: "ipfslite", ClientNonce: clientNonce,
		ServerNonce: begin.GetServerNonce(), ClientEphemeralPublicKey: clientKey.PublicKey(),
		ClientLocalReport: clientReport, ClientEnclaveSignature: clientSignature,
		EncryptedProvisioningPayload: encryptedPayload, AeadNonce: nonce,
	})
	if err != nil {
		return nil, fmt.Errorf("finish Badger Service attestation: %w", err)
	}
	resultBytes, err := protocol.Open(aead, finish.GetAeadNonce(), finish.GetEncryptedResult(), []byte(finish.GetSessionId()))
	if err != nil {
		return nil, errors.New("Badger Service provisioning response authentication failed")
	}
	result := new(pb.ProvisioningResult)
	if err := proto.Unmarshal(resultBytes, result); err != nil {
		return nil, err
	}
	expectedFingerprint := sha256.Sum256(engineKey)
	if result.GetStoreId() != "ipfslite" || !bytes.Equal(result.GetEncryptionKeyFingerprint(), expectedFingerprint[:]) {
		return nil, errors.New("Badger Service opened store with unexpected key")
	}

	closeOnError = false
	return &remoteClient{
		conn: conn, client: pb.NewDatastoreClient(conn), sessionID: finish.GetSessionId(), aead: aead,
		socketPath: socketPath, engineKey: append([]byte(nil), engineKey...),
		clientSignature: append([]byte(nil), clientSignature...), serviceEnclaveID: serviceEnclaveID,
		native: mode == "native",
	}, nil
}

func (r *remoteClient) get(ctx context.Context, key []byte) ([]byte, error) {
	payload, err := r.callContext(ctx, "Get", &pb.KeyRequest{Key: key})
	if err != nil {
		return nil, err
	}
	result := new(pb.ValueReply)
	if err := proto.Unmarshal(payload, result); err != nil {
		return nil, err
	}
	return result.GetValue(), nil
}

func (r *remoteClient) has(ctx context.Context, key []byte) (bool, error) {
	payload, err := r.callContext(ctx, "Has", &pb.KeyRequest{Key: key})
	if err != nil {
		return false, err
	}
	result := new(pb.BoolReply)
	if err := proto.Unmarshal(payload, result); err != nil {
		return false, err
	}
	return result.GetValue(), nil
}

func (r *remoteClient) getSize(ctx context.Context, key []byte) (int, error) {
	payload, err := r.callContext(ctx, "GetSize", &pb.KeyRequest{Key: key})
	if err != nil {
		return -1, err
	}
	result := new(pb.IntReply)
	if err := proto.Unmarshal(payload, result); err != nil {
		return -1, err
	}
	return int(result.GetValue()), nil
}

func (r *remoteClient) put(ctx context.Context, key, value []byte) error {
	return r.mutate(ctx, pb.MutationKind_MUTATION_KIND_PUT, key, value, 0)
}

func (r *remoteClient) delete(ctx context.Context, key []byte) error {
	return r.mutate(ctx, pb.MutationKind_MUTATION_KIND_DELETE, key, nil, 0)
}

func (r *remoteClient) sync(ctx context.Context) error {
	_, err := r.callContext(ctx, "Sync", &pb.Empty{})
	return err
}

func (r *remoteClient) diskUsage(ctx context.Context) (uint64, error) {
	payload, err := r.callContext(ctx, "DiskUsage", &pb.Empty{})
	if err != nil {
		return 0, err
	}
	result := new(pb.UInt64Reply)
	if err := proto.Unmarshal(payload, result); err != nil {
		return 0, err
	}
	return result.GetValue(), nil
}

func (r *remoteClient) collectGarbage(ctx context.Context) error {
	_, err := r.callContext(ctx, "CollectGarbage", &pb.Empty{})
	return err
}

func (r *remoteClient) putWithTTL(ctx context.Context, key, value []byte, ttl time.Duration) error {
	return r.mutate(ctx, pb.MutationKind_MUTATION_KIND_PUT_WITH_TTL, key, value, int64(ttl))
}

func (r *remoteClient) setTTL(ctx context.Context, key []byte, ttl time.Duration) error {
	return r.mutate(ctx, pb.MutationKind_MUTATION_KIND_SET_TTL, key, nil, int64(ttl))
}

func (r *remoteClient) mutate(ctx context.Context, kind pb.MutationKind, key, value []byte, ttlNanoseconds int64) error {
	digest, err := protocol.MutationPayloadDigest(kind, key, value, ttlNanoseconds)
	if err != nil {
		return err
	}
	rpcContext, cancel := r.withLifetime(ctx)
	defer cancel()
	if err := r.acquire(rpcContext); err != nil {
		return err
	}
	defer r.release()
	if err := rpcContext.Err(); err != nil {
		return err
	}
	r.ensurePendingMutationMaps()
	requestKey := mutationRequestKey(kind, digest)
	keyIdentity := string(key)
	if pending := r.pendingMutation; pending != nil {
		terminalAlreadySurfaced := pending.terminal != nil
		pendingErr := r.resolvePendingMutationLocked(rpcContext, pending)
		if errors.Is(pendingErr, ErrRemoteWriteUncertain) {
			return pendingErr
		}
		if !pending.acknowledged {
			return pendingErr
		}
		identical := pending.requestKey == requestKey
		r.removePendingMutation(pending)
		if identical || (pendingErr != nil && !terminalAlreadySurfaced) {
			return pendingErr
		}
	}
	operationID, err := randomRemoteID()
	if err != nil {
		return err
	}
	pending := &pendingMutation{
		sessionID:   r.sessionID,
		operationID: operationID, sequence: r.mutationSequence.Add(1), kind: kind, key: append([]byte(nil), key...),
		digest: append([]byte(nil), digest...), requestKey: requestKey,
	}
	payload, err := r.callContextLocked(rpcContext, "Mutate", &pb.MutationRequest{
		OperationId: operationID, Kind: kind, Key: key, Value: value,
		TtlNanoseconds: ttlNanoseconds, PayloadDigest: digest, OperationSequence: pending.sequence,
	})
	if err != nil {
		if errors.Is(err, errRemoteSessionReplaced) {
			r.pendingMutationsByRequest[requestKey] = pending
			r.pendingMutationsByKey[keyIdentity] = pending
			r.pendingMutation = pending
			return r.resolvePendingMutationLocked(rpcContext, pending)
		}
		var resultErr *remoteResultError
		if errors.As(err, &resultErr) {
			if r.mutationSequence.Load() == pending.sequence {
				r.mutationSequence.Add(^uint64(0))
			}
			return resultErr.err
		}
		r.pendingMutationsByRequest[requestKey] = pending
		r.pendingMutationsByKey[keyIdentity] = pending
		r.pendingMutation = pending
		return fmt.Errorf("%w: mutate failed: %v", ErrRemoteWriteUncertain, err)
	}
	resultErr := r.finishMutationLocked(rpcContext, pending, payload)
	if errors.Is(resultErr, ErrRemoteWriteUncertain) || !pending.acknowledged {
		r.pendingMutationsByRequest[requestKey] = pending
		r.pendingMutationsByKey[keyIdentity] = pending
		r.pendingMutation = pending
	}
	return resultErr
}

func (r *remoteClient) resolvePendingMutationLocked(ctx context.Context, pending *pendingMutation) error {
	if pending.terminal != nil {
		r.acknowledgeMutationLocked(ctx, pending)
		return mutationTerminalError(pending.terminal)
	}
	payload, err := r.callDurableMutationRecoveryLocked(ctx, "MutationStatus", mutationStatusRequest(pending))
	if err != nil {
		return fmt.Errorf("%w: status lookup failed: %v", ErrRemoteWriteUncertain, err)
	}
	return r.finishMutationLocked(ctx, pending, payload)
}

func (r *remoteClient) acknowledgeMutationLocked(ctx context.Context, pending *pendingMutation) {
	if pending.sessionID != r.sessionID {
		pending.acknowledged = true
		return
	}
	_, err := r.callContextLocked(ctx, "MutationAcknowledge", mutationStatusRequest(pending))
	pending.acknowledged = err == nil || pending.sessionID != r.sessionID
}

func (r *remoteClient) callDurableMutationRecoveryLocked(ctx context.Context, method string, message proto.Message) ([]byte, error) {
	payload, err := r.callContextLocked(ctx, method, message)
	if errors.Is(err, errRemoteSessionReplaced) {
		return r.callContextLockedWithoutReattest(ctx, method, message)
	}
	return payload, err
}

func (r *remoteClient) finishMutationLocked(ctx context.Context, pending *pendingMutation, payload []byte) error {
	reply := new(pb.MutationReply)
	if err := proto.Unmarshal(payload, reply); err != nil {
		return fmt.Errorf("%w: invalid terminal reply: %v", ErrRemoteWriteUncertain, err)
	}
	switch reply.GetState() {
	case pb.CommitState_COMMIT_STATE_COMMITTED:
		pending.terminal = reply
		r.acknowledgeMutationLocked(ctx, pending)
		return nil
	case pb.CommitState_COMMIT_STATE_FAILED:
		pending.terminal = reply
		r.acknowledgeMutationLocked(ctx, pending)
		return mapRemoteError(reply.GetErrorCode(), reply.GetErrorMessage())
	case pb.CommitState_COMMIT_STATE_PENDING, pb.CommitState_COMMIT_STATE_UNKNOWN:
		return ErrRemoteWriteUncertain
	default:
		return fmt.Errorf("%w: unexpected mutation state %s", ErrRemoteWriteUncertain, reply.GetState())
	}
}

func mutationTerminalError(reply *pb.MutationReply) error {
	if reply.GetState() == pb.CommitState_COMMIT_STATE_FAILED {
		return mapRemoteError(reply.GetErrorCode(), reply.GetErrorMessage())
	}
	return nil
}

func (r *remoteClient) ensurePendingMutationMaps() {
	if r.pendingMutationsByRequest == nil {
		r.pendingMutationsByRequest = make(map[string]*pendingMutation)
		r.pendingMutationsByKey = make(map[string]*pendingMutation)
	}
}

func (r *remoteClient) removePendingMutation(pending *pendingMutation) {
	delete(r.pendingMutationsByRequest, pending.requestKey)
	delete(r.pendingMutationsByKey, string(pending.key))
	if r.pendingMutation == pending {
		r.pendingMutation = nil
	}
}

func mutationStatusRequest(pending *pendingMutation) *pb.MutationStatusRequest {
	return &pb.MutationStatusRequest{
		OperationId: pending.operationID, Kind: pending.kind, Key: pending.key, PayloadDigest: pending.digest, OperationSequence: pending.sequence,
	}
}

func mutationRequestKey(kind pb.MutationKind, digest []byte) string {
	return fmt.Sprintf("%d:%x", kind, digest)
}

func (r *remoteClient) getExpiration(ctx context.Context, key []byte) (time.Time, error) {
	payload, err := r.callContext(ctx, "GetExpiration", &pb.KeyRequest{Key: key})
	if err != nil {
		return time.Time{}, err
	}
	result := new(pb.IntReply)
	if err := proto.Unmarshal(payload, result); err != nil {
		return time.Time{}, err
	}
	return time.Unix(result.GetValue(), 0), nil
}

func (r *remoteClient) beginTransaction(ctx context.Context, readOnly bool) (string, error) {
	payload, err := r.callContext(ctx, "BeginTransaction", &pb.BeginTransactionRequest{ReadOnly: readOnly})
	if err != nil {
		return "", err
	}
	result := new(pb.BeginTransactionReply)
	if err := proto.Unmarshal(payload, result); err != nil {
		return "", err
	}
	if result.GetTransactionId() == "" {
		return "", errors.New("Badger Service returned an empty transaction ID")
	}
	return result.GetTransactionId(), nil
}

func (r *remoteClient) transactionOperation(ctx context.Context, request *pb.TransactionOperationRequest, result proto.Message) error {
	payload, err := r.callContext(ctx, "TransactionOperation", request)
	if err != nil {
		return err
	}
	if result == nil {
		return nil
	}
	return proto.Unmarshal(payload, result)
}

func (r *remoteClient) commitTransaction(ctx context.Context, transactionID, operationID string) error {
	request := &pb.CommitTransactionRequest{TransactionId: transactionID, OperationId: operationID}
	payload, err := r.callContext(ctx, "CommitTransaction", request)
	if err == nil {
		return r.finishCommit(ctx, request, payload)
	}
	var resultErr *remoteResultError
	if errors.As(err, &resultErr) {
		r.ackFailedCommit(ctx, request, resultErr.payload)
		return resultErr.err
	}
	return r.resolveCommitStatus(ctx, transactionID, operationID, err)
}

func (r *remoteClient) resolveCommitStatus(ctx context.Context, transactionID, operationID string, commitErr error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if errors.Is(commitErr, errRemoteSessionReplaced) {
		return fmt.Errorf("%w: service session was replaced", ErrRemoteCommitUncertain)
	}
	request := &pb.CommitTransactionRequest{TransactionId: transactionID, OperationId: operationID}
	statusPayload, statusErr := r.callContext(ctx, "CommitStatus", request)
	if statusErr != nil {
		var resultErr *remoteResultError
		if errors.As(statusErr, &resultErr) {
			r.ackFailedCommit(ctx, request, resultErr.payload)
			return resultErr.err
		}
		return fmt.Errorf("%w: commit failed: %v; status lookup failed: %v", ErrRemoteCommitUncertain, commitErr, statusErr)
	}
	return r.finishCommit(ctx, request, statusPayload)
}

func (r *remoteClient) ackFailedCommit(ctx context.Context, request *pb.CommitTransactionRequest, payload []byte) {
	state, _ := commitReplyState(payload)
	if state == pb.CommitState_COMMIT_STATE_FAILED {
		_, _ = r.callContext(ctx, "CommitAcknowledge", request)
	}
}

func (r *remoteClient) finishCommit(ctx context.Context, request *pb.CommitTransactionRequest, payload []byte) error {
	state, stateErr := commitReplyState(payload)
	if state == pb.CommitState_COMMIT_STATE_COMMITTED || state == pb.CommitState_COMMIT_STATE_FAILED {
		_, _ = r.callContext(ctx, "CommitAcknowledge", request)
	}
	return stateErr
}

func commitReplyState(payload []byte) (pb.CommitState, error) {
	result := new(pb.CommitTransactionReply)
	if err := proto.Unmarshal(payload, result); err != nil {
		return pb.CommitState_COMMIT_STATE_UNSPECIFIED, err
	}
	switch result.GetState() {
	case pb.CommitState_COMMIT_STATE_COMMITTED:
		return result.GetState(), nil
	case pb.CommitState_COMMIT_STATE_UNKNOWN, pb.CommitState_COMMIT_STATE_PENDING:
		return result.GetState(), ErrRemoteCommitUncertain
	default:
		return result.GetState(), errors.New("remote transaction commit failed")
	}
}

func (r *remoteClient) discardTransaction(ctx context.Context, transactionID string) error {
	_, err := r.callContext(ctx, "DiscardTransaction", &pb.DiscardTransactionRequest{TransactionId: transactionID})
	return err
}

func (r *remoteClient) commitBatch(ctx context.Context, operationID string, operationSequence *uint64, operations []*pb.BatchOperation, digest []byte) error {
	payload, err := r.callBatchContext(ctx, "BatchCommit", operationSequence, func(sequence uint64) proto.Message {
		return &pb.BatchCommitRequest{OperationId: operationID, OperationSequence: sequence, Operations: operations, PayloadDigest: digest}
	})
	if err == nil {
		return r.ackBatchTerminal(ctx, operationID, *operationSequence, digest, payload, ErrRemoteBatchCommitUncertain)
	}
	var resultErr *remoteResultError
	if errors.As(err, &resultErr) {
		return resultErr.err
	}
	return r.resolveBatchStatus(ctx, operationID, *operationSequence, digest, err, ErrRemoteBatchCommitUncertain)
}

func (r *remoteClient) cancelBatch(operationID string, operationSequence *uint64, digest []byte) error {
	ctx, cancel := context.WithTimeout(r.lifetimeContext(), remoteCleanupTimeout)
	defer cancel()
	payload, err := r.callBatchContext(ctx, "BatchCancel", operationSequence, func(sequence uint64) proto.Message {
		return &pb.BatchCancelRequest{OperationId: operationID, OperationSequence: sequence, PayloadDigest: digest}
	})
	if err == nil {
		stateErr := r.ackBatchTerminal(ctx, operationID, *operationSequence, digest, payload, ErrRemoteBatchCancelUncertain)
		if errors.Is(stateErr, ErrRemoteBatchCanceled) {
			return nil
		}
		return stateErr
	}
	var resultErr *remoteResultError
	if errors.As(err, &resultErr) {
		return resultErr.err
	}
	statusErr := r.resolveBatchStatus(ctx, operationID, *operationSequence, digest, err, ErrRemoteBatchCancelUncertain)
	if errors.Is(statusErr, ErrRemoteBatchCanceled) {
		return nil
	}
	return statusErr
}

func (r *remoteClient) resolveBatchStatus(ctx context.Context, operationID string, operationSequence uint64, digest []byte, operationErr, uncertain error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if errors.Is(operationErr, errRemoteSessionReplaced) {
		return fmt.Errorf("%w: service session was replaced", uncertain)
	}
	payload, statusErr := r.callBatchContext(ctx, "BatchStatus", nil, func(_ uint64) proto.Message {
		return &pb.BatchStatusRequest{OperationId: operationID, OperationSequence: operationSequence, PayloadDigest: digest}
	})
	if statusErr != nil {
		var resultErr *remoteResultError
		if errors.As(statusErr, &resultErr) {
			return resultErr.err
		}
		return fmt.Errorf("%w: operation failed: %v; status lookup failed: %v", uncertain, operationErr, statusErr)
	}
	return r.ackBatchTerminal(ctx, operationID, operationSequence, digest, payload, uncertain)
}

func (r *remoteClient) ackBatchTerminal(ctx context.Context, operationID string, operationSequence uint64, digest, payload []byte, uncertain error) error {
	state, stateErr := batchReplyState(payload, uncertain)
	if stateErr != nil && state != pb.CommitState_COMMIT_STATE_FAILED {
		return stateErr
	}
	if state == pb.CommitState_COMMIT_STATE_COMMITTED || state == pb.CommitState_COMMIT_STATE_FAILED || state == pb.CommitState_COMMIT_STATE_CANCELED || state == pb.CommitState_COMMIT_STATE_RETIRED {
		ackPayload, err := r.callBatchContext(ctx, "BatchAcknowledge", nil, func(_ uint64) proto.Message {
			return &pb.BatchAcknowledgeRequest{OperationId: operationID, OperationSequence: operationSequence, PayloadDigest: digest}
		})
		if err != nil {
			return fmt.Errorf("%w: terminal ACK failed: %v", uncertain, err)
		}
		ackState, err := batchReplyState(ackPayload, uncertain)
		if err != nil && ackState != pb.CommitState_COMMIT_STATE_RETIRED {
			return err
		}
	}
	return stateErr
}

func batchReplyState(payload []byte, uncertain error) (pb.CommitState, error) {
	result := new(pb.BatchReply)
	if err := proto.Unmarshal(payload, result); err != nil {
		return pb.CommitState_COMMIT_STATE_UNSPECIFIED, err
	}
	switch result.GetState() {
	case pb.CommitState_COMMIT_STATE_COMMITTED:
		return result.GetState(), nil
	case pb.CommitState_COMMIT_STATE_CANCELED:
		return result.GetState(), ErrRemoteBatchCanceled
	case pb.CommitState_COMMIT_STATE_FAILED:
		return result.GetState(), errors.New("remote batch failed")
	case pb.CommitState_COMMIT_STATE_RETIRED:
		return result.GetState(), nil
	case pb.CommitState_COMMIT_STATE_UNKNOWN, pb.CommitState_COMMIT_STATE_PENDING:
		return result.GetState(), uncertain
	default:
		return result.GetState(), errors.New("remote batch failed")
	}
}

func (r *remoteClient) query(ctx context.Context, query dsextensions.QueryExt) dsq.Results {
	return r.queryTransaction(ctx, "", query, nil)
}

func (r *remoteClient) queryTransaction(ctx context.Context, transactionID string, query dsextensions.QueryExt, onDone func()) dsq.Results {
	if err := ctx.Err(); err != nil {
		if onDone != nil {
			onDone()
		}
		return dsq.ResultsWithContext(query.Query, func(resultsContext context.Context, output chan<- dsq.Result) {
			select {
			case output <- dsq.Result{Error: err}:
			case <-resultsContext.Done():
			}
		})
	}
	reverse := false
	serverHandlesOrder := len(query.Orders) == 0
	if len(query.Orders) > 0 {
		switch query.Orders[0].(type) {
		case dsq.OrderByKey, *dsq.OrderByKey:
			serverHandlesOrder = true
		case dsq.OrderByKeyDescending, *dsq.OrderByKeyDescending:
			serverHandlesOrder = true
			reverse = true
		}
	}
	request := &pb.QueryRequest{
		Prefix: query.Prefix, SeekPrefix: query.SeekPrefix, Reverse: reverse,
		KeysOnly: query.KeysOnly, ReturnExpirations: query.ReturnExpirations,
	}
	baseQuery := query.Query
	baseQuery.Filters = nil
	baseQuery.Offset = 0
	baseQuery.Limit = 0
	baseQuery.Orders = nil
	var started chan struct{}
	if transactionID != "" {
		started = make(chan struct{})
	}
	results := dsq.ResultsWithContext(baseQuery, func(resultsContext context.Context, output chan<- dsq.Result) {
		r.queryStream(ctx, resultsContext, transactionID, request, output, started, onDone)
	})
	if started != nil {
		<-started
	}
	results = dsq.ResultsReplaceQuery(results, query.Query)
	postQuery := query.Query
	postQuery.Prefix = ""
	if serverHandlesOrder {
		postQuery.Orders = nil
	}
	return dsq.NaiveQueryApply(postQuery, results)
}

func (r *remoteClient) queryStream(parentContext, resultsContext context.Context, transactionID string, query *pb.QueryRequest, output chan<- dsq.Result, started chan struct{}, onDone func()) {
	if onDone != nil {
		defer onDone()
	}
	if started != nil {
		close(started)
	}
	rpcContext, cancel := r.withLifetime(parentContext)
	defer cancel()
	resultsStop := context.AfterFunc(resultsContext, cancel)
	defer resultsStop()
	reportError := func(err error) {
		select {
		case output <- dsq.Result{Error: err}:
		case <-resultsContext.Done():
		case <-rpcContext.Done():
		}
	}
	if err := parentContext.Err(); err != nil {
		reportError(err)
		return
	}
	if err := r.acquire(rpcContext); err != nil {
		reportError(err)
		return
	}
	defer r.release()
	for attempt := 0; attempt < 2; attempt++ {
		method := "Query"
		var message proto.Message = query
		if transactionID != "" {
			method = "TransactionQuery"
			message = &pb.TransactionQueryRequest{TransactionId: transactionID, Query: query}
		}
		plain, err := proto.Marshal(message)
		if err != nil {
			reportError(err)
			return
		}
		sequence := r.sequence.Add(1)
		requestID, err := randomRemoteID()
		if err != nil {
			reportError(err)
			return
		}
		aad := protocol.SecureAAD(r.sessionID, sequence, requestID, method)
		nonce, ciphertext, err := protocol.Seal(r.aead, plain, aad)
		if err != nil {
			reportError(err)
			return
		}
		secureRequest := &pb.SecureRequest{
			SessionId: r.sessionID, Sequence: sequence, RequestId: requestID,
			Method: method, Nonce: nonce, Ciphertext: ciphertext,
		}
		var stream grpc.ServerStreamingClient[pb.SecureReply]
		if transactionID == "" {
			stream, err = r.client.Query(rpcContext, secureRequest)
		} else {
			stream, err = r.client.TransactionQuery(rpcContext, secureRequest)
		}
		if err != nil {
			if attempt == 0 && isRemoteSessionLoss(err) {
				if err := r.reattestLocked(rpcContext); err == nil {
					continue
				}
			}
			reportError(status.Convert(err).Err())
			return
		}
		expectedBatch := uint64(1)
		done := false
		for {
			reply, err := stream.Recv()
			if err == io.EOF {
				if !done {
					reportError(errors.New("Badger Service query ended without completion"))
				}
				return
			}
			if err != nil {
				if expectedBatch == 1 && attempt == 0 && isRemoteSessionLoss(err) {
					if err := r.reattestLocked(rpcContext); err == nil {
						break
					}
				}
				if resultsContext.Err() == nil && parentContext.Err() == nil {
					reportError(status.Convert(err).Err())
				}
				return
			}
			batch, err := r.openQueryBatch(reply, sequence, requestID, expectedBatch, aad)
			if err != nil {
				reportError(err)
				return
			}
			expectedBatch++
			for _, entry := range batch.GetEntries() {
				result := dsq.Result{Entry: dsq.Entry{Key: entry.GetKey(), Value: entry.GetValue(), Size: int(entry.GetSize())}}
				if query.GetReturnExpirations() {
					result.Expiration = time.Unix(entry.GetExpirationUnixSeconds(), 0)
				}
				select {
				case output <- result:
				case <-resultsContext.Done():
					return
				case <-parentContext.Done():
					return
				case <-rpcContext.Done():
					return
				}
			}
			if batch.GetDone() {
				done = true
			}
		}
	}
}

func (r *remoteClient) openQueryBatch(reply *pb.SecureReply, sequence uint64, requestID string, expectedBatch uint64, aad []byte) (*pb.QueryBatch, error) {
	if reply.GetSequence() != sequence || reply.GetRequestId() != requestID {
		return nil, errors.New("Badger Service response binding mismatch")
	}
	resultBytes, err := protocol.Open(r.aead, reply.GetNonce(), reply.GetCiphertext(), aad)
	if err != nil {
		return nil, errors.New("Badger Service response authentication failed")
	}
	result := new(pb.OperationResult)
	if err := proto.Unmarshal(resultBytes, result); err != nil {
		return nil, err
	}
	if err := mapRemoteError(result.GetErrorCode(), result.GetErrorMessage()); err != nil {
		return nil, err
	}
	batch := new(pb.QueryBatch)
	if err := proto.Unmarshal(result.GetPayload(), batch); err != nil {
		return nil, err
	}
	if batch.GetBatchIndex() != expectedBatch {
		return nil, errors.New("Badger Service query batch sequence mismatch")
	}
	return batch, nil
}

func (r *remoteClient) close() error {
	r.cancelLifetime()
	if err := r.acquire(context.Background()); err != nil {
		return err
	}
	defer r.release()
	zeroRemote(r.engineKey)
	return r.conn.Close()
}

func (r *remoteClient) call(method string, message proto.Message) ([]byte, error) {
	ctx, cancel := context.WithTimeout(r.lifetimeContext(), 30*time.Second)
	defer cancel()
	return r.callContext(ctx, method, message)
}

func (r *remoteClient) callContext(ctx context.Context, method string, message proto.Message) ([]byte, error) {
	rpcContext, cancel := r.withLifetime(ctx)
	defer cancel()
	if err := r.acquire(rpcContext); err != nil {
		return nil, err
	}
	defer r.release()
	payload, err := r.callContextLocked(rpcContext, method, message)
	if errors.Is(err, errRemoteSessionReplaced) && isReadOnlyRemoteMethod(method) {
		return r.callContextLockedWithoutReattest(rpcContext, method, message)
	}
	return payload, err
}

func (r *remoteClient) callBatchContext(ctx context.Context, method string, operationSequence *uint64, build func(uint64) proto.Message) ([]byte, error) {
	rpcContext, cancel := r.withLifetime(ctx)
	defer cancel()
	if err := r.acquire(rpcContext); err != nil {
		return nil, err
	}
	defer r.release()
	sequence := uint64(0)
	if operationSequence != nil {
		if *operationSequence == 0 {
			*operationSequence = r.batchSequence.Add(1)
		}
		sequence = *operationSequence
	}
	return r.callContextLocked(rpcContext, method, build(sequence))
}

func (r *remoteClient) callContextLocked(rpcContext context.Context, method string, message proto.Message) ([]byte, error) {
	return r.callContextLockedWithReattest(rpcContext, method, message, true)
}

func (r *remoteClient) callContextLockedWithoutReattest(rpcContext context.Context, method string, message proto.Message) ([]byte, error) {
	return r.callContextLockedWithReattest(rpcContext, method, message, false)
}

func (r *remoteClient) callContextLockedWithReattest(rpcContext context.Context, method string, message proto.Message, allowReattest bool) ([]byte, error) {
	if err := rpcContext.Err(); err != nil {
		return nil, err
	}
	plain, err := proto.Marshal(message)
	if err != nil {
		return nil, err
	}
	sequence := r.sequence.Add(1)
	requestID, err := randomRemoteID()
	if err != nil {
		return nil, err
	}
	aad := protocol.SecureAAD(r.sessionID, sequence, requestID, method)
	nonce, ciphertext, err := protocol.Seal(r.aead, plain, aad)
	if err != nil {
		return nil, err
	}
	request := &pb.SecureRequest{SessionId: r.sessionID, Sequence: sequence, RequestId: requestID, Method: method, Nonce: nonce, Ciphertext: ciphertext}
	var reply *pb.SecureReply
	switch method {
	case "Get":
		reply, err = r.client.Get(rpcContext, request)
	case "Has":
		reply, err = r.client.Has(rpcContext, request)
	case "GetSize":
		reply, err = r.client.GetSize(rpcContext, request)
	case "Put":
		reply, err = r.client.Put(rpcContext, request)
	case "Delete":
		reply, err = r.client.Delete(rpcContext, request)
	case "Sync":
		reply, err = r.client.Sync(rpcContext, request)
	case "DiskUsage":
		reply, err = r.client.DiskUsage(rpcContext, request)
	case "CollectGarbage":
		reply, err = r.client.CollectGarbage(rpcContext, request)
	case "PutWithTTL":
		reply, err = r.client.PutWithTTL(rpcContext, request)
	case "SetTTL":
		reply, err = r.client.SetTTL(rpcContext, request)
	case "Mutate":
		reply, err = r.client.Mutate(rpcContext, request)
	case "MutationStatus":
		reply, err = r.client.MutationStatus(rpcContext, request)
	case "MutationAcknowledge":
		reply, err = r.client.MutationAcknowledge(rpcContext, request)
	case "GetExpiration":
		reply, err = r.client.GetExpiration(rpcContext, request)
	case "BeginTransaction":
		reply, err = r.client.BeginTransaction(rpcContext, request)
	case "TransactionOperation":
		reply, err = r.client.TransactionOperation(rpcContext, request)
	case "CommitTransaction":
		reply, err = r.client.CommitTransaction(rpcContext, request)
	case "CommitStatus":
		reply, err = r.client.CommitStatus(rpcContext, request)
	case "CommitAcknowledge":
		reply, err = r.client.CommitAcknowledge(rpcContext, request)
	case "DiscardTransaction":
		reply, err = r.client.DiscardTransaction(rpcContext, request)
	case "BatchCommit":
		reply, err = r.client.BatchCommit(rpcContext, request)
	case "BatchStatus":
		reply, err = r.client.BatchStatus(rpcContext, request)
	case "BatchCancel":
		reply, err = r.client.BatchCancel(rpcContext, request)
	case "BatchAcknowledge":
		reply, err = r.client.BatchAcknowledge(rpcContext, request)
	default:
		return nil, fmt.Errorf("unsupported remote method %q", method)
	}
	if err != nil {
		rpcErr := status.Convert(err).Err()
		if allowReattest && isRemoteSessionLoss(rpcErr) {
			if err := r.reattestLocked(rpcContext); err != nil {
				return nil, fmt.Errorf("re-attest Badger Service: %w", err)
			}
			return nil, errRemoteSessionReplaced
		}
		return nil, rpcErr
	}
	if reply.GetSequence() != sequence || reply.GetRequestId() != requestID {
		return nil, errors.New("Badger Service response binding mismatch")
	}
	resultBytes, err := protocol.Open(r.aead, reply.GetNonce(), reply.GetCiphertext(), aad)
	if err != nil {
		return nil, errors.New("Badger Service response authentication failed")
	}
	result := new(pb.OperationResult)
	if err := proto.Unmarshal(resultBytes, result); err != nil {
		return nil, err
	}
	if err := mapRemoteError(result.GetErrorCode(), result.GetErrorMessage()); err != nil {
		return nil, &remoteResultError{err: err, payload: result.GetPayload()}
	}
	return result.GetPayload(), nil
}

func isRemoteSessionLoss(err error) bool {
	code := status.Code(err)
	return code == codes.Unauthenticated || code == codes.Unavailable
}

func isReadOnlyRemoteMethod(method string) bool {
	switch method {
	case "Get", "Has", "GetSize", "GetExpiration", "DiskUsage":
		return true
	default:
		return false
	}
}

func (r *remoteClient) reattestLocked(ctx context.Context) error {
	if r.socketPath == "" || len(r.engineKey) != 32 || (!r.native && (len(r.clientSignature) == 0 || r.serviceEnclaveID == "")) {
		return errors.New("re-attestation material is unavailable")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	attestationContext, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var replacement *remoteClient
	var err error
	if r.native {
		replacement, err = dialAndAttestModeContext(attestationContext, r.socketPath, r.engineKey, nil, "", "native")
	} else {
		replacement, err = remoteDialAndAttest(attestationContext, r.socketPath, r.engineKey, r.clientSignature, r.serviceEnclaveID)
	}
	if err != nil {
		return err
	}
	oldConn := r.conn
	r.conn = replacement.conn
	r.client = replacement.client
	r.sessionID = replacement.sessionID
	r.aead = replacement.aead
	r.sequence.Store(0)
	r.batchSequence.Store(0)
	r.mutationSequence.Store(0)
	zeroRemote(replacement.engineKey)
	if oldConn != nil {
		_ = oldConn.Close()
	}
	return nil
}

func mapRemoteError(code pb.ErrorCode, message string) error {
	switch code {
	case pb.ErrorCode_ERROR_CODE_OK:
		return nil
	case pb.ErrorCode_ERROR_CODE_NOT_FOUND:
		return ds.ErrNotFound
	case pb.ErrorCode_ERROR_CODE_CLOSED:
		return ErrClosed
	case pb.ErrorCode_ERROR_CODE_CONFLICT:
		return badger.ErrConflict
	case pb.ErrorCode_ERROR_CODE_TXN_TOO_BIG:
		return badger.ErrTxnTooBig
	case pb.ErrorCode_ERROR_CODE_RESOURCE_EXHAUSTED:
		return errors.New(message)
	case pb.ErrorCode_ERROR_CODE_GC_RUNNING:
		return badger.ErrRejected
	case pb.ErrorCode_ERROR_CODE_GC_INCOMPLETE:
		return ErrRemoteGarbageCollectionIncomplete
	case pb.ErrorCode_ERROR_CODE_READ_ONLY_TXN:
		return badger.ErrReadOnlyTxn
	default:
		return errors.New(message)
	}
}

func (r *remoteClient) lifetimeContext() context.Context {
	r.lifeOnce.Do(func() {
		r.lifetime, r.cancel = context.WithCancel(context.Background())
	})
	return r.lifetime
}

func (r *remoteClient) cancelLifetime() {
	r.lifetimeContext()
	r.cancel()
}

func (r *remoteClient) withLifetime(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(r.lifetimeContext(), cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

func (r *remoteClient) acquire(ctx context.Context) error {
	r.gateOnce.Do(func() { r.gate = make(chan struct{}, 1) })
	select {
	case r.gate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *remoteClient) release() { <-r.gate }

func provisioningAAD(handshakeID, storeID string, clientNonce, serverNonce []byte) []byte {
	return protocol.ClientReportData(storeID+"/"+handshakeID, protocol.ProtocolVersion, clientNonce, serverNonce, nil, nil)
}

func randomRemoteID() (string, error) {
	nonce, err := protocol.RandomNonce()
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(nonce[:16]), nil
}

func zeroRemote(value []byte) {
	for i := range value {
		value[i] = 0
	}
}
