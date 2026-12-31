package vsock

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestHandshakePreservesGuestBytes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		parts   []string
		wantErr bool
	}{
		{"fragmented reply", []string{"O", "K 4242\n", "data"}, false},
		{"combined reply and payload", []string{"OK 1234\ndata"}, false},
		{"missing port", []string{"OK\n"}, true},
		{"rejected", []string{"ERR\n"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			host, proxy := net.Pipe()
			defer host.Close()
			defer proxy.Close()
			go func() {
				defer proxy.Close()
				request := make([]byte, len("CONNECT 10000\n"))
				if _, err := io.ReadFull(proxy, request); err != nil || string(request) != "CONNECT 10000\n" {
					return
				}
				for _, part := range tc.parts {
					if _, err := io.WriteString(proxy, part); err != nil {
						return
					}
				}
			}()
			conn, err := handshake(ctx, host, 10000)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			data := make([]byte, 4)
			_, err = io.ReadFull(conn, data)
			require.NoError(t, err)
			require.Equal(t, "data", string(data))
		})
	}
}

func TestHandshakeCancelsWithoutReply(t *testing.T) {
	host, proxy := net.Pipe()
	defer host.Close()
	defer proxy.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := handshake(ctx, host, 10000)
		done <- err
	}()
	_, err := io.ReadFull(proxy, make([]byte, len("CONNECT 10000\n")))
	require.NoError(t, err)
	cancel()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(time.Second):
		t.Fatal("proxy wait outlived cancellation")
	}
}
