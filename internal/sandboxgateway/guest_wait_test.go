package sandboxgateway

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	sandboxpb "github.com/syscode-labs/imp/internal/proto/sandbox"
	gwpb "github.com/syscode-labs/imp/internal/proto/sandboxgateway"
)

func waitFixture(t *testing.T) (*Server, context.Context, net.Listener, *gwpb.VMRef) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "imp-wait")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	server, err := NewServer(Options{SocketDir: dir, HMACKey: []byte(testKey)})
	require.NoError(t, err)
	vm := &gwpb.VMRef{Namespace: "ns1", VmName: "vm1"}
	md, ok := metadata.FromOutgoingContext(authed(t.Context(), "uid1", vm.Namespace, vm.VmName))
	require.True(t, ok)
	ctx, err := server.authorize(metadata.NewIncomingContext(t.Context(), md))
	require.NoError(t, err)
	lis, err := net.Listen("unix", VSOCKPath(dir, vm.Namespace, vm.VmName))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lis.Close() })
	return server, ctx, lis, vm
}

type writeGuest struct {
	fakeGuest
	calls atomic.Int32
}

func (g *writeGuest) WriteFile(ctx context.Context, req *sandboxpb.WriteFileRequest) (*sandboxpb.WriteFileResponse, error) {
	g.calls.Add(1)
	// An ambiguous failure after dispatch must never cause the append to be replayed.
	return nil, status.Error(codes.Unavailable, "response lost")
}

func TestGatewayWaitsForBootButNeverReplaysWrite(t *testing.T) {
	server, ctx, lis, vm := waitFixture(t)
	guest := &writeGuest{fakeGuest: fakeGuest{token: GuestToken([]byte(testKey), "uid1", vm.Namespace, vm.VmName)}}
	gs := grpc.NewServer()
	sandboxpb.RegisterSandboxControlServer(gs, guest)
	t.Cleanup(gs.Stop)
	go func() {
		// A booting guest may close the first VSOCK handshake before HTTP/2 is up.
		first, err := lis.Accept()
		if err != nil {
			return
		}
		_, _ = io.ReadFull(first, make([]byte, len("CONNECT 10000\n")))
		_ = first.Close()
		_ = gs.Serve(proxyListener{lis})
	}()
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	_, err := server.WriteFile(ctx, &gwpb.WriteFileRequest{Vm: vm, Path: "/file", Append: true, Content: []byte("x")})
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Equal(t, int32(1), guest.calls.Load())
}

func TestGatewayCanceledConnectionWait(t *testing.T) {
	s, ctx, lis, vm := waitFixture(t)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, maxWaitingRequests+1)
	read := func(ctx context.Context) {
		_, err := s.ReadFile(ctx, &gwpb.ReadFileRequest{Vm: vm, Path: "/file"})
		done <- err
	}
	// Accept connections but withhold the VSOCK handshake until cancellation.
	// Every accepted connection has crossed authentication and reserved a slot.
	require.NoError(t, lis.(*net.UnixListener).SetDeadline(time.Now().Add(guestSetupTimeout)))
	accept := func() {
		conn, err := lis.Accept()
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
	}
	waitCanceled := func() {
		select {
		case err := <-done:
			require.Equal(t, codes.Canceled, status.Code(err))
		case <-time.After(2 * time.Second):
			t.Fatal("canceled guest request remained parked")
		}
	}

	first, leave := context.WithCancel(ctx)
	defer leave()
	go read(first)
	for i := 1; i < maxWaitingRequests; i++ {
		go read(ctx)
	}
	for range maxWaitingRequests {
		accept()
	}
	_, err := s.Stat(ctx, &gwpb.StatRequest{Vm: &gwpb.VMRef{Namespace: "ns1", VmName: "other"}})
	require.Equal(t, codes.PermissionDenied, status.Code(err), "request binding precedes parking")
	_, err = s.WriteFile(ctx, &gwpb.WriteFileRequest{Vm: vm, Path: "/file"})
	require.Equal(t, codes.ResourceExhausted, status.Code(err))

	leave()
	waitCanceled()
	go read(ctx)
	accept()
	cancel()
	for range maxWaitingRequests {
		waitCanceled()
	}
	require.True(t, s.waiting.reserve(maxWaitingBytes))
	s.waiting.release(maxWaitingBytes)
}

func expiringCaller(t *testing.T, s *Server, vm *gwpb.VMRef, expiry time.Time) context.Context {
	t.Helper()
	bearer, err := IssueSession([]byte(testKey), "uid1", vm.Namespace, vm.VmName, expiry)
	require.NoError(t, err)
	md, ok := metadata.FromOutgoingContext(authed(t.Context(), "uid1", vm.Namespace, vm.VmName))
	require.True(t, ok)
	md.Set(metaAuthorization, "Bearer "+bearer)
	ctx, err := s.authorize(metadata.NewIncomingContext(t.Context(), md))
	require.NoError(t, err)
	return ctx
}

func TestGatewayExpiryDuringHandshake(t *testing.T) {
	s, _, _, vm := waitFixture(t)
	expiry := time.Now().Truncate(time.Second).Add(2 * time.Second)
	// The proxy never replies. The grant expires before the caller or setup budget.
	ctx, cancel := context.WithDeadline(expiringCaller(t, s, vm, expiry), expiry.Add(time.Second))
	defer cancel()
	_, err := s.ReadFile(ctx, &gwpb.ReadFileRequest{Vm: vm, Path: "/file"})
	require.Equal(t, codes.Unauthenticated, status.Code(err))
	require.NoError(t, ctx.Err())
	require.ErrorIs(t, err, errGrantExpired)
	require.True(t, s.waiting.reserve(maxWaitingBytes))
	s.waiting.release(maxWaitingBytes)
}

