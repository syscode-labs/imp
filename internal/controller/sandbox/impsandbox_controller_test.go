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

package sandbox

import (
	"context"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	sandboxv1alpha1 "github.com/syscode-labs/imp/api/sandbox/v1alpha1"
	impv1alpha1 "github.com/syscode-labs/imp/api/v1alpha1"
	"github.com/syscode-labs/imp/internal/cnidetect"
	"github.com/syscode-labs/imp/internal/sandboxgateway"
)

func newReconcilerScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(s))
	require.NoError(t, impv1alpha1.AddToScheme(s))
	require.NoError(t, sandboxv1alpha1.AddToScheme(s))
	return s
}

func newTestSandbox() *sandboxv1alpha1.ImpSandbox {
	return &sandboxv1alpha1.ImpSandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "sb", Namespace: "team-a"},
		Spec: sandboxv1alpha1.ImpSandboxSpec{
			ClassRef: &impv1alpha1.ClusterObjectRef{Name: "small"},
			Image:    "alpine:3",
			Tenancy:  sandboxv1alpha1.TenancyStandard,
		},
	}
}

type reconcilerFixture struct {
	r        *ImpSandboxReconciler
	scheme   *runtime.Scheme
	cniStore *cnidetect.Store
}

func newFixture(t *testing.T, objs ...client.Object) *reconcilerFixture {
	t.Helper()
	scheme := newReconcilerScheme(t)
	cniStore := &cnidetect.Store{}
	builder := fake.NewClientBuilder().
		WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			// The fake client does not assign the backing VM UID like the API server does.
			if vm, ok := obj.(*impv1alpha1.ImpVM); ok && vm.UID == "" {
				vm.UID = "test-vm"
			}
			return c.Create(ctx, obj, opts...)
		}}).
		WithScheme(scheme).
		WithStatusSubresource(&sandboxv1alpha1.ImpSandbox{}).
		WithObjects(&corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "kubernetes"},
			Spec:       corev1.ServiceSpec{ClusterIP: "192.0.2.1"},
		}).WithObjects(objs...)
	return &reconcilerFixture{
		scheme:   scheme,
		cniStore: cniStore,
		r: &ImpSandboxReconciler{
			Client:   builder.Build(),
			Scheme:   scheme,
			Recorder: record.NewFakeRecorder(64),
			CNIStore: cniStore,
		},
	}
}

func TestReconcile_createsNetworkAndVM(t *testing.T) {
	f := newFixture(t, newTestSandbox())

	res, err := f.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "sb"}})
	require.NoError(t, err)
	assert.False(t, res.RequeueAfter > 0)

	net := &impv1alpha1.ImpNetwork{}
	require.NoError(t, f.r.Get(context.Background(), types.NamespacedName{Namespace: "team-a", Name: "sb-net"}, net))
	assert.True(t, net.Spec.NAT.Enabled)
	assert.Equal(t, "10.214", net.Spec.Subnet[:len("10.214")])

	vm := &impv1alpha1.ImpVM{}
	require.NoError(t, f.r.Get(context.Background(), types.NamespacedName{Namespace: "team-a", Name: "sb"}, vm))
	assert.Equal(t, impv1alpha1.VMLifecyclePersistent, vm.Spec.Lifecycle)
	assert.Equal(t, "sb-net", vm.Spec.NetworkRef.Name)
	assert.Equal(t, "sb", vm.Labels[sandboxv1alpha1.SandboxOwnerLabel])

	sb := &sandboxv1alpha1.ImpSandbox{}
	require.NoError(t, f.r.Get(context.Background(), types.NamespacedName{Namespace: "team-a", Name: "sb"}, sb))
	assert.Equal(t, "sb", sb.Status.VMName)
	assert.Equal(t, sandboxv1alpha1.TenancyStandard, sb.Status.EffectiveTenancy)
}

