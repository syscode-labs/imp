//go:build linux

package guest

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/syscode-labs/imp/internal/proto/sandbox"
)

// Keep the transport open and the process idle after the session closes.
type idleTerminal struct {
	pb.SandboxControl_TerminalServer
	ctx    context.Context
	start  *pb.TerminalRequest
	server *SandboxServer
	id     string
}

func (s *idleTerminal) Context() context.Context { return s.ctx }
func (s *idleTerminal) Recv() (*pb.TerminalRequest, error) {
	if s.start != nil {
		first := s.start
		s.start = nil
		return first, nil
	}
	<-s.ctx.Done()
	return nil, s.ctx.Err()
}

func (s *idleTerminal) Send(*pb.TerminalFrame) error {
	_, err := s.server.CloseSession(s.ctx, &pb.CloseSessionRequest{SessionId: s.id})
	return err
}

func TestTerminalStopsWhenSessionCloses(t *testing.T) {
	t.Setenv(envSandboxControlToken, t.Name())
	server := NewSandboxServer()
	opened, err := server.OpenSession(t.Context(), &pb.OpenSessionRequest{Token: t.Name()})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	stream := &idleTerminal{ctx: ctx, server: server, id: opened.SessionId, start: &pb.TerminalRequest{
		SessionId: opened.SessionId, Command: []string{"sh", "-c", "echo ready; read -r answer"}, Rows: 24, Cols: 80,
	}}
	err = server.Terminal(stream)
	require.Equal(t, codes.Unauthenticated, status.Code(err), "%v", err)
	require.NoError(t, ctx.Err())
}
