package net

import (
	"context"
	"errors"
	"math"

	"github.com/dcnetio/gothreads-lib/cbor"
	"github.com/dcnetio/gothreads-lib/core/app"
	lstore "github.com/dcnetio/gothreads-lib/core/logstore"
	core "github.com/dcnetio/gothreads-lib/core/net"
	"github.com/dcnetio/gothreads-lib/core/thread"
	"github.com/ipfs/go-cid"
	cbornode "github.com/ipfs/go-ipld-cbor"
	"github.com/libp2p/go-libp2p/core/peer"
)

func (n *net) LocalJournalEnabled() bool { return n.uploads != nil }

// RecoverLocalRecord finishes only a document transaction that has already
// committed. Never run the reducer twice or fetch blocks from a peer here.
func (n *net) RecoverLocalRecord(ctx context.Context, tid thread.ID, lid peer.ID, id cid.Cid, token core.Token) error {
	ctx, end, err := n.begin(ctx)
	if err != nil {
		return err
	}
	defer end()
	gate := n.semaphores.Get(semaThreadUpdate(tid))
	if err := gate.AcquireContext(ctx); err != nil {
		return err
	}
	defer gate.Release()
	if c, ok := n.getConnectorProtected(tid, token); !ok || c == nil {
		return app.ErrThreadInUse
	}
	lg, err := n.store.GetLog(tid, lid)
	if err != nil {
		return err
	}
	if lg.PrivKey == nil || lg.PubKey == nil || !lid.MatchesPublicKey(lg.PubKey) {
		return errors.New("invalid local journal log")
	}
	sk, err := n.store.ServiceKey(tid)
	if err != nil {
		return err
	}
	rec, err := n.localRecord(ctx, id, sk)
	if err != nil {
		return err
	}
	if err := rec.Verify(lg.PubKey); err != nil {
		return err
	}
	check := func(id cid.Cid, data []byte) error {
		sum, err := id.Prefix().Sum(data)
		if err != nil || !sum.Equals(id) {
			return errors.New("invalid local journal block CID")
		}
		return nil
	}
	if err := check(id, rec.RawData()); err != nil {
		return err
	}
	block, err := n.bstore.Get(ctx, rec.BlockID())
	if err != nil {
		return err
	}
	if err := check(rec.BlockID(), block.RawData()); err != nil {
		return err
	}
	node, err := cbornode.DecodeBlock(block)
	if err != nil {
		return err
	}
	event, err := cbor.EventFromNode(node)
	if err != nil {
		return err
	}
	for _, part := range []cid.Cid{event.HeaderID(), event.BodyID()} {
		b, err := n.bstore.Get(ctx, part)
		if err != nil {
			return err
		}
		if err := check(part, b.RawData()); err != nil {
			return err
		}
	}
	if !lg.Head.ID.Equals(id) {
		if !lg.Head.ID.Equals(rec.PrevID()) || lg.Head.Counter == math.MaxInt64 {
			return lstore.ErrHeadConflict
		}
		next := thread.Head{ID: id, Counter: lg.Head.Counter + 1}
		if err := lstore.CompareAndSwapHead(n.store, tid, lid, lg.Head, next); err != nil {
			return err
		}
		lg.Head = next
	}
	n.cacheCommittedRecord(tid, lid, rec, lg.Head.Counter)
	if n.uploads != nil {
		n.uploads.mark(uploadKey{tid, lid})
	}
	return nil
}
