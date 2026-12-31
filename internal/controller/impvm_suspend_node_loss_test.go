package controller

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	imp "github.com/syscode-labs/imp/api/v1alpha1"
)

func nodeLossFixture(t *testing.T, vm *imp.ImpVM, nodes ...client.Object) *ImpVMReconciler {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, imp.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(vm).WithObjects(vm).WithObjects(nodes...).Build()
	return &ImpVMReconciler{Client: c, Scheme: scheme, Recorder: record.NewFakeRecorder(10)}
}

func localSleepVM() *imp.ImpVM {
	saved := metav1.NewTime(time.Unix(100, 0))
	return &imp.ImpVM{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "asleep", Finalizers: []string{finalizerImp}},
		Spec:       imp.ImpVMSpec{NodeName: "source", Lifecycle: imp.VMLifecycleEphemeral, ClassRef: &imp.ClusterObjectRef{Name: "small"}, Image: "test", DesiredState: imp.VMDesiredStateScaleToZero},
		Status:     imp.ImpVMStatus{NodeName: "source", Phase: imp.VMPhaseSuspended, IP: "192.0.2.34", SuspendedAt: &saved, SuspendSnapshotPath: "/snapshots/asleep"},
	}
}

func TestNodeLossPreservesLocalState(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		phase                  imp.VMPhase
		persistent, reschedule bool
	}{
		{"sleeping", imp.VMPhaseSuspended, false, false},
		{"saving", imp.VMPhaseSuspending, false, false},
		{"restoring", imp.VMPhaseResuming, false, false},
		{"persistent", imp.VMPhaseSuspended, true, false},
		{"automatic rescheduling", imp.VMPhaseResuming, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vm := localSleepVM()
			vm.Status.Phase = tc.phase
			if tc.persistent {
				vm.Spec.Lifecycle = imp.VMLifecyclePersistent
			}
			vm.Spec.RescheduleOnNodeLoss = tc.reschedule
			if tc.phase == imp.VMPhaseSuspending {
				vm.Status.SuspendSnapshotPath = ""
				vm.Status.SuspendedAt = nil
			}
			r := nodeLossFixture(t, vm)
			ctx := t.Context()
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(vm)}
			check := func(healthy bool) {
				t.Helper()
				result, err := r.Reconcile(ctx, req)
				require.NoError(t, err)
				got := &imp.ImpVM{}
				require.NoError(t, r.Get(ctx, req.NamespacedName, got))
				require.Equal(t, vm.Spec.NodeName, got.Spec.NodeName)
				require.Equal(t, vm.Status.NodeName, got.Status.NodeName)
				require.Equal(t, vm.Status.Phase, got.Status.Phase)
				require.Equal(t, vm.Status.IP, got.Status.IP)
				require.Equal(t, vm.Status.SuspendSnapshotPath, got.Status.SuspendSnapshotPath)
				require.True(t, vm.Status.SuspendedAt.Equal(got.Status.SuspendedAt))
				require.Positive(t, result.RequeueAfter)
				if healthy {
					require.True(t, apimeta.IsStatusConditionTrue(got.Status.Conditions, imp.ConditionNodeHealthy))
				} else {
					require.True(t, apimeta.IsStatusConditionFalse(got.Status.Conditions, imp.ConditionNodeHealthy))
					ready := apimeta.FindStatusCondition(got.Status.Conditions, imp.ConditionReady)
					require.NotNil(t, ready)
					require.Equal(t, metav1.ConditionFalse, ready.Status)
					require.Equal(t, "SuspendNodeUnavailable", ready.Reason)
				}
			}
			check(false)
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: vm.Spec.NodeName}}
			require.NoError(t, r.Create(ctx, node))
			check(false)
			node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
			require.NoError(t, r.Status().Update(ctx, node))
			check(true)
		})
	}
}

func TestNodeLossStaleRunningCannotUnassignSuspendedVM(t *testing.T) {
	vm := localSleepVM()
	r := nodeLossFixture(t, vm)
	stale := &imp.ImpVM{}
	ctx := t.Context()
	key := client.ObjectKeyFromObject(vm)
	require.NoError(t, r.Get(ctx, key, stale))
	// A stale cache still sees Running when the agent finishes the suspend.
	saved := stale.DeepCopy()
	stale.Status = imp.ImpVMStatus{Phase: imp.VMPhaseRunning, NodeName: "source"}
	require.NoError(t, r.Status().Update(ctx, stale))
	saved.ResourceVersion = stale.ResourceVersion
	require.NoError(t, r.Status().Update(ctx, saved))
	_, err := r.syncStatus(ctx, stale)
	require.True(t, apierrors.IsConflict(err), "expected a write conflict, got %v", err)
	current := &imp.ImpVM{}
	require.NoError(t, r.Get(ctx, key, current))
	require.Equal(t, vm.Spec.NodeName, current.Spec.NodeName)
	require.Equal(t, vm.Status.Phase, current.Status.Phase)
	require.Equal(t, vm.Status.SuspendSnapshotPath, current.Status.SuspendSnapshotPath)
}

