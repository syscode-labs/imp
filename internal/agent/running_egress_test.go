//go:build linux

package agent

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sandbox "github.com/syscode-labs/imp/api/sandbox/v1alpha1"
	imp "github.com/syscode-labs/imp/api/v1alpha1"
	"github.com/syscode-labs/imp/internal/agent/network"
)

func TestRunningSandboxEgress(t *testing.T) {
	ctx := t.Context()
	d, vm, net := suspendNetwork(t)
	d.NodeName, vm.Spec.NodeName = "worker", "worker"
	sb := &sandbox.ImpSandbox{ObjectMeta: metav1.ObjectMeta{Name: vm.Name, Namespace: vm.Namespace, UID: "sandbox-uid"}}
	vm.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(sb, sandbox.GroupVersion.WithKind("ImpSandbox"))}
	vm.Spec.NetworkRef.Name = vm.Name + "-net"
	n := &imp.ImpNetwork{}
	n.Name, n.Namespace, n.UID = vm.Spec.NetworkRef.Name, vm.Namespace, "network-uid"
	n.OwnerReferences = vm.DeepCopy().OwnerReferences
	n.Spec.Subnet = "10.214.0.0/30"
	const metadata, peer = "169.254.169.254/32", "10.214.0.0/16"
	n.Spec.Firewall = &imp.FirewallSpec{DenyCIDRs: []string{metadata}}
	require.NoError(t, d.Client.Create(ctx, n))
	info, err := d.setupNetwork(ctx, vm)
	require.NoError(t, err)
	d.procs[vmKey(vm)] = &fcProc{uid: vm.UID, pid: 42, netInfo: info}
	vm.Status.IP, vm.Status.RuntimePID = info.IP, 42

	r := ImpNetworkReconciler{Client: d.Client, NodeName: d.NodeName, NodeIP: "192.0.2.10", Net: net, RefreshSandboxEgress: d.RefreshSandboxEgress}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(n)}
	reconcile := func() error {
		_, err := r.Reconcile(ctx, req)
		return err
	}
	// The first network update races ahead of the Running status write.
	n.Spec.Firewall.DenyCIDRs = []string{metadata, peer}
	require.NoError(t, d.Client.Update(ctx, n))
	require.Empty(t, r.runningSandboxNetwork(ctx, vm))
	require.NoError(t, reconcile())
	require.Empty(t, net.AddEgressDenyCalls)
	vm.Status.Phase = imp.VMPhaseRunning
	require.NoError(t, d.Client.Create(ctx, vm))
	require.Equal(t, []ctrl.Request{req}, r.runningSandboxNetwork(ctx, vm))

	net.AddEgressDenyErr = errors.New("stage failed")
	require.ErrorIs(t, reconcile(), net.AddEgressDenyErr)
	require.Len(t, net.SyncFDBCalls, 1)
	net.AddEgressDenyErr = nil
	require.NoError(t, reconcile())
	require.Len(t, net.AddEgressDenyCalls, 2)
	require.Equal(t, network.EgressDenyCall{Subnet: n.Spec.Subnet, DenyCIDRs: []string{metadata, peer}}, net.AddEgressDenyCalls[1])

	// A smaller list stays additive. Empty policy must not prune the peer.
	for _, targets := range [][]string{{peer}, nil} {
		n.Spec.Firewall.DenyCIDRs = targets
		require.NoError(t, d.Client.Update(ctx, n))
		require.NoError(t, reconcile())
	}
	require.Len(t, net.AddEgressDenyCalls, 3)
	require.Equal(t, []string{peer}, net.AddEgressDenyCalls[2].DenyCIDRs)

	// Returning to the launch list must still check for a missing drop.
	n.Spec.Firewall.DenyCIDRs = []string{metadata}
	require.NoError(t, d.Client.Update(ctx, n))
	net.AddEgressDenyErr = errors.New("failed to restore launch rule")
	require.ErrorIs(t, reconcile(), net.AddEgressDenyErr)
	net.AddEgressDenyErr = nil
	require.NoError(t, reconcile())
	launch := network.EgressDenyCall{Subnet: info.Subnet, DenyCIDRs: []string{metadata}}
	require.Equal(t, []network.EgressDenyCall{launch, launch}, net.AddEgressDenyCalls[3:])
	require.Len(t, net.EnsureEgressDenyCalls, 1)
	require.Empty(t, net.RemoveEgressDenyCalls)

	for _, mutate := range []func(*imp.ImpVM){
		func(v *imp.ImpVM) { v.UID = "other" },
		func(v *imp.ImpVM) { v.Status.IP = "10.214.0.1" },
		func(v *imp.ImpVM) { v.Status.RuntimePID++ },
		func(v *imp.ImpVM) { v.Spec.NodeName = "remote" },
		func(v *imp.ImpVM) { v.Status.Phase = imp.VMPhaseSuspended },
		func(v *imp.ImpVM) { v.OwnerReferences = nil },
		func(v *imp.ImpVM) { v.Spec.NetworkGroup = "shared" },
	} {
		other := vm.DeepCopy()
		mutate(other)
		require.Error(t, d.RefreshSandboxEgress(ctx, other))
	}
	n.Spec.Firewall.DenyCIDRs = []string{"999.0.0.1/32"}
	require.NoError(t, d.Client.Update(ctx, n))
	require.ErrorContains(t, reconcile(), "invalid sandbox destination")
	n.Spec.Firewall.DenyCIDRs = []string{peer}
	n.Spec.Subnet = "10.214.0.0/16"
	require.NoError(t, d.Client.Update(ctx, n))
	require.ErrorContains(t, reconcile(), "launch network changed")
	n.Spec.Subnet = info.Subnet
	n.OwnerReferences[0].UID = "foreign"
	require.NoError(t, d.Client.Update(ctx, n))
	require.NoError(t, reconcile())
	require.Error(t, d.RefreshSandboxEgress(ctx, vm))
	n.OwnerReferences[0].UID = sb.UID
	require.NoError(t, d.Client.Delete(ctx, n))
	n.ResourceVersion, n.UID = "", "replacement"
	require.NoError(t, d.Client.Create(ctx, n))
	require.ErrorContains(t, reconcile(), "launch network changed")
	require.Len(t, net.AddEgressDenyCalls, 5)
	require.NoError(t, d.Stop(ctx, vm))
	require.Equal(t, []string{info.Subnet}, net.RemoveEgressDenyCalls)
	require.Error(t, d.RefreshSandboxEgress(ctx, vm))
}

