//go:build linux

package agent

import (
	"context"
	"errors"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	sandbox "github.com/syscode-labs/imp/api/sandbox/v1alpha1"
	impdevv1alpha1 "github.com/syscode-labs/imp/api/v1alpha1"
	"github.com/syscode-labs/imp/internal/agent/network"
)

// ImpNetworkReconciler watches ImpNetwork objects on behalf of the node agent.
// When VTEPTable changes, it syncs the local VXLAN FDB for running local VMs.
type ImpNetworkReconciler struct {
	client.Client
	Scheme               *runtime.Scheme
	NodeName             string
	NodeIP               string
	Net                  network.NetManager
	RefreshSandboxEgress func(context.Context, *impdevv1alpha1.ImpVM) error
}

// +kubebuilder:rbac:groups=imp.dev,resources=impnetworks,verbs=get;list;watch
// +kubebuilder:rbac:groups=imp.dev,resources=impnetworks/status,verbs=get;update;patch

func (r *ImpNetworkReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var impNet impdevv1alpha1.ImpNetwork
	if err := r.Get(ctx, req.NamespacedName, &impNet); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	vm, err := r.localNetworkVM(ctx, &impNet)
	if err != nil || vm == nil {
		return ctrl.Result{}, err
	}
	var policyErr error
	if r.Net != nil && r.RefreshSandboxEgress != nil && sandboxNetworkOwner(vm, &impNet) != "" {
		policyErr = r.RefreshSandboxEgress(ctx, vm)
	}
	if err := syncNetworkFDB(ctx, &impNet, r.NodeIP, r.Net); err != nil {
		logf.FromContext(ctx).WithValues("node", r.NodeName).Error(err, "syncNetworkFDB failed")
		return ctrl.Result{}, errors.Join(policyErr, err)
	}
	return ctrl.Result{}, policyErr
}

// Index only running VMs on this node. The cache scopes
// index lookups by namespace, just like the direct owner lookup.
const runningVMNetworkIndex = "imp.dev/localRunningNetwork"

func localRunningNetwork(vm *impdevv1alpha1.ImpVM, node string) string {
	if vm.Spec.NodeName != node || vm.Status.Phase != impdevv1alpha1.VMPhaseRunning || vm.Spec.NetworkRef == nil {
		return ""
	}
	return vm.Spec.NetworkRef.Name
}

func runningVMNetwork(node string) client.IndexerFunc {
	return func(obj client.Object) []string {
		name := localRunningNetwork(obj.(*impdevv1alpha1.ImpVM), node)
		if name == "" {
			return nil
		}
		return []string{name}
	}
}

// Prefer the dedicated sandbox owner for policy. Other local users
// still need FDB sync if that sandbox is absent or on another node.
func (r *ImpNetworkReconciler) localNetworkVM(ctx context.Context, n *impdevv1alpha1.ImpNetwork) (*impdevv1alpha1.ImpVM, error) {
	if owner := metav1.GetControllerOf(n); owner != nil && owner.Kind == "ImpSandbox" && n.Name == owner.Name+"-net" {
		var vm impdevv1alpha1.ImpVM
		err := r.Get(ctx, client.ObjectKey{Namespace: n.Namespace, Name: owner.Name}, &vm)
		if client.IgnoreNotFound(err) != nil {
			return nil, err
		}
		if err == nil && localRunningNetwork(&vm, r.NodeName) == n.Name {
			return &vm, nil
		}
	}
	var list impdevv1alpha1.ImpVMList
	if err := r.List(ctx, &list, client.InNamespace(n.Namespace), client.MatchingFields{runningVMNetworkIndex: n.Name}); err != nil {
		return nil, err
	}
	for i := range list.Items {
		if localRunningNetwork(&list.Items[i], r.NodeName) == n.Name {
			return &list.Items[i], nil
		}
	}
	return nil, nil
}

// Labels alone must not opt an attached network into policy updates.
func sandboxNetworkOwner(vm *impdevv1alpha1.ImpVM, n *impdevv1alpha1.ImpNetwork) types.UID {
	if vm.DeletionTimestamp != nil || n.DeletionTimestamp != nil || vm.Namespace != n.Namespace ||
		vm.Spec.NetworkRef == nil || vm.Spec.NetworkRef.Name != n.Name || n.Name != vm.Name+"-net" ||
		vm.Spec.NetworkGroup != "" || n.Spec.IPAM != nil {
		return ""
	}
	a, b := metav1.GetControllerOf(vm), metav1.GetControllerOf(n)
	if a == nil || b == nil || a.UID != b.UID || a.Kind != "ImpSandbox" || b.Kind != a.Kind ||
		a.Name != vm.Name || b.Name != a.Name || a.APIVersion != sandbox.GroupVersion.String() || b.APIVersion != a.APIVersion {
		return ""
	}
	return a.UID
}

// Cover a network update between setup and the Running status write, even
// when the network never changes again. Use the existing VM informer.
func (r *ImpNetworkReconciler) runningSandboxNetwork(_ context.Context, obj client.Object) []ctrl.Request {
	vm := obj.(*impdevv1alpha1.ImpVM)
	if vm.Spec.NodeName != r.NodeName || vm.Status.Phase != impdevv1alpha1.VMPhaseRunning ||
		vm.Spec.NetworkRef == nil || vm.Spec.NetworkRef.Name != vm.Name+"-net" || !sandbox.IsSandboxOwned(vm) {
		return nil
	}
	return []ctrl.Request{{NamespacedName: types.NamespacedName{Namespace: vm.Namespace, Name: vm.Spec.NetworkRef.Name}}}
}

func (r *ImpNetworkReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &impdevv1alpha1.ImpVM{}, runningVMNetworkIndex, runningVMNetwork(r.NodeName)); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&impdevv1alpha1.ImpNetwork{}).
		Watches(&impdevv1alpha1.ImpVM{}, handler.EnqueueRequestsFromMapFunc(r.runningSandboxNetwork),
			builder.WithPredicates(predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
				before := e.ObjectOld.(*impdevv1alpha1.ImpVM).Status
				after := e.ObjectNew.(*impdevv1alpha1.ImpVM).Status
				return before.Phase != after.Phase || before.RuntimePID != after.RuntimePID || before.IP != after.IP
			}})).
		Named("agent-impnetwork").
		Complete(r)
}

// syncNetworkFDB ensures VXLAN exists for the network and reconciles FDB with
// remote (non-local) VTEP entries.
func syncNetworkFDB(ctx context.Context, netObj *impdevv1alpha1.ImpNetwork, nodeIP string, mgr network.NetManager) error {
	if mgr == nil || nodeIP == "" {
		return nil
	}

	netKey := netObj.Namespace + "/" + netObj.Name
	bridgeName := network.BridgeName(netKey)
	vni, ifaceName := network.VXLANParams(string(netObj.UID))

	if err := mgr.EnsureVXLAN(ctx, vni, ifaceName, nodeIP, bridgeName); err != nil {
		return err
	}

	var remoteEntries []network.FDBEntry
	for _, e := range netObj.Status.VTEPTable {
		if e.NodeIP == nodeIP {
			continue
		}
		remoteEntries = append(remoteEntries, network.FDBEntry{
			MAC:   e.VMMAC,
			DstIP: e.NodeIP,
		})
	}
	return mgr.SyncFDB(ctx, ifaceName, remoteEntries)
}
