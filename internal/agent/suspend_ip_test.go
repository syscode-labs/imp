//go:build linux

package agent

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	imp "github.com/syscode-labs/imp/api/v1alpha1"
	"github.com/syscode-labs/imp/internal/agent/network"
)

const leaseTestNet = "default/overlay"
const leaseTestSubnet = "192.0.2.0/29"

func suspendNetwork(t *testing.T) (*FirecrackerDriver, *imp.ImpVM, *network.StubNetManager) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, imp.AddToScheme(scheme))
	require.NoError(t, coordinationv1.AddToScheme(scheme))
	overlay := &imp.ImpNetwork{}
	overlay.Namespace, overlay.Name = "default", "overlay"
	overlay.Spec.Subnet = leaseTestSubnet
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(overlay).
		WithIndex(&imp.ImpVM{}, runningVMNetworkIndex, runningVMNetwork("worker")).Build()
	net := &network.StubNetManager{}
	d := &FirecrackerDriver{Client: c, Claims: network.NewLeaseAllocator(c), Net: net, Alloc: network.NewAllocator(), procs: make(map[string]*fcProc)}
	vm := &imp.ImpVM{}
	vm.Namespace, vm.Name, vm.UID = "default", "sleeping", "vm-1"
	vm.Spec.NetworkRef = &imp.LocalObjectRef{Name: "overlay"}
	return d, vm, net
}

func TestSuspendIPHeldUntilDeletion(t *testing.T) {
	ctx := t.Context()
	d, vm, _ := suspendNetwork(t)
	info, err := d.setupNetwork(ctx, vm)
	require.NoError(t, err)
	vm.Status.IP = info.IP
	vm.Status.Phase = imp.VMPhaseSuspending
	d.procs[vmKey(vm)] = &fcProc{netInfo: info}
	require.NoError(t, d.Stop(ctx, vm))
	other := network.NewLeaseAllocator(d.Client)
	ip, err := other.Allocate(ctx, leaseTestNet, leaseTestSubnet, "", "other")
	require.NoError(t, err)
	require.NotEqual(t, info.IP, ip, "a different guest claimed the sleeping VM's IP")
	// Termination must work even after losing the process map and allocator.
	vm.Status.Phase = imp.VMPhaseTerminating
	restarted := &FirecrackerDriver{Claims: other}
	require.NoError(t, restarted.Stop(ctx, vm))
	require.NoError(t, restarted.Stop(ctx, vm))
	reused, err := other.Allocate(ctx, leaseTestNet, leaseTestSubnet, "", "third")
	require.NoError(t, err)
	require.Equal(t, info.IP, reused)
}

func TestResumeIPUsesSnapshotAddress(t *testing.T) {
	ctx := t.Context()
	d, vm, net := suspendNetwork(t)
	first, err := d.Claims.Allocate(ctx, leaseTestNet, leaseTestSubnet, "", "first")
	require.NoError(t, err)
	info, err := d.setupNetwork(ctx, vm)
	require.NoError(t, err)
	vm.Status.IP = info.IP
	vm.Status.Phase = imp.VMPhaseSuspending
	d.procs[vmKey(vm)] = &fcProc{netInfo: info}
	require.NoError(t, d.Stop(ctx, vm))
	require.NoError(t, d.Claims.Release(ctx, leaseTestNet, first, "first"))
	vm.Status.Phase = imp.VMPhaseResuming
	net.SetupVMErr = errors.New("tap unavailable")
	_, err = d.setupNetwork(ctx, vm)
	require.ErrorContains(t, err, "tap unavailable")
	leases := &coordinationv1.LeaseList{}
	require.NoError(t, d.Client.List(ctx, leases))
	require.Len(t, leases.Items, 1, "a failed restore must keep its original lease")
	net.SetupVMErr = nil
	resumed, err := d.setupNetwork(ctx, vm)
	require.NoError(t, err)
	require.Equal(t, vm.Status.IP, resumed.IP, "a lower address became free while suspended")
	require.NoError(t, d.Client.List(ctx, leases))
	require.Len(t, leases.Items, 1)
}

func TestResumeIPRejectsConflictBeforeTap(t *testing.T) {
	ctx := t.Context()
	d, vm, net := suspendNetwork(t)
	occupied, err := d.Claims.Allocate(ctx, leaseTestNet, leaseTestSubnet, "", "different")
	require.NoError(t, err)
	vm.Status.Phase = imp.VMPhaseResuming
	for _, ip := range []string{occupied, "", "invalid", "192.0.2.0", "192.0.2.1", "192.0.2.7", "198.51.100.2"} {
		vm.Status.IP = ip
		_, err := d.setupNetwork(ctx, vm)
		require.Error(t, err, "invalid or occupied snapshot address accepted")
	}
	require.Empty(t, net.SetupVMCalls)
	leases := &coordinationv1.LeaseList{}
	require.NoError(t, d.Client.List(ctx, leases))
	require.Len(t, leases.Items, 1)
	require.Equal(t, "different", *leases.Items[0].Spec.HolderIdentity)
}

func TestResumeIPReusedNameCannotStealSuspendedLease(t *testing.T) {
	ctx := t.Context()
	d, vm, net := suspendNetwork(t)
	info, err := d.setupNetwork(ctx, vm)
	require.NoError(t, err)
	vm.Status.IP = info.IP
	vm.Status.Phase = imp.VMPhaseSuspending
	d.procs[vmKey(vm)] = &fcProc{netInfo: info}
	require.NoError(t, d.Stop(ctx, vm))
	replacement := vm.DeepCopy()
	replacement.UID = "vm-2"
	replacement.Status.Phase = imp.VMPhaseResuming
	_, err = d.setupNetwork(ctx, replacement)
	require.Error(t, err)
	require.Len(t, net.SetupVMCalls, 1)
	replacement.Status.Phase = imp.VMPhaseTerminating
	require.NoError(t, d.Stop(ctx, replacement))
	leases := &coordinationv1.LeaseList{}
	require.NoError(t, d.Client.List(ctx, leases))
	require.Len(t, leases.Items, 1)
	require.Len(t, leases.Items[0].OwnerReferences, 1)
	require.Equal(t, vm.UID, leases.Items[0].OwnerReferences[0].UID)
}
