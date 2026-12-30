package noderuntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	imp "github.com/syscode-labs/imp/api/v1alpha1"
	"github.com/syscode-labs/imp/internal/agent"
	"github.com/syscode-labs/imp/internal/runtimeapi"
)

// The driver owns the process even if a caller loses the RPC response.
type resumeDriver struct {
	fakeDriver
	starts   atomic.Int32
	pid      atomic.Int64
	started  chan struct{}
	release  chan struct{}
	startErr error
}

func (d *resumeDriver) Start(_ context.Context, _ *imp.ImpVM) (int64, error) {
	attempt := d.starts.Add(1)
	if attempt == 1 && d.started != nil {
		close(d.started)
		<-d.release
	}
	if d.startErr != nil {
		return 0, d.startErr
	}
	pid := int64(40 + attempt)
	d.pid.Store(pid)
	return pid, nil
}

func (d *resumeDriver) Inspect(context.Context, *imp.ImpVM) (agent.VMState, error) {
	pid := d.pid.Load()
	return agent.VMState{Running: pid != 0, PID: pid}, nil
}

func (d *resumeDriver) Stop(context.Context, *imp.ImpVM) error {
	d.pid.Store(0)
	return nil
}

func resumingVM() *imp.ImpVM {
	vm := testVM()
	vm.Spec.NodeName = "node-a"
	vm.Status.Phase = imp.VMPhaseResuming
	vm.Status.SuspendSnapshotPath = "/snapshots/worker"
	return vm
}

func TestConcurrentResumeSharesOutcome(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		d := &resumeDriver{started: make(chan struct{}), release: make(chan struct{})}
		b := &Backend{Driver: d, StatePath: dir}
		vm := resumingVM()
		var all sync.WaitGroup
		const callers = 12
		results := make(chan int64, callers)
		for range callers {
			all.Go(func() {
				pid, err := b.Start(t.Context(), vm.DeepCopy())
				if err != nil {
					t.Errorf("join resume: %v", err)
				}
				results <- pid
			})
		}
		<-d.started
		synctest.Wait()
		starts := d.starts.Load()
		stale := vm.DeepCopy()
		stale.UID = "replacement"
		_, conflict := b.Start(t.Context(), stale)
		stopErr := b.Stop(t.Context(), vm)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, canceled := b.Start(ctx, vm)
		close(d.release)
		all.Wait()
		require.Equal(t, int32(1), starts)
		require.Error(t, conflict)
		require.Error(t, stopErr)
		require.ErrorIs(t, canceled, context.Canceled)
		for range callers {
			require.Equal(t, int64(41), <-results)
		}
		require.Equal(t, int32(1), d.starts.Load())
	})
}

func TestResumeRetryAndIdentity(t *testing.T) {
	d := &resumeDriver{startErr: errors.New("restore failed")}
	b := &Backend{Driver: d, StatePath: t.TempDir()}
	vm := resumingVM()
	_, err := b.Start(t.Context(), vm)
	require.ErrorIs(t, err, d.startErr)
	d.startErr = nil
	first, err := b.Start(t.Context(), vm)
	require.NoError(t, err)
	retry, err := b.Start(t.Context(), vm)
	require.NoError(t, err)
	require.Equal(t, first, retry, "lost success response must not boot a second VMM")
	replacement := vm.DeepCopy()
	replacement.UID = "new-uid"
	_, err = b.Start(t.Context(), replacement)
	require.Error(t, err, "a new UID must never inherit a live VM by name")
	require.Equal(t, int32(2), d.starts.Load())
	require.NoError(t, b.Stop(t.Context(), vm))
	again, err := b.Start(t.Context(), replacement)
	require.NoError(t, err)
	require.NotEqual(t, first, again)
}

func TestResumeRejectsMissingState(t *testing.T) {
	vm := resumingVM()
	vm.Status.SuspendSnapshotPath = ""
	d := &resumeDriver{}
	_, err := (&Backend{Driver: d, StatePath: t.TempDir()}).Start(t.Context(), vm)
	require.Error(t, err)
	require.Zero(t, d.starts.Load(), "missing restore input must not turn into a cold boot")
}

func TestResumeRejectsDifferentRestoreSource(t *testing.T) {
	d := &resumeDriver{}
	b := &Backend{Driver: d, StatePath: t.TempDir()}
	vm := resumingVM()
	_, err := b.Start(t.Context(), vm)
	require.NoError(t, err)
	moved := vm.DeepCopy()
	moved.Spec.NodeName = "node-b"
	_, err = b.Start(t.Context(), moved)
	require.Error(t, err)
	other := vm.DeepCopy()
	other.Status.SuspendSnapshotPath += "-old"
	_, err = b.Start(t.Context(), other)
	require.Error(t, err)
	later := vm.DeepCopy()
	now := metav1.Now()
	later.Status.SuspendedAt = &now
	_, err = b.Start(t.Context(), later)
	require.Error(t, err)
	require.Equal(t, int32(1), d.starts.Load())
}

func TestResumeRuntimeRestartDoesNotDuplicateUnverifiedPID(t *testing.T) {
	vm := resumingVM()
	dir := t.TempDir()
	before := &Backend{Driver: &resumeDriver{}, StatePath: dir}
	_, err := before.Start(t.Context(), vm)
	require.NoError(t, err)
	d := &resumeDriver{fakeDriver: fakeDriver{alive: true}}
	after := &Backend{Driver: d, StatePath: dir}
	_, err = after.Start(t.Context(), vm)
	require.ErrorContains(t, err, "reattachment")
	require.Zero(t, d.starts.Load())
}

type interruptedDriver struct {
	resumeDriver
}

func (d *interruptedDriver) Inspect(ctx context.Context, vm *imp.ImpVM) (agent.VMState, error) {
	if d.pid.Load() != 0 && d.starts.Load() == 1 {
		return agent.VMState{}, errors.New("post-restore inspect failed")
	}
	return d.resumeDriver.Inspect(ctx, vm)
}

func TestResumeFailureCleansUpBeforeRetry(t *testing.T) {
	d := &interruptedDriver{}
	b := &Backend{Driver: d, StatePath: t.TempDir()}
	vm := resumingVM()
	_, err := b.Start(t.Context(), vm)
	require.ErrorContains(t, err, "post-restore inspect failed")
	require.Zero(t, d.pid.Load())
	_, err = b.Start(t.Context(), vm)
	require.NoError(t, err)
	require.Equal(t, int32(2), d.starts.Load())
}

func TestResumeAfterClientDisconnect(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "imp-handoff")
	require.NoError(t, err)
	defer func() { _ = os.RemoveAll(dir) }()
	d := &resumeDriver{started: make(chan struct{}), release: make(chan struct{})}
	b := &Backend{Driver: d, StatePath: dir}
	srv := runtimeapi.NewServer(b)
	path := filepath.Join(dir, "runtime.sock")
	require.NoError(t, srv.Start(path))
	defer func() { _ = srv.Close() }()
	vm := resumingVM()
	client := runtimeapi.NewClient(path)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := client.Start(ctx, vm); done <- err }()
	select {
	case <-d.started:
	case <-time.After(3 * time.Second):
		close(d.release)
		t.Fatal("runtime never received start")
	}
	cancel()
	select {
	case err = <-done:
	case <-time.After(time.Second):
		err = errors.New("client kept waiting after cancellation")
	}
	close(d.release)
	// The independent second client can arrive on either side of completion.
	pid, retryErr := runtimeapi.NewClient(path).Start(t.Context(), vm)
	require.NoError(t, retryErr)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, int64(41), pid)
	require.Equal(t, int32(1), d.starts.Load())
}
