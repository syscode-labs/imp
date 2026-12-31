//go:build linux

package sandboxgateway

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gw "github.com/syscode-labs/imp/internal/proto/sandboxgateway"
)

func trackedProcess(t *testing.T, c gw.SandboxGatewayClient, ctx context.Context, vm *gw.VMRef, script string, seconds int32) (gw.SandboxGateway_RunProcessClient, string, string) {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "pid")
	st, err := c.RunProcess(ctx, &gw.ExecRequest{Vm: vm, Command: []string{"sh", "-c", script, "sh", marker}, TimeoutSeconds: seconds})
	require.NoError(t, err)
	start, err := st.Recv()
	require.NoError(t, err)
	require.False(t, start.Final)
	require.NotEmpty(t, start.Handle)
	var pid string
	require.Eventually(t, func() bool {
		b, err := os.ReadFile(marker)
		pid = strings.TrimSpace(string(b))
		n, parseErr := strconv.Atoi(pid)
		return err == nil && parseErr == nil && n > 0
	}, 3*time.Second, 5*time.Millisecond)
	require.NotEqual(t, pid, start.Handle)
	return st, start.Handle, "/proc/" + pid + "/stat"
}

func stoppedProcess(t *testing.T, path string) {
	t.Helper()
	require.Eventually(t, func() bool {
		b, err := os.ReadFile(path)
		return os.IsNotExist(err) || strings.Contains(string(b), ") Z ")
	}, 3*time.Second, 5*time.Millisecond)
}

func TestProcessExitAndGroupCleanup(t *testing.T) {
	c, ctx, vm := transferStack(t)
	st, id, child := trackedProcess(t, c, ctx, vm, `trap '' HUP; sleep 60 & echo $! > "$1"; exit 7`, 0)
	final, err := st.Recv()
	require.NoError(t, err)
	require.True(t, final.Final)
	require.Equal(t, id, final.Handle)
	require.EqualValues(t, 7, final.ExitCode)
	require.False(t, final.Canceled)
	_, err = st.Recv()
	require.ErrorIs(t, err, io.EOF)
	stoppedProcess(t, child)
	_, err = c.CancelProcess(ctx, &gw.CancelProcessRequest{Vm: vm, Handle: id})
	require.Equal(t, codes.NotFound, status.Code(err))
}

const waitForCancel = `echo $$ > "$1"; exec sleep 60`

func TestProcessOwnerCancellation(t *testing.T) {
	c, ctx, vm := transferStack(t)
	first, id1, path1 := trackedProcess(t, c, ctx, vm, waitForCancel, 0)
	second, id2, path2 := trackedProcess(t, c, ctx, vm, waitForCancel, 0)
	require.NotEqual(t, id1, id2)
	_, err := c.CancelProcess(ctx, &gw.CancelProcessRequest{Vm: &gw.VMRef{Namespace: vm.Namespace, VmName: "foreign"}, Handle: id1})
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	// A reissued VM name with another sandbox UID derives a different guest credential.
	replacement := authed(t.Context(), "uid2", vm.Namespace, vm.VmName)
	_, err = c.CancelProcess(replacement, &gw.CancelProcessRequest{Vm: vm, Handle: id1})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	_, err = c.CancelProcess(ctx, &gw.CancelProcessRequest{Vm: vm, Handle: "unknown"})
	require.Equal(t, codes.NotFound, status.Code(err))
	cancel := func(st gw.SandboxGateway_RunProcessClient, id, path string) {
		t.Helper()
		_, err := c.CancelProcess(ctx, &gw.CancelProcessRequest{Vm: vm, Handle: id})
		require.NoError(t, err)
		end, err := st.Recv()
		require.NoError(t, err)
		require.True(t, end.Final && end.Canceled)
		require.Equal(t, id, end.Handle)
		_, err = st.Recv()
		require.ErrorIs(t, err, io.EOF)
		stoppedProcess(t, path)
	}
	cancel(first, id1, path1)
	_, err = os.Stat(path2)
	require.NoError(t, err)
	_, err = c.CancelProcess(ctx, &gw.CancelProcessRequest{Vm: vm, Handle: id1})
	require.Equal(t, codes.NotFound, status.Code(err))
	cancel(second, id2, path2)
}

func TestProcessDisconnectAndTimeout(t *testing.T) {
	c, ctx, vm := transferStack(t)
	for _, seconds := range []int32{0, 1} {
		owner, leave := context.WithCancel(ctx)
		st, _, path := trackedProcess(t, c, owner, vm, waitForCancel, seconds)
		expected := codes.DeadlineExceeded
		if seconds == 0 {
			leave()
			expected = codes.Canceled
		}
		_, err := st.Recv()
		leave()
		require.Equal(t, expected, status.Code(err), "%v", err)
		stoppedProcess(t, path)
	}
}
