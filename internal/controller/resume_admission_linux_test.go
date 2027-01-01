//go:build linux

package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	imp "github.com/syscode-labs/imp/api/v1alpha1"
	"github.com/syscode-labs/imp/internal/agent"
)

func TestResumeAdmission(t *testing.T) {
	type limits = imp.ClusterImpNodeProfileSpec
	for _, tc := range []struct {
		name    string
		profile limits
		want    int
	}{
		{"two", limits{VCPUCapacity: 4, MemoryMiB: 4096, MaxImpVMs: 2}, 2},
		{"one_slot", limits{VCPUCapacity: 4, MemoryMiB: 4096, MaxImpVMs: 1}, 1},
		{"one_cpu", limits{VCPUCapacity: 1, MemoryMiB: 4096, MaxImpVMs: 2}, 1},
		{"one_guest_memory", limits{VCPUCapacity: 4, MemoryMiB: defaultMemoryReserveMiB + 512, MaxImpVMs: 2}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			scheme := runtime.NewScheme()
			if err := core.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			if err := imp.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			node := &core.Node{ObjectMeta: meta.ObjectMeta{Name: "node", Labels: map[string]string{labelImpEnabled: "true"}}}
			node.Status.Allocatable = core.ResourceList{core.ResourceCPU: resource.MustParse("8"), core.ResourceMemory: resource.MustParse("8Gi")}
			node.Status.Conditions = []core.NodeCondition{{Type: core.NodeReady, Status: core.ConditionTrue}}
			profile := &imp.ClusterImpNodeProfile{ObjectMeta: meta.ObjectMeta{Name: node.Name}, Spec: tc.profile}
			class := &imp.ImpVMClass{ObjectMeta: meta.ObjectMeta{Name: "guest"}, Spec: imp.ImpVMClassSpec{VCPU: 1, MemoryMiB: 512}}
			guest := func(name string) *imp.ImpVM {
				vm := &imp.ImpVM{ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: name, UID: types.UID(name), Generation: 1, Finalizers: []string{finalizerImp}}}
				vm.Spec.ClassRef = &imp.ClusterObjectRef{Name: class.Name}
				return vm
			}
			a, b := guest("a"), guest("b")
			for _, vm := range []*imp.ImpVM{a, b} {
				vm.Spec.NodeName = node.Name
				vm.Spec.DesiredState = imp.VMDesiredStateRunning
				vm.Status.Phase = imp.VMPhaseSuspended
				vm.Status.SuspendSnapshotPath = t.TempDir()
				now := meta.Now()
				vm.Status.SuspendedAt = &now
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(a).WithObjects(node, profile, class, a, b).Build()
			machine := agent.NewStubDriver()
			r := &agent.ImpVMReconciler{Client: c, APIReader: c, Scheme: scheme, NodeName: node.Name, Driver: machine}
			scheduler := &ImpVMReconciler{Client: c}
			admitNew := func() bool {
				got, err := scheduler.schedule(ctx, guest("new"))
				if err != nil {
					t.Fatal(err)
				}
				return got == node.Name
			}
			admit := func(vm *imp.ImpVM) {
				t.Helper()
				key := client.ObjectKeyFromObject(vm)
				if _, err := scheduler.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
					t.Fatal(err)
				}
				if err := c.Get(ctx, key, vm); err != nil {
					t.Fatal(err)
				}
			}
			step := func(vm *imp.ImpVM) {
				key := client.ObjectKeyFromObject(vm)
				if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
					t.Fatal(err)
				}
				if err := c.Get(ctx, key, vm); err != nil {
					t.Fatal(err)
				}
			}
			if !admitNew() {
				t.Fatal("empty node rejected control placement")
			}
			// Both requests must survive an agent restart without consuming a slot.
			step(a)
			step(b)
			if a.Status.Phase != imp.VMPhaseSuspended || b.Status.Phase != imp.VMPhaseSuspended || !admitNew() {
				t.Fatal("agent bypassed admission")
			}
			admit(a)
			if a.Status.Phase != imp.VMPhaseResuming {
				t.Fatal("first guest denied")
			}
			spare := admitNew()
			if spare != (tc.want == 2) {
				t.Fatalf("unexpected placement control %t", spare)
			}
			// Rebuild from API state after leadership changes.
			scheduler = &ImpVMReconciler{Client: c}
			admit(b)
			step(a)
			step(b)
			running := 0
			for _, vm := range []*imp.ImpVM{a, b} {
				state, err := machine.Inspect(ctx, vm)
				if err != nil {
					t.Fatal(err)
				}
				if state.Running && vm.Status.Phase == imp.VMPhaseRunning {
					running++
				}
			}
			if running != tc.want {
				t.Fatalf("after admission %d running, want %d", running, tc.want)
			}
			if tc.want == 1 {
				if b.Status.Phase != imp.VMPhaseSuspended || b.Status.SuspendSnapshotPath == "" {
					t.Fatal("lost queued snapshot")
				}
				if err := machine.Stop(ctx, a); err != nil {
					t.Fatal(err)
				}
				a.Status.Phase = imp.VMPhaseSuspended
				a.Status.RuntimePID = 0
				a.Status.SuspendSnapshotPath = t.TempDir()
				now := meta.Now()
				a.Status.SuspendedAt = &now
				if err := c.Status().Update(ctx, a); err != nil {
					t.Fatal(err)
				}
				admit(b)
				step(b)
				if b.Status.Phase != imp.VMPhaseRunning {
					t.Fatal("queued guest could not use released slot")
				}
			}
		})
	}
}

