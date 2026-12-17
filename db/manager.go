package db

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/dcnetio/gothreads-lib/core/app"
	lstore "github.com/dcnetio/gothreads-lib/core/logstore"
	"github.com/dcnetio/gothreads-lib/core/net"
	"github.com/dcnetio/gothreads-lib/core/thread"
	sym "github.com/dcnetio/gothreads-lib/crypto/symmetric"
	kt "github.com/dcnetio/gothreads-lib/db/keytransform"
	"github.com/dcnetio/gothreads-lib/jsonpatcher"
	pb "github.com/dcnetio/gothreads-lib/net/pb"
	"github.com/dcnetio/gothreads-lib/util"
	proto "github.com/gogo/protobuf/proto"
	ds "github.com/ipfs/go-datastore"
	"github.com/ipfs/go-datastore/keytransform"
	"github.com/ipfs/go-datastore/query"
	logging "github.com/ipfs/go-log/v2"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
	"github.com/multiformats/go-multibase"
	"golang.org/x/sync/errgroup"
)

var (
	// ErrDBClosed indicates a write raced with closing the database.
	ErrDBClosed        = errors.New("database is closed")
	snapshotPendingKey = ds.NewKey("/snapshot/pending")
	// ErrDBNotFound indicates that the specified db doesn't exist in the manager.
	ErrDBNotFound = errors.New("db not found")
	// ErrDBExists indicates that the specified db alrady exists in the manager.
	ErrDBExists = errors.New("db already exists")
	// ErrSnapshotPending requires retrying the interrupted snapshot import.
	ErrSnapshotPending = errors.New("snapshot import is pending, retry PreloadDBFromReader")

	// MaxLoadConcurrency is the max number of dbs that will be concurrently loaded when the manager starts.
	MaxLoadConcurrency = 100

	dsManagerBaseKey = ds.NewKey("/manager")
)

type Manager struct {
	io.Closer

	opts *NewOptions

	store   kt.TxnDatastoreExtended
	network app.Net

	initLock     sync.Mutex
	initializing map[thread.ID]chan struct{}
	lk           sync.RWMutex
	closed       bool
	dbs          map[thread.ID]*DB
}

// NewManager hydrates and starts dbs from prefixes.
func NewManager(store kt.TxnDatastoreExtended, network app.Net, opts ...NewOption) (*Manager, error) {
	args := &NewOptions{}
	for _, opt := range opts {
		opt(args)
	}
	if err := util.SetLogLevels(map[string]logging.LogLevel{
		"db": util.LevelFromDebugFlag(args.Debug),
	}); err != nil {
		return nil, err
	}

	m := &Manager{
		store:   store,
		network: network,
		opts:    args,
		dbs:     make(map[thread.ID]*DB),
	}

	results, err := store.Query(context.Background(), query.Query{
		Prefix:   dsManagerBaseKey.String(),
		KeysOnly: true,
	})
	if err != nil {
		return nil, err
	}
	defer results.Close()

	log.Info("manager: loading dbs")
	eg, gctx := errgroup.WithContext(context.Background())
	loaded := make(map[thread.ID]struct{})
	lim := make(chan struct{}, MaxLoadConcurrency)
	var lk sync.Mutex
	var i int
	var queryErr error
	for res := range results.Next() {
		if res.Error != nil {
			queryErr = res.Error
			break
		}

		lim <- struct{}{}
		res := res
		eg.Go(func() error {
			defer func() { <-lim }()
			if gctx.Err() != nil {
				return nil
			}

			parts := strings.Split(ds.RawKey(res.Key).String(), "/")
			if len(parts) < 3 {
				return nil
			}
			id, err := thread.Decode(parts[2])
			if err != nil {
				return nil
			}
			lk.Lock()
			if _, ok := loaded[id]; ok {
				lk.Unlock()
				return nil
			}
			loaded[id] = struct{}{}
			lk.Unlock()

			s, opts, err := wrapDB(store, id, m.opts, "")
			if err != nil {
				return fmt.Errorf("wrapping db: %v", err)
			}
			d, err := newDB(s, m.network, id, opts)
			if err != nil {
				return fmt.Errorf("unable to reload db %s: %s", id, err)
			}

			lk.Lock()
			m.dbs[id] = d
			i++
			if i%MaxLoadConcurrency == 0 {
				log.Infof("manager: loaded %d dbs", i)
			}
			lk.Unlock()
			return nil
		})
	}
	if err := errors.Join(queryErr, eg.Wait()); err != nil {
		return nil, err
	}

	log.Infof("manager: finished loading %d dbs", len(m.dbs))
	return m, nil
}

