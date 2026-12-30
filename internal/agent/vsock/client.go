// Package vsock provides a gRPC dialer over Firecracker's VSOCK Unix socket proxy.
package vsock

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"syscall"

	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
)

// Dial connects to a guest VM's gRPC server via Firecracker's VSOCK Unix socket proxy.
// sockPath is the path to the Firecracker VSOCK Unix socket (e.g. /run/imp/sockets/vmname.vsock).
// port is the guest VSOCK port (e.g. 10000).
func Dial(ctx context.Context, sockPath string, port uint32) (*grpc.ClientConn, error) {
	return grpc.NewClient("passthrough:///vsock",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return dialVSOCK(ctx, sockPath, port)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
}

// DialReady waits for HTTP/2 readiness before the caller sends any guest RPC.
// The caller must bound the wait. gRPC handles backoff during guest startup.
func DialReady(ctx context.Context, sockPath string, port uint32) (*grpc.ClientConn, error) {
	return dialReady(ctx, func(attempt context.Context) (net.Conn, error) {
		return dialVSOCK(attempt, sockPath, port)
	})
}

func dialReady(ctx context.Context, dial func(context.Context) (net.Conn, error)) (*grpc.ClientConn, error) {
	wait, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	conn, err := grpc.NewClient("passthrough:///vsock",
		grpc.WithContextDialer(func(attempt context.Context, _ string) (net.Conn, error) {
			stream, err := dial(attempt)
			// Keep the original cause before gRPC flattens transport errors.
			// Only retry a proxy that's still booting or closed the handshake.
			if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) &&
				!errors.Is(err, syscall.ECONNRESET) && !errors.Is(err, syscall.ECONNREFUSED) && !errors.Is(err, syscall.EPIPE) {
				stop(err)
			}
			return stream, err
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		return nil, err
	}
	for wait.Err() == nil {
		state := conn.GetState()
		switch state {
		case connectivity.Ready:
			return conn, nil
		case connectivity.Idle:
			conn.Connect()
		case connectivity.Shutdown:
			stop(net.ErrClosed)
		}
		conn.WaitForStateChange(wait, state)
	}
	_ = conn.Close()
	return nil, context.Cause(wait)
}

// dialVSOCK connects to the Firecracker VSOCK proxy Unix socket and performs
// the CONNECT handshake to reach the guest on the given port.
func dialVSOCK(ctx context.Context, sockPath string, port uint32) (net.Conn, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", sockPath)
	if err != nil {
		return nil, fmt.Errorf("dial vsock proxy %s: %w", sockPath, err)
	}

	stream, err := handshake(ctx, conn, port)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return stream, nil
}

// The proxy reply may be split across reads or share a read with the
// first HTTP/2 frame. Keep any buffered guest bytes for the gRPC transport.
type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(b []byte) (int, error) { return c.reader.Read(b) }

func handshake(ctx context.Context, conn net.Conn, port uint32) (net.Conn, error) {
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if _, err := fmt.Fprintf(conn, "CONNECT %d\n", port); err != nil {
		return nil, fmt.Errorf("vsock CONNECT: %w", err)
	}
	reader := bufio.NewReaderSize(conn, 64)
	line, err := reader.ReadSlice('\n')
	if err != nil {
		return nil, fmt.Errorf("vsock read response: %w", err)
	}
	// Firecracker returns the host-side port, which can differ from port.
	peer, ok := strings.CutPrefix(string(line[:len(line)-1]), "OK ")
	if !ok {
		return nil, fmt.Errorf("vsock proxy rejected connection")
	}
	if _, err := strconv.ParseUint(peer, 10, 32); err != nil {
		return nil, fmt.Errorf("invalid vsock proxy port")
	}
	return &bufferedConn{Conn: conn, reader: reader}, nil
}
