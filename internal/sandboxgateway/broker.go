package sandboxgateway

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"

	"google.golang.org/grpc"

	gwpb "github.com/syscode-labs/imp/internal/proto/sandboxgateway"
)

// BrokerSocket lives outside the runtime API and Firecracker socket directories.
const BrokerSocket = "/run/imp/sandbox-broker/guest.sock"

func (s *Server) brokerServer() *grpc.Server {
	gs := grpc.NewServer(grpc.UnaryInterceptor(s.AuthUnary), grpc.StreamInterceptor(s.AuthStream))
	gwpb.RegisterSandboxGatewayServer(gs, s)
	return gs
}

// StartGuestBroker exposes only the typed sandbox operations to the gateway.
// The node runtime remains the sole owner of the guest transport.
func StartGuestBroker(keyFile string, resolve func(string, string, string, string) (string, bool)) (func(), error) {
	if resolve == nil || keyFile == "" {
		return nil, errors.New("guest broker requires identity verification")
	}
	lis, err := listenBroker(BrokerSocket)
	if err != nil {
		return nil, err
	}
	b := Server{keyFile: keyFile, resolve: resolve}
	gs := b.brokerServer()
	go func() { _ = gs.Serve(lis) }()
	return gs.Stop, nil
}

func listenBroker(path string) (net.Listener, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // Match DirectoryOrCreate so the non-root gateway can traverse the mount.
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || stat.Uid != 0 || info.Mode().Perm()&0o022 != 0 {
		return nil, errors.New("unsafe guest broker directory")
	}
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("unexpected file at %s", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	lis, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	// Only the new broker endpoint is group-accessible. Never touch VMM sockets.
	if err = os.Chown(path, 0, 65532); err == nil {
		err = os.Chmod(path, 0o660) //nolint:gosec // dedicated non-root gateway group
	}
	if err != nil {
		_ = lis.Close()
		return nil, err
	}
	return lis, nil
}