type confirmedRestoreFailure struct{ error }

func (confirmedRestoreFailure) RestoreStopped() bool { return true }

func TestResumeAdmissionFailure(t *testing.T) {
	for _, confirmed := range []bool{true, false} {
		r, c, vms := admissionFixture(t, 2)
		ctx := t.Context()
		machine := agent.NewStubDriver()
		a := &agent.ImpVMReconciler{Client: c, APIReader: c, NodeName: "home", Driver: machine, RetryInterval: time.Minute}
		req := func(i int) ctrl.Request { return ctrl.Request{NamespacedName: client.ObjectKeyFromObject(vms[i])} }
		_, err := r.Reconcile(ctx, req(0))
		require.NoError(t, err)
		failure := errors.New("unknown outcome")
		if confirmed {
			failure = confirmedRestoreFailure{failure}
		}
		machine.InjectStartError(failure)
		_, err = a.Reconcile(ctx, req(0))
		require.ErrorIs(t, err, failure)
		first := &imp.ImpVM{}
		require.NoError(t, c.Get(ctx, req(0).NamespacedName, first))
		require.NotEmpty(t, first.Status.SuspendSnapshotPath)
		require.NotNil(t, first.Status.ResumeRequest)
		_, err = r.Reconcile(ctx, req(0))
		require.NoError(t, err)
		_, err = r.Reconcile(ctx, req(1))
		require.NoError(t, err)
		second := &imp.ImpVM{}
		require.NoError(t, c.Get(ctx, req(1).NamespacedName, second))
		if confirmed {
			require.Equal(t, imp.VMPhaseSuspended, first.Status.Phase)
			require.NotNil(t, first.Status.ResumeRequest.RetryAfter)
			require.Equal(t, imp.VMPhaseResuming, second.Status.Phase)
			_, err = a.Reconcile(ctx, req(1))
			require.NoError(t, err)
			state, err := machine.Inspect(ctx, second)
			require.NoError(t, err)
			require.True(t, state.Running)
		} else {
			require.Equal(t, imp.VMPhaseResuming, first.Status.Phase)
			require.Equal(t, imp.VMPhaseSuspended, second.Status.Phase)
		}
	}
}

func TestResumeAdmissionChecksLiveIdentity(t *testing.T) {
	r, c, vms := admissionFixture(t, 1)
	ctx := t.Context()
	key := client.ObjectKeyFromObject(vms[0])
	req := ctrl.Request{NamespacedName: key}
	_, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	stale := &imp.ImpVM{}
	require.NoError(t, c.Get(ctx, key, stale))
	require.Equal(t, imp.VMPhaseResuming, stale.Status.Phase)
	replacement := stale.DeepCopy()
	replacement.UID = "replacement"
	live := fake.NewClientBuilder().WithScheme(c.Scheme()).WithObjects(replacement).Build()
	machine := agent.NewStubDriver()
	a := &agent.ImpVMReconciler{Client: c, APIReader: live, NodeName: "home", Driver: machine}
	_, err = a.Reconcile(ctx, req)
	require.NoError(t, err)
	state, err := machine.Inspect(ctx, stale)
	require.NoError(t, err)
	require.False(t, state.Running)
}