type listCountingClient struct {
	client.Client
	lists, rows int
}

func (c *listCountingClient) List(ctx context.Context, list client.ObjectList,
	opts ...client.ListOption) error {
	err := c.Client.List(ctx, list, opts...)
	if vms, ok := list.(*imp.ImpVMList); ok {
		c.lists++
		c.rows += len(vms.Items)
	}
	return err
}

func TestNetworkReconcileAvoidsVMListForGeneratedSandbox(t *testing.T) {
	ctx := t.Context()
	d, vm, net := suspendNetwork(t)
	d.NodeName, vm.Spec.NodeName = "worker", "worker"
	sb := &sandbox.ImpSandbox{ObjectMeta: metav1.ObjectMeta{
		Name: vm.Name, Namespace: vm.Namespace, UID: "sandbox-uid"}}
	vm.OwnerReferences = []metav1.OwnerReference{
		*metav1.NewControllerRef(sb, sandbox.GroupVersion.WithKind("ImpSandbox"))}
	vm.Spec.NetworkRef.Name = vm.Name + "-net"
	n := &imp.ImpNetwork{}
	n.Name, n.Namespace, n.UID = vm.Spec.NetworkRef.Name, vm.Namespace, "network-uid"
	n.OwnerReferences = vm.DeepCopy().OwnerReferences
	require.NoError(t, d.Client.Create(ctx, n))
	vm.Status.Phase = imp.VMPhaseRunning
	require.NoError(t, d.Client.Create(ctx, vm))

	refreshes := 0
	counting := &listCountingClient{Client: d.Client}
	r := ImpNetworkReconciler{Client: counting, NodeName: d.NodeName,
		NodeIP: "192.0.2.10", Net: net,
		RefreshSandboxEgress: func(context.Context, *imp.ImpVM) error {
			refreshes++
			return nil
		}}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(n)}

	_, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, 1, refreshes)
	require.Zero(t, counting.lists)
	require.Len(t, net.SyncFDBCalls, 1)

	// No local users. Do not copy the remote owner or unrelated VMs.
	vm.Spec.NodeName = "remote"
	require.NoError(t, d.Client.Update(ctx, vm))
	local := func(name string) *imp.ImpVM {
		v := vm.DeepCopy()
		v.Name, v.UID, v.ResourceVersion = name, "", ""
		v.OwnerReferences = nil
		v.Spec.NodeName = d.NodeName
		return v
	}
	pending := local("pending")
	pending.Status.Phase = imp.VMPhasePending
	wrongNetwork := local("different-network")
	wrongNetwork.Spec.NetworkRef.Name = "other-net"
	elsewhere := local("other-namespace")
	elsewhere.Namespace = "elsewhere"
	for _, v := range []*imp.ImpVM{pending, wrongNetwork, elsewhere} {
		require.NoError(t, d.Client.Create(ctx, v))
	}
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, 1, counting.lists)
	require.Zero(t, counting.rows)
	require.Equal(t, 1, refreshes)
	require.Len(t, net.SyncFDBCalls, 1)

	// A different local VM still needs forwarding but cannot refresh policy.
	require.NoError(t, d.Client.Create(ctx, local("other")))
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, 1, refreshes)
	require.Equal(t, 2, counting.lists)
	require.Equal(t, 1, counting.rows)
	require.Len(t, net.SyncFDBCalls, 2)
}
