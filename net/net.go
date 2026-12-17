// Package net implements the network layer for go-threads.
// Nodes exchange messages with each other via gRPC, and the format is defined under /pb.
package net

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math"
	gonet "net"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dcnetio/gothreads-lib/broadcast"
	"github.com/dcnetio/gothreads-lib/cbor"
	"github.com/dcnetio/gothreads-lib/core/app"
	lstore "github.com/dcnetio/gothreads-lib/core/logstore"
	core "github.com/dcnetio/gothreads-lib/core/net"
	"github.com/dcnetio/gothreads-lib/core/thread"
	sym "github.com/dcnetio/gothreads-lib/crypto/symmetric"
	pb "github.com/dcnetio/gothreads-lib/net/pb"
	"github.com/dcnetio/gothreads-lib/net/queue"
	"github.com/dcnetio/gothreads-lib/net/util"
	tu "github.com/dcnetio/gothreads-lib/util"
	bs "github.com/ipfs/boxo/blockstore"
	"github.com/ipfs/go-cid"
	format "github.com/ipfs/go-ipld-format"
	logging "github.com/ipfs/go-log/v2"
	gostream "github.com/libp2p/go-libp2p-gostream"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	pstore "github.com/libp2p/go-libp2p/core/peerstore"
	ma "github.com/multiformats/go-multiaddr"
	"google.golang.org/grpc"
)

var (
	log = logging.Logger("net")

	// MaxThreadsExchanged is the maximum number of threads for the single edge exchange.
	MaxThreadsExchanged = 2 // 2 is the minimum number of threads for the exchange to work for app

	// ExchangeCompressionTimeout is the maximum duration of collecting threads for the exchange edges request.
	ExchangeCompressionTimeout = PullTimeout / 2

	// QueuePollInterval is the polling interval for the call queue.
	QueuePollInterval = time.Millisecond * 500

	// EventBusCapacity is the buffer size of local event bus listeners.
	EventBusCapacity = 1

	// notifyTimeout is the duration to wait for a subscriber to read a new record.
	notifyTimeout = time.Second * 5

	// tokenChallengeBytes is the byte length of token challenges.
	tokenChallengeBytes = 32

	// tokenChallengeTimeout is the duration of time given to an identity to complete a token challenge.
	tokenChallengeTimeout = time.Minute
)

const (
	callPriorityLow  = 1
	callPriorityHigh = 3
)

var (
	_ util.SemaphoreKey = (*semaThreadUpdate)(nil)
)

// semaphore protecting thread info updates
type semaThreadUpdate thread.ID

func (t semaThreadUpdate) Key() string {
	return "tu:" + string(t)
}

// semaRecordApply serializes remote reducers without acquiring the writer lock.
type semaRecordApply thread.ID

func (t semaRecordApply) Key() string { return "apply:" + string(t) }

// net is an implementation of app.Net.
type net struct {
	conf          Config
	recordHints   recordReadHints
	indexRevision atomic.Uint64
	defaultIndex  atomic.Pointer[defaultLogIndex]
	readers       chan struct{}
	lifecycle     sync.Mutex
	active        sync.WaitGroup
	closing       bool
	closeOnce     sync.Once
	closeErr      error

	format.DAGService
	host   host.Host
	bstore bs.Blockstore

	store lstore.Logstore

	rpc      *grpc.Server
	server   *server
	listener gonet.Listener
	bus      *broadcast.Broadcaster

	connectors map[thread.ID]*app.Connector
	connLock   sync.RWMutex

	semaphores      *util.SemaphorePool
	queueGetLogs    queue.CallQueue
	queueGetRecords queue.CallQueue
	threadExternal  core.ThreadExternal
	uploads         *uploadQueue

	ctx    context.Context
	cancel context.CancelFunc
}

// Config is used to specify thread instance options.
type Config struct {
	// RetryLocalWrites reconciles locally signed logs with the configured storage peers.
	RetryLocalWrites          bool
	NetPullingLimit           uint
	NetPullingStartAfter      time.Duration
	NetPullingInitialInterval time.Duration
	NetPullingInterval        time.Duration
	NoNetPulling              bool
	NoExchangeEdgesMigration  bool
	PubSub                    bool
	Debug                     bool
}

func (c Config) Validate() error {
	if c.NetPullingLimit <= 0 {
		return errors.New("NetPullingLimit must be greater than zero")
	}
	if c.NetPullingStartAfter <= 0 {
		return errors.New("NetPullingStartAfter must be greater than zero")
	}
	if c.NetPullingInitialInterval <= 0 {
		return errors.New("NetPullingInitialInterval must be greater than zero")
	}
	if c.NetPullingInterval <= 0 {
		return errors.New("NetPullingInterval must be greater than zero")
	}
	return nil
}

// NewNetwork creates an instance of net from the given host and thread store.
func NewNetwork(
	ctx context.Context,
	h host.Host,
	bstore bs.Blockstore,
	ds format.DAGService,
	ls lstore.Logstore,
	conf Config,
	serverOptions []grpc.ServerOption,
	dialOptions []grpc.DialOption,
	threadExtern core.ThreadExternal,
	serviceExtern core.ServiceExternal,
) (app.Net, error) {
	if err := conf.Validate(); err != nil {
		return nil, fmt.Errorf("validating config: %v", err)
	}

	if err := tu.SetLogLevels(map[string]logging.LogLevel{
		"net":      tu.LevelFromDebugFlag(conf.Debug),
		"logstore": tu.LevelFromDebugFlag(conf.Debug),
	}); err != nil {
		return nil, err
	}

	if conf.RetryLocalWrites && threadExtern == nil {
		return nil, errors.New("retrying local writes requires a storage peer provider")
	}
	conf.NetPullingLimit = min(conf.NetPullingLimit, maxPullPage)
	ctx, cancel := context.WithCancel(ctx)
	n := &net{
		conf:            conf,
		readers:         make(chan struct{}, 32),
		DAGService:      ds,
		host:            h,
		bstore:          bstore,
		rpc:             grpc.NewServer(serverOptions...),
		bus:             broadcast.NewBroadcaster(EventBusCapacity),
		connectors:      make(map[thread.ID]*app.Connector),
		ctx:             ctx,
		cancel:          cancel,
		semaphores:      util.NewSemaphorePool(1),
		queueGetLogs:    queue.NewFFQueue(ctx, QueuePollInterval, conf.NetPullingInterval),
		queueGetRecords: queue.NewFFQueue(ctx, QueuePollInterval, conf.NetPullingInterval),
		threadExternal:  threadExtern,
	}

	n.store = &indexedLogstore{Logstore: ls, n: n}
	err := n.migrateHeadsIfNeeded(ctx, ls)
	if err != nil {
		return nil, err
	}

	n.server, err = newServer(n, dialOptions...)
	if err != nil {
		return nil, err
	}

	listener, err := gostream.Listen(h, thread.Protocol)
	if err != nil {
		return nil, err
	}
	n.listener = listener
	pb.RegisterServiceServer(n.rpc, n.server)
	if serviceExtern != nil {
		if err := serviceExtern.RegisterServiceServers(h, n.rpc); err != nil {
			return nil, err
		}
	}
	go func() {
		if err := n.rpc.Serve(listener); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			log.Fatalf("serve error: %v", err)
		}
	}()
	if conf.RetryLocalWrites {
		n.startUploads()
	}
	return n, nil
}

func (n *net) countRecords(ctx context.Context, tid thread.ID, lid peer.ID, rid cid.Cid) (int64, error) {
	var (
		cursor        = rid
		counter int64 = 0
	)
	sk, err := n.store.ServiceKey(tid)
	if err != nil {
		return 0, err
	}

	index, err := n.indexName(tid, lid)
	if err != nil {
		return 0, err
	}
	var remote context.Context
	seen := make(map[cid.Cid]struct{})
	for cursor.Defined() {
		if _, exists := seen[cursor]; exists {
			return 0, errors.New("record chain contains a cycle")
		}
		seen[cursor] = struct{}{}
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		r, err := n.localRecord(ctx, cursor, sk)
		if err != nil {
			// Old heads may be missing local envelopes. Share a single timeout
			// across all network reads for this log.
			if remote == nil {
				var cancel context.CancelFunc
				remote, cancel = context.WithTimeout(ctx, PullTimeout)
				defer cancel()
			}
			r, err = cbor.GetRecord(remote, n, cursor, sk)
			if err != nil {
				return 0, err
			}
		}
		// A counter-less legacy head may still have a committed prefix.
		if next, pos, err := n.recordLink(tid, recordPrefix(index), r.PrevID()); err == nil && next.Equals(cursor) && pos > 0 && pos <= math.MaxInt64-counter {
			return counter + pos, nil
		}
		cursor = r.PrevID()
		counter++
	}
	return counter, nil
}

