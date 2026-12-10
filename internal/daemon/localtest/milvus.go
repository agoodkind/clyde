package localtest

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/milvus-io/milvus-proto/go-api/v3/milvuspb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type rejectingMilvusServer struct {
	milvuspb.UnimplementedMilvusServiceServer
}

func (rejectingMilvusServer) Connect(
	context.Context,
	*milvuspb.ConnectRequest,
) (*milvuspb.ConnectResponse, error) {
	return nil, status.Error(codes.PermissionDenied, "fixture rejected the Milvus connection")
}

// RejectMilvusConnections starts a loopback Milvus server that rejects Connect.
//
// Tests can exercise daemon fallback without waiting for the SDK dial deadline.
//
// Set the fixture's Milvus address with:
//
//	address := localtest.RejectMilvusConnections(t)
//	daemonConfig := fmt.Sprintf("[conversation.milvus]\naddress = %q\n", address)
func RejectMilvusConnections(t *testing.T) string {
	t.Helper()
	var config net.ListenConfig
	listener, err := config.Listen(t.Context(), "tcp", "[::1]:0")
	if err != nil {
		t.Fatalf("listen for fixture Milvus connections: %v", err)
	}

	server := grpc.NewServer()
	var rejectingServer rejectingMilvusServer
	milvuspb.RegisterMilvusServiceServer(server, rejectingServer)
	done := make(chan error, 1)
	go func() {
		defer close(done)
		defer func() {
			if recovered := recover(); recovered != nil {
				t.Errorf("fixture Milvus server panicked: %v", recovered)
			}
		}()
		done <- server.Serve(listener)
	}()
	t.Cleanup(func() {
		server.Stop()
		if err := <-done; err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			t.Errorf("serve fixture Milvus connections: %v", err)
		}
	})

	return listener.Addr().String()
}