// GetToken provides access to thread network tokens.
func (m *Manager) GetToken(ctx context.Context, identity thread.Identity) (thread.Token, error) {
	log.Debug("manager: getting token")
	return m.network.GetToken(ctx, identity)
}

// Serialize imports only for the same database. Never wait for a peer or
// snapshot reader while holding the manager-wide mutex.
func (m *Manager) lockInit(ctx context.Context, id thread.ID) (func(), error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		m.lk.RLock()
		closed := m.closed
		m.lk.RUnlock()
		if closed {
			return nil, ErrDBClosed
		}
		m.initLock.Lock()
		if m.initializing == nil {
			m.initializing = make(map[thread.ID]chan struct{})
		}
		done := m.initializing[id]
		if done == nil {
			done = make(chan struct{})
			m.initializing[id] = done
			m.initLock.Unlock()
			return func() { m.initLock.Lock(); delete(m.initializing, id); close(done); m.initLock.Unlock() }, nil
		}
		m.initLock.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-done:
		}
	}
}

// SnapshotRequired is a download hint. Import and reuse still check the
// database, thread key and pending marker under the per-thread lock.
func (m *Manager) SnapshotRequired(ctx context.Context, id thread.ID) (bool, error) {
	m.lk.RLock()
	database := m.dbs[id]
	m.lk.RUnlock()
	if database == nil {
		return true, nil
	}
	return database.snapshotPending.Load(), ctx.Err()
}

