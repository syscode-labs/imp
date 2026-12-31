//go:build linux

package sandboxgateway

import (
	"bytes"
	"context"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gw "github.com/syscode-labs/imp/internal/proto/sandboxgateway"
)

func startTerminal(t *testing.T, script string) (gw.SandboxGateway_TerminalClient, context.CancelFunc) {
	t.Helper()
	client, ctx, vm := transferStack(t)
	ctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	stream, err := client.Terminal(ctx)
	require.NoError(t, err)
	require.NoError(t, stream.Send(&gw.TerminalRequest{Vm: vm, Command: []string{"sh", "-c", script}, Rows: 24, Cols: 80}))
	return stream, cancel
}

func readTerminalLine(t *testing.T, stream gw.SandboxGateway_TerminalClient) string {
	t.Helper()
	var data []byte
	for !bytes.Contains(data, []byte("\n")) {
		frame, err := stream.Recv()
		require.NoError(t, err)
		require.False(t, frame.Final)
		data = append(data, frame.Output...)
	}
	return strings.TrimSpace(string(data))
}

func TestTerminalInputAndResize(t *testing.T) {
	stream, _ := startTerminal(t, `test -t 0 && test -t 1 && test -t 2 || exit 1
stty -echo
stty size
read -r answer
stty size
printf '%s' "$answer" >&2
printf '\377'
exit 7`)
	require.Equal(t, "24 80", readTerminalLine(t, stream))
	require.NoError(t, stream.Send(&gw.TerminalRequest{Rows: 40, Cols: 100}))
	require.NoError(t, stream.Send(&gw.TerminalRequest{Input: []byte("received\n")}))
	var out []byte
	for {
		f, err := stream.Recv()
		require.NoError(t, err)
		if f.Final {
			require.Empty(t, f.Output)
			require.EqualValues(t, 7, f.ExitCode)
			break
		}
		out = append(out, f.Output...)
	}
	require.Equal(t, []byte("40 100\r\nreceived\xff"), out)
	_, err := stream.Recv()
	require.ErrorIs(t, err, io.EOF)
}

func TestTerminalDisconnect(t *testing.T) {
	for _, mode := range []string{"cancel", "close", "resize", "repeat", "data"} {
		t.Run(mode, func(t *testing.T) {
			stream, cancel := startTerminal(t, `echo $$; read -r answer`)
			pid, err := strconv.Atoi(readTerminalLine(t, stream))
			require.NoError(t, err)
			require.Positive(t, pid)
			want := codes.InvalidArgument
			switch mode {
			case "cancel":
				cancel()
				want = codes.Canceled
			case "close":
				require.NoError(t, stream.CloseSend())
				want = codes.Canceled
			case "resize":
				require.NoError(t, stream.Send(&gw.TerminalRequest{Rows: 65536, Cols: 80}))
			case "repeat":
				require.NoError(t, stream.Send(&gw.TerminalRequest{Command: []string{"echo"}}))
			case "data":
				require.NoError(t, stream.Send(&gw.TerminalRequest{Input: make([]byte, 16385)}))
				want = codes.ResourceExhausted
			}
			_, err = stream.Recv()
			require.Equal(t, want, status.Code(err), "%v", err)
			require.Eventually(t, func() bool {
				_, err := os.Stat("/proc/" + strconv.Itoa(pid))
				return os.IsNotExist(err)
			}, 3*time.Second, 5*time.Millisecond)
		})
	}
}

func TestTerminalOutputLimit(t *testing.T) {
	stream, _ := startTerminal(t, `head -c 1048577 /dev/zero`)
	total := 0
	for {
		frame, err := stream.Recv()
		if err != nil {
			require.Equal(t, codes.ResourceExhausted, status.Code(err), "%v", err)
			break
		}
		require.False(t, frame.Final)
		total += len(frame.Output)
	}
	require.Positive(t, total)
	require.LessOrEqual(t, total, 1<<20)
}

// A same-group background child must not keep the terminal open or outlive the command.
func TestTerminalChildCleanup(t *testing.T) {
	for _, mode := range []string{"exit", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			script := `trap '' HUP; sleep 60 & echo $!`
			if mode == "cancel" {
				script += "; wait"
			}
			stream, cancel := startTerminal(t, script)
			pid, err := strconv.Atoi(readTerminalLine(t, stream))
			require.NoError(t, err)
			if mode == "cancel" {
				cancel()
				_, err = stream.Recv()
				require.Equal(t, codes.Canceled, status.Code(err))
			} else {
				f, err := stream.Recv()
				require.NoError(t, err)
				require.True(t, f.Final)
				require.Zero(t, f.ExitCode)
			}
			require.Eventually(t, func() bool {
				stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
				return os.IsNotExist(err) || strings.Contains(string(stat), ") Z ")
			}, 3*time.Second, 5*time.Millisecond)
		})
	}
}
