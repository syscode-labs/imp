/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	impdevv1alpha1 "github.com/syscode-labs/imp/api/v1alpha1"
)

func newWarmPoolTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(s))
	require.NoError(t, impdevv1alpha1.AddToScheme(s))
	return s
}

// TestWarmPoolReconciler_idleWhenNoBaseSnapshot verifies that the pool stays idle
// when the referenced ImpVMSnapshot has no elected base snapshot yet.
func TestWarmPoolReconciler_idleWhenNoBaseSnapshot(t *testing.T) {
	scheme := newWarmPoolTestScheme(t)

	pool := &impdevv1alpha1.ImpWarmPool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-pool",
			UID:       "pool-uid",
			Namespace: "default",
		},
		Spec: impdevv1alpha1.ImpWarmPoolSpec{
			SnapshotRef:  "my-snap",
			Size:         2,
			TemplateName: "my-template",
		},
	}

	pool.Status.ReadyCount = 1
	// Snapshot with no BaseSnapshot elected.
	snap := &impdevv1alpha1.ImpVMSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-snap",
			Namespace: "default",
		},
		Spec: impdevv1alpha1.ImpVMSnapshotSpec{
			SourceVMName:      "source-vm",
			SourceVMNamespace: "default",
			Storage:           impdevv1alpha1.SnapshotStorageSpec{Type: "node-local"},
		},
		Status: impdevv1alpha1.ImpVMSnapshotStatus{
			BaseSnapshot: "", // not elected
		},
	}

	tpl := &impdevv1alpha1.ImpVMTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-template",
			Namespace: "default",
		},
		Spec: impdevv1alpha1.ImpVMTemplateSpec{
			ClassRef: impdevv1alpha1.ClusterObjectRef{Name: "standard"},
			Image:    "ghcr.io/example/myvm:latest",
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&impdevv1alpha1.ImpWarmPool{}).
		WithObjects(pool, snap, tpl).
		Build()

	r := &ImpWarmPoolReconciler{
		Client: fakeClient,
		Scheme: scheme,
	}

	result, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: client.ObjectKey{Namespace: "default", Name: "my-pool"},
	})
	require.NoError(t, err)
	assert.True(t, result.RequeueAfter > 0, "should requeue when pool is idle")

	require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(pool), pool))
	assert.Zero(t, pool.Status.ReadyCount)
	// No VMs should have been created.
	vmList := &impdevv1alpha1.ImpVMList{}
	require.NoError(t, fakeClient.List(context.Background(), vmList, client.InNamespace("default")))
	assert.Len(t, vmList.Items, 0, "no VMs should be created when pool is idle")
}

// TestWarmPoolReconciler_createsPoolVMs verifies that the reconciler creates spec.size
// VMs when the snapshot has an elected base snapshot.
func TestWarmPoolReconciler_createsPoolVMs(t *testing.T) {
	scheme := newWarmPoolTestScheme(t)

	pool := &impdevv1alpha1.ImpWarmPool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-pool",
			UID:       "pool-uid",
			Namespace: "default",
		},
		Spec: impdevv1alpha1.ImpWarmPoolSpec{
			SnapshotRef:  "my-snap",
			Size:         2,
			TemplateName: "my-template",
		},
	}

	snap, childSnap := electedPoolSnapshots("default", "my-snap", "my-snap-exec")

	tpl := &impdevv1alpha1.ImpVMTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-template",
			Namespace: "default",
		},
		Spec: impdevv1alpha1.ImpVMTemplateSpec{
			ClassRef:    impdevv1alpha1.ClusterObjectRef{Name: "standard"},
			Image:       "ghcr.io/example/myvm:latest",
			RunnerLayer: "example.org/runner:v1",
			CiliumLayer: "example.org/cilium:v1",
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&impdevv1alpha1.ImpWarmPool{}).
		WithObjects(pool, snap, childSnap, tpl).
		Build()

	r := &ImpWarmPoolReconciler{
		Client: fakeClient,
		Scheme: scheme,
	}

	result, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: client.ObjectKey{Namespace: "default", Name: "my-pool"},
	})
	require.NoError(t, err)
	assert.True(t, result.RequeueAfter > 0, "should requeue after pool reconciliation")

	// 2 VMs should have been created.
	vmList := &impdevv1alpha1.ImpVMList{}
	require.NoError(t, fakeClient.List(context.Background(), vmList,
		client.InNamespace("default"),
		client.MatchingLabels{impdevv1alpha1.LabelWarmPool: "my-pool"},
	))
	assert.Len(t, vmList.Items, 2, "should create spec.size VMs")

	for _, vm := range vmList.Items {
		assert.Equal(t, "my-pool", vm.Labels[impdevv1alpha1.LabelWarmPool],
			"VM should carry the warm-pool label")
		assert.Equal(t, "my-snap-exec", vm.Spec.SnapshotRef,
			"VM should reference the elected base snapshot")
		assert.Equal(t, tpl.Spec.RunnerLayer, vm.Spec.RunnerLayer)
		assert.Equal(t, tpl.Spec.CiliumLayer, vm.Spec.CiliumLayer)
	}
}

