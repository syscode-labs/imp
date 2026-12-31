//go:build linux

package guest

import (
	"context"
	"crypto/rand"
	"errors"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/syscode-labs/imp/internal/proto/sandbox"
)

// Bound active handles and keep no history once their owner stream ends.
const maxProcesses = 32

var errProcessCanceled = errors.New("process canceled by handle")

func (s *SandboxServer) RunProcess(req *pb.ExecRequest, stream pb.SandboxControl_RunProcessServer) error {
	closed, err := s.sessionDone(req.SessionId)
	if err != nil {
		return err
	}
	if len(req.Command) == 0 || req.Command[0] == "" || req.TimeoutSeconds < 0 || req.TimeoutSeconds > 60 {
		return status.Error(codes.InvalidArgument, "expected command and timeout of 0..60 seconds")
	}
	timeout := time.Duration(req.TimeoutSeconds) * time.Second
	if timeout == 0 {
		timeout = time.Minute
	}
	limited, end := context.WithTimeout(stream.Context(), timeout)
	defer end()
	ctx, stop := context.WithCancelCause(limited)
	defer stop(nil)
	id := rand.Text()
	s.mu.Lock()
	if len(s.processes) >= maxProcesses {
		s.mu.Unlock()
		return status.Error(codes.ResourceExhausted, "guest process limit reached")
	}
	s.processes[id] = stop
	s.mu.Unlock()

	// A job has no attached terminal or output pipes. Wait for the leader and
	// stop its group even if the first response never reaches the client.
	cmd := exec.Command(req.Command[0], req.Command[1:]...) //nolint:gosec
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var code int32
	if err = ctx.Err(); err == nil {
		err = s.verifySession(req.SessionId)
	}
	if err == nil {
		if err = cmd.Start(); err != nil {
			err = status.Error(codes.FailedPrecondition, "cannot start guest process")
		} else {
			code, err = waitProcessGroup(ctx, stop, closed, cmd, func() error {
				return stream.Send(&pb.ProcessEvent{Handle: id})
			})
		}
	}

	// Serialize retirement with CancelProcess. An accepted cancellation is
	// reflected in the last event even if the command exited concurrently.
	s.mu.Lock()
	delete(s.processes, id)
	s.mu.Unlock()
	canceled := errors.Is(context.Cause(ctx), errProcessCanceled)
	if err != nil && !errors.Is(err, errProcessCanceled) {
		return err
	}
	return stream.Send(&pb.ProcessEvent{Handle: id, Final: true, ExitCode: code, Canceled: canceled})
}

func (s *SandboxServer) CancelProcess(ctx context.Context, req *pb.CancelProcessRequest) (*pb.CancelProcessResponse, error) {
	if !s.Enabled() {
		return nil, ErrSandboxDisabled
	}
	// Check the canceling session and live handle under the same lock.
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.sessions[req.SessionId] == nil {
		return nil, ErrUnknownSession
	}
	if req.Handle == "" {
		return nil, status.Error(codes.InvalidArgument, "process handle required")
	}
	stop, ok := s.processes[req.Handle]
	if !ok {
		return nil, status.Error(codes.NotFound, "no active process for handle")
	}
	stop(errProcessCanceled)
	return &pb.CancelProcessResponse{}, nil
}

// Both PTYs and background handles belong to their opening session. The
// callback either reports a start or pumps terminal output until EOF.
func waitProcessGroup(ctx context.Context, stop context.CancelCauseFunc, closed <-chan struct{}, cmd *exec.Cmd, report func() error) (int32, error) {
	go func() {
		select {
		case <-closed:
			stop(status.Error(codes.Unauthenticated, "guest session closed"))
		case <-ctx.Done():
		}
	}()
	// Keep the leader waitable until the last signal to its process group so
	// its PID cannot be reused as another group's ID.
	killGroup := sync.OnceFunc(func() { _ = unix.Kill(-cmd.Process.Pid, unix.SIGKILL) })
	interrupt := context.AfterFunc(ctx, killGroup)
	defer interrupt()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			err := unix.Waitid(unix.P_PID, cmd.Process.Pid, &unix.Siginfo{}, unix.WEXITED|unix.WNOWAIT, nil)
			if err == unix.EINTR {
				continue
			}
			if err != nil {
				stop(status.Error(codes.Internal, "cannot observe command exit"))
			}
			killGroup()
			return
		}
	}()
	if err := report(); err != nil {
		stop(err)
	}
	<-done
	err := cmd.Wait()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return 0, status.Error(codes.Internal, "cannot wait for command")
	}
	return intToInt32Safe(cmd.ProcessState.ExitCode()), context.Cause(ctx)
}
