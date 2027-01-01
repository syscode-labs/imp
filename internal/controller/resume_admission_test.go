package controller

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	imp "github.com/syscode-labs/imp/api/v1alpha1"
)

// Simulate an informer whose list still shows zero occupants after each write.
type staleCapacityCache struct{ client.Client }

func (c staleCapacityCache) List(ctx context.Context, out client.ObjectList, opts ...client.ListOption) error {
	if vms, ok := out.(*imp.ImpVMList); ok {
		vms.Items = nil
		return nil
	}
	return c.Client.List(ctx, out, opts...)
}

func admissionFixture(t *testing.T, n int) (*ImpVMReconciler, client.Client, []*imp.ImpVM) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, core.AddToScheme(scheme))
	require.NoError(t, imp.AddToScheme(scheme))
	node := &core.Node{ObjectMeta: meta.ObjectMeta{Name: "home", Labels: map[string]string{labelImpEnabled: "true"}}}
	node.Status.Allocatable = core.ResourceList{core.ResourceCPU: resource.MustParse("8"), core.ResourceMemory: resource.MustParse("8Gi")}
	node.Status.Conditions = []core.NodeCondition{{Type: core.NodeReady, Status: core.ConditionTrue}}
	profile := &imp.ClusterImpNodeProfile{ObjectMeta: meta.ObjectMeta{Name: "home"}, Spec: imp.ClusterImpNodeProfileSpec{MaxImpVMs: 1}}
	class := &imp.ImpVMClass{ObjectMeta: meta.ObjectMeta{Name: "guest"}, Spec: imp.ImpVMClassSpec{VCPU: 1, MemoryMiB: 512}}
	objects := []client.Object{node, profile, class}
	var vms []*imp.ImpVM
	now := meta.NewTime(time.Now().Truncate(time.Second))
	for i := range n {
		name := fmt.Sprintf("vm-%d", i)
		vm := &imp.ImpVM{ObjectMeta: meta.ObjectMeta{Name: name, Namespace: "default", UID: types.UID(name), Generation: 1, Finalizers: []string{finalizerImp}}}
		vm.Spec.ClassRef = &imp.ClusterObjectRef{Name: "guest"}
		vm.Spec.NodeName = "home"
		vm.Spec.DesiredState = imp.VMDesiredStateScaleToZero
		vm.Status.Phase = imp.VMPhaseSuspended
		vm.Status.SuspendSnapshotPath = "/test/" + name
		vm.Status.SuspendedAt = &now
		vm.Status.ResumeRequest = &imp.ResumeRequest{Generation: 1, NodeName: "home", SuspendedAt: now}
		objects = append(objects, vm)
		vms = append(vms, vm)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&imp.ImpVM{}).WithObjects(objects...).Build()
	r := &ImpVMReconciler{Client: staleCapacityCache{c}, APIReader: c, Recorder: record.NewFakeRecorder(n + 1)}
	return r, c, vms
}

func TestConcurrentAdmission(t *testing.T) {
	for _, cold := range []bool{false, true} {
		t.Run(fmt.Sprintf("with-placement-%t", cold), func(t *testing.T) {
			r, c, vms := admissionFixture(t, 12)
			if cold {
				newVM := vms[0].DeepCopy()
				newVM.Name = "new"
				newVM.ResourceVersion = ""
				newVM.UID = "new"
				newVM.Spec.NodeName = ""
				newVM.Spec.DesiredState = imp.VMDesiredStateRunning
				newVM.Status = imp.ImpVMStatus{Phase: imp.VMPhasePending}
				require.NoError(t, c.Create(t.Context(), newVM))
				vms = append(vms, newVM)
			}
			begin := make(chan struct{})
			errors := make(chan error, len(vms))
			var group sync.WaitGroup
			for _, vm := range vms {
				group.Go(func() {
					<-begin
					_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(vm)})
					errors <- err
				})
			}
			close(begin)
			group.Wait()
			close(errors)
			for err := range errors {
				require.NoError(t, err)
			}
			all := &imp.ImpVMList{}
			require.NoError(t, c.List(t.Context(), all))
			occupied := 0
			for _, vm := range all.Items {
				switch vm.Status.Phase {
				case imp.VMPhaseResuming, imp.VMPhaseScheduled:
					occupied++
				case imp.VMPhaseSuspended:
					require.NotNil(t, vm.Status.ResumeRequest)
				case imp.VMPhasePending:
					require.Empty(t, vm.Spec.NodeName)
				default:
					t.Fatalf("unexpected phase %s", vm.Status.Phase)
				}
			}
			require.Equal(t, 1, occupied)
		})
	}
}

