package net

import (
	"context"

	"github.com/dcnetio/gothreads-lib/core/thread"
	pb "github.com/dcnetio/gothreads-lib/net/pb"
	"github.com/ipfs/go-cid"
	"github.com/libp2p/go-libp2p/core/peer"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const offsetHeadsHeader = "dc-record-offset-heads-v1"

// A head-only reply can mean our writer is ahead of the storage node.
// Never install the peer's cursor or accept counters as proof of ancestry.
func (n *net) verifyOffsetHeads(ctx context.Context, req *pb.GetRecordsRequest, reply *pb.GetRecordsReply) error {
	var offsets map[peer.ID]thread.Head
	seen := make(map[peer.ID]bool, len(reply.Logs))
	for _, entry := range reply.Logs {
		if entry == nil || entry.LogID == nil || entry.LogID.ID == "" || seen[entry.LogID.ID] ||
			(entry.Log != nil && entry.Log.ID != nil && entry.Log.ID.ID != entry.LogID.ID) {
			return status.Error(codes.DataLoss, "missing, mismatched or duplicate record log")
		}
		lid := entry.LogID.ID
		seen[lid] = true
		if len(entry.Records) != 0 {
			continue
		}
		if offsets == nil {
			offsets = make(map[peer.ID]thread.Head, len(req.Body.Logs))
			for _, cursor := range req.Body.Logs {
				if cursor.Offset != nil && cursor.Offset.Cid.Defined() {
					offsets[cursor.LogID.ID] = thread.Head{ID: cursor.Offset.Cid, Counter: cursor.Counter}
				}
			}
		}
		local, ok := offsets[lid]
		if !ok || entry.Log == nil || entry.Log.ID == nil || entry.Log.Head == nil || !entry.Log.Head.Cid.Defined() {
			return status.Error(codes.DataLoss, "invalid record offset head")
		}
		tid := req.Body.ThreadID.ID
		if !n.includesOffset(ctx, tid, lid, local, entry.Log.Head.Cid) {
			if err := ctx.Err(); err != nil {
				return err
			}
			return status.Errorf(codes.FailedPrecondition, "getting local records (thread %s, log %s): %s", tid, lid, ErrRecordOffset)
		}
	}
	return ctx.Err()
}

func (n *net) includesOffset(ctx context.Context, tid thread.ID, lid peer.ID, local thread.Head, remote cid.Cid) bool {
	hint := recordHint{Head: local, Ancestor: remote}
	if local.ID.Equals(remote) || n.recordHints.get(hint).Defined() {
		return true
	}
	if n.indexedAncestor(ctx, tid, lid, remote) {
		if head, err := n.currentHead(tid, lid); err == nil && head.ID.Equals(local.ID) {
			return true
		}
	}
	// Older stores and staged pages may have no forward index. Walk only
	// local envelopes from the actual requested CID, with a bounded budget.
	key, err := n.store.ServiceKey(tid)
	if err != nil {
		return false
	}
	cursor := local.ID
	for i := 0; i < 5000 && cursor.Defined() && ctx.Err() == nil; i++ {
		rec, err := n.localRecord(ctx, cursor, key)
		if err != nil {
			return false
		}
		cursor = rec.PrevID()
		if cursor.Equals(remote) {
			n.recordHints.put(hint, remote)
			return true
		}
	}
	return false
}
