//go:build linux

package guest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/syscode-labs/imp/internal/proto/sandbox"
)

func TestExecWriterText(t *testing.T) {
	ctx, stop := context.WithCancelCause(t.Context())
	defer stop(nil)
	var text string
	w := execWriter{stop: stop, emit: func(frame *pb.ExecResponse) error { text += frame.Stdout; return nil }}
	for _, part := range []string{"a\xf0", "\x9f\x94", "\x8cb"} {
		n, err := w.Write([]byte(part))
		require.NoError(t, err)
		require.Equal(t, len(part), n)
	}
	require.Equal(t, "a🔌b", text)
	require.Empty(t, w.tail)
	_, err := w.Write([]byte{0xff})
	require.Equal(t, codes.DataLoss, status.Code(err))
	require.ErrorIs(t, context.Cause(ctx), err)
}

func TestExecUnaryOutputBound(t *testing.T) {
	t.Setenv(envSandboxControlToken, t.Name())
	s := NewSandboxServer()
	opened, err := s.OpenSession(t.Context(), &pb.OpenSessionRequest{Token: t.Name()})
	require.NoError(t, err)
	require.True(t, opened.ExecStream)
	id := opened.SessionId
	run := func(command string) (*pb.ExecResponse, error) {
		return s.Exec(t.Context(), &pb.ExecRequest{SessionId: id, Command: []string{"sh", "-c", command}})
	}
	response, err := run("head -c 1048576 /dev/zero")
	require.NoError(t, err)
	require.Len(t, response.Stdout, pb.MaxExecOutputBytes)
	_, err = run("head -c 1048576 /dev/zero; printf x >&2")
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	_, err = run("printf '\\342'")
	require.Equal(t, codes.DataLoss, status.Code(err))
}