func (n *net) migrateHeadsIfNeeded(ctx context.Context, ls lstore.Logstore) (err error) {
	if n.conf.NoExchangeEdgesMigration {
		return nil
	}

	threadIds, err := ls.Threads()
	if err != nil {
		return err
	}

	log.Info("checking for heads migration")
	isMigrationNeeded := false

	for _, tid := range threadIds {
		tInfo, err := ls.GetThread(tid)
		if err != nil {
			return err
		}

		for _, l := range tInfo.Logs {
			heads, err := ls.Heads(tid, l.ID)
			if err != nil {
				return err
			}
			changed := false
			hslice := make([]thread.Head, 0)
			for _, h := range heads {
				// In this case we didn't migrate the thread
				if h.Counter == thread.CounterUndef && h.ID != cid.Undef {
					changed = true
					if !isMigrationNeeded {
						log.Info("starting migrating heads")
						isMigrationNeeded = true
					}
					counter, err := n.countRecords(ctx, tid, l.ID, h.ID)
					if err != nil {
						return err
					}
					log.Debugf("counter for thread %s, log %s, head %s is %d", tid, l.ID, h.ID, counter)

					hslice = append(hslice, thread.Head{ID: h.ID, Counter: counter})
				} else {
					hslice = append(hslice, h)
				}
			}
			if !changed {
				continue
			}
			err = ls.SetHeads(tid, l.ID, hslice)
			if err != nil {
				return err
			}
		}
	}

	if isMigrationNeeded {
		log.Info("finished migrating heads")
	}

	return nil
}

// begin pins network resources through shutdown without holding a writer
// lock. Nested operations can return cancellation while Close waits.
func (n *net) begin(ctx context.Context) (context.Context, func(), error) {
	n.lifecycle.Lock()
	defer n.lifecycle.Unlock()
	if n.closing {
		return nil, nil, context.Canceled
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	n.active.Add(1)
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(n.ctx, cancel)
	return ctx, func() { stop(); cancel(); n.active.Done() }, nil
}

func (n *net) Close() error {
	n.closeOnce.Do(func() { n.closeErr = n.closeNetwork() })
	return n.closeErr
}

func (n *net) closeNetwork() (err error) {
	n.lifecycle.Lock()
	n.closing = true
	n.cancel()
	n.lifecycle.Unlock()
	n.active.Wait()
	tu.StopGRPCServer(n.rpc)
	n.server.Lock()
	for _, c := range n.server.conns {
		if err = c.Close(); err != nil {
			log.Errorf("error closing connection: %v", err)
		}
	}
	n.server.Unlock()

	var errs []error
	weakClose := func(name string, c interface{}) {
		if cl, ok := c.(io.Closer); ok {
			if err = cl.Close(); err != nil {
				errs = append(errs, fmt.Errorf("%s error: %v", name, err))
			}
		}
	}
	weakClose("DAGService", n.DAGService)
	weakClose("host", n.host)
	weakClose("threadstore", n.store)
	if len(errs) > 0 {
		return fmt.Errorf("failed while closing net; err(s): %q", errs)
	}

	n.bus.Discard()
	n.listener.Close()
	return nil
}

func (n *net) Host() host.Host {
	return n.host
}

func (n *net) Store() lstore.Logstore {
	return n.store
}

func (n *net) GetHostID(_ context.Context) (peer.ID, error) {
	return n.host.ID(), nil
}

// 获取Pubsub对象
func (n *net) GetPubsub() *pubsub.PubSub {
	if n.server == nil {
		return nil
	}
	return n.server.ps
}

func (n *net) GetToken(ctx context.Context, identity thread.Identity) (tok thread.Token, err error) {
	msg := make([]byte, tokenChallengeBytes)
	if _, err = rand.Read(msg); err != nil {
		return
	}
	sctx, cancel := context.WithTimeout(ctx, tokenChallengeTimeout)
	defer cancel()
	sig, err := identity.Sign(sctx, msg)
	if err != nil {
		return
	}
	key := identity.GetPublic()
	if ok, err := key.Verify(msg, sig); !ok || err != nil {
		return tok, fmt.Errorf("bad signature")
	}
	return thread.NewToken(n.getPrivKey(), key)
}

func (n *net) CreateThread(
	_ context.Context,
	id thread.ID,
	opts ...core.NewThreadOption,
) (info thread.Info, err error) {
	args := &core.NewThreadOptions{}
	for _, opt := range opts {
		opt(args)
	}
	// @todo: Check identity key against ACL.
	identity, err := n.Validate(id, args.Token, false)
	if err != nil {
		return
	}
	if identity != nil {
		log.Debugf("creating thread with identity: %s", identity)
	} else {
		identity = thread.NewLibp2pPubKey(n.getPrivKey().GetPublic())
	}

	if err = n.ensureUniqueLog(id, args.LogKey, identity); err != nil {
		return
	}

	info = thread.Info{
		ID:  id,
		Key: args.ThreadKey,
	}
	if !info.Key.Defined() {
		info.Key = thread.NewRandomKey()
	}
	if err = n.store.AddThread(info); err != nil {
		return
	}
	if _, err = n.createLog(id, args.LogKey, identity); err != nil {
		return
	}

	return n.getThreadWithAddrs(id)
}

func (n *net) AddThread(
	ctx context.Context,
	addr ma.Multiaddr,
	opts ...core.NewThreadOption,
) (info thread.Info, err error) {
	args := &core.NewThreadOptions{}
	for _, opt := range opts {
		opt(args)
	}

	id, err := thread.FromAddr(addr)
	if err != nil {
		return
	}
	identity, err := n.Validate(id, args.Token, false)
	if err != nil {
		return
	}
	if identity != nil {
		log.Debugf("adding thread with identity: %s", identity)
	} else {
		identity = thread.NewLibp2pPubKey(n.getPrivKey().GetPublic())
	}

	if err = n.ensureUniqueLog(id, args.LogKey, identity); err != nil {
		return
	}

	threadComp, err := ma.NewComponent(thread.Name, id.String())
	if err != nil {
		return
	}
	peerAddr := addr.Decapsulate(threadComp)
	addri, err := peer.AddrInfoFromP2pAddr(peerAddr)
	if err != nil {
		return
	}

	// Check if we're trying to dial ourselves (regardless of addr)
	addFromSelf := addri.ID == n.host.ID()
	if addFromSelf {
		// Error if we don't have the thread locally
		if _, err = n.store.GetThread(id); errors.Is(err, lstore.ErrThreadNotFound) {
			err = fmt.Errorf("cannot retrieve thread from self: %v", err)
			return
		}
	}

	// Even if we already have the thread locally, we might still need to add a new log
	if err = n.store.AddThread(thread.Info{
		ID:  id,
		Key: args.ThreadKey,
	}); err != nil {
		return
	}
	if args.ThreadKey.CanRead() || args.LogKey != nil {
		if _, err = n.createLog(id, args.LogKey, identity); err != nil {
			return
		}
	}

	// Skip if trying to dial ourselves (already have the logs)
	if !addFromSelf {
		if err = n.Host().Connect(ctx, *addri); err != nil {
			return
		}

		if err = n.queueGetLogs.Call(addri.ID, id, func(_ context.Context, p peer.ID, t thread.ID) error {
			return n.updateLogsFromPeer(ctx, p, t)
		}); err != nil {
			return
		}
	}
	return n.getThreadWithAddrs(id)
}

func (n *net) GetThread(_ context.Context, id thread.ID, opts ...core.ThreadOption) (info thread.Info, err error) {
	args := &core.ThreadOptions{}
	for _, opt := range opts {
		opt(args)
	}
	if _, err = n.Validate(id, args.Token, true); err != nil {
		return
	}
	return n.getThreadWithAddrs(id)
}

func (n *net) getThreadWithAddrs(id thread.ID) (info thread.Info, err error) {
	var tinfo thread.Info
	var peerID *ma.Component
	var threadID *ma.Component
	tinfo, err = n.store.GetThread(id)
	if err != nil {
		return
	}
	peerID, err = ma.NewComponent("p2p", n.host.ID().String())
	if err != nil {
		return
	}
	threadID, err = ma.NewComponent("thread", tinfo.ID.String())
	if err != nil {
		return
	}
	addrs := n.host.Addrs()
	res := make([]ma.Multiaddr, len(addrs))
	for i := range addrs {
		res[i] = addrs[i].Encapsulate(peerID).Encapsulate(threadID)
	}
	tinfo.Addrs = res
	return tinfo, nil
}

func (n *net) PullThread(ctx context.Context, id thread.ID, opts ...core.ThreadOption) error {
	args := &core.ThreadOptions{}
	for _, opt := range opts {
		opt(args)
	}
	if _, err := n.Validate(id, args.Token, true); err != nil {
		return err
	}
	return n.pullThread(ctx, id)
}

type semaPull thread.ID

func (t semaPull) Key() string { return "pull:" + string(t) }

type timestampedRecord struct {
	id         cid.Cid
	createtime int64
	logid      peer.ID
}

func (n *net) pullThread(ctx context.Context, tid thread.ID) error {
	ctx, end, err := n.begin(ctx)
	if err != nil {
		return err
	}
	defer end()
	gate := n.semaphores.Get(semaPull(tid))
	if err := gate.AcquireContext(ctx); err != nil {
		return err
	}
	defer gate.Release()
	if app, ok := n.getConnector(tid); ok {
		if err := app.CheckSyncReady(); err != nil {
			return err
		}
	}
	offsets, peers, err := n.threadOffsets(tid)
	if err != nil {
		return err
	}
	if n.threadExternal != nil {
		loaded, err := n.threadExternal.PreloadThread(ctx, tid)
		if err != nil {
			return err
		}
		if loaded {
			offsets, peers, err = n.threadOffsets(tid)
			if err != nil {
				return err
			}
		}
		if ext, err := n.threadExternal.GetPeers(ctx, tid); err == nil && len(ext) > 0 {
			peers = ext
		}
	}
	connector, connected := n.getConnector(tid)
	var ordered []timestampedRecord
	var tail map[cid.Cid]core.Record
	times := make(map[peer.ID]int64)
	var expected pullTargets
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := n.server.getRecords(ctx, peers, tid, offsets, n.conf.NetPullingLimit, expected)
		if err != nil {
			return err
		}
		more, err := expected.advance(page, int(n.conf.NetPullingLimit))
		if err != nil {
			return err
		}
		// Most refreshes have a single short page. Keep just that page in
		// memory to avoid writing and reloading those events twice.
		if connected && !more {
			tail = make(map[cid.Cid]core.Record)
		}
		for lid, rs := range page {
			if len(rs.records) == 0 {
				continue
			}
			prev := offsets[lid]
			for _, r := range rs.records {
				if !r.PrevID().Equals(prev.ID) {
					return fmt.Errorf("record page does not extend requested CID: %w", ErrRecordOffset)
				}
				if prev.Counter == math.MaxInt64 {
					return errors.New("log counter overflow")
				}
				prev = thread.Head{ID: r.Cid(), Counter: prev.Counter + 1}
				if connected {
					// Stage encrypted blocks in the local DAG. Only the reducer can commit
					// the head. Keep small sort keys, never all pages of decrypted events.
					if !more {
						tail[r.Cid()] = r
					} else if err := n.stageRecord(ctx, r); err != nil {
						return err
					}
					at, err := connector.GetNetRecordCreateTime(ctx, NewRecord(r, tid, lid))
					if err != nil {
						return err
					}
					// A clock rollback must not apply a child before its own parent.
					if last, ok := times[lid]; ok && at < last {
						at = last
					}
					times[lid] = at
					ordered = append(ordered, timestampedRecord{r.Cid(), at, lid})
				}
			}
			if !connected {
				if err := n.putRecords(ctx, tid, lid, rs.records, prev.Counter); err != nil {
					return err
				}
			}
			// Keep the physical page cursor even if a legacy peer reports
			// its tip counter for every page. The next request always carries CID.
			offsets[lid] = prev
		}
		if !more {
			break
		}
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		a, b := ordered[i], ordered[j]
		if a.createtime != b.createtime {
			return a.createtime < b.createtime
		}
		return a.logid < b.logid
	})
	if len(ordered) == 0 {
		return ctx.Err()
	}
	key, err := n.store.ServiceKey(tid)
	if err != nil {
		return err
	}
	for _, item := range ordered {
		if err := ctx.Err(); err != nil {
			return err
		}
		r := tail[item.id]
		staged := cid.Undef
		if r == nil {
			staged = item.id
			r, err = n.localRecord(ctx, item.id, key)
			if err != nil {
				return err
			}
		}
		if err = n.applyRecords(ctx, tid, item.logid, []core.Record{r}, staged); err != nil {
			return err
		}
	}
	return nil
}

