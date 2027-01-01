package noderuntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	impdevv1alpha1 "github.com/syscode-labs/imp/api/v1alpha1"
	"github.com/syscode-labs/imp/internal/agent"
	"github.com/syscode-labs/imp/internal/runtimeapi"
)

type stalledPolicyDriver struct {
	fakeDriver
	expired, release chan struct{}
}

func (d *stalledPolicyDriver) RefreshSandboxEgress(ctx context.Context, _ *impdevv1alpha1.ImpVM) error {
	if _, ok := ctx.Deadline(); !ok {
		return errors.New("no runtime policy deadline")
	}
	<-ctx.Done()
	close(d.expired)
	<-d.release // simulate waiting for the canceled command to exit
	return errors.New("command killed")
}

func TestSandboxEgressDeadlineKeepsClaimUntilExit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		vm, other := testVM(), testVM()
		other.Name, other.UID = "other", "other-uid"
		d := &stalledPolicyDriver{expired: make(chan struct{}), release: make(chan struct{})}
		defer close(d.release)
		b := &Backend{Driver: d}
		done := make(chan error, 1)
		start := time.Now()
		go func() { done <- b.RefreshSandboxEgress(context.Background(), vm) }()
		select {
		case err := <-done:
			t.Fatalf("refresh returned before command cleanup: %v", err)
		case <-d.expired:
		}
		require.Equal(t, 15*time.Second, time.Since(start))
		_, _, err := b.lifecycle.claim(vm, true)
		require.ErrorContains(t, err, "conflicting VM operation")
		op, _, err := b.lifecycle.claim(other, true)
		require.NoError(t, err)
		b.lifecycle.finish(op)

		d.release <- struct{}{}
		require.ErrorIs(t, <-done, context.DeadlineExceeded)
		b.Driver = &fakeDriver{}
		require.NoError(t, b.RefreshSandboxEgress(t.Context(), vm))
	})
}

func TestSandboxEgressUsesExclusiveVMClaim(t *testing.T) {
	vm := testVM()
	b := &Backend{Driver: &fakeDriver{}}
	server := runtimeapi.NewServer(b)
	// macOS temporary test paths can exceed the Unix socket path limit.
	dir, err := os.MkdirTemp("/tmp", "imp-egress")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "runtime.sock")
	require.NoError(t, server.Start(socket))
	t.Cleanup(func() { _ = server.Close() })
	c := runtimeapi.NewClient(socket)
	// An update must neither join a pending start nor overlap a stop.
	for _, exclusive := range []bool{false, true} {
		op, _, err := b.lifecycle.claim(vm, exclusive)
		require.NoError(t, err)
		require.ErrorContains(t, c.RefreshSandboxEgress(t.Context(), vm), "conflicting VM operation")
		b.lifecycle.finish(op)
		require.NoError(t, c.RefreshSandboxEgress(t.Context(), vm))
	}
}

func TestBackendStartPersistsRuntimeInventory(t *testing.T) {
	t.Parallel()

	vm := testVM()
	driver := &fakeDriver{startPID: 42, state: agent.VMState{Running: true, PID: 42, IP: "10.0.0.2"}}
	backend := &Backend{Driver: driver, StatePath: t.TempDir()}

	pid, err := backend.Start(context.Background(), vm)
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if pid != 42 {
		t.Fatalf("Start() PID = %d, want 42", pid)
	}

	record, err := backend.inventory().load(vm.UID)
	if err != nil {
		t.Fatalf("load() error = %v", err)
	}
	if record.UID != vm.UID || record.Namespace != vm.Namespace || record.Name != vm.Name || record.PID != 42 || record.IP != "10.0.0.2" {
		t.Fatalf("inventory record = %#v, want VM identity, PID, and IP", record)
	}
}

func TestBackendStopRemovesRuntimeInventoryAfterSuccessfulStop(t *testing.T) {
	t.Parallel()

	vm := testVM()
	driver := &fakeDriver{startPID: 42, state: agent.VMState{Running: true, PID: 42, IP: "10.0.0.2"}}
	backend := &Backend{Driver: driver, StatePath: t.TempDir()}
	if _, err := backend.Start(context.Background(), vm); err != nil {
		t.Fatalf("Start() error = %v", err)
	}

	if err := backend.Stop(context.Background(), vm); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if _, err := backend.inventory().load(vm.UID); !errors.Is(err, errInventoryNotFound) {
		t.Fatalf("load() error = %v, want inventory removed", err)
	}
}

