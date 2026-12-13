package net

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/dcnetio/gothreads-lib/cbor"
	core "github.com/dcnetio/gothreads-lib/core/net"
	"github.com/dcnetio/gothreads-lib/core/thread"
	sym "github.com/dcnetio/gothreads-lib/crypto/symmetric"
	"github.com/ipfs/go-cid"
	cbornode "github.com/ipfs/go-ipld-cbor"
	"github.com/libp2p/go-libp2p/core/peer"
)

// Permit one legacy checkpoint interval per page, rounded up to whole
// batches. No partial success: the next request resumes the persisted scan.
const maxPullPage = 10000
const scanBatchSize = 128
const maxScanBatches = (recordPointInterval + scanBatchSize - 1) / scanBatchSize

var ErrRecordScanBudget = errors.New("committed index scan paused; retry this page")

var ErrRecordOffset = errors.New("record offset is outside the committed log history")

func recordPrefix(index string) string { return "sdk-next-v1:" + index + ":" }

func recordNextKey(index string, parent cid.Cid) string {
	return recordPrefix(index) + parent.String()
}

// Only committed writers and scans anchored at a committed head populate this
// namespace. Keep keys in one path segment for logstore DumpMeta/RestoreMeta.
// Legacy counter indexes may contain uncommitted siblings.
func (n *net) storeNext(tid thread.ID, index string, record core.Record, counter int64) error {
	value := binary.BigEndian.AppendUint64(nil, uint64(counter))
	return n.store.PutBytes(tid, recordNextKey(index, record.PrevID()), append(value, record.Cid().Bytes()...))
}

func (n *net) cacheCommittedRecord(tid thread.ID, lid peer.ID, record core.Record, counter int64) {
	index, err := n.writeIndexName(tid, lid)
	if err != nil {
		log.Errorf("reading index epoch: %v", err)
		return
	}
	// Written only after SetHead. Unlike seq/ entries created by old writers,
	// these positions cannot refer to a sibling left behind by a failed commit.
	if counter > 0 && counter%recordPointInterval == 0 {
		if err := n.storePosition(tid, index, counter, record.Cid()); err != nil {
			log.Errorf("indexing committed counter %d: %v", counter, err)
		}
		if err := n.SetThreadLogPoint(tid, lid, counter, record.Cid()); err != nil {
			log.Errorf("indexing committed checkpoint %d: %v", counter, err)
		}
	}
	if err := n.storeNext(tid, index, record, counter); err != nil {
		// Head is already committed. A later cold read can rebuild the cache.
		log.Errorf("indexing committed record %s: %v", record.Cid(), err)
	}
}

func (n *net) recordNext(tid thread.ID, prefix string, parent cid.Cid) (cid.Cid, error) {
	id, _, err := n.recordLink(tid, prefix, parent)
	return id, err
}

func (n *net) recordLink(tid thread.ID, prefix string, parent cid.Cid) (cid.Cid, int64, error) {
	data, err := n.store.GetBytes(tid, prefix+parent.String())
	if err != nil || data == nil {
		return cid.Undef, 0, err
	}
	if len(*data) <= 8 {
		return cid.Undef, 0, errors.New("invalid committed record link")
	}
	next, err := cid.Cast((*data)[8:])
	if err != nil {
		return cid.Undef, 0, fmt.Errorf("invalid committed record index: %w", err)
	}
	return next, int64(binary.BigEndian.Uint64(*data)), nil
}

// Reading envelopes locally prevents an incomplete committed history from
// silently turning a server read into an unbounded network fetch.
func (n *net) localRecord(ctx context.Context, id cid.Cid, key *sym.Key) (core.Record, error) {
	if key == nil {
		return nil, errors.New("a service-key is required to get records")
	}
	block, err := n.bstore.Get(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("reading committed record %s: %w", id, err)
	}
	if !block.Cid().Equals(id) {
		return nil, errors.New("committed record CID mismatch")
	}
	node, err := cbornode.DecodeBlock(block)
	if err != nil {
		return nil, err
	}
	return cbor.RecordFromNode(node, key)
}

// Base is the last completely indexed head. An active scan retains its original
// Tip across appends, so cancelled reads can continue making bounded-memory
// progress instead of restarting from an ever-growing head.
type recordIndexScan struct {
	Base     cid.Cid
	Tip      cid.Cid
	Cursor   cid.Cid
	Position int64
}

// Release the writer semaphore between batches so long legacy scans allow
// appends and deletion to proceed. Each batch reloads head and scan metadata
// under the semaphore, including after a thread was deleted and recreated.
func (n *net) buildRecordNext(ctx context.Context, tid thread.ID, lid peer.ID, index string, offset cid.Cid, batches *int64) (cid.Cid, error) {
	for *batches > 0 {
		*batches--
		next, more, err := n.scanRecordNext(ctx, tid, lid, index, offset, 0)
		if err != nil || !more {
			return next, err
		}
	}
	return cid.Undef, ErrRecordScanBudget
}