func (n *net) stageRecord(ctx context.Context, r core.Record) error {
	block, err := r.GetBlock(ctx, n)
	if err != nil {
		return err
	}
	event, ok := block.(*cbor.Event)
	if !ok {
		event, err = cbor.EventFromNode(block)
		if err != nil {
			return err
		}
	}
	header, err := event.GetHeader(ctx, n, nil)
	if err != nil {
		return err
	}
	body, err := event.GetBody(ctx, n, nil)
	if err != nil {
		return err
	}
	return n.AddMany(ctx, []format.Node{event, header, body, r})
}

func (n *net) DeleteThread(ctx context.Context, id thread.ID, opts ...core.ThreadOption) error {
	args := &core.ThreadOptions{}
	for _, opt := range opts {
		opt(args)
	}
	if _, err := n.Validate(id, args.Token, false); err != nil {
		return err
	}
	if _, ok := n.getConnectorProtected(id, args.APIToken); !ok {
		return fmt.Errorf("cannot delete thread: %w", app.ErrThreadInUse)
	}

	log.Debugf("deleting thread %s...", id)
	ctx, end, err := n.begin(ctx)
	if err != nil {
		return err
	}
	defer end()
	for _, key := range []util.SemaphoreKey{semaPull(id), semaRecordApply(id), semaThreadUpdate(id)} {
		sem := n.semaphores.Get(key)
		if err := sem.AcquireContext(ctx); err != nil {
			return err
		}
		defer sem.Release()
	}
	err = n.deleteThread(ctx, id)
	return err
}

// deleteThread cleans up all the persistent and in-memory bits of a thread. This includes:
// - Removing all record and event nodes.
// - Deleting all logstore keys, addresses, and heads.
// - Cancelling the pubsub subscription and topic.
// Local subscriptions will not be cancelled and will simply stop reporting.
// This method is internal and *not* thread-safe. It assumes we currently own the thread-lock.
func (n *net) deleteThread(ctx context.Context, id thread.ID) error {
	info, err := n.store.GetThread(id)
	if err != nil {
		return err
	}
	for _, lg := range info.Logs { // Walk logs, removing record and event nodes
		head := lg.Head.ID
		for head.Defined() {
			head, err = n.deleteRecord(ctx, head, info.Key.Service())
			if err != nil {
				return err
			}
		}
	}

	return n.store.DeleteThread(id) // Delete logstore keys, addresses, heads, and metadata
}

