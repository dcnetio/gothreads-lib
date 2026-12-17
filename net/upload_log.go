package net

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/dcnetio/gothreads-lib/cbor"
	lstore "github.com/dcnetio/gothreads-lib/core/logstore"
	"github.com/dcnetio/gothreads-lib/core/thread"
	pb "github.com/dcnetio/gothreads-lib/net/pb"
	"github.com/libp2p/go-libp2p/core/peer"
)

const uploadPageSize = 32

func (k uploadKey) ackKey() string { return "sdk-upload-ack-v1:" + k.lid.String() }

// A committed local Head already describes a durable, ordered set of records.
// Store only the exact CID observed at a storage peer. Missing metadata after
// an interrupted write means re-check the peer, never discard a pending suffix.
func (n *net) uploadLog(ctx context.Context, k uploadKey) (bool, error) {
	lg, err := n.store.GetLog(k.tid, k.lid)
	if errors.Is(err, lstore.ErrLogNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if lg.PrivKey == nil || !lg.Head.ID.Defined() {
		return false, nil
	}
	ack, err := n.store.GetBytes(k.tid, k.ackKey())
	if err != nil {
		return false, err
	}
	if ack != nil && bytes.Equal(*ack, lg.Head.ID.Bytes()) {
		return false, nil
	}
	peers, err := n.threadExternal.GetPeers(ctx, k.tid)
	if err != nil {
		return false, err
	}
	key, err := n.store.ServiceKey(k.tid)
	if err != nil {
		return false, err
	}
	if key == nil {
		return false, errors.New("missing thread service key")
	}
	req := &pb.GetLogsRequest{Body: &pb.GetLogsRequest_Body{
		ThreadID: &pb.ProtoThreadID{ID: k.tid}, ServiceKey: &pb.ProtoKey{Key: key},
	}}

	// Race storage peers. Stop only after one peer has the exact target.
	// Progress on a partial page leaves the job pending for another turn.
	type result struct {
		more bool
		err  error
	}
	results := make(chan result, len(peers))
	work, cancel := context.WithCancel(ctx)
	defer cancel()
	seen := make(map[peer.ID]bool)
	for _, pid := range peers {
		if pid == "" || pid == n.host.ID() || seen[pid] {
			continue
		}
		if work.Err() != nil {
			break
		}
		select {
		case n.uploads.slots <- struct{}{}:
		case <-work.Done():
			continue
		}
		seen[pid] = true
		go func() {
			defer func() { <-n.uploads.slots }()

			client, err := n.server.dialContext(work, pid)
			if err != nil {
				results <- result{err: err}
				return
			}
			more, err := n.sendUploadPage(work, client, k, lg, req)
			if err == nil {
				// A slow or unreachable replica must not delay the next page.
				// The job remains queued until a full head is observed.
				cancel()
			}
			results <- result{more, err}
		}()
	}
	if len(seen) == 0 {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, errors.New("no online storage peer")
	}
	var confirmed, progress bool
	var failures []error
	for range seen {
		res := <-results
		switch {
		case res.err != nil:
			failures = append(failures, res.err)
		case res.more:
			progress = true
		default:
			confirmed = true
		}
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if !confirmed {
		if progress {
			return true, nil
		}
		return false, errors.Join(failures...)
	}
	// Release of an older request cannot clear a concurrent newer append.
	// Do not hold the thread writer over any network call.
	gate := n.semaphores.Get(semaThreadUpdate(k.tid))
	if err := gate.AcquireContext(ctx); err != nil {
		return false, err
	}
	defer gate.Release()
	current, err := n.currentHead(k.tid, k.lid)
	if err != nil || !current.ID.Defined() {
		return false, err
	}
	if !current.ID.Equals(lg.Head.ID) {
		return true, nil
	}
	return false, n.store.PutBytes(k.tid, k.ackKey(), lg.Head.ID.Bytes())
}

func peerUploadHead(ctx context.Context, c pb.ServiceClient, req *pb.GetLogsRequest, lid peer.ID) (thread.Head, bool, error) {
	reply, err := c.GetLogs(ctx, req)
	if err != nil {
		return thread.Head{}, false, err
	}
	var h thread.Head
	found := false
	for _, l := range reply.GetLogs() {
		if l == nil || l.ID == nil {
			return h, false, errors.New("invalid peer log")
		}
		if l.ID.ID != lid {
			continue
		}
		if found || l.Head == nil {
			return h, false, errors.New("ambiguous peer head")
		}
		found = true
		h = thread.Head{ID: l.Head.Cid, Counter: l.Counter}
	}
	return h, found, nil
}

func (n *net) sendUploadPage(ctx context.Context, c pb.ServiceClient, k uploadKey, lg thread.LogInfo, req *pb.GetLogsRequest) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, PushTimeout)
	defer cancel()
	before, found, err := peerUploadHead(ctx, c, req, k.lid)
	if err != nil {
		return false, err
	}
	if before.ID.Equals(lg.Head.ID) {
		return false, nil
	}
	counter := before.Counter
	if !before.ID.Defined() {
		counter = 0
	}
	page, err := n.readRecordPage(ctx, k.tid, k.lid, before.ID, uploadPageSize, &counter)
	if err != nil {
		return false, err
	}
	// Native peers can pull large gaps in pages over the existing libp2p
	// connection. Also send a bounded forward page in case reverse dialing fails.
	if !found || (len(page) == uploadPageSize && !page[len(page)-1].Cid().Equals(lg.Head.ID)) {
		_, err = c.PushLog(ctx, &pb.PushLogRequest{Body: &pb.PushLogRequest_Body{ThreadID: req.Body.ThreadID, Log: logToProto(lg)}})
		if err != nil {
			return false, fmt.Errorf("requesting log sync: %w", err)
		}
	}
	cursor := before.ID
	for _, rec := range page {
		if !rec.PrevID().Equals(cursor) || counter < 0 || counter == math.MaxInt64 {
			return false, ErrRecordOffset
		}
		if err := rec.Verify(lg.PubKey); err != nil {
			return false, err
		}
		wire, err := cbor.RecordToProto(ctx, n, rec)
		if err != nil {
			return false, err
		}
		counter++
		push := &pb.PushRecordRequest{Body: &pb.PushRecordRequest_Body{
			ThreadID: req.Body.ThreadID, LogID: &pb.ProtoPeerID{ID: k.lid}, Record: wire,
		}, Counter: counter}
		if err := n.server.pushWithRecovery(ctx, c, push, k.tid, k.lid); err != nil {
			return false, err
		}
		cursor = rec.Cid()
		if cursor.Equals(lg.Head.ID) {
			break
		}
	}
	// Old nodes may acknowledge enqueue, long before the head is committed.
	after, _, err := peerUploadHead(ctx, c, req, k.lid)
	if err != nil {
		return false, err
	}
	if after.ID.Equals(lg.Head.ID) {
		return false, nil
	}
	if !after.ID.Equals(before.ID) && after.ID.Defined() {
		// Reverse pull may commit past this page. Only a verified forward
		// step earns an immediate retry. A fork must still back off.
		if after.ID.Equals(cursor) {
			return true, nil
		}
		if n.includesOffset(ctx, k.tid, k.lid, lg.Head, after.ID) {
			for _, rec := range page {
				if rec.Cid().Equals(after.ID) {
					return true, nil
				}
			}
			if n.includesOffset(ctx, k.tid, k.lid, after, cursor) {
				return true, nil
			}
		}
	}
	return false, errors.New("storage peer has not confirmed the uploaded page")
}