// NewDB creates a new db and prefixes its datastore with base key.
func (m *Manager) NewDB(ctx context.Context, id thread.ID, opts ...NewManagedOption) (*DB, error) {
	unlock, err := m.lockInit(ctx, id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	log.Debugf("manager: creating new db with id %s", id)
	m.lk.RLock()
	_, ok := m.dbs[id]
	m.lk.RUnlock()
	if ok {
		return nil, ErrDBExists
	}

	args := &NewManagedOptions{}
	for _, opt := range opts {
		opt(args)
	}
	if args.Name != "" && !nameRx.MatchString(args.Name) { // Pre-check name
		return nil, ErrInvalidName
	}

	if args.Key.Defined() && !args.Key.CanRead() {
		return nil, ErrThreadReadKeyRequired
	}
	log.Debugf("manager: creating thread with net %s", id)
	if _, err := m.network.CreateThread(
		ctx,
		id,
		net.WithThreadKey(args.Key),
		net.WithLogKey(args.LogKey),
		net.WithNewThreadToken(args.Token),
	); err != nil {
		return nil, err
	}
	log.Debugf("manager: created thread with net %s", id)

	store, dbOpts, err := wrapDB(m.store, id, m.opts, args.Name, args.Collections...)
	if err != nil {
		return nil, err
	}
	db, err := newDB(store, m.network, id, dbOpts)
	if err != nil {
		return nil, err
	}
	if err := m.register(id, db); err != nil {
		return nil, err
	}

	log.Debugf("manager: created new db with id %s", id)
	return db, nil
}

// NewDBFromAddr creates a new db from address and prefixes its datastore with base key.
// Unlike NewDB, this method takes a list of collections added to the original db that
// should also be added to this host.
func (m *Manager) NewDBFromAddr(
	ctx context.Context,
	addr ma.Multiaddr,
	key thread.Key,
	opts ...NewManagedOption,
) (*DB, error) {
	id, err := thread.FromAddr(addr)
	if err != nil {
		return nil, err
	}
	unlock, err := m.lockInit(ctx, id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return m.newDBFromAddr(ctx, addr, key, opts...)
}

func (m *Manager) newDBFromAddr(ctx context.Context, addr ma.Multiaddr, key thread.Key, opts ...NewManagedOption) (*DB, error) {
	log.Debugf("manager: creating new db from address %s", addr)
	id, err := thread.FromAddr(addr)
	if err != nil {
		return nil, err
	}

	m.lk.RLock()
	existing, ok := m.dbs[id]
	m.lk.RUnlock()

	args := &NewManagedOptions{}
	for _, opt := range opts {
		opt(args)
	}
	if args.Name != "" && !nameRx.MatchString(args.Name) { // Pre-check name
		return nil, ErrInvalidName
	}

	if key.Defined() && !key.CanRead() {
		return nil, ErrThreadReadKeyRequired
	}
	if ok {
		pending, err := existing.datastore.Has(ctx, snapshotPendingKey)
		if err != nil {
			return nil, err
		}
		if pending {
			return nil, ErrSnapshotPending
		}
		info, err := m.network.GetThread(ctx, id, net.WithThreadToken(args.Token))
		if err != nil {
			return nil, err
		}
		if key.Defined() && !bytes.Equal(info.Key.Bytes(), key.Bytes()) {
			return nil, errors.New("thread key does not match existing database")
		}
		if args.Block {
			return existing, m.network.PullThread(ctx, id, net.WithThreadToken(args.Token))
		}
		go func() {
			pullCtx, cancel := context.WithTimeout(context.Background(), pullThreadBackgroundTimeout)
			defer cancel()
			if err := m.network.PullThread(pullCtx, id, net.WithThreadToken(args.Token)); err != nil {
				log.Errorf("pulling thread %s: %v", id, err)
			}
		}()
		return existing, nil
	}
	log.Debugf("manager: adding thread to net %s", id)
	if _, err := m.network.AddThread(
		ctx,
		addr,
		net.WithThreadKey(key),
		net.WithLogKey(args.LogKey),
		net.WithNewThreadToken(args.Token),
	); err != nil {
		if !errors.Is(err, lstore.ErrLogExists) && !errors.Is(err, lstore.ErrThreadExists) {
			return nil, err
		}
		info, getErr := m.network.GetThread(ctx, id, net.WithThreadToken(args.Token))
		if getErr != nil {
			return nil, getErr
		}
		if !bytes.Equal(info.Key.Bytes(), key.Bytes()) {
			return nil, errors.New("thread key does not match existing database")
		}
	}
	log.Debugf("manager: added thread to net %s", id)

	store, dbOpts, err := wrapDB(m.store, id, m.opts, args.Name, args.Collections...)
	if err != nil {
		return nil, err
	}
	db, err := newDB(store, m.network, id, dbOpts)
	if err != nil {
		return nil, err
	}
	if err := m.register(id, db); err != nil {
		return nil, err
	}

	if args.Block {
		log.Debugf("manager: pulling thread %s", id)
		if err = m.network.PullThread(ctx, id, net.WithThreadToken(args.Token)); err != nil {
			return nil, err
		}
		log.Debugf("manager: pulled thread %s", id)
	} else {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), pullThreadBackgroundTimeout)
			defer cancel()
			log.Debugf("manager: pulling thread %s", id)
			if err := m.network.PullThread(ctx, id, net.WithThreadToken(args.Token)); err != nil {
				log.Errorf("error pulling thread %s", id)
			}
			log.Debugf("manager: pulled thread %s", id)
		}()
	}

	log.Debugf("manager: created new db from address %s", addr)
	return db, nil
}

// ListDBs returns a list of all dbs.
func (m *Manager) ListDBs(ctx context.Context, opts ...ManagedOption) (map[thread.ID]*DB, error) {
	log.Debug("manager: listing dbs")
	args := &ManagedOptions{}
	for _, opt := range opts {
		opt(args)
	}

	m.lk.RLock()
	defer m.lk.RUnlock()
	dbs := make(map[thread.ID]*DB)
	for id, db := range m.dbs {
		if db.snapshotPending.Load() {
			continue
		}
		log.Debugf("manager: getting thread %s from net", id)
		if _, err := m.network.GetThread(ctx, id, net.WithThreadToken(args.Token)); err != nil {
			return nil, err
		}
		log.Debugf("manager: got thread %s from net", id)
		dbs[id] = db
	}

	log.Debug("manager: listed dbs")
	return dbs, nil
}