func (n *net) AddReplicator(
	ctx context.Context,
	id thread.ID,
	paddr ma.Multiaddr,
	opts ...core.ThreadOption,
) (pid peer.ID, err error) {
	args := &core.ThreadOptions{}
	for _, opt := range opts {
		opt(args)
	}
	if _, err = n.Validate(id, args.Token, true); err != nil {
		return
	}

	info, err := n.store.GetThread(id)
	if err != nil {
		return
	}

	// Extract peer portion
	p2p, err := paddr.ValueForProtocol(ma.P_P2P)
	if err != nil {
		return
	}
	pid, err = peer.Decode(p2p)
	if err != nil {
		return
	}

	// Update local addresses
	addr, err := ma.NewMultiaddr("/" + ma.ProtocolWithCode(ma.P_P2P).Name + "/" + p2p)
	if err != nil {
		return
	}
	managedLogs, err := n.store.GetManagedLogs(info.ID)
	if err != nil {
		return
	}
	for _, lg := range managedLogs {
		if err = n.store.AddAddr(info.ID, lg.ID, addr, pstore.PermanentAddrTTL); err != nil {
			return
		}
	}
	info, err = n.store.GetThread(info.ID) // Update info
	if err != nil {
		return
	}

	// Check if we're dialing ourselves (regardless of addr)
	if pid != n.host.ID() {
		// If not, update peerstore address
		var dialable ma.Multiaddr
		dialable, err = getDialable(paddr)
		if err == nil {
			n.host.Peerstore().AddAddr(pid, dialable, pstore.PermanentAddrTTL)
		}

		// Send all logs to the new replicator
		for _, l := range info.Logs {
			if err = n.server.pushLog(ctx, info.ID, l, pid, info.Key.Service(), nil); err != nil {
				for _, lg := range managedLogs {
					// Rollback this log only and then bail
					if lg.ID == l.ID {
						if err := n.store.SetAddrs(info.ID, lg.ID, lg.Addrs, pstore.PermanentAddrTTL); err != nil {
							log.Errorf("error rolling back log address change: %s", err)
						}
						break
					}
				}
				return
			}
		}
	}

	// Send the updated log(s) to peers
	var addrs []ma.Multiaddr
	for _, l := range info.Logs {
		addrs = append(addrs, l.Addrs...)
	}
	peers, err := n.uniquePeers(addrs)
	if err != nil {
		return
	}

	var wg sync.WaitGroup
	for _, p := range peers {
		wg.Add(1)
		go func(pid peer.ID) {
			defer wg.Done()
			for _, lg := range managedLogs {
				if err = n.server.pushLog(ctx, info.ID, lg, pid, nil, nil); err != nil {
					log.Errorf("error pushing log %s to %s: %v", lg.ID, pid, err)
				}
			}
		}(p)
	}

	wg.Wait()
	return pid, nil
}

func (n *net) uniquePeers(addrs []ma.Multiaddr) ([]peer.ID, error) {
	var pm = make(map[peer.ID]struct{}, len(addrs))
	for _, addr := range addrs {
		pid, ok, err := n.callablePeer(addr)
		if err != nil {
			return nil, err
		} else if !ok {
			// skip calling itself
			continue
		}
		pm[pid] = struct{}{}
	}
	var ps = make([]peer.ID, 0, len(pm))
	for pid := range pm {
		ps = append(ps, pid)
	}
	return ps, nil
}

// callablePeer attempts to obtain external peer ID from the multiaddress.
func (n *net) callablePeer(addr ma.Multiaddr) (peer.ID, bool, error) {
	p, err := addr.ValueForProtocol(ma.P_P2P)
	if err != nil {
		return "", false, err
	}

	pid, err := peer.Decode(p)
	if err != nil {
		return "", false, err
	}

	if pid.String() == n.host.ID().String() {
		return pid, false, nil
	}

	return pid, true, nil
}

func getDialable(addr ma.Multiaddr) (ma.Multiaddr, error) {
	parts := strings.Split(addr.String(), "/"+ma.ProtocolWithCode(ma.P_P2P).Name)
	return ma.NewMultiaddr(parts[0])
}

func (n *net) CreateRecord(
	ctx context.Context,
	id thread.ID,
	body format.Node,
	opts ...core.ThreadOption,
) (tr core.ThreadRecord, err error) {
	return n.createRecord(ctx, id, body, nil, opts...)
}

// CreateJournaledRecord is an optional SDK extension. Keep the shared
// ThreadOptions and the ordinary CreateRecord API unchanged for other clients.
func (n *net) CreateJournaledRecord(ctx context.Context, id thread.ID, body format.Node, apply func(core.ThreadRecord) error, opts ...core.ThreadOption) (core.ThreadRecord, error) {
	if !n.LocalJournalEnabled() || apply == nil {
		return nil, errors.New("local journal callback unavailable")
	}
	return n.createRecord(ctx, id, body, apply, opts...)
}

func (n *net) createRecord(ctx context.Context, id thread.ID, body format.Node, apply func(core.ThreadRecord) error, opts ...core.ThreadOption) (tr core.ThreadRecord, err error) {
	args := &core.ThreadOptions{}
	for _, opt := range opts {
		opt(args)
	}
	identity, err := n.Validate(id, args.Token, false)
	if err != nil {
		return
	}
	if identity == nil {
		identity = thread.NewLibp2pPubKey(n.getPrivKey().GetPublic())
	}
	con, ok := n.getConnectorProtected(id, args.APIToken)
	if !ok {
		return nil, fmt.Errorf("cannot create record: %w", app.ErrThreadInUse)
	} else if con != nil {
		if err = con.ValidateNetRecordBody(ctx, body, identity); err != nil {
			return
		}
	}

	ctx, end, err := n.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer end()
	ts := n.semaphores.Get(semaThreadUpdate(id))
	if err = ts.AcquireContext(ctx); err != nil {
		return nil, err
	}
	locked := true
	defer func() {
		if locked {
			ts.Release()
		}
	}()
	var lg thread.LogInfo
	var r core.Record
	for attempt := 0; attempt < 3; attempt++ {
		lg, err = n.getOrCreateLog(id, identity)
		if err != nil {
			return
		}
		r, err = n.newRecord(ctx, id, lg, body, identity)
		if err != nil {
			return
		}
		tr = NewRecord(r, id, lg.ID)
		if lg.Head.Counter == math.MaxInt64 {
			return nil, errors.New("log counter overflow")
		}
		head := thread.Head{
			ID:      tr.Value().Cid(),
			Counter: lg.Head.Counter + 1,
		}
		if apply != nil {
			if err = apply(tr); err != nil {
				return nil, err
			}
		} else if args.ApplyRecord != nil {
			if err = args.ApplyRecord(); err != nil {
				return nil, err
			}
		}
		err = lstore.CompareAndSwapHead(n.store, id, lg.ID, lg.Head, head)
		// Once an application has persisted the signed CID, recovery must
		// finish precisely that record, never re-sign it on a different parent.
		if errors.Is(err, lstore.ErrHeadConflict) && apply == nil {
			continue
		}
		if err != nil {
			return nil, err
		}
		break
	}
	if err != nil {
		return nil, err
	}

	//设置loginfo关键记录(counter为10000的倍数的记录）point
	n.cacheCommittedRecord(id, lg.ID, r, lg.Head.Counter+1)
	if n.uploads != nil {
		// The durable head is the pending work. A failed subscriber notification
		// must not prevent this log from reaching storage.
		n.uploads.mark(uploadKey{id, lg.ID})
	}
	log.Debugf("created record %s (thread=%s, log=%s)", tr.Value().Cid(), id, lg.ID)
	if err = n.bus.SendWithTimeout(tr, notifyTimeout); err != nil {
		return
	}
	locked = false
	ts.Release()
	if n.uploads != nil {
		return tr, nil
	}
	if err = n.server.pushRecord(ctx, id, lg.ID, tr.Value(), lg.Head.Counter+1); err != nil {
		return
	}
	return tr, nil
}

func (n *net) AddRecord(
	ctx context.Context,
	id thread.ID,
	lid peer.ID,
	rec core.Record,
	opts ...core.ThreadOption,
) error {
	args := &core.ThreadOptions{}
	for _, opt := range opts {
		opt(args)
	}
	if _, err := n.Validate(id, args.Token, false); err != nil {
		return err
	}

	logpk, err := n.store.PubKey(id, lid)
	if err != nil {
		return err
	}
	if logpk == nil {
		return lstore.ErrLogNotFound
	}

	if err = rec.Verify(logpk); err != nil {
		return err
	}
	if err = n.putRecords(ctx, id, lid, []core.Record{rec}, thread.CounterUndef); err != nil {
		return err
	}
	return n.server.pushRecord(ctx, id, lid, rec, thread.CounterUndef)
}

func (n *net) GetRecord(
	ctx context.Context,
	id thread.ID,
	rid cid.Cid,
	opts ...core.ThreadOption,
) (core.Record, error) {
	args := &core.ThreadOptions{}
	for _, opt := range opts {
		opt(args)
	}
	if _, err := n.Validate(id, args.Token, true); err != nil {
		return nil, err
	}
	return n.getRecord(ctx, id, rid)
}

func (n *net) getRecord(ctx context.Context, id thread.ID, rid cid.Cid) (core.Record, error) {
	sk, err := n.store.ServiceKey(id)
	if err != nil {
		return nil, err
	}
	if sk == nil {
		return nil, fmt.Errorf("a service-key is required to get records")
	}
	return cbor.GetRecord(ctx, n, rid, sk)
}

