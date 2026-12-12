package lstoreds

import (
	"testing"
	"time"

	pb "github.com/dcnetio/gothreads-lib/net/pb"
)

func TestAddressExpiryPrecision(t *testing.T) {
	deadline := time.Unix(1700000000, 990000000)
	for _, expires := range []time.Time{deadline, deadline.Add(time.Duration(1<<63 - 1))} {
		var entry, decoded pb.AddrBookRecord_AddrEntry
		setExpiry(&entry, expires)
		data, err := entry.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		if err := decoded.Unmarshal(data); err != nil {
			t.Fatal(err)
		}
		if !expiryOf(&decoded).Equal(expires) || decoded.Expiry != expires.Unix() {
			t.Fatalf("expiry mismatch %v", expiryOf(&decoded))
		}
	}
	legacy := &pb.AddrBookRecord_AddrEntry{Expiry: deadline.Unix()}
	later := new(pb.AddrBookRecord_AddrEntry)
	setExpiry(later, deadline)
	r := &addrsRecord{AddrBookRecord: &pb.AddrBookRecord{Addrs: []*pb.AddrBookRecord_AddrEntry{later, legacy}}, dirty: true}
	r.cleanAt(deadline.Add(-time.Millisecond))
	if len(r.Addrs) != 1 || r.Addrs[0] != later {
		t.Fatal("fractional TTL lost or legacy address retained")
	}
	r.cleanAt(deadline)
	if len(r.Addrs) != 0 {
		t.Fatal("address retained past deadline")
	}
}