func TestReconcile_preservesSchedulerPlacement(t *testing.T) {
	ctx := context.Background()
	sb := newTestSandbox()
	f := newFixture(t, sb)
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)}
	_, err := f.r.Reconcile(ctx, req)
	require.NoError(t, err)

	vm := &impv1alpha1.ImpVM{}
	require.NoError(t, f.r.Get(ctx, req.NamespacedName, vm))
	vm.Spec.NodeName = "worker-a"
	vm.Status.NodeName = "worker-a"
	vm.Status.Phase = impv1alpha1.VMPhaseRunning
	require.NoError(t, f.r.Update(ctx, vm))

	_, err = f.r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, f.r.Get(ctx, req.NamespacedName, vm))
	require.Equal(t, "worker-a", vm.Spec.NodeName)
	require.NoError(t, f.r.Get(ctx, req.NamespacedName, sb))
	require.True(t, apimeta.IsStatusConditionTrue(sb.Status.Conditions, ConditionReady))
}

func TestReconcile_preservesRequestedRunState(t *testing.T) {
	ctx := t.Context()
	sb := newTestSandbox()
	f := newFixture(t, sb)
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)}
	_, err := f.r.Reconcile(ctx, req)
	require.NoError(t, err)

	idle := &metav1.Duration{Duration: 90 * time.Second}
	for _, want := range []impv1alpha1.VMDesiredState{
		impv1alpha1.VMDesiredStateSuspended,
		impv1alpha1.VMDesiredStateRunning,
		impv1alpha1.VMDesiredStateScaleToZero,
	} {
		vm := &impv1alpha1.ImpVM{}
		require.NoError(t, f.r.Get(ctx, req.NamespacedName, vm))
		vm.Spec.DesiredState = want
		vm.Spec.IdleTimeout = idle.DeepCopy()
		vm.Spec.Image = "stale"
		require.NoError(t, f.r.Update(ctx, vm))

		_, err = f.r.Reconcile(ctx, req)
		require.NoError(t, err)
		current := &impv1alpha1.ImpVM{}
		require.NoError(t, f.r.Get(ctx, req.NamespacedName, current))
		assert.Equal(t, want, current.Spec.DesiredState)
		assert.Equal(t, idle, current.Spec.IdleTimeout)
		assert.Equal(t, sb.Spec.Image, current.Spec.Image)
	}
}

func TestReconcile_recreatesDeletedVM(t *testing.T) {
	f := newFixture(t, newTestSandbox())
	ctx := context.Background()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "sb"}}

	_, err := f.r.Reconcile(ctx, req)
	require.NoError(t, err)

	vm := &impv1alpha1.ImpVM{}
	require.NoError(t, f.r.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: "sb"}, vm))
	require.NoError(t, f.r.Delete(ctx, vm))

	_, err = f.r.Reconcile(ctx, req)
	require.NoError(t, err)

	err = f.r.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: "sb"}, vm)
	require.NoError(t, err)
}

func TestReconcile_hardWithoutCiliumIsDenied(t *testing.T) {
	sb := newTestSandbox()
	sb.Spec.Tenancy = sandboxv1alpha1.TenancyHard
	f := newFixture(t, sb)

	res, err := f.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "sb"}})
	require.NoError(t, err)
	assert.True(t, res.RequeueAfter == retryInterval)

	vmList := &impv1alpha1.ImpVMList{}
	require.NoError(t, f.r.List(context.Background(), vmList))
	assert.Empty(t, vmList.Items, "no VM must be created when hard tenancy cannot be enforced")

	got := &sandboxv1alpha1.ImpSandbox{}
	require.NoError(t, f.r.Get(context.Background(), types.NamespacedName{Namespace: "team-a", Name: "sb"}, got))
	cond := findCondition(got.Status.Conditions, ConditionTenancyEnforced)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Contains(t, cond.Message, "requires Cilium")
}