// Record implements core.Record. The most basic component of a Log.
type Record struct {
	core.Record
	threadID thread.ID
	logID    peer.ID
}

// NewRecord returns a record with the given values.
func NewRecord(r core.Record, id thread.ID, lid peer.ID) core.ThreadRecord {
	return &Record{Record: r, threadID: id, logID: lid}
}

func (r *Record) Value() core.Record {
	return r
}

func (r *Record) ThreadID() thread.ID {
	return r.threadID
}

func (r *Record) LogID() peer.ID {
	return r.logID
}

func (n *net) Subscribe(ctx context.Context, opts ...core.SubOption) (<-chan core.ThreadRecord, error) {
	args := &core.SubOptions{}
	for _, opt := range opts {
		opt(args)
	}

	filter := make(map[thread.ID]struct{})
	for _, id := range args.ThreadIDs {
		if err := id.Validate(); err != nil {
			return nil, err
		}
		if id.Defined() {
			if _, err := n.Validate(id, args.Token, true); err != nil {
				return nil, err
			}
			filter[id] = struct{}{}
		}
	}
	return n.subscribe(ctx, filter)
}

func (n *net) subscribe(ctx context.Context, filter map[thread.ID]struct{}) (<-chan core.ThreadRecord, error) {
	channel := make(chan core.ThreadRecord)
	go func() {
		defer close(channel)
		listener := n.bus.Listen()
		defer listener.Discard()
		for {
			select {
			case <-ctx.Done():
				return
			case i, ok := <-listener.Channel():
				if !ok {
					return
				}
				if rec, ok := i.(*Record); ok {
					if len(filter) > 0 {
						if _, ok := filter[rec.threadID]; ok {
							channel <- rec
						}
					} else {
						channel <- rec
					}
				} else {
					log.Warn("listener received a non-record value")
				}
			}
		}
	}()
	return channel, nil
}

func (n *net) ConnectApp(a app.App, id thread.ID) (*app.Connector, error) {
	if err := id.Validate(); err != nil {
		return nil, err
	}
	info, err := n.getThreadWithAddrs(id)
	if err != nil {
		return nil, fmt.Errorf("error getting thread %s: %v", id, err)
	}
	con, err := app.NewConnector(a, n, info)
	if err != nil {
		return nil, fmt.Errorf("error making connector %s: %v", id, err)
	}
	n.addConnector(id, con)
	return con, nil
}

// @todo: Handle thread ACL checks against ID and readOnly.
func (n *net) Validate(id thread.ID, token thread.Token, readOnly bool) (thread.PubKey, error) {
	if err := id.Validate(); err != nil {
		return nil, err
	}
	return token.Validate(n.getPrivKey())
}

func (n *net) addConnector(id thread.ID, conn *app.Connector) {
	n.connLock.Lock()
	n.connectors[id] = conn
	n.connLock.Unlock()
}

func (n *net) getConnector(id thread.ID) (*app.Connector, bool) {
	n.connLock.RLock()
	defer n.connLock.RUnlock()

	conn, exist := n.connectors[id]
	return conn, exist
}

// getConnectorProtected returns the connector tied to the thread if it exists
// and whether or not the token is valid.
func (n *net) getConnectorProtected(id thread.ID, token core.Token) (*app.Connector, bool) {
	c, exist := n.getConnector(id)
	if !exist {
		return nil, true // thread is not owned by a connector
	}
	if !token.Equal(c.Token()) {
		return nil, false
	}
	return c, true
}

// PutRecord adds an existing record. This method is thread-safe.
func (n *net) PutRecord(ctx context.Context, id thread.ID, lid peer.ID, rec core.Record, counter int64) error {
	if err := id.Validate(); err != nil {
		return err
	}
	return n.putRecords(ctx, id, lid, []core.Record{rec}, counter)
}

// putRecords adds existing records. This method is thread-safe.
func (n *net) putRecords(ctx context.Context, tid thread.ID, lid peer.ID, recs []core.Record, _ int64) error {
	return n.applyRecords(ctx, tid, lid, recs, cid.Undef)
}

// Only the sorted replay of a page staged by this pull may skip DAG writes.
// Extra parents obtained during chain repair must still be persisted.
func (n *net) applyRecords(ctx context.Context, tid thread.ID, lid peer.ID, recs []core.Record, staged cid.Cid) error {
	ctx, end, err := n.begin(ctx)
	if err != nil {
		return err
	}
	defer end()
	applyLock := n.semaphores.Get(semaRecordApply(tid))
	if err := applyLock.AcquireContext(ctx); err != nil {
		return err
	}
	defer applyLock.Release()
	if app, ok := n.getConnector(tid); ok {
		if err := app.CheckSyncReady(); err != nil {
			return err
		}
	}
	chain, head, err := n.loadRecords(ctx, tid, lid, recs, staged)
	if err != nil {
		return fmt.Errorf("loading records failed: %w", err)
	} else if len(chain) == 0 {
		return nil
	}

	var (
		connector, appConnected = n.getConnector(tid)
		identity                = &thread.Libp2pPubKey{}
		readKey                 *sym.Key
		validate                bool
		// setting new counters for heads
		updatedCounter = head.Counter
	)

	if appConnected {
		if err := connector.CheckSyncReady(); err != nil {
			return err
		}
		var err error
		if readKey, err = n.store.ReadKey(tid); err != nil {
			return err
		} else if readKey != nil {
			validate = true
		}
	}

	for _, record := range chain {
		if validate {
			block, err := record.Value().GetBlock(ctx, n)
			if err != nil {
				return err
			}

			event, ok := block.(*cbor.Event)
			if !ok {
				event, err = cbor.EventFromNode(block)
				if err != nil {
					return fmt.Errorf("invalid event: %w", err)
				}
			}

			dbody, err := event.GetBody(ctx, n, readKey)
			if err != nil {
				return err
			}

			if err = identity.UnmarshalBinary(record.Value().PubKey()); err != nil {
				return err
			}

			if err = connector.ValidateNetRecordBody(ctx, dbody, identity); err != nil {
				userErr := err

				// remove stored internal blocks
				header, err := event.GetHeader(ctx, n, nil)
				if err != nil {
					return err
				}

				body, err := event.GetBody(ctx, n, nil)
				if err != nil {
					return err
				}

				if err := n.RemoveMany(ctx, []cid.Cid{event.Cid(), header.Cid(), body.Cid()}); err != nil {
					return fmt.Errorf("removing invalid blocks: %w", err)
				}

				return userErr
			}
		}

		// A concurrent append may have processed part of this chain.
		current, err := n.currentHead(tid, lid)
		if err != nil {
			return err
		}
		if current.ID.Equals(record.Value().Cid()) {
			head = current
			updatedCounter = current.Counter
			continue
		}
		if !record.Value().PrevID().Equals(current.ID) {
			remaining, _, loadErr := n.loadRecords(ctx, tid, lid, []core.Record{record.Value()}, staged)
			if loadErr != nil {
				return loadErr
			}
			if len(remaining) == 0 {
				continue
			}
			return lstore.ErrHeadConflict
		}
		head = current
		if head.Counter == math.MaxInt64 {
			return errors.New("log counter overflow")
		}
		updatedCounter = head.Counter + 1
		if !record.Value().Cid().Equals(staged) {
			if err := n.Add(ctx, record.Value()); err != nil {
				return fmt.Errorf("adding record to the blockstore failed: %w", err)
			}
		}
		acknowledged := false
		commit := func(apply func() error) error {
			ts := n.semaphores.Get(semaThreadUpdate(tid))
			if err := ts.AcquireContext(ctx); err != nil {
				return err
			}
			defer ts.Release()
			current, err := n.currentHead(tid, lid)
			if err != nil {
				return err
			}
			if !current.ID.Equals(head.ID) || current.Counter != head.Counter {
				if current.ID.Equals(record.Value().Cid()) {
					return nil
				}
				return lstore.ErrHeadConflict
			}
			if apply != nil {
				if err := apply(); err != nil {
					return fmt.Errorf("handling record failed: %w", err)
				}
			}
			if err := lstore.CompareAndSwapHead(n.store, tid, lid, head, thread.Head{ID: record.Value().Cid(), Counter: updatedCounter}); err != nil {
				return fmt.Errorf("setting log head failed: %w", err)
			}
			n.cacheCommittedRecord(tid, lid, record.Value(), updatedCounter)
			acknowledged = true
			return nil
		}
		if appConnected {
			err = connector.HandleNetRecordWithCommit(ctx, record, commit)
		} else {
			err = commit(nil)
		}
		if err != nil {
			return err
		}
		if !acknowledged {
			continue
		}

		// Generally broadcasting should not block for too long, i.e. we have to run it
		// under the semaphore to ensure consistent order seen by the listeners. Record
		// bursts could be overcome by adjusting listener buffers (EventBusCapacity).
		if err = n.bus.SendWithTimeout(record, notifyTimeout); err != nil {
			return err
		}
	}

	return nil
}