func TestNodeLossMissingAssignmentCannotMoveSavedState(t *testing.T) {
	vm := localSleepVM()
	vm.Spec.NodeName = ""
	other := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "other", Labels: map[string]string{labelImpEnabled: "true"}},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
	r := nodeLossFixture(t, vm, other)
	ctx := t.Context()
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(vm)}
	_, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	got := &imp.ImpVM{}
	require.NoError(t, r.Get(ctx, req.NamespacedName, got))
	require.Empty(t, got.Spec.NodeName)
	require.Equal(t, vm.Status.Phase, got.Status.Phase)
	require.Equal(t, vm.Status.NodeName, got.Status.NodeName)
	require.Equal(t, vm.Status.SuspendSnapshotPath, got.Status.SuspendSnapshotPath)
	require.True(t, apimeta.IsStatusConditionFalse(got.Status.Conditions, imp.ConditionReady))
}

func TestNodeLossRescheduleRetryPreservesSuspendSource(t *testing.T) {
	vm := localSleepVM()
	vm.Status.Phase = imp.VMPhaseFailed
	vm.Spec.RestartPolicy = &imp.RestartPolicy{Mode: "reschedule"}
	r := nodeLossFixture(t, vm)
	ctx := t.Context()
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(vm)}
	for range 2 {
		_, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
	}
	current := &imp.ImpVM{}
	require.NoError(t, r.Get(ctx, req.NamespacedName, current))
	require.Equal(t, vm.Spec.NodeName, current.Spec.NodeName)
	require.Equal(t, vm.Status.SuspendSnapshotPath, current.Status.SuspendSnapshotPath)
	require.Equal(t, imp.VMPhaseFailed, current.Status.Phase)
	require.Zero(t, current.Status.RestartCount)
	ready := apimeta.FindStatusCondition(current.Status.Conditions, imp.ConditionReady)
	require.NotNil(t, ready)
	require.Equal(t, "SuspendRescheduleUnsupported", ready.Reason)
}

func TestNodeLossRetryChecksFailureVersion(t *testing.T) {
	for _, tc := range []struct {
		name, mode, exhausted string
		current               bool
	}{
		{"current failure", "reschedule", "", true},
		{"reschedule", "reschedule", "", false},
		{"in place", "in-place", "", false},
		{"manual reset", "reschedule", "manual-reset", false},
		{"cool down", "reschedule", "cool-down", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vm := localSleepVM()
			vm.Spec.RestartPolicy = &imp.RestartPolicy{Mode: tc.mode, OnExhaustion: tc.exhausted}
			failed := vm.DeepCopy()
			failed.Status = imp.ImpVMStatus{Phase: imp.VMPhaseFailed, NodeName: vm.Spec.NodeName}
			if tc.exhausted != "" {
				failed.Status.RestartCount = 5
			}
			r := nodeLossFixture(t, failed)
			ctx := t.Context()
			key := client.ObjectKeyFromObject(vm)
			require.NoError(t, r.Get(ctx, key, failed))
			if !tc.current {
				// The VM recovered and suspended since the cached failure.
				vm.ResourceVersion = failed.ResourceVersion
				require.NoError(t, r.Status().Update(ctx, vm))
			}
			_, err := r.handleFailed(ctx, failed)
			got := &imp.ImpVM{}
			require.NoError(t, r.Get(ctx, key, got))
			if tc.current {
				require.NoError(t, err)
				require.Empty(t, got.Spec.NodeName)
				require.Equal(t, imp.VMPhasePending, got.Status.Phase)
				require.Equal(t, int32(1), got.Status.RestartCount)
				require.NotNil(t, got.Status.NextRetryAfter)
				return
			}
			require.Equal(t, vm.Spec.NodeName, got.Spec.NodeName)
			require.Equal(t, vm.Status, got.Status)
			require.True(t, apierrors.IsConflict(err), "expected a write conflict, got %v", err)
		})
	}
}

func TestNodeLossDoesNotDisableExpiry(t *testing.T) {
	vm := localSleepVM()
	vm.Spec.NodeName = ""
	vm.Spec.ExpireAfter = &metav1.Duration{Duration: time.Minute}
	started := metav1.NewTime(time.Unix(1, 0))
	vm.Status.RunningAt = &started
	r := nodeLossFixture(t, vm)
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(vm)}
	_, err := r.Reconcile(t.Context(), req)
	require.NoError(t, err)
	current := &imp.ImpVM{}
	require.NoError(t, r.Get(t.Context(), req.NamespacedName, current))
	require.False(t, current.DeletionTimestamp.IsZero())
}

func TestNodeLossInterruptedRescheduleCountsOnce(t *testing.T) {
	vm := localSleepVM()
	vm.Spec.RestartPolicy = &imp.RestartPolicy{Mode: "reschedule"}
	vm.Status = imp.ImpVMStatus{Phase: imp.VMPhaseFailed, NodeName: vm.Spec.NodeName}
	// Placement was cleared but the retry status write never reached the API.
	vm.Spec.NodeName = ""
	r := nodeLossFixture(t, vm)
	req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(vm)}
	for range 2 {
		_, err := r.Reconcile(t.Context(), req)
		require.NoError(t, err)
	}
	got := &imp.ImpVM{}
	require.NoError(t, r.Get(t.Context(), req.NamespacedName, got))
	require.Equal(t, imp.VMPhasePending, got.Status.Phase)
	require.Equal(t, int32(1), got.Status.RestartCount)
	require.NotNil(t, got.Status.NextRetryAfter)
}
