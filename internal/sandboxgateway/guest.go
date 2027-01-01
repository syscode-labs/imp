package sandboxgateway

import (
	"context"
	"errors"
	"os"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/syscode-labs/imp/internal/agent/vsock"
	sandboxpb "github.com/syscode-labs/imp/internal/proto/sandbox"
)

// execTimeout caps handler-side guest work so wedged guests free the
// gateway's workers instead of accumulating them. Handlers derive their
// own context deadlines from it.
const execTimeout = 60 * time.Second

// Only the transport handshake is retried. Never replay a guest operation.
const (
	maxWaitingRequests = 32
	maxWaitingBytes    = 8 << 20
	guestSetupTimeout  = 5 * time.Second
)

var errGrantExpired = status.Error(codes.Unauthenticated, "sandbox session expired")

type guestWaits struct {
	mu           sync.Mutex
	count, bytes int
}

func (w *guestWaits) reserve(size int) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.count >= maxWaitingRequests || size > maxWaitingBytes-w.bytes {
		return false
	}
	w.count++
	w.bytes += size
	return true
}

func (w *guestWaits) release(size int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.count--
	w.bytes -= size
}

// Keep filesystem paths and raw transport errors off the public RPC.
func guestSetupError(err error) error {
	switch {
	case errors.Is(err, errGrantExpired):
		return errGrantExpired
	case errors.Is(err, context.Canceled), status.Code(err) == codes.Canceled:
		return status.Error(codes.Canceled, "guest setup canceled")
	case errors.Is(err, context.DeadlineExceeded), status.Code(err) == codes.DeadlineExceeded:
		return status.Error(codes.DeadlineExceeded, "guest setup timed out")
	case errors.Is(err, os.ErrPermission):
		return status.Error(codes.FailedPrecondition, "gateway guest socket access denied")
	default:
		return status.Error(codes.Unavailable, "guest transport unavailable")
	}
}

// connectGuest runs only after the caller's VMRef is authorized. The outer
// operation owns the connection after a successful session handoff.
func (s *Server) connectGuest(ctx context.Context, socket string, req proto.Message) (*grpc.ClientConn, *sandboxpb.OpenSessionResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, guestSetupError(err)
	}
	p, ok := principalFromContext(ctx)
	if !ok {
		return nil, nil, status.Error(codes.Unauthenticated, "missing authenticated sandbox identity")
	}
	if socket == "" {
		return nil, nil, status.Error(codes.Unavailable, "sandbox guest unavailable")
	}
	size := proto.Size(req)
	if !s.waiting.reserve(size) {
		return nil, nil, status.Error(codes.ResourceExhausted, "gateway guest wait limit reached")
	}
	defer s.waiting.release(size)
	setup, cancel := context.WithTimeout(ctx, guestSetupTimeout)
	defer cancel()
	// Stop waiting for the transport when the grant expires.
	// Keep the setup budget for retrieving and closing a late session ID.
	dial, stop := context.WithDeadlineCause(setup, p.expires, errGrantExpired)
	conn, err := vsock.DialReady(dial, socket, 10000)
	stop()
	if err != nil {
		return nil, nil, guestSetupError(err)
	}
	// A credential can expire while the guest boots.
	if _, err = s.authorize(setup); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	guest := sandboxpb.NewSandboxControlClient(conn)
	session, err := openGuestSession(setup, guest, p.control)
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	// The guest can finish opening a session after the caller's grant expires.
	// Release that session before returning without dispatching the operation.
	if _, err = s.authorize(setup); err != nil {
		closeGuestSession(setup, guest, session.GetSessionId())
		_ = conn.Close()
		return nil, nil, err
	}
	return conn, session, nil
}

// openGuestSession exchanges the shared guest token for a session handle.
func openGuestSession(ctx context.Context, c sandboxpb.SandboxControlClient, guestToken string) (*sandboxpb.OpenSessionResponse, error) {
	resp, err := c.OpenSession(ctx, &sandboxpb.OpenSessionRequest{Token: guestToken})
	if err != nil {
		switch status.Code(err) {
		case codes.Unavailable, codes.Canceled, codes.DeadlineExceeded:
			return nil, guestSetupError(err)
		default:
			return nil, status.Error(codes.FailedPrecondition, "guest control session rejected")
		}
	}
	if resp.GetSessionId() == "" {
		return nil, status.Error(codes.FailedPrecondition, "guest returned empty session")
	}
	return resp, nil
}

// Keep cleanup bounded even when the caller has already canceled. Only the
// close may outlive the request, never the guest operation.
func closeGuestSession(ctx context.Context, c sandboxpb.SandboxControlClient, sessionID string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	_, _ = c.CloseSession(ctx, &sandboxpb.CloseSessionRequest{SessionId: sessionID}) //nolint:errcheck
}
