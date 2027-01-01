package sandboxgateway

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	sandboxpb "github.com/syscode-labs/imp/internal/proto/sandbox"
	gwpb "github.com/syscode-labs/imp/internal/proto/sandboxgateway"
)

const testKey = "unit-test-key"

func TestAuthorize_missingAndBadMetadata(t *testing.T) {
	s, err := NewServer(Options{SocketDir: t.TempDir(), HMACKey: []byte(testKey)})
	require.NoError(t, err)

	_, err = s.authorize(context.Background())
	assert.Equal(t, codes.Unauthenticated, status.Code(err))

	md := metadata.Pairs(metaSandboxUID, "uid1")
	_, err = s.authorize(metadata.NewIncomingContext(context.Background(), md))
	assert.Equal(t, codes.Unauthenticated, status.Code(err))

	md = metadata.Join(metadata.Pairs(metaSandboxUID, "uid1"), metadata.Pairs(metaAuthorization, "Basic abc"))
	_, err = s.authorize(metadata.NewIncomingContext(context.Background(), md))
	assert.Equal(t, codes.Unauthenticated, status.Code(err))

	md = metadata.Join(
		metadata.Pairs(metaSandboxUID, "uid1", metaSandboxNS, "ns1", metaSandboxVMName, "vm1"),
		metadata.Pairs(metaAuthorization, "Bearer "+Token([]byte(testKey), "uid1", "ns1", "vm1")))
	_, err = s.authorize(metadata.NewIncomingContext(context.Background(), md))
	assert.NoError(t, err)

	md = metadata.Join(
		metadata.Pairs(metaSandboxUID, "uid1", metaSandboxNS, "ns1", metaSandboxVMName, "vm1"),
		metadata.Pairs(metaAuthorization, "Bearer "+Token([]byte(testKey), "uid2", "ns1", "vm1")))
	_, err = s.authorize(metadata.NewIncomingContext(context.Background(), md))
	assert.Equal(t, codes.Unauthenticated, status.Code(err))
}

// fakeGuest is a minimal guest SandboxControl server for proxy tests.
type guestListener struct {
	net.Listener
	connections *atomic.Int32
}

func (l guestListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err == nil {
		l.connections.Add(1)
	}
	return conn, err
}

type fakeGuest struct {
	connections atomic.Int32
	sandboxpb.UnimplementedSandboxControlServer
	token   string
	gotPath string
}

func (f *fakeGuest) OpenSession(_ context.Context, r *sandboxpb.OpenSessionRequest) (*sandboxpb.OpenSessionResponse, error) {
	if r.Token != f.token {
		return nil, status.Error(codes.Unauthenticated, "bad guest token")
	}
	return &sandboxpb.OpenSessionResponse{SessionId: "sess-1"}, nil
}

func (f *fakeGuest) ReadFile(_ context.Context, r *sandboxpb.ReadFileRequest) (*sandboxpb.ReadFileResponse, error) {
	f.gotPath = r.Path
	return &sandboxpb.ReadFileResponse{Content: []byte("data"), Size: 4}, nil
}

func (f *fakeGuest) Exec(_ context.Context, r *sandboxpb.ExecRequest) (*sandboxpb.ExecResponse, error) {
	return &sandboxpb.ExecResponse{ExitCode: 3, Stdout: "out", Stderr: "err"}, nil
}

func (f *fakeGuest) WriteFile(_ context.Context, r *sandboxpb.WriteFileRequest) (*sandboxpb.WriteFileResponse, error) {
	return &sandboxpb.WriteFileResponse{BytesWritten: int64(len(r.GetContent()))}, nil
}

// startStack wires gateway→fake guest over a real unix socket pair and
// returns a client plus cleanup.
func startStack(t *testing.T, guest *fakeGuest) gwpb.SandboxGatewayClient {
	t.Helper()
	// Short base dir: macOS rejects unix sockets whose full path exceeds
	// 104 chars, and testing.T temp dirs are long.
	socketDir, err := os.MkdirTemp("/tmp", "sbxgw")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(socketDir) })
	vmSocket := VSOCKPath(socketDir, "ns1", "vm1")

	unixLis, err := net.Listen("unix", vmSocket)
	guestLis := proxyListener{unixLis}
	require.NoError(t, err)
	t.Cleanup(func() { _ = guestLis.Close() })
	gs := grpc.NewServer()
	sandboxpb.RegisterSandboxControlServer(gs, guest)
	go func() { _ = gs.Serve(guestListener{guestLis, &guest.connections}) }()

	srv, err := NewServer(Options{SocketDir: socketDir, HMACKey: []byte(testKey)})
	require.NoError(t, err)

	return gatewayClient(t, srv)
}