func TestBackendStopRetainsRuntimeInventoryAfterFailedStop(t *testing.T) {
	t.Parallel()

	vm := testVM()
	driver := &fakeDriver{startPID: 42, state: agent.VMState{Running: true, PID: 42, IP: "10.0.0.2"}, stopErr: errors.New("stop failed")}
	backend := &Backend{Driver: driver, StatePath: t.TempDir()}
	if _, err := backend.Start(context.Background(), vm); err != nil {
		t.Fatalf("Start() error = %v", err)
	}

	if err := backend.Stop(context.Background(), vm); err == nil {
		t.Fatal("Stop() error = nil, want error")
	}
	if _, err := backend.inventory().load(vm.UID); err != nil {
		t.Fatalf("load() error = %v, want inventory retained", err)
	}
}

func TestBackendGetReattachesLiveVMFromRuntimeInventory(t *testing.T) {
	t.Parallel()

	vm := testVM()
	vm.Status.RuntimePID = 42
	statePath := t.TempDir()
	starter := &Backend{Driver: &fakeDriver{startPID: 42, state: agent.VMState{Running: true, PID: 42, IP: "10.0.0.2"}}, StatePath: statePath}
	if _, err := starter.Start(context.Background(), vm); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	restartedDriver := &fakeDriver{alive: true}
	restarted := &Backend{Driver: restartedDriver, StatePath: statePath}

	state, err := restarted.Get(context.Background(), vm)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if !state.Running || state.PID != 42 || state.IP != "10.0.0.2" {
		t.Fatalf("Get() = %#v, want recovered runtime state", state)
	}
	if restartedDriver.reattachCalls != 1 {
		t.Fatalf("Reattach() calls = %d, want 1", restartedDriver.reattachCalls)
	}
}

func TestBackendGetDoesNotReattachWhenStatusPIDDoesNotMatchInventory(t *testing.T) {
	t.Parallel()

	vm := testVM()
	statePath := t.TempDir()
	starter := &Backend{Driver: &fakeDriver{startPID: 42, state: agent.VMState{Running: true, PID: 42, IP: "10.0.0.2"}}, StatePath: statePath}
	if _, err := starter.Start(context.Background(), vm); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	vm.Status.RuntimePID = 99
	restartedDriver := &fakeDriver{alive: true}

	state, err := (&Backend{Driver: restartedDriver, StatePath: statePath}).Get(context.Background(), vm)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if state.Running {
		t.Fatalf("Get() = %#v, want not running", state)
	}
	if restartedDriver.reattachCalls != 0 {
		t.Fatalf("Reattach() calls = %d, want 0", restartedDriver.reattachCalls)
	}
}

func testVM() *impdevv1alpha1.ImpVM {
	return &impdevv1alpha1.ImpVM{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "worker", UID: types.UID("vm-uid")},
	}
}

type fakeDriver struct {
	startPID int64
	state    agent.VMState
	stopErr  error
	alive    bool

	reattachCalls int
}

func (d *fakeDriver) Start(context.Context, *impdevv1alpha1.ImpVM) (int64, error) {
	return d.startPID, nil
}
func (d *fakeDriver) Stop(context.Context, *impdevv1alpha1.ImpVM) error { return d.stopErr }
func (d *fakeDriver) Inspect(context.Context, *impdevv1alpha1.ImpVM) (agent.VMState, error) {
	return d.state, nil
}
func (d *fakeDriver) RefreshSandboxEgress(context.Context, *impdevv1alpha1.ImpVM) error {
	return nil
}
func (d *fakeDriver) Reattach(context.Context, *impdevv1alpha1.ImpVM) error {
	d.reattachCalls++
	return nil
}
func (d *fakeDriver) IsAlive(int64) bool { return d.alive }
func (d *fakeDriver) Snapshot(context.Context, *impdevv1alpha1.ImpVM, string) (agent.SnapshotResult, error) {
	return agent.SnapshotResult{}, nil
}
func (d *fakeDriver) GetVSockPath(string) (string, bool) { return "", false }

func TestBackendLinkStatsUsesRuntimeOwnedImplementation(t *testing.T) {
	backend := &Backend{LinkStatsFunc: func(_ context.Context, tapName string) (uint64, error) {
		if tapName != "imptap-test" {
			t.Fatalf("tapName = %q, want imptap-test", tapName)
		}
		return 5678, nil
	}}

	got, err := backend.LinkStats(context.Background(), "imptap-test")
	if err != nil {
		t.Fatalf("LinkStats() error = %v", err)
	}
	if got != 5678 {
		t.Fatalf("LinkStats() = %d, want 5678", got)
	}
}
