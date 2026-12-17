package net

import (
	"context"
	"testing"
	"time"

	"github.com/dcnetio/gothreads-lib/cbor"
	core "github.com/dcnetio/gothreads-lib/core/net"
	"github.com/dcnetio/gothreads-lib/core/thread"
	pb "github.com/dcnetio/gothreads-lib/net/pb"
	cbornode "github.com/ipfs/go-ipld-cbor"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/peerstore"
	mh "github.com/multiformats/go-multihash"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type sdkPushClient struct {
	pb.ServiceClient
	first, retry, logErr error
	original             *pb.PushRecordRequest
	pushes, logs         int
}

func (c *sdkPushClient) PushRecord(ctx context.Context, req *pb.PushRecordRequest, _ ...grpc.CallOption) (*pb.PushRecordReply, error) {
	c.pushes++
	if req != c.original || ctx.Err() != nil {
		return nil, status.Error(codes.Internal, "changed or canceled request")
	}
	if c.pushes == 1 {
		return nil, c.first
	}
	return &pb.PushRecordReply{}, c.retry
}

func (c *sdkPushClient) PushLog(ctx context.Context, req *pb.PushLogRequest, _ ...grpc.CallOption) (*pb.PushLogReply, error) {
	c.logs++
	if req.Body.Log.ID.ID != c.original.Body.LogID.ID || req.Body.ThreadID.ID != c.original.Body.ThreadID.ID || ctx.Err() != nil {
		return nil, status.Error(codes.Internal, "wrong log")
	}
	return &pb.PushLogReply{}, c.logErr
}

func TestSyncSDKPushRecovery(t *testing.T) {
	n := makeNetwork(t).(*net)
	defer n.Close()
	ctx := context.Background()
	info := createThread(t, ctx, n)
	lid := info.Logs[0].ID
	req := &pb.PushRecordRequest{Body: &pb.PushRecordRequest_Body{ThreadID: &pb.ProtoThreadID{ID: info.ID}, LogID: &pb.ProtoPeerID{ID: lid}}, Counter: 3}
	missing := status.Error(codes.FailedPrecondition, pushHistoryRequired)
	offline := status.Error(codes.Unavailable, "offline")
	for _, tc := range []struct {
		name                 string
		first, retry, logErr error
		pushes, logs         int
		want                 codes.Code
	}{
		{"normal", nil, nil, nil, 1, 0, codes.OK},
		{"log", status.Error(codes.NotFound, "log not found"), nil, nil, 2, 1, codes.OK},
		{"history", missing, nil, nil, 2, 1, codes.OK},
		{"still missing", missing, missing, nil, 2, 1, codes.FailedPrecondition},
		{"no ack", missing, offline, nil, 2, 1, codes.Unavailable},
		{"log failed", missing, nil, offline, 1, 1, codes.Unavailable},
		{"offline", offline, nil, nil, 1, 0, codes.Unavailable},
		{"fork", status.Error(codes.FailedPrecondition, "record fork"), nil, nil, 1, 0, codes.FailedPrecondition},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &sdkPushClient{original: req, first: tc.first, retry: tc.retry, logErr: tc.logErr}
			err := n.server.pushWithRecovery(ctx, c, req, info.ID, lid)
			if status.Code(err) != tc.want || c.pushes != tc.pushes || c.logs != tc.logs {
				t.Fatalf("push=%d logs=%d err=%v", c.pushes, c.logs, err)
			}
		})
	}
}

func TestSyncSDKOffsetExchange(t *testing.T) {
	a, b := makeNetwork(t).(*net), makeNetwork(t).(*net)
	defer a.Close()
	defer b.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	info := createThread(t, ctx, a)
	if _, err := b.CreateThread(ctx, info.ID, core.WithThreadKey(info.Key)); err != nil {
		t.Fatal(err)
	}
	body, err := cbornode.WrapObject(map[string]interface{}{"message": "sync"}, mh.SHA2_256, -1)
	if err != nil {
		t.Fatal(err)
	}
	appendRecord := func(n *net) core.ThreadRecord {
		r, err := n.CreateRecord(ctx, info.ID, body)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	first, second, other := appendRecord(a), appendRecord(a), appendRecord(b)
	lid := first.LogID()
	// b has only the first record of a's log and an independent new log.
	lg := info.Logs[0]
	lg.PrivKey = nil
	lg.Managed = false
	lg.Addrs = nil
	if err := b.store.AddLog(info.ID, lg); err != nil {
		t.Fatal(err)
	}
	wire, err := cbor.RecordToProto(ctx, a, first.Value())
	if err != nil {
		t.Fatal(err)
	}
	otherWire, err := cbor.RecordToProto(ctx, a, second.Value())
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*pb.Log_Record){
		func(r *pb.Log_Record) {
			r.EventNode = otherWire.EventNode
			r.HeaderNode = otherWire.HeaderNode
			r.BodyNode = otherWire.BodyNode
		},
		func(r *pb.Log_Record) { r.HeaderNode = otherWire.HeaderNode },
		func(r *pb.Log_Record) { r.BodyNode = otherWire.BodyNode },
	} {
		bad := *wire
		change(&bad)
		if _, err := cbor.RecordFromProto(&bad, info.Key.Service()); err == nil {
			t.Fatal("accepted mismatched blocks")
		}
	}
	rec, err := cbor.RecordFromProto(wire, info.Key.Service())
	if err != nil {
		t.Fatal(err)
	}
	if err := b.putRecords(ctx, info.ID, lid, []core.Record{rec}, 1); err != nil {
		t.Fatal(err)
	}
	pid := b.Host().ID()
	a.Host().Peerstore().AddAddrs(pid, b.Host().Addrs(), peerstore.PermanentAddrTTL)
	offsets := map[peer.ID]thread.Head{lid: {ID: second.Value().Cid(), Counter: 2}}
	page, err := a.server.getRecords(ctx, []peer.ID{pid}, info.ID, offsets, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 1 || len(page[other.LogID()].records) != 1 || !page[other.LogID()].records[0].Cid().Equals(other.Value().Cid()) {
		t.Fatalf("lost independent page: %v", page)
	}
	if h, err := a.currentHead(info.ID, lid); err != nil || !h.ID.Equals(second.Value().Cid()) {
		t.Fatal("head moved")
	}
	// Same counter, unrelated CID. Must fail even if the indexed log contains the peer head.
	offsets[lid] = thread.Head{ID: other.Value().Cid(), Counter: 2}
	if _, err := a.server.getRecords(ctx, []peer.ID{pid}, info.ID, offsets, 10, nil); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("unverified hint accepted: %v", err)
	}
}
