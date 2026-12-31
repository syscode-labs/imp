package vsock

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

func TestDialReadyPreservesPermanentError(t *testing.T) {
	for _, want := range []error{os.ErrPermission, os.ErrNotExist, errors.New("malformed CONNECT reply")} {
		var attempts atomic.Int32
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		conn, err := dialReady(ctx, func(context.Context) (net.Conn, error) {
			attempts.Add(1)
			return nil, fmt.Errorf("dial vsock proxy: %w", want)
		})
		cancel()
		if conn != nil || !errors.Is(err, want) || attempts.Load() != 1 {
			t.Fatalf("expected one attempt returning %v, got conn=%v, err=%v, attempts=%d", want, conn != nil, err, attempts.Load())
		}
	}
}
