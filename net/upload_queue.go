package net

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/dcnetio/gothreads-lib/core/thread"
	"github.com/libp2p/go-libp2p/core/peer"
)

const maxUploads = 50

type uploadKey struct {
	tid thread.ID
	lid peer.ID
}

type uploadState struct {
	dirty bool
	delay time.Duration
	timer *time.Timer
}

// No record bodies in the queue. One entry covers the entire unconfirmed
// suffix of a log. A newer append during a send schedules another turn.
type uploadQueue struct {
	mu      sync.Mutex
	ctx     context.Context
	pending map[uploadKey]*uploadState
	ready   []uploadKey
	wake    chan struct{}
	slots   chan struct{}
}

func (n *net) startUploads() {
	q := &uploadQueue{ctx: n.ctx, pending: make(map[uploadKey]*uploadState), wake: make(chan struct{}, 1), slots: make(chan struct{}, maxUploads)}
	n.uploads = q
	n.active.Add(1)
	go func() {
		defer n.active.Done()
		var workers sync.WaitGroup
		for range maxUploads {
			workers.Add(1)
			go func() {
				defer workers.Done()
				for {
					key, ok := q.next()
					if !ok {
						return
					}
					ctx, cancel := context.WithTimeout(q.ctx, DialTimeout+2*PushTimeout)
					more, err := n.uploadLog(ctx, key)
					cancel()
					q.finish(key, more, err)
				}
			}()
		}
		// Startup is asynchronous. No network or block reads on the login path.
		for q.ctx.Err() == nil {
			if err := n.restoreUploads(); err == nil {
				break
			} else {
				log.Warnf("listing local logs for upload: %v", err)
			}
			select {
			case <-q.ctx.Done():
			case <-time.After(10 * time.Second):
			}
		}
		workers.Wait()
		q.mu.Lock()
		for _, state := range q.pending {
			if state.timer != nil {
				state.timer.Stop()
			}
		}
		q.mu.Unlock()
	}()
}

func (n *net) restoreUploads() error {
	ids, err := n.store.Threads()
	if err != nil {
		return err
	}
	var first error
	for _, tid := range ids {
		if n.ctx.Err() != nil {
			return n.ctx.Err()
		}
		logs, err := n.store.GetManagedLogs(tid)
		if err != nil {
			if first == nil {
				first = err
			}
			continue
		}
		for _, lg := range logs {
			if lg.PrivKey != nil && lg.Head.ID.Defined() {
				n.uploads.mark(uploadKey{tid, lg.ID})
			}
		}
	}
	return first
}

func (q *uploadQueue) mark(key uploadKey) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.ctx.Err() != nil {
		return
	}
	if state := q.pending[key]; state != nil {
		state.dirty = true
		return
	}
	q.pending[key] = &uploadState{}
	q.enqueue(key)
}

// Caller holds mu. One wakeup suffices because each dequeue passes it on.
func (q *uploadQueue) enqueue(key uploadKey) {
	q.ready = append(q.ready, key)
	q.signal()
}
func (q *uploadQueue) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *uploadQueue) next() (uploadKey, bool) {
	for {
		select {
		case <-q.ctx.Done():
			return uploadKey{}, false
		case <-q.wake:
		}
		q.mu.Lock()
		if len(q.ready) == 0 || q.ctx.Err() != nil {
			q.mu.Unlock()
			continue
		}
		key := q.ready[0]
		q.ready[0] = uploadKey{}
		q.ready = q.ready[1:]
		q.pending[key].dirty = false
		if len(q.ready) > 0 {
			q.signal()
		}
		q.mu.Unlock()
		return key, true
	}
}

func (q *uploadQueue) finish(key uploadKey, more bool, err error) {
	q.mu.Lock()
	state := q.pending[key]
	if q.ctx.Err() != nil || (err == nil && !more && !state.dirty) {
		delete(q.pending, key)
		q.mu.Unlock()
		return
	}
	if err == nil {
		state.delay = 0
		q.enqueue(key)
		q.mu.Unlock()
		return
	}
	state.delay = min(30*time.Second, max(time.Second, state.delay*2))
	delay := state.delay
	state.timer = time.AfterFunc(delay, func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		if q.ctx.Err() == nil {
			q.enqueue(key)
		}
	})
	q.mu.Unlock()
	if !errors.Is(err, context.Canceled) && (delay == time.Second || delay == 16*time.Second) {
		log.Warnf("retrying local upload (thread %s, log %s) in %s: %v", key.tid, key.lid, delay, err)
	}
}