func TestReconcile_hardWithCiliumProceeds(t *testing.T) {
	sb := newTestSandbox()
	sb.Spec.Tenancy = sandboxv1alpha1.TenancyHard
	f := newFixture(t, sb)
	f.cniStore.Set(cnidetect.Result{Provider: cnidetect.ProviderCilium})

	_, err := f.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "sb"}})
	require.NoError(t, err)

	vmList := &impv1alpha1.ImpVMList{}
	require.NoError(t, f.r.List(context.Background(), vmList))
	require.Len(t, vmList.Items, 1)

	got := &sandboxv1alpha1.ImpSandbox{}
	require.NoError(t, f.r.Get(context.Background(), types.NamespacedName{Namespace: "team-a", Name: "sb"}, got))
	assert.Equal(t, sandboxv1alpha1.TenancyHard, got.Status.EffectiveTenancy)
}

func TestReconcile_floorBelowHardDeniedAtReconcilerToo(t *testing.T) {
	cfg := &impv1alpha1.ClusterImpConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
		Spec: impv1alpha1.ClusterImpConfigSpec{
			Sandbox: &impv1alpha1.SandboxConfig{FloorTenancy: "hard"},
		},
	}
	f := newFixture(t, newTestSandbox(), cfg)

	res, err := f.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "sb"}})
	require.NoError(t, err)
	assert.True(t, res.RequeueAfter == retryInterval)

	vmList := &impv1alpha1.ImpVMList{}
	require.NoError(t, f.r.List(context.Background(), vmList))
	assert.Empty(t, vmList.Items)
}

func TestReconcile_attachesReferencedNetworkWithoutCreatingOne(t *testing.T) {
	sb := newTestSandbox()
	sb.Spec.NetworkRef = &impv1alpha1.LocalObjectRef{Name: "shared-net"}
	f := newFixture(t, sb)

	_, err := f.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "sb"}})
	require.NoError(t, err)

	networks := &impv1alpha1.ImpNetworkList{}
	require.NoError(t, f.r.List(context.Background(), networks))
	assert.Empty(t, networks.Items, "referenced networks are not duplicated")
}

func TestAllocateSubnet_lowestFreeSequential(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	first, err := f.r.allocateSubnet(ctx)
	require.NoError(t, err)
	assert.Equal(t, "10.214.0.0/30", first.cidr)
	assert.Equal(t, "0", first.index)

	// Simulate the first allocation being taken.
	f.r.Create(ctx, &impv1alpha1.ImpNetwork{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "n0"},
		Spec:       impv1alpha1.ImpNetworkSpec{Subnet: "10.214.0.0/30"},
	})

	second, err := f.r.allocateSubnet(ctx)
	require.NoError(t, err)
	assert.Equal(t, "10.214.0.4/30", second.cidr)
	assert.Equal(t, "1", second.index)
}

func TestAllocateSubnet_skipsForeignOverlappingNetworks(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// A legacy /24 inside the base block occupies /30 slots 0..63 entirely.
	require.NoError(t, f.r.Create(ctx, &impv1alpha1.ImpNetwork{
		ObjectMeta: metav1.ObjectMeta{Namespace: "other", Name: "legacy"},
		Spec:       impv1alpha1.ImpNetworkSpec{Subnet: "10.214.0.0/24"},
	}))

	got, err := f.r.allocateSubnet(ctx)
	require.NoError(t, err)
	assert.Equal(t, "10.214.1.0/30", got.cidr, "must start after the foreign /24")
	assert.Equal(t, "64", got.index)

	idx, convErr := strconv.Atoi(got.index)
	require.NoError(t, convErr)
	assert.GreaterOrEqual(t, idx, 64)
}

