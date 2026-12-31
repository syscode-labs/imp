//go:build linux

package guest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/syscode-labs/imp/internal/proto/sandbox"
)

// Exec preserves the unary response for older gateways.
func (s *SandboxServer) Exec(ctx context.Context, req *pb.ExecRequest) (*pb.ExecResponse, error) {
	var stdout, stderr strings.Builder
	exit, err := s.runExec(ctx, req, func(frame *pb.ExecResponse) error {
		stdout.WriteString(frame.Stdout)
		stderr.WriteString(frame.Stderr)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &pb.ExecResponse{ExitCode: exit, Stdout: stdout.String(), Stderr: stderr.String()}, nil
}

func (s *SandboxServer) ExecStream(req *pb.ExecRequest, stream pb.SandboxControl_ExecStreamServer) error {
	exit, err := s.runExec(stream.Context(), req, stream.Send)
	if err != nil {
		return err
	}
	return stream.Send(&pb.ExecResponse{ExitCode: exit, Final: true})
}

func (s *SandboxServer) runExec(ctx context.Context, req *pb.ExecRequest, send func(*pb.ExecResponse) error) (int32, error) {
	if err := s.verifySession(req.SessionId); err != nil {
		return 0, err
	}
	if len(req.Command) == 0 {
		return 0, fmt.Errorf("command is required")
	}
	timeout := time.Duration(req.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)

	// The two os/exec pipe readers run concurrently. Serialize sends and
	// charge both streams to the same byte budget.
	var mu sync.Mutex
	remaining := pb.MaxExecOutputBytes
	emit := func(frame *pb.ExecResponse) error {
		mu.Lock()
		defer mu.Unlock()
		if err := context.Cause(ctx); err != nil {
			return err
		}
		remaining -= len(frame.Stdout) + len(frame.Stderr)
		if remaining < 0 {
			return status.Error(codes.ResourceExhausted, "command output exceeds 1 MiB")
		}
		return send(frame)
	}
	out := &execWriter{emit: emit, stop: stop}
	diagnostics := &execWriter{emit: emit, stop: stop, stderr: true}
	cmd := exec.CommandContext(ctx, req.Command[0], req.Command[1:]...) //nolint:gosec
	cmd.Stdout, cmd.Stderr = out, diagnostics
	// A shell can leave a child holding the output pipes on cancellation.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	if cause := context.Cause(ctx); cause != nil {
		return 0, cause
	}
	if len(out.tail)+len(diagnostics.tail) > 0 {
		return 0, status.Error(codes.DataLoss, "incomplete UTF-8 command output")
	}
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0, nil
	case errors.As(err, &exit):
		return intToInt32Safe(exit.ExitCode()), nil
	case errors.Is(err, exec.ErrWaitDelay):
		return 0, status.Error(codes.DeadlineExceeded, "command output did not close")
	default:
		return 1, nil
	}
}

type execWriter struct {
	emit   func(*pb.ExecResponse) error
	stop   context.CancelCauseFunc
	stderr bool
	tail   []byte
}

// A pipe read can split a UTF-8 code point. Each stream keeps its own suffix.
func (w *execWriter) Write(p []byte) (int, error) {
	n := len(p)
	if len(w.tail) != 0 {
		p = append(w.tail, p...)
		w.tail = nil
	}
	if len(p) > 0 {
		i := len(p) - 1
		for i > 0 && !utf8.RuneStart(p[i]) {
			i--
		}
		if !utf8.FullRune(p[i:]) {
			w.tail = append([]byte(nil), p[i:]...)
			p = p[:i]
		}
	}
	if len(p) == 0 {
		return n, nil
	}
	if !utf8.Valid(p) {
		err := status.Error(codes.DataLoss, "invalid UTF-8 command output")
		w.stop(err)
		return 0, err
	}
	frame := &pb.ExecResponse{}
	if w.stderr {
		frame.Stderr = string(p)
	} else {
		frame.Stdout = string(p)
	}
	if err := w.emit(frame); err != nil {
		w.stop(err)
		return 0, err
	}
	return n, nil
}