func (n *net) scanRecordNext(ctx context.Context, tid thread.ID, lid peer.ID, index string, offset cid.Cid, checkpoint int64) (next cid.Cid, more bool, err error) {
	sem := n.semaphores.Get(semaThreadUpdate(tid))
	if err := sem.AcquireContext(ctx); err != nil {
		return cid.Undef, false, err
	}
	defer sem.Release()
	head, err := n.currentHead(tid, lid)
	if err != nil || offset.Equals(head.ID) || !head.ID.Defined() {
		return cid.Undef, false, err
	}
	current, err := n.indexName(tid, lid)
	if err != nil {
		return cid.Undef, false, err
	}
	if current != index {
		return cid.Undef, false, ErrRecordOffset
	}
	prefix := recordPrefix(index)
	if checkpoint > 0 {
		if id, err := n.committedSequence(tid, index, checkpoint); err != nil || id.Defined() {
			return id, false, err
		}
	} else if next, err := n.recordNext(tid, prefix, offset); err != nil || next.Defined() {
		return next, false, err
	}
	serviceKey, err := n.store.ServiceKey(tid)
	if err != nil {
		return cid.Undef, false, err
	}
	scanKey := prefix + "scan"
	var scan recordIndexScan
	data, err := n.store.GetBytes(tid, scanKey)
	if err != nil {
		return cid.Undef, false, err
	}
	if data != nil {
		if err := json.Unmarshal(*data, &scan); err != nil {
			return cid.Undef, false, fmt.Errorf("invalid committed record scan: %w", err)
		}
	}
	// A positional seek must never overwrite a long-running root migration
	// (e.g. a pre-upgrade cursor without Position). Reuse compatible scans;
	// keep one independent fallback cursor per log for incompatible seeks.
	if checkpoint > 0 && ((scan.Tip.Defined() && scan.Position < checkpoint) || (!scan.Tip.Defined() && scan.Base.Defined())) {
		scanKey = prefix + "seek"
		scan = recordIndexScan{}
		prior, err := n.store.GetBytes(tid, scanKey)
		if err != nil {
			return cid.Undef, false, err
		}
		if prior != nil {
			if err := json.Unmarshal(*prior, &scan); err != nil {
				return cid.Undef, false, fmt.Errorf("invalid committed record seek: %w", err)
			}
			if scan.Position < checkpoint {
				scan = recordIndexScan{}
			}
		}
	}
	original := scan
	save := func() error {
		data, err := json.Marshal(scan)
		if err != nil {
			return err
		}
		return n.store.PutBytes(tid, scanKey, data)
	}
	// Save even on cancellation or an unavailable block. Cursor advances only
	// after its forward link was persisted, making a retry safe.
	defer func() {
		if original == scan {
			return
		}
		if saveErr := save(); saveErr != nil {
			next = cid.Undef
			more = false
			err = errors.Join(err, saveErr)
		}
	}()
	for steps := 0; steps < scanBatchSize; steps++ {
		if err := ctx.Err(); err != nil {
			return cid.Undef, false, err
		}
		if !scan.Tip.Defined() {
			if scan.Base.Equals(head.ID) {
				return cid.Undef, false, ErrRecordOffset
			}
			scan.Tip = head.ID
			scan.Cursor = head.ID
			scan.Position = head.Counter
		}
		if checkpoint > 0 && (scan.Position < checkpoint || !scan.Cursor.Defined()) {
			return cid.Undef, false, ErrRecordOffset
		}
		if checkpoint > 0 && scan.Position == checkpoint {
			return scan.Cursor, false, n.storePosition(tid, index, checkpoint, scan.Cursor)
		}
		if scan.Cursor.Equals(scan.Base) {
			scan.Base = scan.Tip
			scan.Tip = cid.Undef
			scan.Cursor = cid.Undef
			continue
		}
		if !scan.Cursor.Defined() {
			return cid.Undef, false, errors.New("committed record scan lost its base")
		}
		record, err := n.localRecord(ctx, scan.Cursor, serviceKey)
		if err != nil {
			return cid.Undef, false, err
		}
		if err := n.storeNext(tid, index, record, scan.Position); err != nil {
			return cid.Undef, false, err
		}
		if scan.Position > 0 {
			if scan.Position%recordPointInterval == 0 {
				if err := n.storePosition(tid, index, scan.Position, scan.Cursor); err != nil {
					return cid.Undef, false, err
				}
			}
			scan.Position--
		}
		scan.Cursor = record.PrevID()
		if checkpoint == 0 && record.PrevID().Equals(offset) {
			return record.Cid(), false, nil
		}
	}
	return cid.Undef, true, nil
}