func TestAllocateSubnet_ignoresOutOfRangeNetworks(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	require.NoError(t, f.r.Create(ctx, &impv1alpha1.ImpNetwork{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "user-net"},
		Spec:       impv1alpha1.ImpNetworkSpec{Subnet: "192.168.100.0/24"},
	}))
	require.NoError(t, f.r.Create(ctx, &impv1alpha1.ImpNetwork{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team-a", Name: "bad-net"},
		Spec:       impv1alpha1.ImpNetworkSpec{Subnet: "not-a-cidr"},
	}))

	got, err := f.r.allocateSubnet(ctx)
	require.NoError(t, err)
	assert.Equal(t, "10.214.0.0/30", got.cidr)
}

type brokenNodeDiscovery struct{ client.Client }

func (c brokenNodeDiscovery) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*corev1.NodeList); ok {
		return context.DeadlineExceeded
	}
	return c.Client.List(ctx, list, opts...)
}

func TestNetworkDiscovery(t *testing.T) {
	for _, failure := range []string{"nodes", "service", "headless"} {
		t.Run(failure, func(t *testing.T) {
			ctx := t.Context()
			sb := newTestSandbox()
			sb.UID = "owner"
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}, Spec: corev1.NodeSpec{PodCIDRs: []string{"198.51.100.0/24"}}}
			f := newFixture(t, sb, node)
			key := client.ObjectKey{Namespace: sb.Namespace, Name: sb.Name + "-net"}
			require.NoError(t, f.r.ensureNetwork(ctx, sb, key.Name))
			before := &impv1alpha1.ImpNetwork{}
			require.NoError(t, f.r.Get(ctx, key, before))
			require.Contains(t, before.Spec.Firewall.DenyCIDRs, "198.51.100.0/24")
			require.Contains(t, before.Spec.Firewall.DenyCIDRs, "192.0.2.1/32")

			svc := &corev1.Service{}
			require.NoError(t, f.r.Get(ctx, client.ObjectKey{Namespace: "default", Name: "kubernetes"}, svc))
			switch failure {
			case "nodes":
				f.r.Client = brokenNodeDiscovery{f.r.Client}
			case "service":
				require.NoError(t, f.r.Delete(ctx, svc))
			case "headless":
				svc.Spec.ClusterIP = corev1.ClusterIPNone
				require.NoError(t, f.r.Update(ctx, svc))
			}

			after := &impv1alpha1.ImpNetwork{}
			assert.Error(t, f.r.ensureNetwork(ctx, sb, key.Name))
			require.NoError(t, f.r.Get(ctx, key, after))
			assert.Equal(t, before, after)

			require.NoError(t, f.r.Delete(ctx, after))
			assert.Error(t, f.r.ensureNetwork(ctx, sb, key.Name))
			assert.True(t, apierrors.IsNotFound(f.r.Get(ctx, key, after)))
		})
	}
}

func TestGeneratedServiceRanges(t *testing.T) {
	sb := newTestSandbox()
	sb.UID = "test-owner"
	f := newFixture(t, sb)
	ctx := t.Context()
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)}
	getPolicy := func() []string {
		_, err := f.r.Reconcile(ctx, req)
		require.NoError(t, err)
		net := &impv1alpha1.ImpNetwork{}
		require.NoError(t, f.r.Get(ctx, client.ObjectKey{Namespace: sb.Namespace, Name: sb.Name + "-net"}, net))
		require.NotNil(t, net.Spec.Firewall)
		return net.Spec.Firewall.DenyCIDRs
	}
	require.NoError(t, f.r.ServiceCIDRs.Add("192.0.2.0/24"))
	require.NoError(t, f.r.ServiceCIDRs.Add("192.0.2.0/24"))
	require.NoError(t, f.r.ServiceCIDRs.Add("198.51.100.0/24"))
	created := getPolicy()
	require.ElementsMatch(t, []string{metadataCIDR, "192.0.2.1/32", "192.0.2.0/24", "198.51.100.0/24"}, created)
	require.Equal(t, created, getPolicy())
	f.r.ServiceCIDRs = nil
	require.NoError(t, f.r.ServiceCIDRs.Add("203.0.113.0/24"))
	require.ElementsMatch(t, []string{metadataCIDR, "192.0.2.1/32", "203.0.113.0/24"}, getPolicy())
}