// A guest can exit or change between Start and the agent's next observation.
type restoreObservation struct {
	*agent.StubDriver
	pid   int64
	state agent.VMState
}

func (d restoreObservation) Start(context.Context, *imp.ImpVM) (int64, error) {
	return d.pid, nil
}

func (d restoreObservation) Inspect(context.Context, *imp.ImpVM) (agent.VMState, error) {
	return d.state, nil
}

func TestResumeAdmissionRequiresLiveProcess(t *testing.T) {
	for _, tc := range []struct {
		name  string
		pid   int64
		state agent.VMState
	}{
		{"stopped", 42, agent.VMState{PID: 42}},
		{"different_process", 42, agent.VMState{Running: true, PID: 43}},
		{"no_pid", 0, agent.VMState{Running: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, c, vms := admissionFixture(t, 1)
			ctx := t.Context()
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(vms[0])}
			_, err := r.Reconcile(ctx, req)
			require.NoError(t, err)
			before := &imp.ImpVM{}
			require.NoError(t, c.Get(ctx, req.NamespacedName, before))
			require.Equal(t, imp.VMPhaseResuming, before.Status.Phase)

			driver := restoreObservation{agent.NewStubDriver(), tc.pid, tc.state}
			node := &agent.ImpVMReconciler{Client: c, APIReader: c, NodeName: "home", Driver: driver}
			_, err = node.Reconcile(ctx, req)
			after := &imp.ImpVM{}
			require.NoError(t, c.Get(ctx, req.NamespacedName, after))
			require.Equal(t, imp.VMPhaseResuming, after.Status.Phase)
			require.Equal(t, before.Status, after.Status)
			require.Error(t, err)
		})
	}
}

func TestResumeAdmissionChecksLiveExpiry(t *testing.T) {
	now := time.Now()
	past := meta.NewTime(now.Add(-time.Hour))
	future := meta.NewTime(now.Add(time.Hour))
	ttl := &meta.Duration{Duration: time.Minute}
	for _, tc := range []struct {
		name          string
		ttl           *meta.Duration
		first, expiry *meta.Time
		start         bool
	}{
		{"expired grant", ttl, &past, &past, false},
		{"deadline pending", ttl, &past, nil, false},
		{"stored deadline wins", ttl, &past, &future, true},
		{"disabled", &meta.Duration{}, &past, &past, true},
		{"unset", nil, &past, &past, true},
		{"no first run", ttl, nil, &past, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, cache, vms := admissionFixture(t, 1)
			vm := vms[0]
			ctx := t.Context()
			key := client.ObjectKeyFromObject(vm)
			require.NoError(t, cache.Get(ctx, key, vm))
			vm.Status.Phase = imp.VMPhaseResuming
			require.NoError(t, cache.Status().Update(ctx, vm))

			// Only the live read has the lifetime information.
			vm.Spec.ExpireAfter, vm.Status.RunningAt, vm.Status.ExpiresAt = tc.ttl, tc.first, tc.expiry
			live := fake.NewClientBuilder().WithScheme(cache.Scheme()).WithObjects(vm).Build()
			driver := agent.NewStubDriver()
			a := &agent.ImpVMReconciler{Client: cache, APIReader: live, NodeName: "home", Driver: driver}
			_, err := a.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			require.NoError(t, err)
			state, err := driver.Inspect(ctx, vm)
			require.NoError(t, err)
			require.Equal(t, tc.start, state.Running)
			if !tc.start {
				after := &imp.ImpVM{}
				require.NoError(t, cache.Get(ctx, key, after))
				require.Equal(t, vm.ResourceVersion, after.ResourceVersion)
			}
		})
	}
}
