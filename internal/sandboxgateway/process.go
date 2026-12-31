package sandboxgateway

import (
	"context"
	"io"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/syscode-labs/imp/internal/proto/sandbox"
	gw "github.com/syscode-labs/imp/internal/proto/sandboxgateway"
)

func (s *Server) RunProcess(req *gw.ExecRequest, stream gw.SandboxGateway_RunProcessServer) error {
	ctx := stream.Context()
	socket, err := s.requireVM(ctx, req.GetVm())
	if err != nil {
		return err
	}
	timeout := time.Duration(req.TimeoutSeconds) * time.Second
	if len(req.Command) == 0 || req.Command[0] == "" || timeout < 0 || timeout > execTimeout {
		return status.Error(codes.InvalidArgument, "expected command and timeout of 0..60 seconds")
	}
	if timeout == 0 {
		timeout = execTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return s.withSession(ctx, socket, req, func(ctx context.Context, c pb.SandboxControlClient, session *pb.OpenSessionResponse) error {
		p, _ := principalFromContext(ctx)
		owner, stop := context.WithDeadlineCause(ctx, p.expires, errGrantExpired)
		defer stop()
		events, err := c.RunProcess(owner, &pb.ExecRequest{SessionId: session.GetSessionId(), Command: req.Command, TimeoutSeconds: req.TimeoutSeconds})
		if err != nil {
			return err
		}
		var handle string
		for {
			event, err := events.Recv()
			if cause := context.Cause(owner); cause != nil {
				return cause
			}
			if !time.Now().Before(p.expires) {
				return errGrantExpired
			}
			if err == io.EOF {
				return status.Error(codes.DataLoss, "process ended without exit status")
			}
			if err != nil {
				return err
			}
			if handle == "" {
				if event.Handle == "" || event.Final || event.Canceled || event.ExitCode != 0 {
					return status.Error(codes.DataLoss, "invalid process start")
				}
				handle = event.Handle
			} else if !event.Final || event.Handle != handle {
				return status.Error(codes.DataLoss, "invalid process exit")
			}
			if err = stream.Send(&gw.ProcessEvent{Handle: handle, Final: event.Final, ExitCode: event.ExitCode, Canceled: event.Canceled}); err != nil || event.Final {
				return err
			}
		}
	})
}

func (s *Server) CancelProcess(ctx context.Context, req *gw.CancelProcessRequest) (*gw.CancelProcessResponse, error) {
	socket, err := s.requireVM(ctx, req.GetVm())
	if err != nil {
		return nil, err
	}
	if req.Handle == "" {
		return nil, status.Error(codes.InvalidArgument, "process handle required")
	}
	ctx, cancel := context.WithTimeout(ctx, execTimeout)
	defer cancel()
	err = s.withSession(ctx, socket, req, func(ctx context.Context, c pb.SandboxControlClient, session *pb.OpenSessionResponse) error {
		_, err := c.CancelProcess(ctx, &pb.CancelProcessRequest{SessionId: session.GetSessionId(), Handle: req.Handle})
		return err
	})
	if err != nil {
		return nil, err
	}
	return &gw.CancelProcessResponse{}, nil
}
