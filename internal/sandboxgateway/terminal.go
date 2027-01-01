package sandboxgateway

import (
	"context"
	"io"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/syscode-labs/imp/internal/proto/sandbox"
	gw "github.com/syscode-labs/imp/internal/proto/sandboxgateway"
	"github.com/syscode-labs/imp/internal/sandboxterm"
)

func (s *Server) Terminal(stream gw.SandboxGateway_TerminalServer) error {
	ctx := stream.Context()
	if err := sandboxterm.Deadline(ctx); err != nil {
		return err
	}
	if !s.waiting.reserve(0) {
		return status.Error(codes.ResourceExhausted, "gateway terminal wait limit reached")
	}
	start, err := stream.Recv()
	s.waiting.release(0)
	if err == io.EOF {
		return status.Error(codes.InvalidArgument, "missing terminal start")
	}
	if err != nil {
		return err
	}
	socket, err := s.requireVM(ctx, start.Vm)
	if err != nil {
		return err
	}
	if err = sandboxterm.Start(start.Command, start.Rows, start.Cols, start.Input); err != nil {
		return err
	}
	return s.withSession(ctx, socket, start, func(ctx context.Context, c pb.SandboxControlClient, session *pb.OpenSessionResponse) error {
		p, _ := principalFromContext(ctx)
		grant, end := context.WithDeadlineCause(ctx, p.expires, errGrantExpired)
		defer end()
		ctx, stop := context.WithCancelCause(grant)
		defer stop(nil)
		terminal, err := c.Terminal(ctx)
		if err != nil {
			return err
		}
		err = terminal.Send(&pb.TerminalRequest{SessionId: session.GetSessionId(), Command: start.Command, Rows: start.Rows, Cols: start.Cols})
		// On send EOF, Recv carries the guest's actual status.
		if err != nil && err != io.EOF {
			return err
		}
		if err == nil {
			go func() {
				if err := relayTerminalInput(stream, terminal); err != io.EOF {
					stop(err)
				}
			}()
		}

		remaining := pb.MaxExecOutputBytes
		for {
			frame, err := terminal.Recv()
			if cause := context.Cause(ctx); cause != nil {
				return cause
			}
			// The guest can report its deadline before the matching local
			// timer runs. Never forward a late frame or misreport expiry.
			if !time.Now().Before(p.expires) {
				return errGrantExpired
			}
			if err == io.EOF {
				return status.Error(codes.DataLoss, "terminal ended without exit status")
			}
			if err != nil {
				return err
			}
			if (frame.Final && len(frame.Output) != 0) || (!frame.Final && (len(frame.Output) == 0 || frame.ExitCode != 0)) {
				return status.Error(codes.DataLoss, "invalid terminal response")
			}
			remaining -= len(frame.Output)
			if remaining < 0 {
				return status.Error(codes.ResourceExhausted, "terminal output exceeds 1 MiB")
			}
			if err = stream.Send(&gw.TerminalFrame{Output: frame.Output, Final: frame.Final, ExitCode: frame.ExitCode}); err != nil || frame.Final {
				return err
			}
		}
	})
}

// The handler owns output. Returning from it releases any blocked input receive.
func relayTerminalInput(stream gw.SandboxGateway_TerminalServer, terminal pb.SandboxControl_TerminalClient) error {
	var budget sandboxterm.Budget
	for {
		frame, err := stream.Recv()
		if err == io.EOF {
			return status.Error(codes.Canceled, "terminal input closed")
		}
		if err != nil {
			return err
		}
		if err = budget.Check(frame.Vm != nil || len(frame.Command) != 0, frame.Rows, frame.Cols, frame.Input); err != nil {
			return err
		}
		if err = terminal.Send(&pb.TerminalRequest{Rows: frame.Rows, Cols: frame.Cols, Input: frame.Input}); err != nil {
			return err
		}
	}
}
