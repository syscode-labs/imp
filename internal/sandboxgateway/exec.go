package sandboxgateway

import (
	"context"
	"errors"
	"io"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	sandboxpb "github.com/syscode-labs/imp/internal/proto/sandbox"
	gwpb "github.com/syscode-labs/imp/internal/proto/sandboxgateway"
)

// Exec negotiates the guest RPC before dispatch. Never repeat a command
// after a failed stream, even if the guest sent no output.
func (s *Server) Exec(req *gwpb.ExecRequest, stream gwpb.SandboxGateway_ExecServer) error {
	socket, err := s.requireVM(stream.Context(), req.GetVm())
	if err != nil {
		return err
	}
	if len(req.GetCommand()) == 0 {
		return status.Error(codes.InvalidArgument, "command is required")
	}
	timeout := time.Duration(req.GetTimeoutSeconds()) * time.Second
	if timeout <= 0 || timeout > execTimeout {
		timeout = execTimeout
	}
	ctx, cancel := context.WithTimeout(stream.Context(), timeout)
	defer cancel()
	return s.withSession(ctx, socket, req, func(ctx context.Context, c sandboxpb.SandboxControlClient, session *sandboxpb.OpenSessionResponse) error {
		command := &sandboxpb.ExecRequest{SessionId: session.GetSessionId(), Command: req.GetCommand(), TimeoutSeconds: int32(timeout.Seconds())}
		var output sandboxpb.SandboxControl_ExecStreamClient
		if session.GetExecStream() {
			output, err = c.ExecStream(ctx, command)
			if err != nil {
				return err
			}
		}
		remaining := sandboxpb.MaxExecOutputBytes
		for {
			var resp *sandboxpb.ExecResponse
			if output == nil {
				resp, err = c.Exec(ctx, command)
			} else {
				resp, err = output.Recv()
				if errors.Is(err, io.EOF) {
					return status.Error(codes.DataLoss, "guest stream ended without exit status")
				}
			}
			if err != nil {
				return err
			}
			remaining -= len(resp.GetStdout()) + len(resp.GetStderr())
			if remaining < 0 {
				return status.Error(codes.ResourceExhausted, "command output exceeds 1 MiB")
			}
			if out := resp.GetStdout(); out != "" {
				if err := stream.Send(&gwpb.ExecFrame{Payload: &gwpb.ExecFrame_Stdout{Stdout: out}}); err != nil {
					return err
				}
			}
			if text := resp.GetStderr(); text != "" {
				if err := stream.Send(&gwpb.ExecFrame{Payload: &gwpb.ExecFrame_Stderr{Stderr: text}}); err != nil {
					return err
				}
			}
			if output == nil || resp.GetFinal() {
				return stream.Send(&gwpb.ExecFrame{ExitCode: resp.GetExitCode(), Final: true})
			}
		}
	})
}
