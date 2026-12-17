package db

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	core "github.com/dcnetio/gothreads-lib/core/db"
	"github.com/dcnetio/gothreads-lib/core/net"
	"github.com/dcnetio/gothreads-lib/core/thread"
	"github.com/ipfs/go-cid"
	ds "github.com/ipfs/go-datastore"
	format "github.com/ipfs/go-ipld-format"
	"github.com/libp2p/go-libp2p/core/peer"
)

var localCommitKey = dsPrefix.ChildString("pending-local-record-v1")
var ErrLocalCommitPending = errors.New("local thread record awaiting head commit")

type journalCodec interface {
	ReduceWithMarker([]core.Event, ds.TxnDatastore, ds.Key, core.IndexFunc, ds.Key, []byte) ([]core.ReduceAction, error)
}
type journalNetwork interface {
	LocalJournalEnabled() bool
	CreateJournaledRecord(context.Context, thread.ID, format.Node, func(net.ThreadRecord) error, ...net.ThreadOption) (net.ThreadRecord, error)
	RecoverLocalRecord(context.Context, thread.ID, peer.ID, cid.Cid, net.Token) error
}

type localCommit struct {
	Log    string
	Record string
}

// The DB writer covers reduction, Head CAS and marker cleanup. An unfinished
// transaction cannot be overwritten by a second local change.
func (d *DB) commitLocal(ctx context.Context, journal journalNetwork, node format.Node, token thread.Token, events []core.Event) error {
	if d.localPending.Load() {
		return ErrLocalCommitPending
	}
	var attempted []byte
	apply := func(rec net.ThreadRecord) error {
		data, err := json.Marshal(localCommit{rec.LogID().String(), rec.Value().Cid().String()})
		if err != nil {
			return err
		}
		attempted = data
		return d.dispatcher.dispatch(events, data)
	}
	c := d.connector
	created, err := journal.CreateJournaledRecord(ctx, c.ThreadID(), node, apply, net.WithThreadToken(token), net.WithAPIToken(c.Token()))
	if attempted == nil {
		if err == nil {
			return errors.New("local record application callback missing")
		}
		return err
	}
	if err != nil {
		// A commit error may be ambiguous. Only the reducer's atomic marker
		// can distinguish it from a failure before document commit.
		d.localPending.Store(true)
		retryErr := d.finishLocalLocked(attempted)
		if retryErr == ds.ErrNotFound {
			return err
		}
		if retryErr != nil {
			return errors.Join(err, retryErr)
		}
		if created != nil {
			// Notification errors after a successful Head CAS are distinct.
			return err
		}
		// The exact signed record has now committed. Reporting a failure
		// here would invite the application to issue a second create.
		return nil
	}
	return d.clearLocalLocked()
}

func (d *DB) clearLocalLocked() error {
	if err := d.datastore.Delete(context.Background(), localCommitKey); err != nil {
		d.localPending.Store(true)
		return fmt.Errorf("%w: %w", ErrLocalCommitPending, err)
	}
	d.localPending.Store(false)
	return nil
}

func (d *DB) recoverLocalLocked() error {
	return d.finishLocalLocked(nil)
}

func (d *DB) finishLocalLocked(attempted []byte) error {
	if !d.localPending.Load() {
		return nil
	}
	if d.closed {
		return ErrDBClosed
	}
	ctx, cancel := context.WithTimeout(context.Background(), createNetRecordTimeout)
	defer cancel()
	data, err := d.datastore.Get(ctx, localCommitKey)
	if errors.Is(err, ds.ErrNotFound) {
		d.localPending.Store(false)
		if attempted != nil {
			return ds.ErrNotFound
		}
		return nil
	}
	if err != nil {
		return err
	}
	if attempted != nil && !bytes.Equal(data, attempted) {
		return ErrLocalCommitPending
	}
	var pending localCommit
	if err := json.Unmarshal(data, &pending); err != nil {
		return err
	}
	lid, err := peer.Decode(pending.Log)
	if err != nil {
		return err
	}
	id, err := cid.Decode(pending.Record)
	if err != nil {
		return err
	}
	n, ok := d.connector.Net.(journalNetwork)
	if !ok || !n.LocalJournalEnabled() {
		return ErrLocalCommitPending
	}
	if err := n.RecoverLocalRecord(ctx, d.connector.ThreadID(), lid, id, d.connector.Token()); err != nil {
		return fmt.Errorf("%w: %w", ErrLocalCommitPending, err)
	}
	return d.clearLocalLocked()
}

// MatchesCommittedHeads validates a remote sync check against a fresh local
// snapshot. Never wait behind a writer or retain the DB lock over a peer RPC.
func (d *DB) MatchesCommittedHeads(ctx context.Context, prior thread.Info) bool {
	if ctx.Err() != nil || !d.txnlock.TryRLock() {
		return false
	}
	defer d.txnlock.RUnlock()
	if d.closed || d.snapshotPending.Load() || d.localPending.Load() || prior.ID != d.connector.ThreadID() {
		return false
	}
	now, err := d.connector.Net.GetThread(ctx, prior.ID)
	if err != nil || len(now.Logs) != len(prior.Logs) {
		return false
	}
	heads := make(map[peer.ID]cid.Cid, len(prior.Logs))
	for _, lg := range prior.Logs {
		heads[lg.ID] = lg.Head.ID
	}
	for _, lg := range now.Logs {
		id, ok := heads[lg.ID]
		if !ok || !id.Equals(lg.Head.ID) {
			return false
		}
		delete(heads, lg.ID)
	}
	return ctx.Err() == nil && len(heads) == 0
}
