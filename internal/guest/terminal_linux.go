//go:build linux

package guest

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/syscode-labs/imp/internal/proto/sandbox"
	"github.com/syscode-labs/imp/internal/sandboxterm"
)

func (s *SandboxServer) Terminal(stream pb.SandboxControl_TerminalServer) error {
	if err := sandboxterm.Deadline(stream.Context()); err != nil {
		return err
	}
	start, err := stream.Recv()
	if err == io.EOF {
		return status.Error(codes.InvalidArgument, "missing terminal start")
	}
	if err != nil {
		return err
	}
	closed, err := s.sessionDone(start.SessionId)
	if err != nil {
		return err
	}
	if err = sandboxterm.Start(start.Command, start.Rows, start.Cols, start.Input); err != nil {
		return err
	}

	ctx, stop := context.WithCancelCause(stream.Context())
	defer stop(nil)
	master, slave, err := openTerminal(start.Rows, start.Cols)
	if err != nil {
		return status.Error(codes.FailedPrecondition, "guest terminal unavailable")
	}
	defer master.Close() //nolint:errcheck

	cmd := exec.Command(start.Command[0], start.Command[1:]...) //nolint:gosec
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err = ctx.Err(); err == nil {
		err = s.verifySession(start.SessionId)
	}
	if err == nil {
		err = cmd.Start()
	}
	_ = slave.Close()
	if err != nil {
		return status.Error(codes.FailedPrecondition, "cannot start terminal command")
	}

	// A closed session can otherwise leave an idle command blocked on stdin.
	go func() {
		select {
		case <-closed:
			stop(status.Error(codes.Unauthenticated, "terminal session closed"))
		case <-ctx.Done():
		}
	}()
	// Wait without reaping so the group ID cannot be reused before its final
	// signal. A disconnect also interrupts blocked terminal I/O immediately.
	killGroup := sync.OnceFunc(func() { _ = unix.Kill(-cmd.Process.Pid, unix.SIGKILL) })
	closeOnCancel := context.AfterFunc(ctx, func() {
		killGroup()
		_ = master.Close()
	})
	defer closeOnCancel()
	go func() { stop(s.terminalInput(stream, master, start.SessionId)) }()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			err := unix.Waitid(unix.P_PID, cmd.Process.Pid, &unix.Siginfo{}, unix.WEXITED|unix.WNOWAIT, nil)
			if err == unix.EINTR {
				continue
			}
			if err != nil {
				stop(status.Error(codes.Internal, "cannot observe terminal exit"))
			}
			killGroup()
			return
		}
	}()
	if err = s.terminalOutput(stream, master, start.SessionId); err != nil {
		stop(err)
	}
	<-done
	err = cmd.Wait()
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return status.Error(codes.Internal, "cannot wait for terminal command")
	}
	return stream.Send(&pb.TerminalFrame{Final: true, ExitCode: intToInt32Safe(cmd.ProcessState.ExitCode())})
}

func openTerminal(rows, cols uint32) (*os.File, *os.File, error) {
	fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	master := os.NewFile(uintptr(fd), "ptmx")
	n, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err == nil {
		err = unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0)
	}
	if err == nil {
		err = resizeTerminal(master, rows, cols)
	}
	if err == nil {
		var slave *os.File
		slave, err = os.OpenFile("/dev/pts/"+strconv.Itoa(n), os.O_RDWR|unix.O_NOCTTY|unix.O_NOFOLLOW, 0) //nolint:gosec
		if err == nil {
			return master, slave, nil
		}
	}
	_ = master.Close()
	return nil, nil, err
}

func resizeTerminal(master *os.File, rows, cols uint32) error {
	raw, err := master.SyscallConn()
	if err != nil {
		return err
	}
	var resizeErr error
	err = raw.Control(func(fd uintptr) {
		// Both RPCs validate the dimensions before this conversion.
		size := &unix.Winsize{Row: uint16(rows), Col: uint16(cols)} //nolint:gosec
		resizeErr = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, size)
	})
	if err != nil {
		return err
	}
	return resizeErr
}

func (s *SandboxServer) terminalInput(stream pb.SandboxControl_TerminalServer, master *os.File, id string) error {
	var budget sandboxterm.Budget
	for {
		f, err := stream.Recv()
		if err == io.EOF {
			return status.Error(codes.Canceled, "terminal input closed")
		}
		if err != nil {
			return err
		}
		if err = s.verifySession(id); err != nil {
			return err
		}
		if err = budget.Check(f.SessionId != "" || len(f.Command) != 0, f.Rows, f.Cols, f.Input); err != nil {
			return err
		}
		if len(f.Input) > 0 {
			_, err = master.Write(f.Input)
		} else {
			err = resizeTerminal(master, f.Rows, f.Cols)
		}
		if err != nil {
			return status.Error(codes.Unavailable, "terminal input interrupted")
		}
	}
}

func (s *SandboxServer) terminalOutput(stream pb.SandboxControl_TerminalServer, master *os.File, id string) error {
	remaining := pb.MaxExecOutputBytes
	for {
		data := make([]byte, 16<<10)
		n, err := master.Read(data)
		if n > 0 {
			if err := s.verifySession(id); err != nil {
				return err
			}
			remaining -= n
			if remaining < 0 {
				return status.Error(codes.ResourceExhausted, "terminal output exceeds 1 MiB")
			}
			if err := stream.Send(&pb.TerminalFrame{Output: data[:n]}); err != nil {
				return err
			}
		}
		// Linux returns EIO after the last slave descriptor closes.
		if err == io.EOF || errors.Is(err, unix.EIO) {
			return nil
		}
		if err != nil {
			return status.Error(codes.Unavailable, "terminal output interrupted")
		}
	}
}
