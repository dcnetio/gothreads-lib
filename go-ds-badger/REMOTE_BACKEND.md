# Remote Badger backend

The `go-ds-badger` package keeps its existing public API while optionally forwarding datastore operations to the local EGo/TEE Badger Service.

The remote backend is enabled through `ConfigureRemoteEndpoint` (TEE) or `ConfigureRemoteNativeEndpoint` (native); environment variables cannot enable it. In TEE mode, `ConfigureRemoteIdentity` requires the hard-coded Badger Service EnclaveID and the technical-committee signature of the running dcnode enclave.

The default socket is `/run/dcnetio/badger-service.sock`; update client configuration, service arguments and shared directory mounts together. `NewDatastore` routes only the configured store path remotely and propagates connection errors without opening a local fallback. Encrypted stores at other paths are rejected by automatic routing. Use `NewLocalDatastore` explicitly for known local databases, including legacy dcnode stores that inherited the ipfslite encryption key. The caller must select and validate the existing key; this constructor neither detects nor rotates keys. Never use it as a fallback after a remote connection failure.

Read operations and individual transaction operations return the mapped datastore error directly, preserving sentinel equality required by Boxo blockstore for `Get` and `GetSize`. Commit and batch recovery retain their internal result payload wrappers. Regression tests verify that missing remote blocks are recognized by `ipld.IsNotFound` rather than reported as unexpected Bitswap storage errors.

For an explicitly same-host deployment, `ConfigureRemoteNativeEndpoint` selects the native protocol mode. It is Unix-socket-only: socket directory/file permissions and same-user/container mounting are the authentication boundary, with no enclave proof. Do not expose this endpoint over TCP or use it across hosts. Native mode never falls back to TEE, and TEE mode never falls back to native.

Implemented so far:

- Unix-domain socket transport
- mutual targeted EGo local attestation
- X25519 plus SHA-256 session-key derivation
- AEAD-protected provisioning and data RPCs
- existing `SHA256(global.SecretKey.String())` Badger engine key compatibility
- Get, Put, Delete, Has, GetSize, Sync and TTL methods
- stable-ID recovery for Put, Delete, PutWithTTL and SetTTL; an uncertain mutation blocks later session writes until status is resolved, so TTL retries do not recompute expiration
- Query and QueryExtended prefix scans, key ordering, SeekPrefix, KeysOnly and expiration metadata
- client-side Go filters, non-key ordering, Offset and Limit, preserving custom dcnode filter behavior
- bounded encrypted query batches (256 entries or approximately 1 MiB), 32 MiB maximum entries and a five-minute server scan lifetime
- interactive transactions with timeout commit-status recovery
- atomic ordered Batch Put/Delete with shared count, payload and value limits
- digest-bound Batch operation IDs with terminal commit/cancel status recovery and bounded server retention
- DiskUsage and bounded remote garbage collection
- datastore-lifetime cancellation for queries and calls, including cancellation before `Close` waits for active operations
- strict single-request encrypted RPC sequencing with context-aware waiting and no sequence allocation before gate acquisition
- active remote transactions expire after five minutes of inactivity; finalizer and background Batch cancellation/status recovery use bounded cleanup timeouts
- typed remote mappings for GC already running, incomplete GC and read-only transaction errors while preserving generic resource-limit messages

TEE remote mode attempts the configured socket once the service identity and client signature are configured. Connection, attestation, provisioning and datastore errors fail startup; there is no fallback to local storage. Deployments should validate enclave measurements, production snapshots and failure recovery before switching production traffic. Native mode uses the same strict startup dependency but substitutes same-host Unix-socket permissions for enclave attestation.

When dcnode is eventually deployed with `badgerService.enabled: true`, Badger Service is a strict startup dependency. `DefaultNetwork` opens, attests and provisions the remote encrypted ipfslite datastore before constructing the libp2p host, and dcnode starts its local upgrade/secret HTTP server only after `DefaultNetwork` succeeds. A missing socket, failed attestation, rejected client identity, wrong engine key or failed store provisioning therefore aborts dcnode startup before its HTTP, CID or libp2p application services become available. With `badgerService.enabled: false`, dcnode intentionally uses the legacy local datastore and has no dependency on Badger Service.

This is currently a startup availability guarantee, not a runtime process-supervision guarantee. If Badger Service exits after dcnode has started, datastore operations fail closed, but dcnode does not yet terminate or close every listening socket automatically. Production service management should stop/restart dcnode together with Badger Service until a dedicated authenticated health RPC and a debounced runtime shutdown policy are implemented.

