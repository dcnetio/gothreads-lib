package net

import (
	"context"
	"fmt"
	"sync"

	core "github.com/dcnetio/gothreads-lib/core/net"
	"github.com/dcnetio/gothreads-lib/core/thread"
	sym "github.com/dcnetio/gothreads-lib/crypto/symmetric"
	"github.com/ipfs/go-cid"
	"github.com/libp2p/go-libp2p/core/peer"
)

const recordPointInterval int64 = 10000

// A different key separates post-commit positions from legacy checkpoints. Single-segment metadata also survives hybrid store reopen.
func positionKey(index string, counter int64) string {
	return fmt.Sprintf("sdk-position-v1:%s:%020d", index, counter)
}

func (n *net) storePosition(tid thread.ID, index string, counter int64, id cid.Cid) error {
	return n.store.PutBytes(tid, positionKey(index, counter), id.Bytes())
}

func (n *net) committedSequence(tid thread.ID, index string, counter int64) (cid.Cid, error) {
	data, err := n.store.GetBytes(tid, positionKey(index, counter))
	if err != nil || data == nil {
		return cid.Undef, err
	}
	return cid.Cast(*data)
}

// A CID identifies an immutable parent chain. Include the head counter in
// positional hints so a later counter correction cannot reuse old offsets.
type recordHint struct {
	Head     thread.Head
	Position int64
	Ancestor cid.Cid // positive legacy membership proof for this exact head
}

type recordReadHints struct {
	mu      sync.Mutex
	entries map[recordHint]cid.Cid
	order   []recordHint
	oldest  int
}

func (h *recordReadHints) get(k recordHint) cid.Cid {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.entries[k]
}

func (h *recordReadHints) put(k recordHint, value cid.Cid) {
	h.mu.Lock()
	defer h.mu.Unlock()
	const capacity = 4096
	if h.entries == nil {
		h.entries = make(map[recordHint]cid.Cid)
	}
	if _, exists := h.entries[k]; !exists {
		if len(h.order) < capacity {
			h.order = append(h.order, k)
		} else {
			delete(h.entries, h.order[h.oldest])
			h.order[h.oldest] = k
			h.oldest = (h.oldest + 1) % capacity
		}
	}
	h.entries[k] = value
}

// A legacy sequence or checkpoint may be an orphan. Accept it only if a
// committed forward link proves membership. The page must also join the
// requested parent. Without a parent, use only post-commit positions.
func (n *net) counterAnchor(ctx context.Context, tid thread.ID, lid peer.ID, index string, head thread.Head, end int64, hasParent, usePoint bool) (thread.Head, error) {
	if end == head.Counter {
		return head, nil
	}
	if cached := n.recordHints.get(recordHint{Head: head, Position: end}); cached.Defined() {
		return thread.Head{ID: cached, Counter: end}, nil
	}
	lookup := func(pos int64, point bool) (cid.Cid, error) {
		id, err := n.committedSequence(tid, index, pos)
		if err != nil || id.Defined() || !hasParent {
			return id, err
		}
		if point {
			id, _, err = n.GetThreadLogPoint(tid, lid, pos-1)
		} else {
			return cid.Undef, nil
		}
		if err != nil || !id.Defined() {
			return cid.Undef, nil
		}
		if !n.knownAncestor(ctx, tid, index, id) {
			return cid.Undef, ctx.Err()
		}
		return id, nil
	}
	id, err := lookup(end, false)
	if err != nil || id.Defined() {
		return thread.Head{ID: id, Counter: end}, err
	}
	// A long backward seek has already decoded these intermediate CIDs.
	// Reuse them for nearby pages without writing thousands of links to disk.
	if !hasParent {
		step := int64(scanBatchSize - end%scanBatchSize)
		if step < head.Counter-end {
			if cached := n.recordHints.get(recordHint{Head: head, Position: end + step}); cached.Defined() {
				return thread.Head{ID: cached, Counter: end + step}, nil
			}
		}
	}
	// Include an exact multiple; never round past the head or overflow int64.
	distance := (recordPointInterval - end%recordPointInterval) % recordPointInterval
	if usePoint && distance < head.Counter-end {
		pos := end + distance
		id, err = lookup(pos, true)
		if err != nil || id.Defined() {
			return thread.Head{ID: id, Counter: pos}, err
		}
	}
	return thread.Head{}, nil
}

// Resolve (start, end] backwards from a committed endpoint. No historical
// writes or writer lock on the normal tail, sequence or checkpoint paths.
func (n *net) counterPage(ctx context.Context, tid thread.ID, lid peer.ID, index string, head thread.Head, offset cid.Cid, start int64, limit int, key *sym.Key) ([]core.Record, error) {
	count := min(int64(limit), head.Counter-start)
	end := start + count
	counterOnly := !offset.Defined() && start > 0
	// Keep the resumable forward index for root reads without any position.
	if start == 0 && !offset.Defined() && end == head.Counter {
		return nil, nil
	}
	anchor, err := n.counterAnchor(ctx, tid, lid, index, head, end, !counterOnly, start > 0)
	if err != nil {
		return nil, err
	}
	if !anchor.ID.Defined() {
		if !counterOnly {
			return nil, nil
		}
		anchor = head
		if head.Counter-end >= recordPointInterval {
			// Very old logs may lack both indexes. Continue an anchored migration
			// only down to the required checkpoint, not all the way to genesis.
			checkpoint := end + (recordPointInterval-end%recordPointInterval)%recordPointInterval
			for range maxScanBatches {
				id, more, err := n.scanRecordNext(ctx, tid, lid, index, cid.Undef, checkpoint)
				if err != nil {
					return nil, err
				}
				if !more {
					if !id.Defined() {
						return nil, ErrRecordOffset
					}
					anchor = thread.Head{ID: id, Counter: checkpoint}
					break
				}
			}
			if anchor.Counter != checkpoint {
				return nil, ErrRecordScanBudget
			}
		}
	}
	records := make([]core.Record, count)
	cursor := anchor.ID
	for pos := anchor.Counter; pos > start; pos-- {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !cursor.Defined() {
			if counterOnly {
				return nil, ErrRecordOffset
			}
			return nil, nil
		}
		record, err := n.localRecord(ctx, cursor, key)
		if err != nil {
			// A stale counter can point behind an otherwise readable CID page.
			if !counterOnly && ctx.Err() == nil {
				return nil, nil
			}
			return nil, err
		}
		if pos <= end {
			records[pos-start-1] = record
		} else if counterOnly && pos%scanBatchSize == 0 {
			n.recordHints.put(recordHint{Head: head, Position: pos}, cursor)
		}
		cursor = record.PrevID()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !counterOnly && !cursor.Equals(offset) {
		return nil, nil
	}
	if counterOnly {
		if !cursor.Defined() {
			return nil, ErrRecordOffset
		}
		// Consecutive reverse pages from the Web SDK share the same head.
		n.recordHints.put(recordHint{Head: head, Position: start}, cursor)
		n.recordHints.put(recordHint{Head: head, Position: end}, records[len(records)-1].Cid())
	}
	return records, nil
}
