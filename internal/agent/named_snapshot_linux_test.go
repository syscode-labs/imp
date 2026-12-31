package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	impdevv1alpha1 "github.com/syscode-labs/imp/api/v1alpha1"
)

type namedSnapshotDriver struct {
	VMDriver
	disk       string
	omitMemory bool
}

func (d namedSnapshotDriver) Snapshot(_ context.Context, _ *impdevv1alpha1.ImpVM, dir string) (SnapshotResult, error) {
	sr := SnapshotResult{StatePath: filepath.Join(dir, "vm.state"), MemPath: filepath.Join(dir, "vm.mem")}
	if err := os.WriteFile(sr.StatePath, []byte("state"), 0o600); err != nil {
		return sr, err
	}
	if !d.omitMemory {
		if err := os.WriteFile(sr.MemPath, []byte("memory"), 0o600); err != nil {
			return sr, err
		}
	}
	if d.disk == "" {
		return sr, nil
	}
	return sr, saveSnapshotDisk(sr.StatePath, d.disk)
}

func TestNamedSnapshotPublication(t *testing.T) {
	base := t.TempDir()
	staging := t.TempDir()
	t.Setenv("TMPDIR", staging)
	snap := &impdevv1alpha1.ImpVMSnapshot{}
	snap.Namespace, snap.Name = "tenant", "capture"
	snap.Labels = map[string]string{impdevv1alpha1.LabelSnapshotParent: "schedule"}
	snap.Spec.Storage.Type = "node-local"
	snap.Spec.Storage.NodeLocal = &impdevv1alpha1.NodeLocalSpec{Path: base}
	vm := &impdevv1alpha1.ImpVM{}
	dest := filepath.Join(base, "tenant", "schedule", "capture")
	run := func(t *testing.T, driver VMDriver) (snapExecResult, error) {
		t.Helper()
		r := ImpVMSnapshotReconciler{Driver: driver}
		result, err := r.executeSnapshot(t.Context(), snap, vm)
		entries, readErr := os.ReadDir(staging)
		require.NoError(t, readErr)
		require.Empty(t, entries)
		return result, err
	}
	for _, tc := range []struct {
		name   string
		driver namedSnapshotDriver
	}{
		{"missing memory", namedSnapshotDriver{disk: "/private/a", omitMemory: true}},
		{"missing disk binding", namedSnapshotDriver{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := run(t, tc.driver)
			require.Error(t, err)
			require.NoDirExists(t, dest)
		})
	}
	t.Run("original disk only", func(t *testing.T) {
		result, err := run(t, namedSnapshotDriver{disk: "/private/a"})
		require.NoError(t, err)
		require.Equal(t, dest, result.path)
		state := filepath.Join(dest, "vm.state")
		require.NoError(t, checkSnapshotDisk(state, "/private/a"))
		require.Error(t, checkSnapshotDisk(state, "/private/b"))
		mem := filepath.Join(dest, "vm.mem")
		require.NoError(t, os.WriteFile(mem, []byte("first"), 0o600))
		_, err = run(t, namedSnapshotDriver{disk: "/private/b"})
		require.Error(t, err)
		require.NoError(t, checkSnapshotDisk(state, "/private/a"))
		data, err := os.ReadFile(mem)
		require.NoError(t, err)
		require.Equal(t, "first", string(data))
	})
}

func TestNamedSnapshotChecksOwnerBeforePause(t *testing.T) {
	vm := &impdevv1alpha1.ImpVM{}
	vm.Namespace, vm.Name = "tenant", "worker"
	proc := &fcProc{}
	d := FirecrackerDriver{procs: map[string]*fcProc{vmKey(vm): proc}}
	_, err := d.Snapshot(t.Context(), vm, t.TempDir())
	require.ErrorContains(t, err, "UID")
	vm.UID = "old"
	proc.uid = "replacement"
	_, err = d.Snapshot(t.Context(), vm, t.TempDir())
	require.ErrorContains(t, err, "UID")
	vm.UID = proc.uid
	_, err = d.Snapshot(t.Context(), vm, t.TempDir())
	require.ErrorContains(t, err, "no machine handle")
}

type replacingSnapshotDriver struct {
	VMDriver
	afterCapture func()
}

func (d replacingSnapshotDriver) Snapshot(ctx context.Context, vm *impdevv1alpha1.ImpVM, dir string) (SnapshotResult, error) {
	result, err := d.VMDriver.Snapshot(ctx, vm, dir)
	if err == nil {
		d.afterCapture()
	}
	return result, err
}

func TestNamedSnapshotCannotCompleteReplacement(t *testing.T) {
	ctx := t.Context()
	scheme := runtime.NewScheme()
	require.NoError(t, impdevv1alpha1.AddToScheme(scheme))
	vm := &impdevv1alpha1.ImpVM{}
	vm.Namespace, vm.Name, vm.Spec.NodeName = "tenant", "worker", "here"
	snap := &impdevv1alpha1.ImpVMSnapshot{}
	snap.Namespace, snap.Name, snap.UID = vm.Namespace, "child", "first"
	snap.Labels = map[string]string{impdevv1alpha1.LabelSnapshotParent: "schedule"}
	snap.Spec.SourceVMNamespace, snap.Spec.SourceVMName = vm.Namespace, vm.Name
	snap.Spec.Storage.Type = "node-local"
	snap.Spec.Storage.NodeLocal = &impdevv1alpha1.NodeLocalSpec{Path: t.TempDir()}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(vm, snap).WithStatusSubresource(snap).Build()
	stub := NewStubDriver()
	_, err := stub.Start(ctx, vm)
	require.NoError(t, err)
	driver := replacingSnapshotDriver{VMDriver: stub, afterCapture: func() {
		require.NoError(t, c.Delete(ctx, snap))
		next := snap.DeepCopy()
		next.UID, next.ResourceVersion = "replacement", ""
		require.NoError(t, c.Create(ctx, next))
	}}
	r := ImpVMSnapshotReconciler{Client: c, Scheme: scheme, Driver: driver, NodeName: vm.Spec.NodeName}
	key := client.ObjectKeyFromObject(snap)
	_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	require.True(t, apierrors.IsConflict(err), "expected conflict, got %v", err)
	current := &impdevv1alpha1.ImpVMSnapshot{}
	require.NoError(t, c.Get(ctx, key, current))
	require.Equal(t, "replacement", string(current.UID))
	require.Empty(t, current.Status)
}