func TestGatewayExpiryDuringSessionSetup(t *testing.T) {
	s, renewed, lis, vm := waitFixture(t)
	expiry := time.Now().Truncate(time.Second).Add(2 * time.Second)
	ctx := expiringCaller(t, s, vm, expiry)

	var opened, closed, writes atomic.Int32
	guest := grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handle grpc.UnaryHandler) (any, error) {
		switch req.(type) {
		case *sandboxpb.OpenSessionRequest:
			if opened.Add(1) == 1 {
				// Complete setup at the caller's actual expiry boundary.
				for time.Now().Before(expiry) {
					select {
					case <-time.After(time.Until(expiry)):
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}
			}
		case *sandboxpb.CloseSessionRequest:
			closed.Add(1)
			return &sandboxpb.CloseSessionResponse{}, nil
		case *sandboxpb.WriteFileRequest:
			writes.Add(1)
		}
		return handle(ctx, req)
	}))
	sandboxpb.RegisterSandboxControlServer(guest, &fakeGuest{token: GuestToken([]byte(testKey), "uid1", vm.Namespace, vm.VmName)})
	t.Cleanup(guest.Stop)
	go func() { _ = guest.Serve(proxyListener{lis}) }()

	req := &gwpb.WriteFileRequest{Vm: vm, Path: "/file", Content: []byte("x"), Append: true}
	_, err := s.WriteFile(ctx, req)
	require.Equal(t, int32(1), opened.Load())
	require.Zero(t, writes.Load(), "expired request reached the guest file handler")
	require.Equal(t, codes.Unauthenticated, status.Code(err))
	require.Equal(t, int32(1), closed.Load())
	require.True(t, s.waiting.reserve(maxWaitingBytes))
	s.waiting.release(maxWaitingBytes)

	_, err = s.WriteFile(renewed, req)
	require.NoError(t, err)
	require.Equal(t, int32(1), writes.Load())
	require.Equal(t, int32(2), closed.Load())
}

func TestGatewaySetupBoundWithoutCallerDeadline(t *testing.T) {
	server, ctx, _, vm := waitFixture(t)
	// The socket accepts connections but never responds to CONNECT.
	_, err := server.ReadFile(ctx, &gwpb.ReadFileRequest{Vm: vm, Path: "/file"})
	require.Equal(t, codes.DeadlineExceeded, status.Code(err))
	require.True(t, server.waiting.reserve(maxWaitingBytes))
	server.waiting.release(maxWaitingBytes)
}

func TestGatewayGuestAccessFailure(t *testing.T) {
	err := guestSetupError(fmt.Errorf("dial unix /private/vm.vsock: %w", os.ErrPermission))
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Contains(t, status.Convert(err).Message(), "socket access denied")
	require.NotContains(t, err.Error(), "/private/")
	require.Equal(t, codes.Unavailable, status.Code(guestSetupError(os.ErrNotExist)))
	require.Equal(t, codes.DeadlineExceeded, status.Code(guestSetupError(context.DeadlineExceeded)))
}

func TestGatewayParkingBoundsAndRecovery(t *testing.T) {
	s, ctx, _, vm := waitFixture(t)
	req := &gwpb.WriteFileRequest{Vm: vm, Content: make([]byte, 1<<20)}
	rest := maxWaitingBytes - proto.Size(req) + 1
	require.True(t, s.waiting.reserve(rest))
	_, err := s.WriteFile(ctx, req)
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	s.waiting.release(rest)
	require.True(t, s.waiting.reserve(maxWaitingBytes))
	s.waiting.release(maxWaitingBytes)
}

func TestGatewayCallerDeadlineReleasesCapacity(t *testing.T) {
	s, ctx, _, vm := waitFixture(t)
	ctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	_, err := s.ReadFile(ctx, &gwpb.ReadFileRequest{Vm: vm, Path: "/test"})
	require.Equal(t, codes.DeadlineExceeded, status.Code(err))
	require.True(t, s.waiting.reserve(maxWaitingBytes))
	s.waiting.release(maxWaitingBytes)
}

func TestGatewayClosesGuestSessionAfterCancellation(t *testing.T) {
	s, ctx, lis, vm := waitFixture(t)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var writes, closed atomic.Int32
	guest := grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handle grpc.UnaryHandler) (any, error) {
		switch msg := req.(type) {
		case *sandboxpb.WriteFileRequest:
			// Cancel only after dispatch. The write must not be retried.
			writes.Add(1)
			cancel()
			<-ctx.Done()
			return nil, ctx.Err()
		case *sandboxpb.CloseSessionRequest:
			if msg.GetSessionId() == "sess-1" {
				closed.Add(1)
			}
			return &sandboxpb.CloseSessionResponse{}, nil
		}
		return handle(ctx, req)
	}))
	sandboxpb.RegisterSandboxControlServer(guest, &fakeGuest{token: GuestToken([]byte(testKey), "uid1", vm.Namespace, vm.VmName)})
	t.Cleanup(guest.Stop)
	go func() { _ = guest.Serve(proxyListener{lis}) }()

	_, err := s.WriteFile(ctx, &gwpb.WriteFileRequest{Vm: vm, Path: "/file", Append: true, Content: []byte("x")})
	require.Equal(t, codes.Canceled, status.Code(err))
	require.Equal(t, int32(1), writes.Load())
	require.Equal(t, int32(1), closed.Load())
}