func TestServiceRangesRejectInvalidInput(t *testing.T) {
	var ranges ServiceCIDRs
	for _, input := range []string{"", "bad", "192.0.2.1/24", "0.0.0.0/0", "2001:db8::/64", "::ffff:192.0.2.0/120"} {
		require.Error(t, ranges.Add(input), input)
	}
	require.Empty(t, ranges)
}

func TestGeneratedPolicyDoesNotModifyForeignNetwork(t *testing.T) {
	sb := newTestSandbox()
	sb.UID = "current"
	net := &impv1alpha1.ImpNetwork{ObjectMeta: metav1.ObjectMeta{Namespace: sb.Namespace, Name: sb.Name + "-net"}}
	f := newFixture(t, sb, net)
	ctx := t.Context()
	err := f.r.ensureNetwork(ctx, sb, net.Name)
	require.ErrorContains(t, err, "not owned")
	require.NoError(t, f.r.Get(ctx, client.ObjectKeyFromObject(net), net))
	require.Nil(t, net.Spec.Firewall)
	sb.Spec.NetworkRef = &impv1alpha1.LocalObjectRef{Name: net.Name}
	require.NoError(t, f.r.ensureNetwork(ctx, sb, net.Name))
	require.NoError(t, f.r.Get(ctx, client.ObjectKeyFromObject(net), net))
	require.Nil(t, net.Spec.Firewall)
}

func TestBaselineDenyCIDRs_discoversTopology(t *testing.T) {
	node1 := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}, Spec: corev1.NodeSpec{PodCIDRs: []string{"10.244.0.0/24"}}}
	node2 := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n2"}, Spec: corev1.NodeSpec{PodCIDRs: []string{"10.244.1.0/24"}}}
	f := newFixture(t, node1, node2)

	deny, err := f.r.baselineDenyCIDRs(context.Background())
	require.NoError(t, err)
	assert.Contains(t, deny, "169.254.169.254/32")
	assert.Contains(t, deny, "10.244.0.0/24")
	assert.Contains(t, deny, "10.244.1.0/24")
	assert.Contains(t, deny, "192.0.2.1/32")
	assert.Len(t, deny, 4, "no duplicates expected")
}

func TestEnsureNetwork_setsFirewallDenyList(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}, Spec: corev1.NodeSpec{PodCIDR: "10.244.0.0/24", PodCIDRs: []string{"10.244.0.0/24"}}}
	f := newFixture(t, newTestSandbox(), node)

	res, err := f.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "sb"}})
	require.NoError(t, err)
	assert.Zero(t, res.RequeueAfter)

	net := &impv1alpha1.ImpNetwork{}
	require.NoError(t, f.r.Get(context.Background(), types.NamespacedName{Namespace: "team-a", Name: "sb-net"}, net))
	require.NotNil(t, net.Spec.Firewall)
	assert.Contains(t, net.Spec.Firewall.DenyCIDRs, "169.254.169.254/32")
	assert.Contains(t, net.Spec.Firewall.DenyCIDRs, "10.244.0.0/24")
}