// TestWarmPoolReconciler_doesNotExceedSize verifies that no new VMs are created
// when the pool already has spec.size active members.
func TestWarmPoolReconciler_doesNotExceedSize(t *testing.T) {
	scheme := newWarmPoolTestScheme(t)

	pool := &impdevv1alpha1.ImpWarmPool{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-pool",
			UID:       "pool-uid",
			Namespace: "default",
		},
		Spec: impdevv1alpha1.ImpWarmPoolSpec{
			SnapshotRef:  "my-snap",
			Size:         2,
			TemplateName: "my-template",
		},
	}

	snap, childSnap := electedPoolSnapshots("default", "my-snap", "my-snap-exec")

	tpl := &impdevv1alpha1.ImpVMTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-template",
			Namespace: "default",
		},
		Spec: impdevv1alpha1.ImpVMTemplateSpec{
			ClassRef: impdevv1alpha1.ClusterObjectRef{Name: "standard"},
			Image:    "ghcr.io/example/myvm:latest",
		},
	}

	// Two current VMs owned by the pool, one still starting.
	vm1 := &impdevv1alpha1.ImpVM{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-pool-vm-1",
			Namespace: "default",
			Labels:    map[string]string{impdevv1alpha1.LabelWarmPool: "my-pool"},
		},
		Spec: impdevv1alpha1.ImpVMSpec{
			SnapshotRef: "my-snap-exec",
			ClassRef:    &tpl.Spec.ClassRef, Image: tpl.Spec.Image,
		},
		Status: impdevv1alpha1.ImpVMStatus{
			Phase: impdevv1alpha1.VMPhaseRunning,
		},
	}
	vm2 := &impdevv1alpha1.ImpVM{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-pool-vm-2",
			Namespace: "default",
			Labels:    map[string]string{impdevv1alpha1.LabelWarmPool: "my-pool"},
		},
		Spec: impdevv1alpha1.ImpVMSpec{
			SnapshotRef: "my-snap-exec",
			ClassRef:    &tpl.Spec.ClassRef, Image: tpl.Spec.Image,
		},
		Status: impdevv1alpha1.ImpVMStatus{
			Phase: impdevv1alpha1.VMPhasePending,
		},
	}

	require.NoError(t, ctrl.SetControllerReference(pool, vm1, scheme))
	require.NoError(t, ctrl.SetControllerReference(pool, vm2, scheme))
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&impdevv1alpha1.ImpWarmPool{}, &impdevv1alpha1.ImpVM{}).
		WithObjects(pool, snap, childSnap, tpl, vm1, vm2).
		Build()

	r := &ImpWarmPoolReconciler{
		Client: fakeClient,
		Scheme: scheme,
	}

	_, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: client.ObjectKey{Namespace: "default", Name: "my-pool"},
	})
	require.NoError(t, err)

	// Still only 2 VMs — none created.
	vmList := &impdevv1alpha1.ImpVMList{}
	require.NoError(t, fakeClient.List(context.Background(), vmList,
		client.InNamespace("default"),
		client.MatchingLabels{impdevv1alpha1.LabelWarmPool: "my-pool"},
	))
	assert.Len(t, vmList.Items, 2, "should not create additional VMs when pool is at capacity")
}