func gatewayClient(t *testing.T, srv *Server) gwpb.SandboxGatewayClient {
	t.Helper()
	bufLis := bufconn.Listen(1 << 20)
	gw := grpc.NewServer(
		grpc.ChainUnaryInterceptor(srv.AuthUnary),
		grpc.ChainStreamInterceptor(srv.AuthStream),
	)
	gwpb.RegisterSandboxGatewayServer(gw, srv)
	go func() { _ = gw.Serve(bufLis) }()
	t.Cleanup(gw.Stop)

	gwTarget := fmt.Sprintf("passthrough:///bufnet-%p", bufLis)
	conn, err := grpc.NewClient(gwTarget,
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return bufLis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return gwpb.NewSandboxGatewayClient(conn)
}

func authed(ctx context.Context, uid, namespace, vmName string) context.Context {
	// Outgoing: client-sent metadata. Incoming-context metadata is a
	// server-side concept and never leaves the process.
	return metadata.AppendToOutgoingContext(ctx,
		metaSandboxUID, uid,
		metaSandboxNS, namespace,
		metaSandboxVMName, vmName,
		metaAuthorization, "Bearer "+Token([]byte(testKey), uid, namespace, vmName))
}

func TestGateway_endToEndExecAndFiles(t *testing.T) {
	guest := &fakeGuest{token: GuestToken([]byte(testKey), "uid1", "ns1", "vm1")}
	client := startStack(t, guest)
	ctx := authed(context.Background(), "uid1", "ns1", "vm1")

	stream, err := client.Exec(ctx, &gwpb.ExecRequest{
		Vm:      &gwpb.VMRef{Namespace: "ns1", VmName: "vm1"},
		Command: []string{"echo", "hi"},
	})
	require.NoError(t, err)

	var frames []*gwpb.ExecFrame
	for {
		fr, err := stream.Recv()
		if err != nil {
			break
		}
		frames = append(frames, fr)
	}
	require.Len(t, frames, 3)
	assert.Equal(t, "out", frames[0].GetStdout())
	assert.Equal(t, "err", frames[1].GetStderr())
	assert.True(t, frames[2].GetFinal())
	assert.Equal(t, int32(3), frames[2].GetExitCode())

	w, err := client.WriteFile(ctx, &gwpb.WriteFileRequest{
		Vm: &gwpb.VMRef{Namespace: "ns1", VmName: "vm1"}, Path: "/tmp/x", Content: []byte("abc"),
	})
	require.NoError(t, err)
	assert.Equal(t, int64(3), w.GetBytesWritten())
	assert.Positive(t, guest.connections.Load())
}

func TestGateway_unauthenticatedRejectedBeforeGuest(t *testing.T) {
	client := startStack(t, &fakeGuest{token: "guest-secret"})

	_, err := client.ReadFile(context.Background(), &gwpb.ReadFileRequest{
		Vm: &gwpb.VMRef{Namespace: "ns1", VmName: "vm1"}, Path: "/etc/passwd",
	})
	assert.Equal(t, codes.Unauthenticated, status.Code(err))

	// Valid-format token bound to a different uid: mismatch.
	bad := metadata.AppendToOutgoingContext(context.Background(),
		metaSandboxUID, "someone-else",
		metaSandboxNS, "ns1",
		metaSandboxVMName, "vm1",
		metaAuthorization, "Bearer "+Token([]byte(testKey), "uid1", "ns1", "vm1"))
	_, err = client.ReadFile(bad, &gwpb.ReadFileRequest{
		Vm: &gwpb.VMRef{Namespace: "ns1", VmName: "vm1"}, Path: "/etc/passwd",
	})
	assert.Equal(t, codes.Unauthenticated, status.Code(err))
}

func TestGateway_crossSandboxVMRefRejected(t *testing.T) {
	guest := &fakeGuest{token: "unused"}
	client := startStack(t, guest)
	// Target the live guest socket, changing only one signed field at a time.
	victim := &gwpb.VMRef{Namespace: "ns1", VmName: "vm1"}
	for _, tc := range []struct{ name, namespace, vm string }{
		{"other namespace", "ns2", "vm1"},
		{"other VM", "ns1", "vm2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := authed(t.Context(), "uid-a", tc.namespace, tc.vm)
			denied := func(method string, err error) {
				t.Helper()
				assert.Equal(t, codes.PermissionDenied, status.Code(err), method)
				require.Zero(t, guest.connections.Load(), "%s opened a guest socket", method)
			}

			stream, err := client.Exec(ctx, &gwpb.ExecRequest{Vm: victim, Command: []string{"id"}})
			require.NoError(t, err)
			_, err = stream.Recv()
			denied("Exec", err)
			_, err = client.ReadFile(ctx, &gwpb.ReadFileRequest{Vm: victim, Path: "/tmp/x"})
			denied("ReadFile", err)
			_, err = client.WriteFile(ctx, &gwpb.WriteFileRequest{Vm: victim, Path: "/tmp/x", Content: []byte("x")})
			denied("WriteFile", err)
			_, err = client.ListDir(ctx, &gwpb.ListDirRequest{Vm: victim, Path: "/tmp"})
			denied("ListDir", err)
			_, err = client.Stat(ctx, &gwpb.StatRequest{Vm: victim, Path: "/tmp/x"})
			denied("Stat", err)
			_, err = client.Remove(ctx, &gwpb.RemoveRequest{Vm: victim, Path: "/tmp/x"})
			denied("Remove", err)
		})
	}
}

