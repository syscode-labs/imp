package sandboxgateway

import (
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	sandboxpb "github.com/syscode-labs/imp/internal/proto/sandbox"
	gwpb "github.com/syscode-labs/imp/internal/proto/sandboxgateway"
)

func TestBrokerRechecksTargetAndKey(t *testing.T) {
	_, _, guestSocket, vm := waitFixture(t)
	key := make([]byte, 32)
	guest := &fakeGuest{token: GuestToken(key, "uid1", "ns1", "vm1")}
	gs := grpc.NewServer()
	sandboxpb.RegisterSandboxControlServer(gs, guest)
	go func() { _ = gs.Serve(guestListener{proxyListener{guestSocket}, &guest.connections}) }()
	t.Cleanup(gs.Stop)
	dir := filepath.Dir(guestSocket.Addr().String())
	endpoint := filepath.Join(dir, "guest.sock")
	lis, err := net.Listen("unix", endpoint)
	require.NoError(t, err)
	var lookups atomic.Int32
	var changeAt atomic.Int32
	b := Server{keyFile: filepath.Join(dir, "key"), resolve: func(uid, ns, name, vmUID string) (string, bool) {
		n := lookups.Add(1)
		if uid != "uid1" || ns != "ns1" || name != "vm1" || vmUID != "test-vm" || n == changeAt.Load() {
			return "", false
		}
		return guestSocket.Addr().String(), true
	}}
	srv := b.brokerServer()
	require.Len(t, srv.GetServiceInfo(), 1)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	cc, err := grpc.NewClient("unix://"+endpoint, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = cc.Close() })
	client := gwpb.NewSandboxGatewayClient(cc)
	req := &gwpb.ReadFileRequest{Vm: vm, Path: "/file"}
	ctx := relayCtx(t)
	_, err = client.ReadFile(ctx, req)
	require.Equal(t, codes.Unauthenticated, status.Code(err))
	md, _ := metadata.FromOutgoingContext(authed(ctx, "uid1", "ns1", "vm1"))
	md.Set(metaAuthorization, bearerPrefix+Token(key, "uid1", "ns1", "vm1"))
	valid := metadata.NewOutgoingContext(ctx, md)
	_, err = client.ReadFile(valid, req)
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.NoError(t, os.WriteFile(b.keyFile, key, 0o600))
	_, err = client.ReadFile(authed(ctx, "uid1", "ns1", "vm1"), req)
	require.Equal(t, codes.Unauthenticated, status.Code(err))
	require.Zero(t, lookups.Load())
	resp, err := client.ReadFile(valid, req)
	require.NoError(t, err)
	require.Equal(t, "data", string(resp.Content))
	require.Equal(t, int32(3), lookups.Load())
	// A replacement after opening the session must prevent dispatch.
	changeAt.Store(lookups.Load() + 3)
	_, err = client.WriteFile(valid, &gwpb.WriteFileRequest{Vm: vm, Path: "/never", Content: []byte("x")})
	require.Equal(t, codes.Unavailable, status.Code(err))
	rotated := make([]byte, 32)
	rotated[0] = 1
	require.NoError(t, os.WriteFile(b.keyFile, rotated, 0o600))
	_, err = client.ReadFile(valid, req)
	require.Equal(t, codes.Unauthenticated, status.Code(err))
	require.NoError(t, os.Remove(b.keyFile))
	_, err = client.ReadFile(valid, req)
	require.Equal(t, codes.Unavailable, status.Code(err))
}

func TestBrokerDoesNotReplaceRegularFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "guest.sock")
	require.NoError(t, os.WriteFile(path, []byte("keep"), 0o600))
	_, err := listenBroker(path)
	require.Error(t, err)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "keep", string(data))
}