func TestWarmPoolReconciler_accounting(t *testing.T) {
	type vmType = impdevv1alpha1.ImpVM
	past := metav1.NewTime(time.Now().Add(-time.Minute))
	for _, tc := range []struct {
		name    string
		alter   func(*vmType)
		ready   int32
		created int
	}{
		{"owned", func(*vmType) {}, 1, 0},
		{"label only", func(vm *vmType) { vm.OwnerReferences = nil }, 0, 1},
		{"previous pool", func(vm *vmType) { vm.OwnerReferences[0].UID = "old" }, 0, 1},
		{"different snapshot", func(vm *vmType) { vm.Spec.SnapshotRef = "previous" }, 0, 0},
		{"different image", func(vm *vmType) { vm.Spec.Image = "changed" }, 0, 0},
		{"different runner layer", func(vm *vmType) { vm.Spec.RunnerLayer = "previous" }, 0, 0},
		{"different Cilium layer", func(vm *vmType) { vm.Spec.CiliumLayer = "previous" }, 0, 0},
		{"different network", func(vm *vmType) { vm.Spec.NetworkRef = &impdevv1alpha1.LocalObjectRef{Name: "other"} }, 0, 0},
		{"different class", func(vm *vmType) { vm.Spec.ClassRef = nil }, 0, 0},
		{"different group", func(vm *vmType) { vm.Spec.NetworkGroup = "other" }, 0, 0},
		{"unexpired", func(vm *vmType) {
			vm.Status.RunningAt = &past
			vm.Spec.ExpireAfter = &metav1.Duration{Duration: time.Hour}
		}, 1, 0},
		{"expired", func(vm *vmType) { vm.Status.ExpiresAt = &past }, 0, 0},
		{"expiry status pending", func(vm *vmType) {
			vm.Status.RunningAt = &past
			vm.Spec.ExpireAfter = &metav1.Duration{Duration: time.Minute}
		}, 0, 0},
		{"deleting", func(vm *vmType) { vm.DeletionTimestamp = &past; vm.Finalizers = []string{"test.imp.dev/pending"} }, 0, 0},
		{"failed", func(vm *vmType) { vm.Status.Phase = impdevv1alpha1.VMPhaseFailed }, 0, 1},
		{"automatic restart", func(vm *vmType) {
			vm.Status.Phase = impdevv1alpha1.VMPhaseFailed
			vm.Spec.RestartPolicy = &impdevv1alpha1.RestartPolicy{Mode: "in-place"}
		}, 0, 0},
		{"retry pending", func(vm *vmType) {
			vm.Status.Phase = impdevv1alpha1.VMPhaseFailed
			vm.Spec.RestartPolicy = &impdevv1alpha1.RestartPolicy{Mode: "reschedule"}
			vm.Status.RestartCount = 1
			next := metav1.NewTime(time.Now().Add(time.Hour))
			vm.Status.NextRetryAfter = &next
		}, 0, 0},
		{"cool down", func(vm *vmType) {
			vm.Status.Phase = impdevv1alpha1.VMPhaseFailed
			vm.Spec.RestartPolicy = &impdevv1alpha1.RestartPolicy{OnExhaustion: "cool-down"}
			vm.Status.RestartCount = 5
		}, 0, 0},
		{"manual reset pending", func(vm *vmType) {
			vm.Status.Phase = impdevv1alpha1.VMPhaseFailed
			vm.Spec.RestartPolicy = &impdevv1alpha1.RestartPolicy{OnExhaustion: "manual-reset"}
			vm.Status.RestartCount = 5
		}, 0, 0},
		{"manual reset required", func(vm *vmType) {
			vm.Status.Phase = impdevv1alpha1.VMPhaseRetryExhausted
			vm.Spec.RestartPolicy = &impdevv1alpha1.RestartPolicy{OnExhaustion: "manual-reset"}
			vm.Status.RestartCount = 5
		}, 0, 0},
		{"terminal after retries", func(vm *vmType) {
			vm.Status.Phase = impdevv1alpha1.VMPhaseFailed
			vm.Spec.RestartPolicy = &impdevv1alpha1.RestartPolicy{OnExhaustion: "fail"}
			vm.Status.RestartCount = 5
		}, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := newWarmPoolTestScheme(t)
			pool := &impdevv1alpha1.ImpWarmPool{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "ns", UID: "owner"}}
			pool.Spec = impdevv1alpha1.ImpWarmPoolSpec{TemplateName: "tpl", SnapshotRef: "snap", Size: 1}
			pool.Status.ReadyCount = 2
			tpl := &impdevv1alpha1.ImpVMTemplate{ObjectMeta: metav1.ObjectMeta{Name: "tpl", Namespace: "ns"}}
			tpl.Spec.Image = "image"
			tpl.Spec.ClassRef.Name = "class"
			snap, childSnap := electedPoolSnapshots("ns", "snap", "selected")
			vm := &vmType{ObjectMeta: metav1.ObjectMeta{Name: "existing", Namespace: "ns", UID: "guest", Labels: map[string]string{impdevv1alpha1.LabelWarmPool: "pool"}}}
			vm.Spec = impdevv1alpha1.ImpVMSpec{ClassRef: &tpl.Spec.ClassRef, Image: tpl.Spec.Image, SnapshotRef: snap.Status.BaseSnapshot}
			vm.Status.Phase = impdevv1alpha1.VMPhaseRunning
			require.NoError(t, ctrl.SetControllerReference(pool, vm, scheme))
			tc.alter(vm)
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(pool, vm).WithObjects(pool, tpl, snap, childSnap, vm).Build()
			r := &ImpWarmPoolReconciler{Client: c, Scheme: scheme}
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(pool)}
			ctx := t.Context()
			for range 2 {
				_, err := r.Reconcile(ctx, req)
				require.NoError(t, err)
				require.NoError(t, c.Get(ctx, req.NamespacedName, pool))
				assert.Equal(t, tc.ready, pool.Status.ReadyCount)
				members := &impdevv1alpha1.ImpVMList{}
				require.NoError(t, c.List(ctx, members))
				require.Len(t, members.Items, 1+tc.created)
				for i := range members.Items {
					current := &members.Items[i]
					if current.Name == vm.Name {
						assert.Equal(t, vm.OwnerReferences, current.OwnerReferences)
						continue
					}
					assert.True(t, metav1.IsControlledBy(current, pool))
					assert.Equal(t, "selected", current.Spec.SnapshotRef)
				}
			}
			// An expired VM remains charged until its deletion completes. The
			// pool must then refill exactly one slot on repeated reconciliation.
			if vm.Status.ExpiresAt != nil {
				require.NoError(t, c.Delete(ctx, vm))
				for range 2 {
					_, err := r.Reconcile(ctx, req)
					require.NoError(t, err)
				}
				remaining := &impdevv1alpha1.ImpVMList{}
				require.NoError(t, c.List(ctx, remaining))
				require.Len(t, remaining.Items, 1)
				assert.NotEqual(t, vm.Name, remaining.Items[0].Name)
				assert.True(t, metav1.IsControlledBy(&remaining.Items[0], pool))
			}
			if tc.ready > 0 {
				require.NoError(t, c.Delete(ctx, tpl))
				_, err := r.Reconcile(ctx, req)
				require.NoError(t, err)
				require.NoError(t, c.Get(ctx, req.NamespacedName, pool))
				assert.Zero(t, pool.Status.ReadyCount)
			}

		})
	}
}

