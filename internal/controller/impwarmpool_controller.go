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
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	impv1alpha1 "github.com/syscode-labs/imp/api/v1alpha1"
)

// ImpWarmPoolReconciler reconciles ImpWarmPool objects.
type ImpWarmPoolReconciler struct {
	client.Client
	apiReader client.Reader
	Scheme    *runtime.Scheme
}

// +kubebuilder:rbac:groups=imp.dev,resources=impwarmpools,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=imp.dev,resources=impwarmpools/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=imp.dev,resources=impwarmpools/finalizers,verbs=update
// +kubebuilder:rbac:groups=imp.dev,resources=impvmsnapshots,verbs=get;list;watch
// +kubebuilder:rbac:groups=imp.dev,resources=impvmtemplates,verbs=get;list;watch
// +kubebuilder:rbac:groups=imp.dev,resources=impvms,verbs=get;list;watch;create

func (r *ImpWarmPoolReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	// The cache can miss a just-created member or retain a deleted input.
	// Use the API server for the entire refill decision.
	reader := r.apiReader
	if reader == nil {
		reader = r.Client
	}

	pool := &impv1alpha1.ImpWarmPool{}
	if err := reader.Get(ctx, req.NamespacedName, pool); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if pool.UID == "" || !pool.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	// Fetch the ImpVMSnapshot named by spec.snapshotRef.
	snap := &impv1alpha1.ImpVMSnapshot{}
	if err := reader.Get(ctx, client.ObjectKey{
		Namespace: pool.Namespace,
		Name:      pool.Spec.SnapshotRef,
	}, snap); err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("ImpVMSnapshot not found, requeueing", "snapshotRef", pool.Spec.SnapshotRef)
			return r.reportReady(ctx, pool, 0)
		}
		return ctrl.Result{}, err
	}

	// The parent can retain its last successful election after the spec
	// changes or the execution disappears. Recheck both before refilling.
	baseSnapshot := snap.Status.BaseSnapshot
	if baseSnapshot == "" || baseSnapshot != snap.Spec.BaseSnapshot || !snap.DeletionTimestamp.IsZero() {
		log.Info("Waiting for snapshot election", "pool", pool.Name, "snapshotRef", pool.Spec.SnapshotRef)
		return r.reportReady(ctx, pool, 0)
	}
	child := &impv1alpha1.ImpVMSnapshot{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: pool.Namespace, Name: baseSnapshot}, child); err != nil {
		if apierrors.IsNotFound(err) {
			return r.reportReady(ctx, pool, 0)
		}
		return ctrl.Result{}, err
	}
	if !child.DeletionTimestamp.IsZero() || child.Status.Phase != "Succeeded" || child.Status.TerminatedAt == nil ||
		child.Labels[impv1alpha1.LabelSnapshotParent] != snap.Name || !metav1.IsControlledBy(child, snap) {
		log.Info("Elected execution is not ready or no longer belongs to the parent", "pool", pool.Name, "execution", child.Name)
		return r.reportReady(ctx, pool, 0)
	}

	// Fetch the ImpVMTemplate to build VM specs.
	tpl := &impv1alpha1.ImpVMTemplate{}
	if err := reader.Get(ctx, client.ObjectKey{
		Namespace: pool.Namespace,
		Name:      pool.Spec.TemplateName,
	}, tpl); err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("ImpVMTemplate not found, requeueing", "templateName", pool.Spec.TemplateName)
			return r.reportReady(ctx, pool, 0)
		}
		return ctrl.Result{}, err
	}

	if !tpl.DeletionTimestamp.IsZero() {
		return r.reportReady(ctx, pool, 0)
	}

	// List pool members: ImpVMs labeled with this pool name.
	vmList := &impv1alpha1.ImpVMList{}
	if err := reader.List(ctx, vmList,
		client.InNamespace(pool.Namespace),
		client.MatchingLabels{impv1alpha1.LabelWarmPool: pool.Name},
	); err != nil {
		return ctrl.Result{}, err
	}

	// A label locates candidates. Only this pool generation owns capacity.
	// Keep stale or retiring members charged until they actually go away.
	now := time.Now()
	var readyCount, activeCount int32
	for i := range vmList.Items {
		vm := &vmList.Items[i]
		if !metav1.IsControlledBy(vm, pool) {
			continue
		}
		switch vm.Status.Phase {
		case impv1alpha1.VMPhaseSucceeded:
			continue
		case impv1alpha1.VMPhaseFailed:
			// The VM controller can restart this member. Refilling now
			// would give one slot to both the original and its replacement.
			policy := vm.Spec.RestartPolicy
			awaitingReset := policy != nil && (policy.OnExhaustion == "cool-down" || policy.OnExhaustion == "manual-reset")
			if !awaitingReset && !shouldRestart(policy, vm.Status.RestartCount) {
				continue
			}
		case impv1alpha1.VMPhaseRunning:
			if currentPoolMember(vm, tpl, baseSnapshot, now) {
				readyCount++
			}
		}
		// RetryExhausted waits for a manual reset or removal.
		activeCount++
	}

	// Create missing VMs to reach spec.size.
	toCreate := pool.Spec.Size - activeCount
	if toCreate < 0 {
		toCreate = 0
	}
	for i := int32(0); i < toCreate; i++ {
		if err := r.createPoolMember(ctx, pool, tpl, baseSnapshot); err != nil {
			return ctrl.Result{}, err
		}
	}
	if toCreate > 0 {
		log.Info("Created pool members", "pool", pool.Name, "count", toCreate, "baseSnapshot", baseSnapshot)
	}

	return r.reportReady(ctx, pool, readyCount)
}

