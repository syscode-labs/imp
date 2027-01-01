//go:build linux

package agent

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	sandbox "github.com/syscode-labs/imp/api/sandbox/v1alpha1"
	imp "github.com/syscode-labs/imp/api/v1alpha1"
)

func runningSandboxVM() *imp.ImpVM {
	sb := &sandbox.ImpSandbox{ObjectMeta: metav1.ObjectMeta{Name: "box", Namespace: "team", UID: "box-id"}}
	ref := metav1.NewControllerRef(sb, sandbox.GroupVersion.WithKind("ImpSandbox"))
	return &imp.ImpVM{
		ObjectMeta: metav1.ObjectMeta{Name: sb.Name, Namespace: sb.Namespace, UID: "vm-id", OwnerReferences: []metav1.OwnerReference{*ref}},
		Spec:       imp.ImpVMSpec{NodeName: "node", Lifecycle: imp.VMLifecyclePersistent},
		Status:     imp.ImpVMStatus{Phase: imp.VMPhaseRunning, RuntimePID: 1234},
	}
}

func TestRunningResultOwnership(t *testing.T) {
	r := &ImpVMReconciler{NodeName: "node", RetryInterval: 7 * time.Second}
	base := runningSandboxVM()
	require.Equal(t, r.RetryInterval, r.runningResult(base).RequeueAfter)
	for name, mutate := range map[string]func(*imp.ImpVM){
		"label only": func(v *imp.ImpVM) {
			v.OwnerReferences = nil
			v.Labels = map[string]string{sandbox.SandboxOwnerLabel: v.Name}
		},
		"empty UID":      func(v *imp.ImpVM) { v.OwnerReferences[0].UID = "" },
		"wrong name":     func(v *imp.ImpVM) { v.OwnerReferences[0].Name = "other" },
		"wrong kind":     func(v *imp.ImpVM) { v.OwnerReferences[0].Kind = "Other" },
		"wrong group":    func(v *imp.ImpVM) { v.OwnerReferences[0].APIVersion = "other/v1alpha1" },
		"not controller": func(v *imp.ImpVM) { v.OwnerReferences[0].Controller = nil },
		"other node":     func(v *imp.ImpVM) { v.Spec.NodeName = "elsewhere" },
		"ephemeral":      func(v *imp.ImpVM) { v.Spec.Lifecycle = imp.VMLifecycleEphemeral },
		"deleting":       func(v *imp.ImpVM) { now := metav1.Now(); v.DeletionTimestamp = &now },
		"runner":         func(v *imp.ImpVM) { v.Spec.RunnerConfigSecret = "config" },
	} {
		t.Run(name, func(t *testing.T) {
			v := base.DeepCopy()
			mutate(v)
			require.Zero(t, r.runningResult(v))
		})
	}
	r.SZ = &ScaleToZero{interval: 15 * time.Second}
	base.Spec.DesiredState = imp.VMDesiredStateScaleToZero
	require.Equal(t, r.SZ.interval, r.runningResult(base).RequeueAfter)
}

func TestRunningSandboxRecheck(t *testing.T) {
	ctx := t.Context()
	scheme := runtime.NewScheme()
	require.NoError(t, imp.AddToScheme(scheme))
	vm := runningSandboxVM()
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(vm).WithStatusSubresource(vm).Build()
	key := client.ObjectKeyFromObject(vm)
	require.NoError(t, c.Get(ctx, key, vm))
	driver := NewStubDriver()
	r := &ImpVMReconciler{NodeName: vm.Spec.NodeName, Client: c, Driver: driver}
	driver.IsAliveResult = true
	res, err := r.handleRunning(ctx, vm)
	require.NoError(t, err)
	require.Len(t, driver.ReattachCalls, 1)
	require.Equal(t, r.retryInterval(), res.RequeueAfter)
	outage := errors.New("inspection unavailable")
	driver.InjectInspectError(outage)
	_, err = r.handleRunning(ctx, vm)
	require.ErrorIs(t, err, outage)
	current := &imp.ImpVM{}
	require.NoError(t, c.Get(ctx, key, current))
	require.Equal(t, vm.ResourceVersion, current.ResourceVersion)

	// A newer VM observation wins over a stale process exit.
	driver.IsAliveResult = false
	current.Status.RuntimePID++
	require.NoError(t, c.Status().Update(ctx, current))
	_, err = r.handleRunning(ctx, vm)
	require.True(t, apierrors.IsConflict(err), "expected a status conflict, got %v", err)
	require.NoError(t, c.Get(ctx, key, current))
	require.Equal(t, imp.VMPhaseRunning, current.Status.Phase)
	res, err = r.handleRunning(ctx, current)
	require.NoError(t, err)
	require.Zero(t, res)
	require.NoError(t, c.Get(ctx, key, current))
	require.Equal(t, imp.VMPhaseFailed, current.Status.Phase)
}
