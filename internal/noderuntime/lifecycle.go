package noderuntime

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"

	imp "github.com/syscode-labs/imp/api/v1alpha1"
	"github.com/syscode-labs/imp/internal/runtimeapi"
)

// Socket names are scoped to namespace/name. A replacement UID cannot
// safely start on that name until the previous operation finishes.
type lifecycle struct {
	mu     sync.Mutex
	active map[types.NamespacedName]*operation
}

type operation struct {
	key       types.NamespacedName
	target    inventoryRecord
	exclusive bool
	done      chan struct{}
	pid       int64
	err       error
}

// A suspend directory may be reused across successive sleep cycles.
func recordFor(vm *imp.ImpVM, pid int64, ip string) inventoryRecord {
	r := inventoryRecord{UID: vm.UID, Namespace: vm.Namespace, Name: vm.Name, PID: pid, IP: ip,
		NodeName: vm.Spec.NodeName, Snapshot: vm.Status.SuspendSnapshotPath}
	if vm.Status.SuspendedAt != nil {
		r.SuspendedAt = vm.Status.SuspendedAt.UnixNano()
	}
	return r
}

func (l *lifecycle) claim(vm *imp.ImpVM, exclusive bool) (*operation, bool, error) {
	if vm == nil || vm.UID == "" || vm.Namespace == "" || vm.Name == "" {
		return nil, false, errors.New("VM identity required")
	}
	key := types.NamespacedName{Namespace: vm.Namespace, Name: vm.Name}
	target := recordFor(vm, 0, "")
	l.mu.Lock()
	defer l.mu.Unlock()
	if op := l.active[key]; op != nil {
		if exclusive || op.exclusive || op.target != target {
			return nil, false, fmt.Errorf("conflicting VM operation for %s", key)
		}
		return op, false, nil
	}
	if l.active == nil {
		l.active = make(map[types.NamespacedName]*operation)
	}
	op := &operation{key: key, target: target, exclusive: exclusive, done: make(chan struct{})}
	l.active[key] = op
	return op, true, nil
}

func (l *lifecycle) finish(op *operation) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.active, op.key)
	close(op.done)
}

// Start joins concurrent starts for the same VM and restore source. The
// runtime owns the operation even when an individual RPC client disconnects.
func (b *Backend) Start(ctx context.Context, vm *imp.ImpVM) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if vm != nil && vm.Status.Phase == imp.VMPhaseResuming && vm.Status.SuspendSnapshotPath == "" {
		return 0, errors.New("resume requires a suspend snapshot")
	}
	op, owner, err := b.lifecycle.claim(vm, false)
	if err != nil {
		return 0, err
	}
	if !owner {
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-op.done:
			return op.pid, op.err
		}
	}
	defer b.lifecycle.finish(op)
	op.pid, op.err = b.start(ctx, vm)
	return op.pid, op.err
}

func (b *Backend) start(ctx context.Context, vm *imp.ImpVM) (pid int64, err error) {
	if vm.Status.SuspendSnapshotPath != "" {
		if pid, err := b.restoredPID(ctx, vm); err != nil || pid != 0 {
			return pid, err
		}
	}
	pid, err = b.Driver.Start(ctx, vm)
	if vm.Status.SuspendSnapshotPath != "" {
		// Keep the lifecycle claim until we know whether a failed attempt left
		// anything running. The caller may release capacity only on confirmation.
		launched := pid
		defer func() {
			if err == nil {
				return
			}
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			defer cancel()
			if launched > 0 {
				if stopErr := b.Driver.Stop(cleanup, vm); stopErr != nil {
					err = errors.Join(err, fmt.Errorf("stop incomplete restore: %w", stopErr))
					return
				}
				if b.Driver.IsAlive(launched) {
					return
				}
			}
			if active, checkErr := b.restoredPID(cleanup, vm); active == 0 && checkErr == nil {
				err = &runtimeapi.StoppedRestoreError{Cause: err}
			}
		}()
	}
	if err != nil {
		return 0, err
	}
	state, err := b.Driver.Inspect(ctx, vm)
	if err != nil {
		return 0, fmt.Errorf("inspect started VM: %w", err)
	}
	if vm.Status.SuspendSnapshotPath != "" && (!state.Running || state.PID != pid || pid <= 0) {
		return 0, errors.New("restored VM process could not be confirmed")
	}
	if err := b.inventory().save(recordFor(vm, pid, state.IP)); err != nil {
		return 0, fmt.Errorf("persist started VM: %w", err)
	}
	return pid, nil
}

// A response or status patch can be lost after a successful restore. Require
// agreement between the live driver and durable inventory before reusing it.
func (b *Backend) restoredPID(ctx context.Context, vm *imp.ImpVM) (int64, error) {
	state, err := b.Driver.Inspect(ctx, vm)
	if err != nil {
		return 0, fmt.Errorf("inspect before resume: %w", err)
	}
	record, err := b.inventory().load(vm.UID)
	if err != nil && !errors.Is(err, errInventoryNotFound) {
		return 0, fmt.Errorf("read resume inventory: %w", err)
	}
	if state.Running {
		if err != nil || state.PID <= 0 || record != recordFor(vm, state.PID, record.IP) {
			return 0, errors.New("running VM does not match resume inventory")
		}
		return state.PID, nil
	}
	if err == nil && record.PID > 0 && b.Driver.IsAlive(record.PID) {
		return 0, errors.New("live VM inventory requires reattachment before resume")
	}
	return 0, nil
}
