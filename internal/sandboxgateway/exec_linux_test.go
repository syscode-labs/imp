//go:build linux

package sandboxgateway

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/syscode-labs/imp/internal/guest"
	gwpb "github.com/syscode-labs/imp/internal/proto/sandboxgateway"
)

func startExec(t *testing.T, seconds int32, command ...string) (gwpb.SandboxGateway_ExecClient, context.CancelFunc) {
	t.Helper()
	t.Setenv("IMP_SANDBOX_CONTROL_TOKEN", testGuestToken())
	client := startExecStack(t, guest.NewSandboxServer())
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	stream, err := client.Exec(authed(ctx, "uid1", "ns1", "vm1"), &gwpb.ExecRequest{
		Vm: &gwpb.VMRef{Namespace: "ns1", VmName: "vm1"}, Command: command, TimeoutSeconds: seconds,
	})
	require.NoError(t, err)
	return stream, cancel
}

func TestExecBeforeExit(t *testing.T) {
	// The command cannot finish until the client receives both streams.
	path := filepath.Join(t.TempDir(), "release")
	require.NoError(t, unix.Mkfifo(path, 0600))
	release, err := os.OpenFile(path, os.O_RDWR, 0)
	require.NoError(t, err)
	defer release.Close()
	stream, _ := startExec(t, 4, "sh", "-c", `printf out; printf err >&2; read -r line < "$1"; printf %s "$line"; exit 7`, "sh", path)
	var out, errs string
	for out != "out" || errs != "err" {
		frame, err := stream.Recv()
		require.NoError(t, err)
		require.False(t, frame.Final)
		out += frame.GetStdout()
		errs += frame.GetStderr()
	}
	_, err = io.WriteString(release, "released\n")
	require.NoError(t, err)
	for {
		frame, err := stream.Recv()
		require.NoError(t, err)
		if frame.Final {
			require.EqualValues(t, 7, frame.ExitCode)
			break
		}
		out += frame.GetStdout()
		errs += frame.GetStderr()
	}
	require.Equal(t, "outreleased", out)
	require.Equal(t, "err", errs)
	_, err = stream.Recv()
	require.ErrorIs(t, err, io.EOF)
}

func TestExecStopsGuestProcesses(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout int32
		want    codes.Code
	}{
		{"cancel", 5, codes.Canceled}, {"timeout", 1, codes.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream, cancel := startExec(t, tc.timeout, "sh", "-c", `sleep 60 & echo "$$ $!"; wait`)
			frame, err := stream.Recv()
			require.NoError(t, err)
			pids := strings.Fields(frame.GetStdout())
			require.Len(t, pids, 2)
			if tc.want == codes.Canceled {
				cancel()
			}
			_, err = stream.Recv()
			require.Equal(t, tc.want, status.Code(err))
			for _, s := range pids {
				pid, err := strconv.Atoi(s)
				require.NoError(t, err)
				require.Eventually(t, func() bool {
					stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
					return os.IsNotExist(err) || strings.Contains(string(stat), ") Z ")
				}, 2*time.Second, 10*time.Millisecond, "PID %d still running", pid)
			}
		})
	}
}

func TestExecSharedOutputLimit(t *testing.T) {
	stream, _ := startExec(t, 4, "sh", "-c", `head -c 614400 /dev/zero; head -c 614400 /dev/zero >&2`)
	received := 0
	for {
		frame, err := stream.Recv()
		if err != nil {
			require.Equal(t, codes.ResourceExhausted, status.Code(err))
			break
		}
		require.False(t, frame.Final)
		received += len(frame.GetStdout()) + len(frame.GetStderr())
		require.LessOrEqual(t, received, 1<<20)
	}
}