// GetDB returns a db by id.
func (m *Manager) GetDB(ctx context.Context, id thread.ID, opts ...ManagedOption) (*DB, error) {
	log.Debugf("manager: getting db %s", id)
	args := &ManagedOptions{}
	for _, opt := range opts {
		opt(args)
	}

	log.Debugf("manager: getting thread %s from net", id)
	if _, err := m.network.GetThread(ctx, id, net.WithThreadToken(args.Token)); err != nil {
		return nil, err
	}
	log.Debugf("manager: got thread %s from net", id)

	log.Debugf("manager: getting db %s from map", id)
	m.lk.RLock()
	db, ok := m.dbs[id]
	m.lk.RUnlock()
	if !ok {
		return nil, ErrDBNotFound
	}
	if err := db.CheckSyncReady(); err != nil {
		return nil, err
	}
	return db, nil
}

// DeleteDB deletes a db by id.
func (m *Manager) DeleteDB(ctx context.Context, id thread.ID, deleteThreadFlag bool, opts ...ManagedOption) error {
	unlock, err := m.lockInit(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	log.Debugf("manager: deleting db %s", id)
	args := &ManagedOptions{}
	for _, opt := range opts {
		opt(args)
	}

	log.Debugf("manager: getting thread %s from net", id)
	if _, err := m.network.GetThread(ctx, id, net.WithThreadToken(args.Token)); err != nil {
		return err
	}
	log.Debugf("manager: got thread %s from net", id)

	m.lk.RLock()
	db, ok := m.dbs[id]
	m.lk.RUnlock()
	if !ok {
		return ErrDBNotFound
	}

	if err := db.Close(); err != nil {
		return err
	}

	if deleteThreadFlag {
		log.Debugf("manager: deleting thread %s from net", id)
		if err := m.network.DeleteThread(
			ctx,
			id,
			net.WithThreadToken(args.Token),
			net.WithAPIToken(db.connector.Token()),
		); err != nil {
			return err
		}
		log.Debugf("manager: deleted thread %s from net", id)
	}
	// Cleanup keys used by the db
	if err := id.Validate(); err != nil {
		return err
	}
	if err := m.deleteThreadNamespace(id); err != nil {
		return err
	}

	m.lk.Lock()
	delete(m.dbs, id)
	m.lk.Unlock()

	log.Debugf("manager: deleted db %s", id)
	return nil
}

func (m *Manager) deleteThreadNamespace(id thread.ID) error {
	pre := dsManagerBaseKey.ChildString(id.String())
	q := query.Query{Prefix: pre.String(), KeysOnly: true}
	results, err := m.store.Query(context.Background(), q)
	if err != nil {
		return err
	}
	defer results.Close()
	for result := range results.Next() {
		if err := m.store.Delete(context.Background(), ds.NewKey(result.Key)); err != nil {
			return err
		}
	}
	return nil
}

// Net returns the manager's thread network.
func (m *Manager) Net() net.Net {
	return m.network
}

func (m *Manager) register(id thread.ID, d *DB) error {
	m.lk.Lock()
	if m.closed {
		m.lk.Unlock()
		_ = d.Close()
		return ErrDBClosed
	}
	m.dbs[id] = d
	m.lk.Unlock()
	return nil
}

// Close never holds the registry lock while waiting for a DB transaction.
// A transaction callback may need the registry to finish.
func (m *Manager) Close() error {
	m.lk.Lock()
	m.closed = true
	dbs := make([]*DB, 0, len(m.dbs))
	for _, d := range m.dbs {
		dbs = append(dbs, d)
	}
	m.lk.Unlock()
	var err error
	for _, d := range dbs {
		if e := d.Close(); e != nil {
			err = errors.Join(err, e)
		}
	}
	return err
}

// GetDBRecordsCount returns the number of records in the db.
func (m *Manager) GetDBRecordsCount(ctx context.Context, tid thread.ID) (uint64, error) {
	info, err := m.network.GetThread(ctx, tid)
	if err != nil {
		return 0, err
	}
	count := uint64(0)
	for _, log := range info.Logs {
		count += uint64(log.Head.Counter)
	}
	return count, nil
}

// ExportDBToFile exports  db state to a file. first line of the file contains the thread state. Each subsequent line contains a record in the db.
func (m *Manager) ExportDBToFile(ctx context.Context, id thread.ID, path string, readKey *sym.Key) (threadInfo thread.Info, err error) {
	log.Debugf("manager: exporting db %s to file %s", id.String(), path)
	m.lk.RLock()
	db, ok := m.dbs[id]
	m.lk.RUnlock()
	if !ok {
		return thread.Info{}, ErrDBNotFound
	}
	db.txnlock.RLock()
	defer db.txnlock.RUnlock()
	if db.localPending.Load() {
		return thread.Info{}, ErrLocalCommitPending
	}
	if pending, err := db.datastore.Has(ctx, snapshotPendingKey); err != nil {
		return thread.Info{}, err
	} else if pending {
		return thread.Info{}, ErrSnapshotPending
	}
	var logState strings.Builder
	logs, threadInfo, err := m.network.GetPbLogs(ctx, id)
	if err != nil {
		return thread.Info{}, err
	}
	for i, log := range logs {
		mbaseLog, err := multibase.Encode(multibase.Base64, []byte(log.String()))
		if err != nil {
			return thread.Info{}, err
		}
		if i > 0 {
			logState.WriteByte(';')
		}
		logState.WriteString(mbaseLog)
	}
	logfile, err := os.Create(path)
	if err != nil {
		return thread.Info{}, err
	}
	defer func() {
		if closeErr := logfile.Close(); err == nil {
			err = closeErr
		}
	}()
	if _, err := logfile.WriteString(logState.String()); err != nil {
		return thread.Info{}, err
	}
	// export db state to file
	q := &Query{}
	txn, err := db.datastore.NewTransactionExtended(ctx, true)
	if err != nil {
		return thread.Info{}, fmt.Errorf("error building internal query: %v", err)
	}
	defer txn.Discard(context.Background())
	i, err := newIterator(txn, baseKey, q)
	if err != nil {
		return thread.Info{}, err
	}
	defer i.Close()
	for res := range i.iter.Next() {
		if res.Error != nil {
			return thread.Info{}, res.Error
		}
		var enc []byte
		// encrypt record if readKey is provided
		if readKey != nil {
			encBytes, err := readKey.Encrypt(res.Entry.Value)
			if err != nil {
				return thread.Info{}, err
			}
			mValue, err := multibase.Encode(multibase.Base64, encBytes)
			if err != nil {
				return thread.Info{}, err
			}
			record := fmt.Sprintf("%s|%s", res.Entry.Key, mValue)
			enc = []byte(record)
		} else {
			// encode value with multibase
			mValue, err := multibase.Encode(multibase.Base64, res.Entry.Value)
			if err != nil {
				return thread.Info{}, err
			}
			record := fmt.Sprintf("%s|%s", res.Entry.Key, mValue)
			enc = []byte(record)
		}
		if err := ctx.Err(); err != nil {
			return thread.Info{}, err
		}
		if _, err := logfile.Write(append([]byte("\n"), enc...)); err != nil {
			return thread.Info{}, err
		}

	}
	return threadInfo, nil
}

func (m *Manager) PreloadDBFromReader(ctx context.Context, input io.Reader, addr ma.Multiaddr, key thread.Key, opts ...NewManagedOption) error {
	return m.PreloadDBFromSource(ctx, func() (io.ReadCloser, error) { return io.NopCloser(input), nil }, addr, key, opts...)
}

// PreloadDBFromSource opens the snapshot only after the per-thread lock
// and reuse checks. Concurrent calls do not start duplicate file transfers.
func (m *Manager) PreloadDBFromSource(ctx context.Context, open func() (io.ReadCloser, error), addr ma.Multiaddr, key thread.Key, opts ...NewManagedOption) error {

	id, err := thread.FromAddr(addr)
	if err != nil {
		return err
	}
	unlock, err := m.lockInit(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	if !key.CanRead() {
		return ErrThreadReadKeyRequired
	}
	args := &NewManagedOptions{}
	for _, opt := range opts {
		opt(args)
	}
	if args.Name != "" && !nameRx.MatchString(args.Name) {
		return ErrInvalidName
	}
	m.lk.RLock()
	database := m.dbs[id]
	m.lk.RUnlock()
	pendingKey := snapshotPendingKey
	if database != nil {
		info, err := m.network.GetThread(ctx, id, net.WithThreadToken(args.Token))
		if err != nil {
			return err
		}
		if !bytes.Equal(info.Key.Bytes(), key.Bytes()) {
			return errors.New("thread key does not match existing database")
		}
		pending, err := database.datastore.Has(ctx, pendingKey)
		if err != nil {
			return err
		}
		if !pending {
			_, err := m.newDBFromAddr(ctx, addr, key, opts...)
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	input, err := open()
	if err != nil {
		return err
	}
	defer input.Close()
	reader := bufio.NewReader(input)
	header, err := ReadLine(reader)
	if err != nil && err != io.EOF {
		return err
	}
	logs, err := parseSnapshotLogs(header)
	if err != nil {
		return err
	}
	if database == nil {
		_, err = m.network.AddThread(ctx, addr, net.WithThreadKey(key), net.WithLogKey(args.LogKey), net.WithNewThreadToken(args.Token))
		if err != nil {
			if !errors.Is(err, lstore.ErrLogExists) && !errors.Is(err, lstore.ErrThreadExists) {
				return err
			}
			info, getErr := m.network.GetThread(ctx, id, net.WithThreadToken(args.Token))
			if getErr != nil {
				return getErr
			}
			if !bytes.Equal(info.Key.Bytes(), key.Bytes()) {
				return errors.New("thread key does not match existing database")
			}
		}
		store, dbOpts, err := wrapDB(m.store, id, m.opts, args.Name, args.Collections...)
		if err != nil {
			return err
		}
		// Persist the gate before ConnectApp exposes the new DB to remote writers.
		if err := store.Put(ctx, pendingKey, []byte{1}); err != nil {
			return err
		}
		database, err = newDB(store, m.network, id, dbOpts)
		if err != nil {
			return err
		}

		if err := m.register(id, database); err != nil {
			return err
		}
	}
	// A crash after the document commit must not mix those documents with
	// a different snapshot on retry. Commit the header digest with the rows.
	digest := sha256.Sum256(header)
	marker, err := database.datastore.Get(ctx, pendingKey)
	if err != nil {
		return err
	}
	switch {
	case bytes.Equal(marker, []byte{1}):
		if err := database.importRows(ctx, reader, key.Read(), digest[:]); err != nil {
			return err
		}
	case bytes.Equal(marker, digest[:]): // Only head installation remains.
	default:
		return errors.New("snapshot rows already committed; retry with the original snapshot")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := m.network.PreLoadLogs(id, logs); err != nil {
		return err
	}
	if err := database.datastore.Delete(ctx, pendingKey); err != nil {
		return err
	}
	database.snapshotPending.Store(false)
	if args.Block {
		return m.network.PullThread(ctx, id, net.WithThreadToken(args.Token))
	}
	go func() {
		pullCtx, cancel := context.WithTimeout(context.Background(), pullThreadBackgroundTimeout)
		defer cancel()
		if err := m.network.PullThread(pullCtx, id, net.WithThreadToken(args.Token)); err != nil {
			log.Errorf("pulling thread %s: %v", id, err)
		}
	}()
	return nil
}

// parseSnapshotLogs accepts the SDK's plain header and node snapshots carrying
// a 32-byte prefix. Malformed nonempty entries must never be silently skipped.
func parseSnapshotLogs(header []byte) ([]pb.Log, error) {
	parse := func(data []byte) ([]pb.Log, error) {
		logs := make([]pb.Log, 0)
		seen := make(map[peer.ID]struct{})
		for _, entry := range strings.Split(string(data), ";") {
			if entry == "" {
				continue
			}
			_, decoded, err := multibase.Decode(entry)
			if err != nil {
				return nil, fmt.Errorf("invalid snapshot log header: %w", err)
			}
			var log pb.Log
			if err := proto.UnmarshalText(string(decoded), &log); err != nil {
				return nil, fmt.Errorf("invalid snapshot log: %w", err)
			}
			if log.ID == nil || log.ID.ID == "" || log.PubKey == nil || log.PubKey.PubKey == nil || log.Head == nil {
				return nil, errors.New("snapshot log is missing its identity")
			}
			lid, err := peer.IDFromPublicKey(log.PubKey.PubKey)
			if err != nil || lid != log.ID.ID {
				return nil, errors.New("snapshot log identity does not match public key")
			}
			if _, duplicate := seen[lid]; duplicate {
				return nil, errors.New("duplicate snapshot log identity")
			}
			seen[lid] = struct{}{}
			for _, addr := range log.Addrs {
				if addr.Multiaddr == nil {
					return nil, errors.New("invalid snapshot log address")
				}
			}
			if log.Counter < 0 {
				return nil, errors.New("invalid snapshot log counter")
			}
			logs = append(logs, log)
		}
		if len(logs) == 0 {
			return nil, errors.New("snapshot log header is empty")
		}
		return logs, nil
	}
	logs, err := parse(header)
	if err == nil {
		return logs, nil
	}
	if len(header) > 32 {
		return parse(header[32:])
	}
	return nil, err
}

func (m *Manager) importDBStateFromReader(id thread.ID, reader *bufio.Reader, readKey *sym.Key) error {
	m.lk.RLock()
	database, ok := m.dbs[id]
	m.lk.RUnlock()
	if !ok {
		return ErrDBNotFound
	}
	return database.importRows(context.Background(), reader, readKey, nil)
}

func (database *DB) importRows(ctx context.Context, reader *bufio.Reader, readKey *sym.Key, marker []byte) error {
	database.txnlock.Lock()
	defer database.txnlock.Unlock()
	if database.closed {
		return ErrDBClosed
	}
	if database.localPending.Load() {
		return ErrLocalCommitPending
	}
	txn, err := database.datastore.NewTransactionExtended(ctx, false)
	if err != nil {
		return err
	}
	defer txn.Discard(context.WithoutCancel(ctx))
	index := defaultIndexFunc(database)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		record, readErr := ReadLine(reader)
		if readErr != nil && readErr != io.EOF {
			return readErr
		}
		if len(record) > 0 {
			parts := strings.SplitN(string(record), "|", 2)
			if len(parts) != 2 {
				return errors.New("invalid snapshot row")
			}
			key := ds.NewKey(parts[0])
			if !baseKey.IsAncestorOf(key) || len(key.Namespaces()) != len(baseKey.Namespaces())+2 {
				return fmt.Errorf("invalid snapshot document key %s", key)
			}
			_, value, err := multibase.Decode(parts[1])
			if err != nil {
				return err
			}
			if readKey != nil {
				value, err = readKey.Decrypt(value)
				if err != nil {
					return err
				}
			}
			exists, err := txn.Has(ctx, key)
			if err != nil {
				return err
			}
			revision, err := txn.Has(ctx, jsonpatcher.RevisionKey(key))
			if err != nil {
				return err
			}
			if !exists && !revision {
				if err := txn.Put(ctx, key, value); err != nil {
					return err
				}
				names := key.Namespaces()
				if err := index(names[len(names)-2], key, nil, value, txn); err != nil {
					return err
				}
			}
		}
		if readErr == io.EOF {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if marker != nil {
		if err := txn.Put(ctx, snapshotPendingKey, marker); err != nil {
			return err
		}
	}
	return txn.Commit(ctx)
}

func ReadLine(r *bufio.Reader) ([]byte, error) {
	var (
		isPrefix = true
		err      error
		line, ln []byte
	)

	for isPrefix && err == nil {
		line, isPrefix, err = r.ReadLine()
		ln = append(ln, line...)
	}

	return ln, err
}

// wrapDB copies the manager's base config,
// wraps the datastore with an id prefix,
// and merges specified collection configs with those from base
func wrapDB(
	store kt.TxnDatastoreExtended,
	id thread.ID,
	base *NewOptions,
	name string,
	collections ...CollectionConfig,
) (kt.TxnDatastoreExtended, *NewOptions, error) {
	if err := id.Validate(); err != nil {
		return nil, nil, err
	}
	store = kt.WrapTxnDatastore(store, keytransform.PrefixTransform{
		Prefix: dsManagerBaseKey.ChildString(id.String()),
	})
	opts := &NewOptions{
		Name:        name,
		Collections: append(base.Collections, collections...),
		EventCodec:  base.EventCodec,
		Debug:       base.Debug,
	}
	return store, opts, nil
}
