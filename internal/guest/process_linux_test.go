//go:build linux

package guest

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/syscode-labs/imp/internal/proto/sandbox"
)

type processOwner struct {
	pb.SandboxControl_RunProcessServer
	ctx     context.Context
	onStart func(*pb.ProcessEvent) error
}

func (o processOwner) Context() context.Context          { return o.ctx }
func (o processOwner) Send(event *pb.ProcessEvent) error { return o.onStart(event) }

func TestProcessRetiresAfterFailureOrSessionClose(t *testing.T) {
	t.Setenv(envSandboxControlToken, t.Name())
	s := NewSandboxServer()
	session, err := s.OpenSession(t.Context(), &pb.OpenSessionRequest{Token: t.Name()})
	require.NoError(t, err)
	req := &pb.ExecRequest{SessionId: session.SessionId, Command: []string{"/missing-command"}, TimeoutSeconds: 5}
	lost := errors.New("start reply lost")
	owner := processOwner{ctx: t.Context(), onStart: func(*pb.ProcessEvent) error { return lost }}
	require.Equal(t, codes.FailedPrecondition, status.Code(s.RunProcess(req, owner)))
	require.Empty(t, s.processes)
	req.Command = []string{"sleep", "60"}
	require.ErrorIs(t, s.RunProcess(req, owner), lost)
	require.Empty(t, s.processes)

	owner.onStart = func(start *pb.ProcessEvent) error {
		require.False(t, start.Final)
		_, err := s.CancelProcess(t.Context(), &pb.CancelProcessRequest{SessionId: "unknown", Handle: start.Handle})
		require.ErrorIs(t, err, ErrUnknownSession)
		canceled, stop := context.WithCancel(t.Context())
		stop()
		_, err = s.CancelProcess(canceled, &pb.CancelProcessRequest{SessionId: req.SessionId, Handle: start.Handle})
		require.ErrorIs(t, err, context.Canceled)
		_, err = s.CloseSession(t.Context(), &pb.CloseSessionRequest{SessionId: req.SessionId})
		return err
	}
	require.Equal(t, codes.Unauthenticated, status.Code(s.RunProcess(req, owner)))
	require.Empty(t, s.processes)
	require.ErrorIs(t, s.RunProcess(req, owner), ErrUnknownSession)
}

func TestProcessLimit(t *testing.T) {
	t.Setenv(envSandboxControlToken, t.Name())
	s := NewSandboxServer()
	session, err := s.OpenSession(t.Context(), &pb.OpenSessionRequest{Token: t.Name()})
	require.NoError(t, err)
	for i := range maxProcesses {
		s.processes[strconv.Itoa(i)] = nil
	}
	owner := processOwner{ctx: t.Context()}
	req := &pb.ExecRequest{SessionId: session.SessionId, Command: []string{"true"}}
	require.Equal(t, codes.ResourceExhausted, status.Code(s.RunProcess(req, owner)))
	require.Len(t, s.processes, maxProcesses)
}