// Load, validate and cache all records in log between last provided and currentHead.
func (n *net) loadRecords(
	ctx context.Context,
	tid thread.ID,
	lid peer.ID,
	recs []core.Record,
	staged cid.Cid,
) ([]core.ThreadRecord, thread.Head, error) {
	if len(recs) == 0 {
		return nil, thread.HeadUndef, errors.New("cannot load empty record chain")
	}
	head, err := n.currentHead(tid, lid)
	if err != nil {
		return nil, thread.HeadUndef, err
	}

	supplied := make(map[cid.Cid]core.Record, len(recs))
	for _, record := range recs {
		supplied[record.Cid()] = record
	}
	last := recs[len(recs)-1]
	if last.Cid().Equals(head.ID) || (head.ID.Defined() && !recs[0].PrevID().Equals(head.ID) && !last.PrevID().Equals(head.ID) && n.indexedAncestor(ctx, tid, lid, last.Cid())) {
		return nil, head, nil
	}
	logpk, err := n.store.PubKey(tid, lid)
	if err != nil {
		return nil, head, err
	}
	if logpk == nil {
		return nil, head, lstore.ErrLogNotFound
	}
	chain := make([]core.Record, 0, len(recs))
	seen := make(map[cid.Cid]struct{})
	// Legacy retransmits lack forward indexes. Prove membership locally
	// before trying to fetch parents of an already acknowledged record.
	if head.ID.Defined() && !recs[0].PrevID().Equals(head.ID) {
		proof := recordHint{Head: head, Ancestor: last.Cid()}
		if n.recordHints.get(proof).Defined() {
			return nil, head, nil
		}
		if present, err := n.bstore.Has(ctx, last.Cid()); err != nil {
			return nil, head, err
		} else if present {
			sk, err := n.store.ServiceKey(tid)
			if err != nil {
				return nil, head, err
			}
			cursor := head.ID
			for i := 0; i < 5000 && cursor.Defined(); i++ {
				if err := ctx.Err(); err != nil {
					return nil, head, err
				}
				r, err := n.localRecord(ctx, cursor, sk)
				if err != nil {
					break
				}
				cursor = r.PrevID()
				if cursor.Equals(last.Cid()) {
					n.recordHints.put(proof, cursor)
					return nil, head, nil
				}
			}
		}
	}
	missing := 0
	var fetch context.Context
	cursor := last.Cid()
	for cursor.Defined() && !cursor.Equals(head.ID) {
		if err := ctx.Err(); err != nil {
			return nil, head, err
		}
		if _, exists := seen[cursor]; exists {
			return nil, head, errors.New("record chain contains a cycle")
		}
		seen[cursor] = struct{}{}
		record, ok := supplied[cursor]
		if !ok {
			missing++
			if missing > 5000 {
				return nil, head, errors.New("missing parent limit reached; pull thread pages")
			}
			if fetch == nil {
				var cancel context.CancelFunc
				fetch, cancel = context.WithTimeout(ctx, PullTimeout)
				defer cancel()
			}
			record, err = n.getRecord(fetch, tid, cursor)
			if err != nil {
				return nil, head, err
			}
		}
		if !record.Cid().Equals(cursor) {
			return nil, head, errors.New("record CID does not match its parent link")
		}
		if err = record.Verify(logpk); err != nil {
			return nil, head, err
		}
		chain = append(chain, record)
		cursor = record.PrevID()
	}
	if head.ID.Defined() && !cursor.Equals(head.ID) {
		return nil, head, errors.New("record chain does not extend acknowledged head")
	}
	tRecords := make([]core.ThreadRecord, 0, len(chain))
	for i := len(chain) - 1; i >= 0; i-- {
		var r = chain[i]
		block, err := r.GetBlock(ctx, n)
		if err != nil {
			return nil, head, err
		}

		event, ok := block.(*cbor.Event)
		if !ok {
			event, err = cbor.EventFromNode(block)
			if err != nil {
				return nil, head, fmt.Errorf("invalid event: %w", err)
			}
		}

		header, err := event.GetHeader(ctx, n, nil)
		if err != nil {
			return nil, head, err
		}

		body, err := event.GetBody(ctx, n, nil)
		if err != nil {
			return nil, head, err
		}

		// store internal blocks locally, record envelope will be added by the caller after successful processing
		if !r.Cid().Equals(staged) {
			if err = n.AddMany(ctx, []format.Node{event, header, body}); err != nil {
				return nil, head, err
			}
		}
		tRecords = append(tRecords, NewRecord(r, tid, lid))
	}

	return tRecords, head, nil
}

func (n *net) isKnown(ctx context.Context, rec cid.Cid) (bool, error) {
	return n.bstore.Has(ctx, rec)
}

func (n *net) currentHead(tid thread.ID, lid peer.ID) (thread.Head, error) {
	var head thread.Head
	heads, err := n.store.Heads(tid, lid)
	if err != nil {
		return head, err
	}

	if len(heads) > 0 {
		head = heads[0]
	} else {
		head = thread.HeadUndef
	}

	return head, nil
}

// newRecord creates a new record with the given body as a new event body.
func (n *net) newRecord(
	ctx context.Context,
	id thread.ID,
	lg thread.LogInfo,
	body format.Node,
	pk thread.PubKey,
) (core.Record, error) {
	if lg.PrivKey == nil {
		return nil, fmt.Errorf("a private-key is required to create records")
	}
	sk, err := n.store.ServiceKey(id)
	if err != nil {
		return nil, err
	}
	if sk == nil {
		return nil, fmt.Errorf("a service-key is required to create records")
	}
	rk, err := n.store.ReadKey(id)
	if err != nil {
		return nil, err
	}
	if rk == nil {
		return nil, fmt.Errorf("a read-key is required to create records")
	}
	event, err := cbor.CreateEvent(ctx, n, body, rk)
	if err != nil {
		return nil, err
	}
	return cbor.CreateRecord(ctx, n, cbor.CreateRecordConfig{
		Block:      event,
		Prev:       lg.Head.ID,
		Key:        lg.PrivKey,
		PubKey:     pk,
		ServiceKey: sk,
	})
}

// getPrivKey returns the host's private key.
func (n *net) getPrivKey() crypto.PrivKey {
	return n.host.Peerstore().PrivKey(n.host.ID())
}

// deleteRecord remove a record from the dag service.
func (n *net) deleteRecord(ctx context.Context, rid cid.Cid, sk *sym.Key) (prev cid.Cid, err error) {
	rec, err := cbor.GetRecord(ctx, n, rid, sk)
	if err != nil {
		return
	}
	if err = cbor.RemoveRecord(ctx, n, rec); err != nil {
		return
	}
	event, err := cbor.EventFromRecord(ctx, n, rec)
	if err != nil {
		return
	}
	if err = cbor.RemoveEvent(ctx, n, event); err != nil {
		return
	}
	return rec.PrevID(), nil
}