func (r *ImpWarmPoolReconciler) reportReady(ctx context.Context, pool *impv1alpha1.ImpWarmPool, count int32) (ctrl.Result, error) {
	if pool.Status.ReadyCount != count {
		base := pool.DeepCopy()
		pool.Status.ReadyCount = count
		if err := r.Status().Patch(ctx, pool, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
}

// currentPoolMember checks observable inputs for the Running count. A
// consumer must independently verify the live guest before any checkout.
func currentPoolMember(vm *impv1alpha1.ImpVM, tpl *impv1alpha1.ImpVMTemplate, base string, now time.Time) bool {
	if !vm.DeletionTimestamp.IsZero() || vm.Spec.SnapshotRef != base ||
		vm.Spec.ClassRef == nil || *vm.Spec.ClassRef != tpl.Spec.ClassRef ||
		vm.Spec.Image != tpl.Spec.Image || vm.Spec.NetworkGroup != tpl.Spec.NetworkGroup ||
		vm.Spec.RunnerLayer != tpl.Spec.RunnerLayer || vm.Spec.CiliumLayer != tpl.Spec.CiliumLayer {
		return false
	}
	actual, want := vm.Spec.NetworkRef, tpl.Spec.NetworkRef
	if (actual == nil) != (want == nil) || (actual != nil && *actual != *want) {
		return false
	}
	if expiry := vm.Status.ExpiresAt; expiry != nil {
		return now.Before(expiry.Time)
	}
	// The expiry controller can still be writing the absolute deadline.
	if ttl := vm.Spec.ExpireAfter; ttl != nil && ttl.Duration > 0 {
		return vm.Status.RunningAt != nil && now.Before(vm.Status.RunningAt.Add(ttl.Duration))
	}
	return true
}

// createPoolMember creates a single ImpVM pool member.
func (r *ImpWarmPoolReconciler) createPoolMember(
	ctx context.Context,
	pool *impv1alpha1.ImpWarmPool,
	tpl *impv1alpha1.ImpVMTemplate,
	baseSnapshot string,
) error {
	vm := &impv1alpha1.ImpVM{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: pool.Name + "-",
			Namespace:    pool.Namespace,
			Labels: map[string]string{
				impv1alpha1.LabelWarmPool: pool.Name,
			},
		},
		Spec: impv1alpha1.ImpVMSpec{
			ClassRef:    &tpl.Spec.ClassRef,
			Image:       tpl.Spec.Image,
			RunnerLayer: tpl.Spec.RunnerLayer,
			CiliumLayer: tpl.Spec.CiliumLayer,
			SnapshotRef: baseSnapshot,
		},
	}
	if tpl.Spec.NetworkRef != nil {
		vm.Spec.NetworkRef = tpl.Spec.NetworkRef
	}
	if tpl.Spec.RestartPolicy != nil {
		vm.Spec.RestartPolicy = tpl.Spec.RestartPolicy
	}
	if tpl.Spec.Probes != nil {
		vm.Spec.Probes = tpl.Spec.Probes
	}
	if tpl.Spec.GuestAgent != nil {
		vm.Spec.GuestAgent = tpl.Spec.GuestAgent
	}
	if tpl.Spec.NetworkGroup != "" {
		vm.Spec.NetworkGroup = tpl.Spec.NetworkGroup
	}
	if pool.Spec.ExpireAfter != nil {
		d := *pool.Spec.ExpireAfter
		vm.Spec.ExpireAfter = &d
	} else if tpl.Spec.ExpireAfter != nil {
		d := *tpl.Spec.ExpireAfter
		vm.Spec.ExpireAfter = &d
	}

	if err := ctrl.SetControllerReference(pool, vm, r.Scheme); err != nil {
		return err
	}

	return r.Create(ctx, vm)
}

func (r *ImpWarmPoolReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.apiReader = mgr.GetAPIReader()
	return ctrl.NewControllerManagedBy(mgr).
		For(&impv1alpha1.ImpWarmPool{}).
		Owns(&impv1alpha1.ImpVM{}).
		Complete(r)
}
