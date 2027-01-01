package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	impdevv1alpha1 "github.com/syscode-labs/imp/api/v1alpha1"
)

// pidCounter generates monotonically increasing fake PIDs.
var pidCounter int64

type stubVM struct {
	pid int64
	ip  string
}

// StubDriver is a VMDriver for testing and CI.
// It simulates VM start/stop/inspect without any real processes.
// Safe for concurrent use.
type StubDriver struct {
	mu         sync.Mutex
	states     map[string]*stubVM // keyed by "namespace/name"
	startErr   error
	stopErr    error
	inspectErr error

	// IsAliveResult is returned by IsAlive.
	IsAliveResult bool
	// ReattachCalls records the vmKey of each Reattach call for test assertions.
	ReattachCalls []string
	// ReattachErr is returned by Reattach (one-shot, cleared after use).
	ReattachErr error
}

// InjectStartError causes the next Start call to return err (one-shot).
func (d *StubDriver) InjectStartError(err error) { d.mu.Lock(); d.startErr = err; d.mu.Unlock() }

// InjectStopError causes the next Stop call to return err (one-shot).
func (d *StubDriver) InjectStopError(err error) { d.mu.Lock(); d.stopErr = err; d.mu.Unlock() }

// InjectInspectError causes the next Inspect call to return err (one-shot).
func (d *StubDriver) InjectInspectError(err error) { d.mu.Lock(); d.inspectErr = err; d.mu.Unlock() }

// NewStubDriver creates a new StubDriver with empty state.
func NewStubDriver() *StubDriver {
	return &StubDriver{states: make(map[string]*stubVM)}
}

func vmKey(vm *impdevv1alpha1.ImpVM) string {
	return fmt.Sprintf("%s/%s", vm.Namespace, vm.Name)
}

// Start allocates a fake PID and IP and marks the VM as running immediately.
func (d *StubDriver) Start(_ context.Context, vm *impdevv1alpha1.ImpVM) (int64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.startErr != nil {
		err := d.startErr
		d.startErr = nil
		return 0, err
	}
	pid := atomic.AddInt64(&pidCounter, 1) + 10000
	ip := fmt.Sprintf("192.168.100.%d", pid%254+1)
	d.states[vmKey(vm)] = &stubVM{pid: pid, ip: ip}
	return pid, nil
}

// Stop removes the VM's entry.
func (d *StubDriver) Stop(_ context.Context, vm *impdevv1alpha1.ImpVM) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopErr != nil {
		err := d.stopErr
		d.stopErr = nil
		return err
	}
	delete(d.states, vmKey(vm))
	return nil
}

// Inspect returns the current state. Returns running=false if not started or already stopped.
func (d *StubDriver) Inspect(_ context.Context, vm *impdevv1alpha1.ImpVM) (VMState, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.inspectErr != nil {
		err := d.inspectErr
		d.inspectErr = nil
		return VMState{}, err
	}
	s, ok := d.states[vmKey(vm)]
	if !ok {
		return VMState{Running: false}, nil
	}
	return VMState{Running: true, IP: s.ip, PID: s.pid}, nil
}

// Snapshot writes placeholder files to destDir and returns their paths.
// Returns an error if the VM is not currently running.
func (d *StubDriver) Snapshot(_ context.Context, vm *impdevv1alpha1.ImpVM, destDir string) (SnapshotResult, error) {
	d.mu.Lock()
	_, ok := d.states[vmKey(vm)]
	d.mu.Unlock()
	if !ok {
		return SnapshotResult{}, fmt.Errorf("VM %s/%s is not running", vm.Namespace, vm.Name)
	}
	statePath := filepath.Join(destDir, "vm.state")
	memPath := filepath.Join(destDir, "vm.mem")
	if err := os.WriteFile(statePath, []byte("stub-state"), 0o600); err != nil {
		return SnapshotResult{}, err
	}
	if err := os.WriteFile(memPath, []byte("stub-mem"), 0o600); err != nil {
		return SnapshotResult{}, err
	}
	if err := os.WriteFile(statePath+".rootfs", []byte("stub-rootfs"), 0o600); err != nil {
		return SnapshotResult{}, err
	}
	return SnapshotResult{StatePath: statePath, MemPath: memPath}, nil
}

// IsAlive returns IsAliveResult. The pid argument is ignored.
func (d *StubDriver) IsAlive(_ int64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.IsAliveResult
}

// Reattach records the call and returns ReattachErr (one-shot, cleared after use).
func (d *StubDriver) Reattach(_ context.Context, vm *impdevv1alpha1.ImpVM) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.ReattachCalls = append(d.ReattachCalls, vmKey(vm))
	if d.ReattachErr != nil {
		err := d.ReattachErr
		d.ReattachErr = nil
		return err
	}
	return nil
}