func TestGateway_guestSocketAbsent(t *testing.T) {
	client := startStack(t, &fakeGuest{token: "unused"})
	ctx := authed(context.Background(), "uid1", "ns1", "ghost")

	_, err := client.ReadFile(ctx, &gwpb.ReadFileRequest{
		Vm: &gwpb.VMRef{Namespace: "ns1", VmName: "ghost"}, Path: "/x",
	})
	assert.Equal(t, codes.Unavailable, status.Code(err))
}

func TestVSOCKPath_matchesAgentConvention(t *testing.T) {
	// The agent writes <SocketDir>/<ns>-<name>.sock with .vsock sibling.
	dir := t.TempDir()
	p := VSOCKPath(dir, "team-a", "sb1")
	assert.Equal(t, filepath.Join(dir, "team-a-sb1.vsock"), p)
	_, err := os.Stat(p)
	assert.Error(t, err, fmt.Sprintf("socket %s must not pre-exist", p))
}

func TestGateway_healthAndReflectionAuthGated(t *testing.T) {
	srv, err := NewServer(Options{SocketDir: t.TempDir(), HMACKey: []byte(testKey)})
	require.NoError(t, err)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	gs := grpc.NewServer(
		grpc.ChainUnaryInterceptor(srv.AuthUnary),
		grpc.ChainStreamInterceptor(srv.AuthStream),
	)
	gwpb.RegisterSandboxGatewayServer(gs, srv)
	// Mirror ListenAndServe: health/reflection registered server-level, so
	// the auth interceptor must be what gates them.
	grpc_health_v1.RegisterHealthServer(gs, health.NewServer())
	reflection.Register(gs)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	conn, err := grpc.NewClient(lis.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	// Health is a registered server-level service; the auth interceptor is
	// server-scoped, so it must be gated exactly like gateway RPCs.
	hc := grpc_health_v1.NewHealthClient(conn)
	_, err = hc.Check(context.Background(), &grpc_health_v1.HealthCheckRequest{})
	assert.Equal(t, codes.Unauthenticated, status.Code(err))
}

// proxyListener requires the same handshake as the Firecracker host socket
// before handing the stream to the fake guest service.
type proxyListener struct{ net.Listener }

func (l proxyListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if err = conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		_ = conn.Close()
		return nil, err
	}
	const req = "CONNECT 10000\n"
	buf := make([]byte, len(req))
	if _, err = io.ReadFull(conn, buf); err != nil || string(buf) != req {
		_ = conn.Close()
		return nil, fmt.Errorf("expected Firecracker CONNECT on the guest control port")
	}
	if _, err = io.WriteString(conn, "OK 40792\n"); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err = conn.SetDeadline(time.Time{}); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}