Transaction and mutation terminal results are acknowledged after the client learns a definitive outcome, so normal sequential traffic releases recovery capacity. Unacknowledged transaction results remain bounded at 256 per session and 4096 globally; a new commit is rejected before applying when that recovery capacity is full.

Successful unary mutations persist a receipt in the same Badger transaction as the application write. Receipt authority is **storeID + operationID**, shared by every authorized dcnode version accessing that store. Attested ClientEnclaveID remains an authorization and audit identity only. A stable operation ID and identical payload recover across enclave measurement changes and service restarts without reapplying the value or extending TTL; reusing the ID with a different payload is rejected.

The complete raw root `\x00dcnet/mut/` is hidden or rejected by all public read/write, transaction, Batch and Query paths. Current writes use `\x00dcnet/mut/v2/` followed by SHA256(uint32 big-endian storeID byte length || storeID || uint32 big-endian operationID byte length || operationID). The receipt protobuf version remains 1. Receipts have no expiry, so storage grows with successful mutations.

Before the first Mutate/MutationStatus for each provisioned store (also on ACK receipt fallback), the service serializes a lazy migration over the complete v1 raw prefix. It validates committed/OK receipts, groups them by operation ID via the target v2 key, and accepts duplicate legacy identities only when binding, state and error fields agree. Invalid or conflicting receipts fail closed with `invalid mutation receipt`. Scan and copy transactions contain at most 256 records; copies recheck v2 atomically and retain v1. A durable completion marker is written only after all copies succeed, including an empty legacy store. An interrupted migration resumes by rescanning and comparing already copied v2 receipts. Initial work is O(N) with additional v2 storage; after completion, an in-memory cache or the persisted marker avoids rescanning for every new operation. Cancellation is checked between records and batches, but does not preempt a Badger call or waiting for the migration mutex. Large stores should trigger Status in a maintenance window to finish migration before normal traffic.

Rolling the database back to an older service binary is unsafe: it only understands identity-scoped v1 receipts, can reapply a v2 operation, and may add v1 receipts after the completion marker. Before upgrading again, stop writes, reconcile possible duplicates, and use controlled offline maintenance to clear the completion marker and rerun migration. Resolve conflicts explicitly; do not discard receipts or force the marker. Alternating or simultaneous old/new service writers are unsupported.

The client must retain the stable operation ID. The official client retains uncertain IDs only in memory, so a client-process restart still requires an upper-layer durable operation journal or explicit operational reconciliation. An enclave upgrade alone no longer changes receipt authority. Transaction and Batch terminal results remain process-memory state and do not survive a Badger Service restart.

Remote `Batch` accepts at most 4096 operations, 32 MiB of aggregate key/value data, and 16 MiB per value. The client checks limits incrementally and validates the full payload when computing its digest. It buffers the complete operation list and sends it in one atomic, ordered RPC. Callers splitting larger workloads lose cross-batch atomicity.

Batch sequences are contiguous within one attested session. An authenticated rejection before admission leaves the sequence available. If a transport failure obscures admission, the client checks status before issuing the next sequence. Only an authenticated UNKNOWN for this unresolved request, before any ACK in that session, permits reuse. The old handle is then blocked. This relies on the service serializing requests and rejecting late requests with older secure sequence numbers.

The client acknowledges committed, failed and canceled results. All three consume the service's 256-result per-session limit until acknowledged. If an ACK reply is lost, retry the same method on the same batch handle. The client retains the authenticated result and repeats only the ACK. A replacement session cannot resolve an old batch. Reconcile an uncertain outcome before retrying a non-idempotent operation.

The tagged integration test in `badger-service/integration` connects this official client to the real service handlers and a temporary encrypted Badger database by injecting an already established AEAD session through code compiled only with `badger_service_integration`. It validates the encrypted data plane, including missing keys, conflicts, discard, batch, close, and encrypted persistence. It does not call or validate `dialAndAttest`, EGo reports, enclave signatures, UDS permissions, or production takeover.

An additional native integration test uses a real Unix socket and the production constructor and handshake to provision an existing encrypted database, read old data, persist new data, and re-handshake after restarting the service. This covers native transport and provisioning without test-session injection; it does not validate EGo local attestation.

Garbage collection checks cancellation between rounds. Badger's `RunValueLogGC` call is synchronous, so one round already in progress is not preemptible; cancellation takes effect before the next round.
