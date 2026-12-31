//go:build linux

package guest

import (
	"context"

	"google.golang.org/grpc/stats"
)

type guestSession struct {
	done  chan struct{}
	owner *sessionConnection
}

type sessionConnectionKey struct{}

// SandboxServer.mu guards both indexes. A nil map marks a closed connection
// so an OpenSession handler finishing after ConnEnd cannot leak a session.
type sessionConnection struct {
	ids map[string]struct{}
}

// TagConn gives every RPC on this transport the same session owner.
func (s *SandboxServer) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context {
	if !s.Enabled() {
		return ctx
	}
	return context.WithValue(ctx, sessionConnectionKey{}, &sessionConnection{ids: make(map[string]struct{})})
}

// HandleConn retires sessions even if the client never received their IDs.
func (s *SandboxServer) HandleConn(ctx context.Context, event stats.ConnStats) {
	if _, ok := event.(*stats.ConnEnd); !ok {
		return
	}
	owner, _ := ctx.Value(sessionConnectionKey{}).(*sessionConnection)
	if owner == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id := range owner.ids {
		s.closeSessionLocked(id)
	}
	owner.ids = nil
}

// A session spans multiple RPCs. Completing one does not end the session.
func (*SandboxServer) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context {
	return ctx
}

func (*SandboxServer) HandleRPC(context.Context, stats.RPCStats) {}
