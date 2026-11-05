//go:build badger_service_integration

package badger

import (
	"errors"

	protocol "github.com/dcnetio/badger-rpc-protocol"
	pb "github.com/dcnetio/badger-rpc-protocol/gen/go/badgerrpc/v1"
	"google.golang.org/grpc"
)

// NewDatastoreWithTestSession connects the official client data plane to an
// already established test session. It is unavailable in production builds.
func NewDatastoreWithTestSession(conn *grpc.ClientConn, sessionID string, sessionKey []byte) (*Datastore, error) {
	if conn == nil || sessionID == "" {
		return nil, errors.New("test connection and session ID are required")
	}
	aead, err := protocol.NewAEAD(sessionKey)
	if err != nil {
		return nil, err
	}
	return &Datastore{
		remote: &remoteClient{
			conn:      conn,
			client:    pb.NewDatastoreClient(conn),
			sessionID: sessionID,
			aead:      aead,
		},
		closing: make(chan struct{}),
	}, nil
}
