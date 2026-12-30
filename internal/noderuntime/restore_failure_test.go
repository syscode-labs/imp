package noderuntime

import (
	"context"
	"errors"
	"net/rpc"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	imp "github.com/syscode-labs/imp/api/v1alpha1"
	"github.com/syscode-labs/imp/internal/agent"
	"github.com/syscode-labs/imp/internal/runtimeapi"
)

type uncertainLaunch struct{ resumeDriver }

func (d *uncertainLaunch) Inspect(ctx context.Context, vm *imp.ImpVM) (agent.VMState, error) {
	if d.starts.Load() != 0 {
		return agent.VMState{}, errors.New("unknown inventory")
	}
	return d.resumeDriver.Inspect(ctx, vm)
}

func TestResumeLegacyClientGetsError(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "imp-legacy")
	require.NoError(t, err)
	defer func() { _ = os.RemoveAll(dir) }()
	driver := &resumeDriver{startErr: errors.New("restore rejected")}
	srv := runtimeapi.NewServer(&Backend{Driver: driver, StatePath: dir})
	path := filepath.Join(dir, "legacy.sock")
	require.NoError(t, srv.Start(path))
	defer func() { _ = srv.Close() }()
	c, err := rpc.Dial("unix", path)
	require.NoError(t, err)
	defer func() { _ = c.Close() }()
	var result struct{ PID int64 }
	err = c.Call("Runtime.Start", struct{ VM *imp.ImpVM }{resumingVM()}, &result)
	require.ErrorContains(t, err, "restore rejected")
	require.Zero(t, result.PID)
}

func TestResumeFailureReceipt(t *testing.T) {
	for _, tc := range []struct {
		name      string
		driver    driver
		confirmed bool
	}{
		{"stopped", &resumeDriver{startErr: errors.New("restore rejected")}, true},
		{"unverified", &uncertainLaunch{resumeDriver{startErr: errors.New("restore rejected")}}, false},
		{"cleanup", &interruptedDriver{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, err := os.MkdirTemp("/tmp", "imp-outcome")
			require.NoError(t, err)
			defer func() { _ = os.RemoveAll(dir) }()
			srv := runtimeapi.NewServer(&Backend{Driver: tc.driver, StatePath: dir})
			path := filepath.Join(dir, "test.sock")
			require.NoError(t, srv.Start(path))
			defer func() { _ = srv.Close() }()
			c := runtimeapi.NewClient(path)
			_, err = c.Start(t.Context(), resumingVM())
			require.Error(t, err)
			var stopped interface{ RestoreStopped() bool }
			require.Equal(t, tc.confirmed, errors.As(err, &stopped) && stopped.RestoreStopped())
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			_, err = c.Start(ctx, resumingVM())
			require.Error(t, err)
			require.False(t, errors.As(err, &stopped))
		})
	}
}