func TestAdmissionGuards(t *testing.T) {
	for name, alter := range map[string]func(*imp.ImpVM){
		"generation": func(vm *imp.ImpVM) { vm.Status.ResumeRequest.Generation++ },
		"source":     func(vm *imp.ImpVM) { vm.Status.ResumeRequest.NodeName = "elsewhere" },
		"suspension": func(vm *imp.ImpVM) { vm.Status.ResumeRequest.SuspendedAt = meta.NewTime(time.Unix(1, 0)) },
		"cancel":     func(vm *imp.ImpVM) { vm.Spec.DesiredState = imp.VMDesiredStateSuspended },
	} {
		t.Run(name, func(t *testing.T) {
			r, c, vms := admissionFixture(t, 1)
			vm := vms[0]
			key := client.ObjectKeyFromObject(vm)
			require.NoError(t, c.Get(t.Context(), key, vm))
			alter(vm)
			if name == "cancel" {
				require.NoError(t, c.Update(t.Context(), vm))
			} else {
				require.NoError(t, c.Status().Update(t.Context(), vm))
			}
			_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
			require.NoError(t, err)
			current := &imp.ImpVM{}
			require.NoError(t, c.Get(t.Context(), key, current))
			require.Equal(t, imp.VMPhaseSuspended, current.Status.Phase)
			require.Nil(t, current.Status.ResumeRequest)
		})
	}
}

func TestAdmissionStaleWriteAndRetry(t *testing.T) {
	r, c, vms := admissionFixture(t, 1)
	key := client.ObjectKeyFromObject(vms[0])
	vm := &imp.ImpVM{}
	require.NoError(t, c.Get(t.Context(), key, vm))
	stale := vm.DeepCopy()
	later := meta.NewTime(time.Now().Add(time.Hour).Truncate(time.Second))
	vm.Status.ResumeRequest.RetryAfter = &later
	require.NoError(t, c.Status().Update(t.Context(), vm))
	_, err := r.admitResume(t.Context(), stale)
	require.Error(t, err)
	result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
	require.NoError(t, c.Get(t.Context(), key, vm))
	require.Equal(t, imp.VMPhaseSuspended, vm.Status.Phase)
	r.Now = func() time.Time { return later.Time }
	_, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
	require.NoError(t, err)
	require.NoError(t, c.Get(t.Context(), key, vm))
	require.Equal(t, imp.VMPhaseResuming, vm.Status.Phase)
	require.Nil(t, vm.Status.ResumeRequest.RetryAfter)
}

func TestAdmissionWaitsForUsableNode(t *testing.T) {
	for _, state := range []string{"network unavailable", "deleting", "missing label"} {
		t.Run(state, func(t *testing.T) {
			ctx := t.Context()
			r, c, vms := admissionFixture(t, 1)
			node := &core.Node{}
			require.NoError(t, c.Get(ctx, client.ObjectKey{Name: "home"}, node))
			const role = "node-role.kubernetes.io/worker"
			switch state {
			case "missing label":
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(vms[0]), vms[0]))
				vms[0].Spec.NodeSelector = map[string]string{role: ""}
				require.NoError(t, c.Update(ctx, vms[0]))
			case "deleting":
				node.Finalizers = []string{"test.imp.dev/hold"}
				require.NoError(t, c.Update(ctx, node))
				require.NoError(t, c.Delete(ctx, node))
			case "network unavailable":
				node.Status.Conditions = append(node.Status.Conditions, core.NodeCondition{Type: core.NodeNetworkUnavailable, Status: core.ConditionTrue})
				require.NoError(t, c.Status().Update(ctx, node))
			}

			cold := &imp.ImpVM{Spec: imp.ImpVMSpec{ClassRef: vms[0].Spec.ClassRef, NodeSelector: vms[0].Spec.NodeSelector}}
			placement, err := r.schedule(ctx, cold)
			require.NoError(t, err)
			if placement != "" {
				t.Errorf("unexpected placement on %q", placement)
			}

			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(vms[0])}
			result, err := r.Reconcile(ctx, req)
			require.NoError(t, err)
			vm := &imp.ImpVM{}
			require.NoError(t, c.Get(ctx, req.NamespacedName, vm))
			require.Equal(t, imp.VMPhaseSuspended, vm.Status.Phase)
			require.Positive(t, result.RequeueAfter)
			require.Equal(t, vms[0].Status.ResumeRequest, vm.Status.ResumeRequest)
			require.Equal(t, vms[0].Status.SuspendSnapshotPath, vm.Status.SuspendSnapshotPath)
			require.Equal(t, "home", vm.Spec.NodeName)

			switch state {
			case "deleting":
				return
			case "missing label":
				node.Labels[role] = ""
				require.NoError(t, c.Update(ctx, node))
			case "network unavailable":
				node.Status.Conditions[1].Status = core.ConditionFalse
				require.NoError(t, c.Status().Update(ctx, node))
			}
			placement, err = r.schedule(ctx, cold)
			require.NoError(t, err)
			require.Equal(t, "home", placement)
			_, err = r.Reconcile(ctx, req)
			require.NoError(t, err)
			require.NoError(t, c.Get(ctx, req.NamespacedName, vm))
			require.Equal(t, imp.VMPhaseResuming, vm.Status.Phase)
		})
	}
}