func TestSandboxLeavesForeignVMAlone(t *testing.T) {
	for name, owner := range map[string]types.UID{"unowned": "", "previous": "previous"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			sb := newTestSandbox()
			sb.UID = "current"
			sb.Status.VMName = sb.Name
			setReadyCondition(&sb.Status, metav1.ConditionTrue, "Running", "previous VM")
			vm := &impv1alpha1.ImpVM{ObjectMeta: metav1.ObjectMeta{
				Namespace: sb.Namespace, Name: sb.Name, UID: "unrelated", Labels: sandboxLabels(sb),
			}}
			if owner != "" {
				old := sb.DeepCopy()
				old.UID = owner
				vm.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(old, sandboxv1alpha1.GroupVersion.WithKind("ImpSandbox"))}
			}
			f := newFixture(t, sb, vm)
			key := client.ObjectKeyFromObject(sb)
			before := &impv1alpha1.ImpVM{}
			require.NoError(t, f.r.Get(ctx, key, before))
			_, err := f.r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			assert.ErrorContains(t, err, "not owned")
			current := &sandboxv1alpha1.ImpSandbox{}
			require.NoError(t, f.r.Get(ctx, key, current))
			assert.Empty(t, current.Status.VMName)
			ready := findCondition(current.Status.Conditions, ConditionReady)
			require.NotNil(t, ready)
			assert.Equal(t, metav1.ConditionFalse, ready.Status)

			require.NoError(t, f.r.Delete(ctx, current))
			res, err := f.r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			require.NoError(t, err)
			assert.Zero(t, res.RequeueAfter)
			assert.True(t, apierrors.IsNotFound(f.r.Get(ctx, key, current)))
			after := &impv1alpha1.ImpVM{}
			require.NoError(t, f.r.Get(ctx, key, after))
			assert.Equal(t, before, after)
		})
	}
}

// Change ownership after the reconciler reads the VM but before it writes.
type vmOwnershipChange struct{ client.Client }

func (c vmOwnershipChange) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := c.Client.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	if vm, ok := obj.(*impv1alpha1.ImpVM); ok && len(vm.OwnerReferences) > 0 {
		other := vm.DeepCopy()
		other.OwnerReferences = nil
		return c.Client.Update(ctx, other)
	}
	return nil
}

func TestSandboxVMOwnershipChangeDuringWrite(t *testing.T) {
	for _, op := range []string{"patch", "delete"} {
		t.Run(op, func(t *testing.T) {
			ctx := t.Context()
			sb := newTestSandbox()
			sb.UID = "owner"
			vm := &impv1alpha1.ImpVM{ObjectMeta: metav1.ObjectMeta{
				Namespace: sb.Namespace, Name: sb.Name, UID: "backing",
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sb, sandboxv1alpha1.GroupVersion.WithKind("ImpSandbox"))},
			}}
			f := newFixture(t, sb, vm)
			base := f.r.Client
			f.r.Client = vmOwnershipChange{base}
			var err error
			if op == "patch" {
				err = f.r.ensureVM(ctx, sb, sb.Name+"-net", sb.Name)
			} else {
				_, err = f.r.reconcileDelete(ctx, sb)
			}
			assert.True(t, apierrors.IsConflict(err), "expected stale write to conflict, got %v", err)
			got := &impv1alpha1.ImpVM{}
			require.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(vm), got))
			assert.Empty(t, got.OwnerReferences)
			assert.Equal(t, vm.Spec, got.Spec)
		})
	}
}

func TestDelete_removesBackingVMBeforeFinalizerRelease(t *testing.T) {
	ctx := context.Background()

	// Deleting sandbox with its finalizer and backing VM already in place.
	// The fake client rejects setting deletionTimestamp post-create, so the
	// deleted state is constructed directly.
	now := metav1.Now()
	sb := newTestSandbox()
	sb.Finalizers = []string{sandboxFinalizer}
	sb.DeletionTimestamp = &now
	sb.UID = "owner"
	vm := &impv1alpha1.ImpVM{ObjectMeta: metav1.ObjectMeta{
		Namespace: sb.Namespace, Name: sb.Name, UID: "backing",
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sb, sandboxv1alpha1.GroupVersion.WithKind("ImpSandbox"))},
	}}
	f := newFixture(t, sb, vm)

	res, err := f.r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "sb"}})
	require.NoError(t, err)
	assert.True(t, res.RequeueAfter == retryInterval, "waits while backing VM still exists")

	require.True(t, apierrors.IsNotFound(f.r.Get(ctx, client.ObjectKeyFromObject(vm), vm)))
	_, err = f.r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "sb"}})
	require.NoError(t, err)

	// With the finalizer released the fake client garbage-collects the
	// sandbox — assert that terminal state.
	final := &sandboxv1alpha1.ImpSandbox{}
	err = f.r.Get(ctx, types.NamespacedName{Namespace: "team-a", Name: "sb"}, final)
	assert.True(t, apierrors.IsNotFound(err), "sandbox must be gone after teardown, got %v", err)
}