// getLocalRecords preserves the caller-visible paging API for local readers.
func (n *net) getLocalRecords(ctx context.Context, tid thread.ID, lid peer.ID, offset cid.Cid, limit int, counter int64) ([]core.Record, error) {
	return n.readRecordPage(ctx, tid, lid, offset, limit, &counter)
}

// Return the effective start counter to the RPC layer, including when an
// unusable counter was reset to the root. A supplied CID always wins.
func (n *net) readRecordPage(ctx context.Context, tid thread.ID, lid peer.ID, offset cid.Cid, limit int, start *int64) ([]core.Record, error) {
	ctx, done, err := n.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	if limit <= 0 || limit > maxPullPage {
		return nil, errors.New("record limit is out of range")
	}
	revision := n.indexRevision.Load()
	index, err := n.indexName(tid, lid)
	if err != nil {
		return nil, err
	}
	head, err := n.currentHead(tid, lid)
	if err != nil {
		return nil, err
	}
	// Never combine a pre-reset index with a post-reset head.
	if revision != n.indexRevision.Load() {
		current, err := n.indexName(tid, lid)
		if err != nil {
			return nil, err
		}
		if current != index {
			return nil, ErrRecordOffset
		}
	}
	if !head.ID.Defined() || offset.Equals(head.ID) {
		return nil, nil
	}
	serviceKey, err := n.store.ServiceKey(tid)
	if err != nil {
		return nil, err
	}
	prefix := recordPrefix(index)
	counter := *start
	if !offset.Defined() && (counter <= 0 || counter >= head.Counter) {
		counter = 0
		*start = 0
	}
	if !offset.Defined() && counter > 0 {
		page, seekErr := n.counterPage(ctx, tid, lid, index, head, offset, counter, limit, serviceKey)
		if !errors.Is(seekErr, ErrRecordOffset) {
			return page, seekErr
		}
		// Legacy heads can overstate the physical length. Start again at
		// genesis and reset the wire counter instead of claiming a gap.
		counter = 0
		*start = 0
	}
	batches := maxScanBatches
	records := make([]core.Record, 0, limit)
	seen := make(map[cid.Cid]struct{}, limit)
	for cursor := offset; len(records) < limit && !cursor.Equals(head.ID); {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		next, position, err := n.recordLink(tid, prefix, cursor)
		if err != nil {
			return nil, err
		}
		if !next.Defined() {
			// A missed post-commit cache write can occur anywhere in a
			// page. Seek only the suffix, joining it to the last verified CID.
			consumed := int64(len(records))
			if counter >= 0 && head.Counter > counter && consumed < head.Counter-counter {
				page, seekErr := n.counterPage(ctx, tid, lid, index, head, cursor, counter+consumed, limit-len(records), serviceKey)
				if seekErr != nil {
					return nil, seekErr
				}
				if len(page) > 0 {
					*start = counter
					return append(records, page...), nil
				}
			}
			next, err = n.buildRecordNext(ctx, tid, lid, index, cursor, &batches)
			if err != nil {
				return nil, err
			}
			if !next.Defined() {
				break
			}
		}
		if position == 0 {
			_, position, err = n.recordLink(tid, prefix, cursor)
			if err != nil {
				return nil, err
			}
		}
		if position > 0 {
			counter = position - 1 - int64(len(records))
			*start = counter
		}
		if _, exists := seen[next]; exists || next.Equals(offset) {
			return nil, errors.New("cycle in committed record index")
		}
		seen[next] = struct{}{}
		record, err := n.localRecord(ctx, next, serviceKey)
		if err != nil {
			return nil, err
		}
		if !record.PrevID().Equals(cursor) {
			return nil, errors.New("committed record index parent mismatch")
		}
		records = append(records, record)
		cursor = next
	}
	return records, nil
}

func (n *net) indexedAncestor(ctx context.Context, tid thread.ID, lid peer.ID, target cid.Cid) bool {
	index, err := n.indexName(tid, lid)
	return err == nil && n.knownAncestor(ctx, tid, index, target)
}

func (n *net) knownAncestor(ctx context.Context, tid thread.ID, index string, target cid.Cid) bool {
	if !target.Defined() || ctx.Err() != nil {
		return false
	}
	child, err := n.recordNext(tid, recordPrefix(index), target)
	if err != nil || !child.Defined() {
		return false
	}
	key, err := n.store.ServiceKey(tid)
	if err != nil {
		return false
	}
	record, err := n.localRecord(ctx, child, key)
	return err == nil && record.PrevID().Equals(target)
}