// startPulling periodically pulls on all threads.
func (n *net) StartPulling() {
	if n.conf.NoNetPulling {
		return
	}
	select {
	case <-time.After(n.conf.NetPullingStartAfter):
	case <-n.ctx.Done():
		return
	}

	// set pull cycle interval into initial value,
	// it will be redefined on the next iteration
	var interval = n.conf.NetPullingInitialInterval

	// group threads by peers and exchange edges efficiently
	var compressor = queue.NewThreadPacker(n.ctx, MaxThreadsExchanged, ExchangeCompressionTimeout)
	go n.startExchange(compressor)

PullCycle:
	for {
		ts, err := n.store.Threads()
		if err != nil {
			log.Errorf("error listing threads: %s", err)
			return
		}
		log.Infof("pulling %d threads", len(ts))

		if len(ts) == 0 {
			// if there are no threads served, just wait and retry
			select {
			case <-time.After(interval):
				interval = n.conf.NetPullingInterval
				continue PullCycle
			case <-n.ctx.Done():
				return
			}
		}

		var (
			period = interval
			ticker = time.NewTicker(period)
			idx    = 0
		)

		for {
			select {
			case <-ticker.C:
				var tid = ts[idx]
				if n.threadExternal == nil { //If thread external is empty, get peers locally based on thread id.
					if _, peers, err := n.threadOffsets(tid); err != nil {
						log.Errorf("error getting thread info %s: %s", tid, err)
					} else {
						for _, pid := range peers {
							compressor.Add(pid, tid)
						}
					}
				} else { //If thread external is not empty, get peers from thread external based on thread id
					if peers, err := n.threadExternal.GetPeers(n.ctx, tid); err != nil {
						log.Debugf("error getting thread peers from threadExternal %s: %s", tid, err)
					} else {
						for _, pid := range peers {
							compressor.Add(pid, tid)
						}
					}
				}
				idx++
				if idx >= len(ts) {
					ticker.Stop()
					interval = n.conf.NetPullingInterval
					continue PullCycle
				}

			case <-n.ctx.Done():
				ticker.Stop()
				return
			}
		}
	}
}

func (n *net) startExchange(compressor queue.ThreadPacker) {
	for pack := range compressor.Run() {
		go func(p queue.ThreadPack) {
			if err := n.server.exchangeEdges(n.ctx, p.Peer, p.Threads); err != nil {
				log.Debugf("exchangeEdges with %s failed: %v", p.Peer, err)
			}
		}(pack)
	}
}

// createLog creates a new log with the given peer as host.
func (n *net) createLog(id thread.ID, key crypto.Key, identity thread.PubKey) (info thread.LogInfo, err error) {
	var ok bool
	if key == nil {
		info.PrivKey, info.PubKey, err = crypto.GenerateEd25519Key(rand.Reader)
		if err != nil {
			return
		}
	} else if info.PrivKey, ok = key.(crypto.PrivKey); ok {
		info.PubKey = info.PrivKey.GetPublic()
	} else if info.PubKey, ok = key.(crypto.PubKey); !ok {
		return info, fmt.Errorf("invalid log-key")
	}
	info.ID, err = peer.IDFromPublicKey(info.PubKey)
	if err != nil {
		return
	}
	addr, err := ma.NewMultiaddr("/" + ma.ProtocolWithCode(ma.P_P2P).Name + "/" + n.host.ID().String())
	if err != nil {
		return
	}
	info.Addrs = []ma.Multiaddr{addr}
	// If we're creating the log, we're 'managing' it
	info.Managed = true

	// Add to thread
	if err = n.store.AddLog(id, info); err != nil {
		return info, err
	}
	lidb, err := info.ID.MarshalBinary()
	if err != nil {
		return info, err
	}
	if err = n.store.PutBytes(id, identity.String(), lidb); err != nil {
		return info, err
	}
	return info, nil
}

// getOrCreateLog returns a log for identity under the given thread.
// If no log exists, a new one is created.
func (n *net) getOrCreateLog(id thread.ID, identity thread.PubKey) (info thread.LogInfo, err error) {
	if identity == nil {
		identity = thread.NewLibp2pPubKey(n.getPrivKey().GetPublic())
	}
	lidb, err := n.store.GetBytes(id, identity.String())
	if err != nil {
		return info, err
	}
	// Check if we have an old-style "own" (unindexed) log
	if lidb == nil && identity.Equals(thread.NewLibp2pPubKey(n.getPrivKey().GetPublic())) {
		thrd, err := n.store.GetThread(id)
		if err != nil {
			return info, err
		}
		ownLog := thrd.GetFirstPrivKeyLog()
		if ownLog != nil {
			return *ownLog, nil
		}
	} else if lidb != nil {
		lid, err := peer.IDFromBytes(*lidb)
		if err != nil {
			return info, err
		}
		return n.store.GetLog(id, lid)
	}
	return n.createLog(id, nil, identity)
}

// createExternalLogsIfNotExist creates an external logs if doesn't exists. The created
// logs will have cid.Undef as the current head. Is thread-safe.
func (n *net) createExternalLogsIfNotExist(
	tid thread.ID,
	lis []thread.LogInfo,
) error {
	ctx, end, err := n.begin(n.ctx)
	if err != nil {
		return err
	}
	defer end()
	ts := n.semaphores.Get(semaThreadUpdate(tid))
	if err := ts.AcquireContext(ctx); err != nil {
		return err
	}
	defer ts.Release()

	for _, li := range lis {
		if currHeads, err := n.Store().Heads(tid, li.ID); err != nil {
			return err
		} else if len(currHeads) == 0 {
			li.Head = thread.HeadUndef
			if err = n.Store().AddLog(tid, li); err != nil {
				if !errors.Is(err, lstore.ErrLogExists) {
					return err
				}
				if err = lstore.CompareAndSwapHead(n.store, tid, li.ID, thread.HeadUndef, li.Head); err != nil && !errors.Is(err, lstore.ErrHeadConflict) {
					return err
				}
			}
		} else {
			// update log addresses
			if err = n.Store().AddAddrs(tid, li.ID, li.Addrs, pstore.PermanentAddrTTL); err != nil {
				return err
			}
		}
	}
	return nil
}

func (n *net) createExternalLogsIfNotExistForPreload(
	tid thread.ID,
	lis []thread.LogInfo,
) error {
	ctx, end, err := n.begin(n.ctx)
	if err != nil {
		return err
	}
	defer end()
	ts := n.semaphores.Get(semaThreadUpdate(tid))
	if err := ts.AcquireContext(ctx); err != nil {
		return err
	}
	defer ts.Release()

	for _, li := range lis {
		if currHeads, err := n.Store().Heads(tid, li.ID); err != nil {
			return err
		} else if len(currHeads) == 0 {
			if err = n.Store().AddLog(tid, li); err != nil {
				if !errors.Is(err, lstore.ErrLogExists) {
					return err
				}
				if err = lstore.CompareAndSwapHead(n.store, tid, li.ID, thread.HeadUndef, li.Head); err != nil && !errors.Is(err, lstore.ErrHeadConflict) {
					return err
				}
			}
		} else {
			// update log addresses
			if err = n.Store().AddAddrs(tid, li.ID, li.Addrs, pstore.PermanentAddrTTL); err != nil {
				return err
			}
		}
	}
	return nil
}