func electedPoolSnapshots(ns, parent, selected string) (*impdevv1alpha1.ImpVMSnapshot, *impdevv1alpha1.ImpVMSnapshot) {
	now := metav1.Now()
	snap := &impdevv1alpha1.ImpVMSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: parent, Namespace: ns, UID: "parent-uid"},
		Spec: impdevv1alpha1.ImpVMSnapshotSpec{
			SourceVMName: "source-vm", SourceVMNamespace: ns,
			Storage:      impdevv1alpha1.SnapshotStorageSpec{Type: "node-local"},
			BaseSnapshot: selected,
		},
		Status: impdevv1alpha1.ImpVMSnapshotStatus{BaseSnapshot: selected},
	}
	execution := &impdevv1alpha1.ImpVMSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: selected, Namespace: ns, UID: "child-uid",
			Labels:          map[string]string{impdevv1alpha1.LabelSnapshotParent: parent},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(snap, impdevv1alpha1.GroupVersion.WithKind("ImpVMSnapshot"))}},
		Spec: snap.Spec,
		Status: impdevv1alpha1.ImpVMSnapshotStatus{
			Phase: "Succeeded", TerminatedAt: &now,
			SnapshotPath: "/var/lib/imp/snapshots/" + selected,
		},
	}
	execution.Spec.BaseSnapshot = ""
	return snap, execution
}

