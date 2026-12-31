//go:build linux

package guest

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/test/bufconn"

	pb "github.com/syscode-labs/imp/internal/proto/sandbox"
)

func TestSandboxSessionDisconnect(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	s := NewSandboxServer()
	s.token = t.Name()
	lis := bufconn.Listen(1 << 16)
	// Hold one reply after the guest has created the session. The caller
	// can disconnect without ever learning the ID needed to close it.
	var firstReply atomic.Bool
	lost := make(chan string, 1)
	srv := grpc.NewServer(grpc.StatsHandler(s), grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		resp, err := next(ctx, req)
		if opened, ok := resp.(*pb.OpenSessionResponse); ok && err == nil && !firstReply.Swap(true) {
			lost <- opened.SessionId
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return resp, err
	}))
	pb.RegisterSandboxControlServer(srv, s)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	dial := func() *grpc.ClientConn {
		conn, err := grpc.NewClient("passthrough:///guest", grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }))
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
	first := dial()
	open := &pb.OpenSessionRequest{Token: t.Name()}
	failed := make(chan error, 1)
	go func() {
		_, err := pb.NewSandboxControlClient(first).OpenSession(ctx, open)
		failed <- err
	}()
	var id string
	select {
	case id = <-lost:
	case <-ctx.Done():
		t.Fatal("guest did not open the first session")
	}
	done, err := s.sessionDone(id)
	require.NoError(t, err)
	other := pb.NewSandboxControlClient(dial())
	live, err := other.OpenSession(ctx, open)
	require.NoError(t, err)

	require.NoError(t, first.Close())
	require.Error(t, <-failed)
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("guest retained a session after its connection disappeared")
	}
	require.ErrorIs(t, s.verifySession(id), ErrUnknownSession)
	require.NoError(t, s.verifySession(live.SessionId))
	_, err = other.CloseSession(ctx, &pb.CloseSessionRequest{SessionId: live.SessionId})
	require.NoError(t, err)
	require.ErrorIs(t, s.verifySession(live.SessionId), ErrUnknownSession)
}

func TestSandboxTransportEnd(t *testing.T) {
	s := NewSandboxServer()
	s.token = t.Name()
	ctx := s.TagConn(t.Context(), nil)
	req := &pb.OpenSessionRequest{Token: t.Name()}
	open := func() string {
		resp, err := s.OpenSession(ctx, req)
		require.NoError(t, err)
		return resp.SessionId
	}
	a, b, c := open(), open(), open()
	closeReq := &pb.CloseSessionRequest{SessionId: a}
	_, err := s.CloseSession(ctx, closeReq)
	require.NoError(t, err)
	require.NoError(t, s.verifySession(b))
	s.HandleConn(ctx, &stats.ConnEnd{})
	for _, id := range []string{a, b, c} {
		require.ErrorIs(t, s.verifySession(id), ErrUnknownSession)
	}
	_, err = s.CloseSession(ctx, closeReq)
	require.NoError(t, err)
	_, err = s.OpenSession(ctx, req)
	require.ErrorIs(t, err, context.Canceled)
}