func TestAdmissionPinnedToOriginalNode(t *testing.T) {
	r, c, vms := admissionFixture(t, 1)
	node := &core.Node{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKey{Name: "home"}, node))
	other := node.DeepCopy()
	other.Name = "free"
	other.ResourceVersion = ""
	require.NoError(t, c.Create(t.Context(), other))
	node.Spec.Unschedulable = true
	require.NoError(t, c.Update(t.Context(), node))
	key := client.ObjectKeyFromObject(vms[0])
	_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
	require.NoError(t, err)
	vm := &imp.ImpVM{}
	require.NoError(t, c.Get(t.Context(), key, vm))
	require.Equal(t, imp.VMPhaseSuspended, vm.Status.Phase)
	require.Equal(t, "home", vm.Spec.NodeName)
	require.NotNil(t, vm.Status.ResumeRequest)
}

type interruptedClassRead struct{ client.Reader }

func (c interruptedClassRead) Get(ctx context.Context, key client.ObjectKey, out client.Object, opts ...client.GetOption) error {
	if _, ok := out.(*imp.ImpVMClass); ok && key.Name == "new-class" {
		return context.DeadlineExceeded
	}
	return c.Reader.Get(ctx, key, out, opts...)
}

func TestAdmissionUnknownIncoming(t *testing.T) {
	r, c, vms := admissionFixture(t, 1)
	ctx := t.Context()
	profile := &imp.ClusterImpNodeProfile{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Name: "home"}, profile))
	profile.Spec = imp.ClusterImpNodeProfileSpec{VCPUCapacity: 1}
	require.NoError(t, c.Update(ctx, profile))
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(vms[0])})
	require.NoError(t, err)
	for _, ref := range []imp.ImpVMSpec{
		{ClassRef: &imp.ClusterObjectRef{Name: "new-class"}},
		{TemplateRef: &imp.LocalObjectRef{Name: "missing-template"}},
	} {
		r.APIReader = interruptedClassRead{c}
		node, err := r.schedule(ctx, &imp.ImpVM{Spec: ref})
		require.Empty(t, node)
		require.Error(t, err)
	}
}

func TestAdmissionWaitsForStop(t *testing.T) {
	for name, limit := range map[string]imp.ClusterImpNodeProfileSpec{
		"slot":   {MaxImpVMs: 1},
		"cpu":    {VCPUCapacity: 1},
		"memory": {MemoryMiB: defaultMemoryReserveMiB + 512},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			r, c, vms := admissionFixture(t, 2)
			p := &imp.ClusterImpNodeProfile{}
			require.NoError(t, c.Get(ctx, client.ObjectKey{Name: "home"}, p))
			p.Spec = limit
			require.NoError(t, c.Update(ctx, p))
			owner, waiting := vms[0], vms[1]
			owner.Status = imp.ImpVMStatus{Phase: imp.VMPhaseRunning, NodeName: "home", RuntimePID: 1234}
			require.NoError(t, c.Status().Update(ctx, owner))
			require.NoError(t, c.Delete(ctx, owner))
			step := func(vm *imp.ImpVM) {
				t.Helper()
				key := client.ObjectKeyFromObject(vm)
				_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
				require.NoError(t, err)
				require.NoError(t, c.Get(ctx, key, vm))
			}
			step(owner)
			require.Equal(t, imp.VMPhaseTerminating, owner.Status.Phase)
			require.Equal(t, "home", owner.Status.NodeName)
			next := &imp.ImpVM{Spec: imp.ImpVMSpec{ClassRef: waiting.Spec.ClassRef}}
			node, err := r.schedule(ctx, next)
			require.NoError(t, err)
			require.Empty(t, node, "placement used capacity before stop")
			step(waiting)
			require.Equal(t, imp.VMPhaseSuspended, waiting.Status.Phase)
			// The agent clears ownership only after Stop and local cleanup.
			owner.Status.NodeName = ""
			owner.Status.RuntimePID = 0
			require.NoError(t, c.Status().Update(ctx, owner))
			node, err = r.schedule(ctx, next)
			require.NoError(t, err)
			require.Equal(t, "home", node)
			step(waiting)
			require.Equal(t, imp.VMPhaseResuming, waiting.Status.Phase)
		})
	}
}