func findCondition(conds []metav1.Condition, condType string) *metav1.Condition {
	for i := range conds {
		if conds[i].Type == condType {
			return &conds[i]
		}
	}
	return nil
}

func TestSessionSecret_mintedAndDelivered(t *testing.T) {
	sb := newTestSandbox()
	sb.UID = "uid-1234"
	f := newFixture(t, sb)
	f.r.SessionHMACKey = []byte("test-cluster-key-32-bytes-long!!")

	_, err := f.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "sb"}})
	require.NoError(t, err)

	sec := &corev1.Secret{}
	require.NoError(t, f.r.Get(context.Background(), types.NamespacedName{Namespace: "team-a", Name: "sb-session"}, sec))
	assert.True(t, sandboxgateway.Verify(f.r.SessionHMACKey, string(sb.UID), sb.Namespace, sb.Name, string(sec.Data["token"])))

	vm := &impv1alpha1.ImpVM{}
	require.NoError(t, f.r.Get(context.Background(), types.NamespacedName{Namespace: "team-a", Name: "sb"}, vm))
	require.Len(t, vm.Spec.Env, 1)
	assert.Equal(t, "IMP_SANDBOX_CONTROL_TOKEN", vm.Spec.Env[0].Name)
	assert.Equal(t, sandboxgateway.GuestToken([]byte("test-cluster-key-32-bytes-long!!"), "uid-1234", "team-a", "sb"), vm.Spec.Env[0].Value)

	got := &sandboxv1alpha1.ImpSandbox{}
	require.NoError(t, f.r.Get(context.Background(), types.NamespacedName{Namespace: "team-a", Name: "sb"}, got))
	require.NotNil(t, got.Status.SessionSecretRef)
	assert.Equal(t, "sb-session", got.Status.SessionSecretRef.Name)
}

func TestSessionSecret_rebindsWhenVMIsReplaced(t *testing.T) {
	sb := newTestSandbox()
	sb.UID = "sandbox-uid"
	f := newFixture(t, sb)
	f.r.SessionHMACKey = make([]byte, 32)
	for _, id := range []string{"first-vm", "replacement-vm"} {
		_, err := f.r.ensureSessionSecret(t.Context(), sb, id)
		require.NoError(t, err)
		var sec corev1.Secret
		require.NoError(t, f.r.Get(t.Context(), types.NamespacedName{Namespace: sb.Namespace, Name: sessionSecretName(sb.Name)}, &sec))
		bound, _, valid := sandboxgateway.SessionBinding(f.r.SessionHMACKey, string(sb.UID), sb.Namespace, sb.Name, string(sec.Data["token"]))
		require.True(t, valid)
		require.Equal(t, id, bound)
	}
}

func TestSessionSecret_skippedWithoutKey(t *testing.T) {
	f := newFixture(t, newTestSandbox())

	_, err := f.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "sb"}})
	require.NoError(t, err)

	secrets := &corev1.SecretList{}
	require.NoError(t, f.r.List(context.Background(), secrets))
	assert.Empty(t, secrets.Items)

	got := &sandboxv1alpha1.ImpSandbox{}
	require.NoError(t, f.r.Get(context.Background(), types.NamespacedName{Namespace: "team-a", Name: "sb"}, got))
	assert.Nil(t, got.Status.SessionSecretRef)
}

