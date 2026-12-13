package net

import (
	"crypto/rand"
	"fmt"

	lstore "github.com/dcnetio/gothreads-lib/core/logstore"
	"github.com/dcnetio/gothreads-lib/core/thread"
	"github.com/libp2p/go-libp2p/core/peer"
)

// Normal appends use CAS. Explicit replacements through Net.Store may
// abandon an entire suffix, including sparse positions and paused scans.
type indexedLogstore struct {
	lstore.Logstore
	n *net
}

func (s *indexedLogstore) CompareAndSwapHead(tid thread.ID, lid peer.ID, old, next thread.Head) error {
	return lstore.CompareAndSwapHead(s.Logstore, tid, lid, old, next)
}

func (s *indexedLogstore) SetHead(tid thread.ID, lid peer.ID, h thread.Head) error {
	return s.SetHeads(tid, lid, []thread.Head{h})
}

func (s *indexedLogstore) SetHeads(tid thread.ID, lid peer.ID, heads []thread.Head) error {
	return s.replace(tid, lid, heads, func() error { return s.Logstore.SetHeads(tid, lid, heads) })
}

func (s *indexedLogstore) ClearHeads(tid thread.ID, lid peer.ID) error {
	return s.replace(tid, lid, nil, func() error { return s.Logstore.ClearHeads(tid, lid) })
}

func (s *indexedLogstore) DeleteLog(tid thread.ID, lid peer.ID) error {
	return s.replace(tid, lid, nil, func() error { return s.Logstore.DeleteLog(tid, lid) })
}

func epochKey(lid peer.ID) string { return "sdk-epoch-v1:" + lid.String() }

func (s *indexedLogstore) replace(tid thread.ID, lid peer.ID, heads []thread.Head, change func() error) error {
	_, end, err := s.n.begin(s.n.ctx)
	if err != nil {
		return err
	}
	defer end()
	// SetHead has no caller context and may be invoked from a writer
	// callback. Return a retryable conflict instead of waiting on ourselves.
	gate := s.n.semaphores.Get(semaThreadUpdate(tid))
	if !gate.TryAcquire() {
		return lstore.ErrHeadConflict
	}
	defer gate.Release()
	old, err := s.Heads(tid, lid)
	if err != nil {
		return err
	}
	// Counter migration preserves the same immutable chain. Rotate before
	// replacement so even a failed write only costs an index rebuild.
	sameChain := len(old) == 1 && len(heads) == 1 && old[0].ID.Equals(heads[0].ID)
	if sameChain && (old[0].Counter == heads[0].Counter || old[0].Counter == thread.CounterUndef || heads[0].Counter == thread.CounterUndef) {
		return change()
	}
	if len(old) > 0 {
		var epoch [16]byte
		if _, err := rand.Read(epoch[:]); err != nil {
			return err
		}
		if err := s.PutBytes(tid, epochKey(lid), epoch[:]); err != nil {
			return err
		}
		s.n.defaultIndex.Store(nil)
		s.n.indexRevision.Add(1)
	}
	return change()
}

// Resolve once per page or scan batch, never once per historical block.
func (n *net) indexName(tid thread.ID, lid peer.ID) (string, error) {
	epoch, err := n.store.GetBytes(tid, epochKey(lid))
	if err != nil {
		return "", err
	}
	if epoch == nil {
		return lid.String(), nil
	}
	return fmt.Sprintf("%s:%x", lid.String(), *epoch), nil
}

// Commits and explicit resets for a thread share the writer gate. Cache
// only the default namespace so clearing metadata cannot revive an old
// epoch. Sequential imports need one metadata lookup for the whole run.
type defaultLogIndex struct {
	tid  thread.ID
	lid  peer.ID
	name string
}

func (n *net) writeIndexName(tid thread.ID, lid peer.ID) (string, error) {
	if last := n.defaultIndex.Load(); last != nil && last.tid == tid && last.lid == lid {
		return last.name, nil
	}
	name, err := n.indexName(tid, lid)
	if err == nil && name == lid.String() {
		n.defaultIndex.Store(&defaultLogIndex{tid, lid, name})
	}
	return name, err
}