func TestWarmPoolReconciler_staleElection(t *testing.T) {
	type snapshot = impdevv1alpha1.ImpVMSnapshot
	for _, tc := range []struct {
		name   string
		change func(*snapshot, *snapshot)
	}{
		{"cleared", func(s, _ *snapshot) { s.Spec.BaseSnapshot = "" }},
		{"reselecting", func(s, _ *snapshot) { s.Spec.BaseSnapshot = "new" }},
		{"missing", func(_, c *snapshot) { c.Name = "other" }},
		{"failed", func(_, c *snapshot) { c.Status.Phase = "Failed" }},
		{"incomplete", func(_, c *snapshot) { c.Status.TerminatedAt = nil }},
		{"deleting", func(_, c *snapshot) {
			now := metav1.Now()
			c.DeletionTimestamp = &now
			c.Finalizers = []string{"test.imp.dev/pending"}
		}},
		{"unowned", func(_, c *snapshot) { c.OwnerReferences = nil }},
		{"previous parent", func(_, c *snapshot) { c.OwnerReferences[0].UID = "old" }},
		{"mislabeled", func(_, c *snapshot) { c.Labels = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := newWarmPoolTestScheme(t)
			pool := &impdevv1alpha1.ImpWarmPool{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "ns", UID: "pool-uid"}}
			pool.Spec = impdevv1alpha1.ImpWarmPoolSpec{TemplateName: "tpl", SnapshotRef: "snap", Size: 2}
			pool.Status.ReadyCount = 1
			tpl := &impdevv1alpha1.ImpVMTemplate{ObjectMeta: metav1.ObjectMeta{Name: "tpl", Namespace: "ns"}}
			tpl.Spec.ClassRef.Name = "class"
			tpl.Spec.Image = "image"
			parent, child := electedPoolSnapshots("ns", "snap", "selected")
			tc.change(parent, child)
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(pool).WithObjects(pool, tpl, parent, child).Build()
			r := &ImpWarmPoolReconciler{Client: c, Scheme: scheme}
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(pool)}
			ctx := t.Context()
			for range 2 {
				_, err := r.Reconcile(ctx, req)
				require.NoError(t, err)
				require.NoError(t, c.Get(ctx, req.NamespacedName, pool))
				require.Zero(t, pool.Status.ReadyCount)
				var vms impdevv1alpha1.ImpVMList
				require.NoError(t, c.List(ctx, &vms))
				require.Empty(t, vms.Items)
			}
		})
	}
}

// Reads lag behind the API server, but writes always go to the server.
type warmPoolStaleCache struct {
	client.Client
	cache client.Reader
}

func (c warmPoolStaleCache) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return c.cache.Get(ctx, key, obj, opts...)
}

func (c warmPoolStaleCache) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	return c.cache.List(ctx, list, opts...)
}

func TestWarmPoolReconciler_staleCache(t *testing.T) {
	for _, change := range []string{"created member", "pool removed", "template removed", "parent removed", "child removed"} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			scheme := newWarmPoolTestScheme(t)
			pool := &impdevv1alpha1.ImpWarmPool{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "ns", UID: "owner"}}
			pool.Spec = impdevv1alpha1.ImpWarmPoolSpec{TemplateName: "tpl", SnapshotRef: "snap", Size: 1}
			tpl := &impdevv1alpha1.ImpVMTemplate{ObjectMeta: metav1.ObjectMeta{Name: "tpl", Namespace: "ns"}}
			tpl.Spec.Image = "image"
			tpl.Spec.ClassRef.Name = "class"
			parent, child := electedPoolSnapshots("ns", "snap", "selected")
			build := func() client.Client {
				return fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(pool).WithObjects(pool, tpl, parent, child).Build()
			}
			live, cache := build(), build()
			r := &ImpWarmPoolReconciler{Client: warmPoolStaleCache{live, cache}, apiReader: live, Scheme: scheme}
			want := 0
			switch change {
			case "created member":
				want = 1
			case "pool removed":
				require.NoError(t, live.Delete(ctx, pool))
			case "template removed":
				require.NoError(t, live.Delete(ctx, tpl))
			case "parent removed":
				require.NoError(t, live.Delete(ctx, parent))
			case "child removed":
				require.NoError(t, live.Delete(ctx, child))
			}
			for range 2 {
				_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(pool)})
				require.NoError(t, err)
				var members impdevv1alpha1.ImpVMList
				require.NoError(t, live.List(ctx, &members))
				require.Len(t, members.Items, want)
			}
		})
	}
}