func TestSessionSecret_rotatesOnKeyChange(t *testing.T) {
	sb := newTestSandbox()
	sb.UID = "uid-rotate"
	f := newFixture(t, sb)
	f.r.SessionHMACKey = []byte("old-key-old-key-old-key-old-key!!")

	_, err := f.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "sb"}})
	require.NoError(t, err)

	// Cluster key rotates.
	f.r.SessionHMACKey = []byte("new-key-new-key-new-key-new-key!!")
	_, err = f.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "sb"}})
	require.NoError(t, err)

	sec := &corev1.Secret{}
	require.NoError(t, f.r.Get(context.Background(), types.NamespacedName{Namespace: "team-a", Name: "sb-session"}, sec))
	assert.True(t, sandboxgateway.Verify(f.r.SessionHMACKey, string(sb.UID), sb.Namespace, sb.Name, string(sec.Data["token"])))
}

// The chart allows Secret updates but does not grant patch on Secrets.
type sessionChartClient struct {
	client.Client
	t *testing.T
}

func (c sessionChartClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if _, ok := obj.(*corev1.Secret); ok {
		c.t.Fatal("the installed sandbox controller cannot patch Secrets")
	}
	return c.Client.Patch(ctx, obj, patch, opts...)
}

func TestSessionSecret_refreshesBeforeExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sb := newTestSandbox()
		sb.UID = "test-uid"
		f := newFixture(t, sb)
		f.r.Client = sessionChartClient{Client: f.r.Client, t: t}
		f.r.SessionHMACKey = []byte("controller-fixture")
		ctx := t.Context()
		reconcile := func() (ctrl.Result, *corev1.Secret) {
			res, err := f.r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sb)})
			require.NoError(t, err)
			sec := &corev1.Secret{}
			require.NoError(t, f.r.Get(ctx, client.ObjectKey{Namespace: sb.Namespace, Name: sessionSecretName(sb.Name)}, sec))
			return res, sec
		}
		valid := func(sec *corev1.Secret) bool {
			return sandboxgateway.Verify(f.r.SessionHMACKey, string(sb.UID), sb.Namespace, sb.Name, string(sec.Data["token"]))
		}
		result, first := reconcile()
		require.True(t, valid(first))
		require.Equal(t, 10*time.Minute, result.RequeueAfter)
		time.Sleep(3 * time.Minute)
		res, unchanged := reconcile()
		require.Equal(t, first.ResourceVersion, unchanged.ResourceVersion, "early reconcile rewrote session")
		require.Equal(t, 7*time.Minute, res.RequeueAfter, "reconcile must preserve renewal deadline")
		unchanged.Data["extra"] = []byte("preserve")
		require.NoError(t, f.r.Update(ctx, unchanged))
		time.Sleep(res.RequeueAfter)
		_, next := reconcile()
		require.NotEqual(t, unchanged.ResourceVersion, next.ResourceVersion)
		require.Equal(t, unchanged.Data["extra"], next.Data["extra"])
		require.True(t, valid(first), "old bearer must survive the handover until its deadline")
		require.True(t, valid(next))
		time.Sleep(5 * time.Minute)
		require.False(t, valid(first))
		require.True(t, valid(next))
		time.Sleep(time.Hour)
		_, recovered := reconcile()
		require.False(t, valid(next))
		require.True(t, valid(recovered), "controller must recover after missing a renewal")
	})
}

func TestSessionSecret_doesNotAdoptForeignSecret(t *testing.T) {
	sb := newTestSandbox()
	sb.UID = "current"
	foreign := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: sb.Namespace, Name: sessionSecretName(sb.Name)}}
	f := newFixture(t, sb, foreign)
	f.r.SessionHMACKey = []byte("controller-fixture")
	_, err := f.r.ensureSessionSecret(t.Context(), sb, "test-vm")
	require.ErrorContains(t, err, "not owned")
	require.NoError(t, f.r.Get(t.Context(), client.ObjectKeyFromObject(foreign), foreign))
	require.Empty(t, foreign.OwnerReferences)
	require.Empty(t, foreign.Data)
}