// ensureUniqueLog returns a non-nil error if a log with key already exists,
// or if a log for identity already exists for the given thread.
func (n *net) ensureUniqueLog(id thread.ID, key crypto.Key, identity thread.PubKey) (err error) {
	thrd, err := n.store.GetThread(id)
	if errors.Is(err, lstore.ErrThreadNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var lid peer.ID
	if key != nil {
		switch key := key.(type) {
		case crypto.PubKey:
			lid, err = peer.IDFromPublicKey(key)
			if err != nil {
				return err
			}
		case crypto.PrivKey:
			lid, err = peer.IDFromPrivateKey(key)
			if err != nil {
				return err
			}
		default:
			return fmt.Errorf("invalid log key")
		}
	} else {
		lidb, err := n.store.GetBytes(id, identity.String())
		if err != nil {
			return err
		}
		if lidb == nil {
			// Check if we have an old-style "own" (unindexed) log
			if identity.Equals(thread.NewLibp2pPubKey(n.getPrivKey().GetPublic())) {
				if thrd.GetFirstPrivKeyLog().PrivKey != nil {
					return lstore.ErrThreadExists
				}
			}
			return nil
		}
		lid, err = peer.IDFromBytes(*lidb)
		if err != nil {
			return err
		}
	}
	_, err = n.store.GetLog(id, lid)
	if err == nil {
		return lstore.ErrLogExists
	}
	if !errors.Is(err, lstore.ErrLogNotFound) {
		return err
	}
	return nil
}

// updateRecordsFromPeer fetches new logs & records from the peer and adds them in the local peer store.
func (n *net) updateRecordsFromPeer(ctx context.Context, pid peer.ID, tid thread.ID) error {
	ctx, end, err := n.begin(ctx)
	if err != nil {
		return err
	}
	defer end()
	gate := n.semaphores.Get(semaPull(tid))
	if err := gate.AcquireContext(ctx); err != nil {
		return err
	}
	defer gate.Release()
	// Keep the wire cursor independent of concurrent local pushes. Re-reading
	// every log and address per page could also jump over a pinned CID.
	offsets, _, err := n.threadOffsets(tid)
	if err != nil {
		return fmt.Errorf("getting offsets for thread %s failed: %w", tid, err)
	}
	var expected pullTargets
	for {
		if app, ok := n.getConnector(tid); ok {
			if err := app.CheckSyncReady(); err != nil {
				return err
			}
		}
		req, sk, err := n.server.buildGetRecordsRequest(tid, offsets, n.conf.NetPullingLimit, expected)
		if err != nil {
			return err
		}
		recs, err := n.server.getRecordsFromPeer(ctx, tid, pid, req, sk, expected)
		if err != nil {
			return err
		}
		more, err := expected.advance(recs, int(n.conf.NetPullingLimit))
		if err != nil {
			return err
		}

		for lid, rs := range recs {
			if len(rs.records) == 0 {
				continue
			}
			cursor := offsets[lid]
			for _, r := range rs.records {
				if !r.PrevID().Equals(cursor.ID) {
					return fmt.Errorf("record page does not extend requested CID: %w", ErrRecordOffset)
				}
				if cursor.Counter == math.MaxInt64 {
					return errors.New("log counter overflow")
				}
				cursor = thread.Head{ID: r.Cid(), Counter: cursor.Counter + 1}
			}
			if err := n.putRecords(ctx, tid, lid, rs.records, rs.counter); err != nil {
				return err
			}
			after, err := n.currentHead(tid, lid)
			if err != nil {
				return err
			}
			if after.ID.Equals(offsets[lid].ID) {
				return errors.New("peer page did not advance local head")
			}
			offsets[lid] = cursor
		}
		if !more {
			return nil
		}
	}
}

// updateLogsFromPeer gets new logs information from the peer and adds it in the local peer store.
func (n *net) updateLogsFromPeer(ctx context.Context, pid peer.ID, tid thread.ID) error {
	ctx, end, err := n.begin(ctx)
	if err != nil {
		return err
	}
	defer end()
	lgs, err := n.server.getLogs(ctx, tid, pid)
	if err != nil {
		return err
	}
	return n.createExternalLogsIfNotExist(tid, lgs)
}

// GetPbLogs returns all logs for a thread.
func (n *net) GetPbLogs(ctx context.Context, tid thread.ID) ([]*pb.Log, thread.Info, error) {
	info, err := n.store.GetThread(tid)
	if err != nil {
		return nil, info, err
	}
	logs := make([]*pb.Log, len(info.Logs))
	for i, info := range info.Logs {
		logs[i] = logToProto(info)
	}
	return logs, info, nil
}

func (n *net) PreLoadLogs(tid thread.ID, logs []pb.Log) error {
	lgs := make([]thread.LogInfo, len(logs))
	for i, l := range logs {
		lgs[i] = logFromProto(&l)
	}
	return n.createExternalLogsIfNotExistForPreload(tid, lgs)
}

// returns offsets and involved peers for all known thread's logs.
func (n *net) threadOffsets(tid thread.ID) (map[peer.ID]thread.Head, []peer.ID, error) {
	info, err := n.store.GetThread(tid)
	if err != nil {
		return nil, nil, err
	}
	var (
		offsets = make(map[peer.ID]thread.Head, len(info.Logs))
		addrs   []ma.Multiaddr
	)
	for _, lg := range info.Logs {
		offsets[lg.ID] = lg.Head
		addrs = append(addrs, lg.Addrs...)
	}
	peers, err := n.uniquePeers(addrs)
	if err != nil {
		return nil, nil, err
	}
	return offsets, peers, nil
}

// Set the key node to be recorded in the thread's log. If the incoming counter is a multiple of 10000, the key node will be recorded, otherwise it will not be recorded.
func (n *net) SetThreadLogPoint(tid thread.ID, lid peer.ID, counter int64, rcid cid.Cid) (err error) {
	if counter <= 0 || counter%recordPointInterval != 0 {
		return
	}
	//构造关键节点的记录的key
	key := fmt.Sprintf("%s/%d", lid.String(), counter)
	err = n.store.PutBytes(tid, key, rcid.Bytes())
	return
}

// Get the key nodes recorded in the thread's log, and return the key nodes that are the nearest multiple of 10,000 on counter.
func (n *net) GetThreadLogPoint(tid thread.ID, lid peer.ID, counter int64) (rcid cid.Cid, pointCounter int64, err error) {
	//向上找最近的10000倍数
	if counter < 0 || counter >= math.MaxInt64/recordPointInterval*recordPointInterval {
		return cid.Undef, 0, errors.New("invalid checkpoint counter")
	}
	pointCounter = (counter/recordPointInterval + 1) * recordPointInterval
	//构造关键节点的记录的key
	key := fmt.Sprintf("%s/%d", lid.String(), pointCounter)
	data, err := n.store.GetBytes(tid, key)
	if err != nil || data == nil {
		return
	}
	rcid, err = cid.Cast(*data)
	return
}

// Exchange thread records with  peers that have the thread.
func (n *net) Exchange(ctx context.Context, tid thread.ID) error {
	ctx, end, err := n.begin(ctx)
	if err != nil {
		return err
	}
	defer end()
	// Get thread info.
	info, err := n.store.GetThread(tid)
	if err != nil {
		return err
	}
	// Get peers with the thread.
	addrs := make([]ma.Multiaddr, 0, len(info.Logs))
	for _, lg := range info.Logs {
		addrs = append(addrs, lg.Addrs...)
	}
	peers, err := n.uniquePeers(addrs)
	if err != nil {
		return err
	}
	// Get addresses from external object
	if n.threadExternal != nil {
		resPeers, err := n.threadExternal.GetPeers(ctx, tid)
		if n.uploads != nil && err != nil {
			return err
		}
		if err == nil && len(resPeers) > 0 {
			peers = resPeers
		}
	}
	// Exchange with each peer.
	for _, pid := range peers {
		go func(pId peer.ID) {
			if err := n.server.exchangeEdges(n.ctx, pId, []thread.ID{tid}); err != nil && n.ctx.Err() == nil {
				log.Debugf("exchanging thread %s with %s: %v", tid, pId, err)
			}
		}(pid)
	}
	return nil
}

// Pin the first merged response. Later writes and new logs belong to the
// next pull. A nil set denotes a legacy full page with no advertised head.
type pullTargets map[peer.ID]map[cid.Cid]struct{}

func (targets *pullTargets) advance(page map[peer.ID]peerRecords, limit int) (bool, error) {
	first := *targets == nil
	if first {
		*targets = make(pullTargets)
	}
	for lid, pending := range *targets {
		rs := page[lid]
		if len(rs.records) > 0 {
			continue
		}
		if len(pending) > 0 {
			return false, errors.New("missing continuation of advertised log")
		}
		delete(*targets, lid)
	}
	for lid, rs := range page {
		pending, active := (*targets)[lid]
		if !first && !active {
			delete(page, lid)
			continue
		}
		if pending == nil {
			if len(rs.tips) == 0 {
				if !rs.advertised && len(rs.records) >= limit {
					(*targets)[lid] = nil
				} else {
					delete(*targets, lid)
				}
				continue
			}
			pending = make(map[cid.Cid]struct{}, len(rs.tips))
			for _, tip := range rs.tips {
				pending[tip] = struct{}{}
			}
			(*targets)[lid] = pending
			continue
		}
		for i, r := range rs.records {
			delete(pending, r.Cid())
			if len(pending) == 0 {
				// A busy writer may have extended this page past the pinned tip.
				if extra := len(rs.records) - i - 1; extra > 0 {
					rs.records = rs.records[:i+1]
					if rs.counter >= int64(extra) {
						rs.counter -= int64(extra)
					} else {
						rs.counter = thread.CounterUndef
					}
					page[lid] = rs
				}
				break
			}
		}
		if len(pending) == 0 {
			delete(*targets, lid)
		} else if len(rs.tips) == 0 && (rs.advertised || len(rs.records) < limit) {
			return false, errors.New("record page stopped before advertised head")
		}
	}
	return len(*targets) > 0, nil
}
