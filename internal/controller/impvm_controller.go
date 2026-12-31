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
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	impdevv1alpha1 "github.com/syscode-labs/imp/api/v1alpha1"
	"github.com/syscode-labs/imp/internal/tracing"
)

const (
	finalizerImp           = "imp/finalizer"
	AnnotationResetRetries = "imp/reset-retries"
)

var terminationTimeout = 2 * time.Minute

// ImpVMReconciler reconciles ImpVM objects.
type ImpVMReconciler struct {
	client.Client
	// Capacity decisions must see the last committed assignment, including
	// after an operator restart. The manager cache may still be catching up.
	APIReader   client.Reader
	admissionMu sync.Mutex
	Scheme      *runtime.Scheme
	Recorder    record.EventRecorder
	// Now is an optional clock for deadline evaluation. Production uses time.Now.
	Now func() time.Time
}

func (r *ImpVMReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// +kubebuilder:rbac:groups=imp.dev,resources=impvms,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=imp.dev,resources=impvms/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=imp.dev,resources=impvms/finalizers,verbs=update
// +kubebuilder:rbac:groups=core,resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups=imp.dev,resources=clusterimpnodeprofiles,verbs=get;list;watch
// +kubebuilder:rbac:groups=imp.dev,resources=clusterimpconfigs,verbs=get;list;watch
// +kubebuilder:rbac:groups=core,resources=events,verbs=create;patch

func (r *ImpVMReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	log := logf.FromContext(ctx)

	vm := &impdevv1alpha1.ImpVM{}
	if err := r.Get(ctx, req.NamespacedName, vm); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	ctx, span := otel.Tracer("imp.operator").Start(ctx, "operator.impvm.reconcile",
		trace.WithAttributes(
			attribute.String("vm.name", req.Name),
			attribute.String("vm.namespace", req.Namespace),
			attribute.String("vm.phase", string(vm.Status.Phase)),
		))
	defer func() { tracing.RecordError(span, err); span.End() }()

	// 1. Handle deletion
	if !vm.DeletionTimestamp.IsZero() {
		return r.handleDeletion(ctx, vm)
	}

	// 2. Ensure finalizer
	if !controllerutil.ContainsFinalizer(vm, finalizerImp) {
		patch := client.MergeFrom(vm.DeepCopy())
		controllerutil.AddFinalizer(vm, finalizerImp)
		return ctrl.Result{}, r.Patch(ctx, vm, patch)
	}

	// 3. Handle manual retry reset annotation
	if vm.Annotations[AnnotationResetRetries] == "true" {
		return r.handleResetRetries(ctx, vm)
	}

	// 4. Fail fast on invalid reference wiring even when webhooks are disabled.
	// This prevents silent "Starting" confusion for missing class/template refs.
	if specErr := validateImpVMSpecRefs(vm); specErr != nil {
		msg := specErr.Error()
		alreadyMarked := vm.Status.Phase == impdevv1alpha1.VMPhaseFailed && hasSpecInvalidCondition(vm, msg)
		if !alreadyMarked {
			base := vm.DeepCopy()
			vm.Status.Phase = impdevv1alpha1.VMPhaseFailed
			setCondition(vm, impdevv1alpha1.ConditionScheduled, metav1.ConditionFalse, EventReasonSpecInvalid, msg)
			setCondition(vm, impdevv1alpha1.ConditionReady, metav1.ConditionFalse, EventReasonSpecInvalid, msg)
			if err := r.Status().Patch(ctx, vm, client.MergeFrom(base)); err != nil {
				return ctrl.Result{}, err
			}
			r.Recorder.Event(vm, corev1.EventTypeWarning, EventReasonSpecInvalid, msg)
		}
		return ctrl.Result{}, nil
	}

	// 5. Clearing placement can succeed before the retry status is written.
	// Let handleFailed finish that retry before scheduling a replacement.
	retrying := vm.Status.Phase == impdevv1alpha1.VMPhaseFailed &&
		vm.Spec.RestartPolicy != nil && vm.Spec.RestartPolicy.Mode == "reschedule"
	if vm.Spec.NodeName == "" && !requiresSuspendNode(vm) && !retrying {
		if err := r.scheduleAndAssign(ctx, vm, span); err != nil {
			return ctrl.Result{}, err
		}
		if vm.Spec.NodeName == "" {
			log.Info("No node available", "vm", vm.Name)
			vmCopy := vm.DeepCopy()
			vm.Status.Phase = impdevv1alpha1.VMPhasePending
			setUnscheduled(vm)
			if err := r.Status().Patch(ctx, vm, client.MergeFrom(vmCopy)); err != nil {
				return ctrl.Result{}, err
			}
			r.Recorder.Event(vm, corev1.EventTypeWarning, EventReasonUnschedulable,
				"No eligible node with available capacity")
			return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
		}
		r.Recorder.Event(vm, corev1.EventTypeNormal, EventReasonScheduled, "VM scheduled to node "+vm.Spec.NodeName)
		return ctrl.Result{}, nil
	}

	// 6. Handle Failed phase — apply restart policy before re-syncing.
	expiryRequeueAfter, done, err := r.reconcileExpiry(ctx, vm)
	if err != nil || done {
		return ctrl.Result{}, err
	}

	// 7. Handle Failed phase — apply restart policy before re-syncing.
	if vm.Status.Phase == impdevv1alpha1.VMPhaseFailed {
		result, err = r.handleFailed(ctx, vm)
		if err != nil {
			return ctrl.Result{}, err
		}
		if expiryRequeueAfter > 0 &&
			(result.RequeueAfter == 0 || expiryRequeueAfter < result.RequeueAfter) {
			result.RequeueAfter = expiryRequeueAfter
		}
		return result, nil
	}

	// 8. SyncStatus
	result, err = r.syncStatus(ctx, vm)
	if err != nil {
		return ctrl.Result{}, err
	}
	if expiryRequeueAfter > 0 &&
		(result.RequeueAfter == 0 || expiryRequeueAfter < result.RequeueAfter) {
		result.RequeueAfter = expiryRequeueAfter
	}
	return result, nil
}

// Serialize placement with admitResume until the assignment counts against
// capacity. Release the lock before syncStatus can attempt resume admission.
func (r *ImpVMReconciler) scheduleAndAssign(ctx context.Context, vm *impdevv1alpha1.ImpVM, span trace.Span) error {
	r.admissionMu.Lock()
	defer r.admissionMu.Unlock()
	nodeName, err := r.schedule(ctx, vm)
	if err != nil || nodeName == "" {
		return err
	}

	specPatch := client.MergeFromWithOptions(vm.DeepCopy(), client.MergeFromWithOptimisticLock{})
	vm.Spec.NodeName = nodeName
	tracing.InjectToVM(ctx, vm, span)
	if err := r.Patch(ctx, vm, specPatch); err != nil {
		return err
	}
	vmCopy := vm.DeepCopy()
	vm.Status.NodeName = nodeName
	vm.Status.Phase = impdevv1alpha1.VMPhaseScheduled
	setScheduled(vm, nodeName)
	if vm.Status.ScheduledAt == nil {
		now := metav1.Now()
		vm.Status.ScheduledAt = &now
		if !vm.CreationTimestamp.IsZero() {
			ObserveSchedulingLatency(now.Sub(vm.CreationTimestamp.Time))
		}
	}
	return r.Status().Patch(ctx, vm, client.MergeFrom(vmCopy))
}

func (r *ImpVMReconciler) reconcileExpiry(ctx context.Context, vm *impdevv1alpha1.ImpVM) (time.Duration, bool, error) {
	if vm.Spec.ExpireAfter == nil || vm.Spec.ExpireAfter.Duration <= 0 {
		if vm.Status.ExpiresAt == nil {
			return 0, false, nil
		}
		base := vm.DeepCopy()
		vm.Status.ExpiresAt = nil
		if err := r.Status().Patch(ctx, vm, client.MergeFrom(base)); err != nil {
			return 0, false, err
		}
		return 0, false, nil
	}

	if vm.Status.RunningAt == nil {
		// Expiration is anchored to first Running transition.
		return 0, false, nil
	}

	if vm.Status.ExpiresAt == nil {
		base := vm.DeepCopy()
		exp := metav1.NewTime(vm.Status.RunningAt.Add(vm.Spec.ExpireAfter.Duration))
		vm.Status.ExpiresAt = &exp
		if err := r.Status().Patch(ctx, vm, client.MergeFrom(base)); err != nil {
			return 0, false, err
		}
	}

	remaining := time.Until(vm.Status.ExpiresAt.Time)
	if remaining <= 0 {
		if err := r.Delete(ctx, vm); err != nil && !apierrors.IsNotFound(err) {
			return 0, true, err
		}
		r.Recorder.Event(vm, corev1.EventTypeNormal, EventReasonExpired,
			"VM expired and was deleted")
		return 0, true, nil
	}
	return remaining, false, nil
}

// Even before the agent publishes the path, a suspend in progress may
// already own the only recoverable state on the assigned node.
func requiresSuspendNode(vm *impdevv1alpha1.ImpVM) bool {
	switch vm.Status.Phase {
	case impdevv1alpha1.VMPhaseSuspending, impdevv1alpha1.VMPhaseSuspended, impdevv1alpha1.VMPhaseResuming:
		return true
	default:
		return vm.Status.SuspendSnapshotPath != ""
	}
}

// Preserve the phase so the original agent can continue after recovery.
// Marking the VM Failed could trigger the restart policy and a fresh boot.
func (r *ImpVMReconciler) waitForSuspendNode(ctx context.Context, vm *impdevv1alpha1.ImpVM, reason string) (ctrl.Result, error) {
	base := vm.DeepCopy()
	setNodeUnhealthy(vm, reason)
	setCondition(vm, impdevv1alpha1.ConditionReady, metav1.ConditionFalse, "SuspendNodeUnavailable",
		"Node-local suspend state unavailable: "+reason)
	if !equality.Semantic.DeepEqual(base.Status.Conditions, vm.Status.Conditions) {
		if err := r.Status().Patch(ctx, vm, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
}

func (r *ImpVMReconciler) syncStatus(ctx context.Context, vm *impdevv1alpha1.ImpVM) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	if vm.Status.Phase == impdevv1alpha1.VMPhaseSuspended && vm.Status.ResumeRequest != nil {
		return r.admitResume(ctx, vm)
	}

	if vm.Spec.NodeName == "" && requiresSuspendNode(vm) {
		return r.waitForSuspendNode(ctx, vm, "missing node assignment")
	}
	node := &corev1.Node{}
	err := r.Get(ctx, client.ObjectKey{Name: vm.Spec.NodeName}, node)
	if err != nil && !apierrors.IsNotFound(err) {
		// Transient API error — let controller-runtime retry with backoff.
		return ctrl.Result{}, err
	}
	nodeHealthy := err == nil && isNodeReady(node)

	if !nodeHealthy {
		reason := "node not found"
		if err == nil {
			reason = "node is not Ready"
		}
		log.Info("Assigned node unhealthy", "node", vm.Spec.NodeName, "reason", reason)

		if requiresSuspendNode(vm) {
			return r.waitForSuspendNode(ctx, vm, reason)
		}

		// Reject stale Running observations if a suspend began concurrently.
		if vm.Spec.Lifecycle == impdevv1alpha1.VMLifecycleEphemeral {
			// Clear assignment — spec patch first.
			specPatch := client.MergeFromWithOptions(vm.DeepCopy(), client.MergeFromWithOptimisticLock{})
			vm.Spec.NodeName = ""
			if err2 := r.Patch(ctx, vm, specPatch); err2 != nil {
				return ctrl.Result{}, err2
			}
			// Status patch — take vmCopy after spec patch so resourceVersion is current.
			vmCopy := vm.DeepCopy()
			setNodeUnhealthy(vm, reason)
			vm.Status.NodeName = ""
			vm.Status.Phase = impdevv1alpha1.VMPhasePending
			setUnscheduled(vm)
			vm.Status.SuspendedAt = nil
			if err2 := r.Status().Patch(ctx, vm, client.MergeFromWithOptions(vmCopy, client.MergeFromWithOptimisticLock{})); err2 != nil {
				return ctrl.Result{}, err2
			}
			r.Recorder.Event(vm, corev1.EventTypeNormal, EventReasonRescheduling,
				"Ephemeral VM rescheduled after node loss")
			return ctrl.Result{}, nil
		}
		// Persistent → reschedule if opted in and no PVC attached, otherwise fail.
		if vm.Spec.RescheduleOnNodeLoss {
			attached, err := r.hasPVCAttached(ctx, vm)
			if err != nil {
				return ctrl.Result{}, err
			}
			if !attached {
				specPatch := client.MergeFromWithOptions(vm.DeepCopy(), client.MergeFromWithOptimisticLock{})
				vm.Spec.NodeName = ""
				if err2 := r.Patch(ctx, vm, specPatch); err2 != nil {
					return ctrl.Result{}, err2
				}
				vmCopy := vm.DeepCopy()
				setNodeUnhealthy(vm, reason)
				vm.Status.NodeName = ""
				vm.Status.Phase = impdevv1alpha1.VMPhasePending
				setUnscheduled(vm)
				vm.Status.SuspendedAt = nil
				if err2 := r.Status().Patch(ctx, vm, client.MergeFromWithOptions(vmCopy, client.MergeFromWithOptimisticLock{})); err2 != nil {
					return ctrl.Result{}, err2
				}
				r.Recorder.Event(vm, corev1.EventTypeNormal, EventReasonRescheduling,
					"Persistent VM rescheduled after node loss (no PVC attached)")
				return ctrl.Result{}, nil
			}
		}
		vmCopy := vm.DeepCopy()
		setNodeUnhealthy(vm, reason)
		vm.Status.Phase = impdevv1alpha1.VMPhaseFailed
		if err2 := r.Status().Patch(ctx, vm, client.MergeFromWithOptions(vmCopy, client.MergeFromWithOptimisticLock{})); err2 != nil {
			return ctrl.Result{}, err2
		}
		r.Recorder.Event(vm, corev1.EventTypeWarning, EventReasonNodeLost,
			"Assigned node lost; persistent VM marked Failed")
		return ctrl.Result{}, nil
	}

	// Node healthy — take base before ALL mutations so diffs are non-empty.
	base := vm.DeepCopy()
	setNodeHealthy(vm)
	setScheduled(vm, vm.Spec.NodeName)

	var annotationChanged bool
	if vm.Status.Phase == impdevv1alpha1.VMPhaseRunning {
		if vm.Status.RunningAt == nil {
			now := metav1.Now()
			vm.Status.RunningAt = &now
			if vm.Status.ScheduledAt != nil {
				ObserveBootLatency(now.Sub(vm.Status.ScheduledAt.Time))
			}
		}
		httpSpec := resolveHTTPCheck(vm, r.globalHTTPCheck(ctx))
		if httpSpec != nil {
			annotationChanged = r.applyHTTPCheck(ctx, vm, httpSpec)
		} else {
			setReadyFromPhase(vm)
		}
	} else {
		setReadyFromPhase(vm)
	}

	// Status patch first (status subresource; base.rv == vm.rv so no rv in body → no conflict).
	if err2 := r.Status().Patch(ctx, vm, client.MergeFrom(base)); err2 != nil {
		return ctrl.Result{}, err2
	}
	// Annotation patch second — vm.rv now updated by the status patch response,
	// so diff(base, vm) includes the new rv which satisfies the server's optimistic check.
	if annotationChanged {
		if err2 := r.Patch(ctx, vm, client.MergeFrom(base)); err2 != nil {
			return ctrl.Result{}, err2
		}
	}

	if vm.Status.Phase == impdevv1alpha1.VMPhaseRunning {
		return ctrl.Result{}, nil // watch-driven in steady state
	}
	return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
}

func (r *ImpVMReconciler) handleDeletion(ctx context.Context, vm *impdevv1alpha1.ImpVM) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(vm, finalizerImp) {
		return ctrl.Result{}, nil
	}

	// An unscheduled VM never had an agent responsible for cleanup. A scheduled
	// VM with an empty status.nodeName has instead been acknowledged by its agent,
	// but only after the operator first requested termination below.
	if vm.Status.NodeName == "" && vm.Spec.NodeName == "" {
		patch := client.MergeFrom(vm.DeepCopy())
		controllerutil.RemoveFinalizer(vm, finalizerImp)
		return ctrl.Result{}, r.Patch(ctx, vm, patch)
	}

	// Check for termination timeout.
	deadline := vm.DeletionTimestamp.Add(terminationTimeout)
	if r.now().After(deadline) {
		r.Recorder.Event(vm, corev1.EventTypeWarning, EventReasonTerminationTimeout,
			"Finalizer force-removed after 2min termination timeout")
		patch := client.MergeFrom(vm.DeepCopy())
		controllerutil.RemoveFinalizer(vm, finalizerImp)
		return ctrl.Result{}, r.Patch(ctx, vm, patch)
	}

	// A Terminating VM with no acknowledgement node has been cleaned up by the
	// agent. A non-Terminating VM with the same empty value is an older object
	// whose status was never initialized, so seed it before signaling the agent.
	if vm.Status.NodeName == "" && vm.Status.Phase == impdevv1alpha1.VMPhaseTerminating {
		patch := client.MergeFrom(vm.DeepCopy())
		controllerutil.RemoveFinalizer(vm, finalizerImp)
		return ctrl.Result{}, r.Patch(ctx, vm, patch)
	}

	// Signal the assigned agent and retain its acknowledgement node until it has
	// stopped the runtime and completed local cleanup.
	if vm.Status.NodeName == "" || vm.Status.Phase != impdevv1alpha1.VMPhaseTerminating {
		vmCopy := vm.DeepCopy()
		if vm.Status.NodeName == "" {
			vm.Status.NodeName = vm.Spec.NodeName
		}
		vm.Status.Phase = impdevv1alpha1.VMPhaseTerminating
		if err := r.Status().Patch(ctx, vm, client.MergeFrom(vmCopy)); err != nil {
			return ctrl.Result{}, err
		}
		r.Recorder.Event(vm, corev1.EventTypeNormal, EventReasonTerminating,
			"Waiting for agent to stop VM")
	}

	return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
}

// hasPVCAttached returns true if any PVC in vm.Namespace has an owner reference
// pointing to this ImpVM. Used to gate automatic reschedule on node loss
// (PVCs cannot follow the VM to a new node).
func (r *ImpVMReconciler) hasPVCAttached(ctx context.Context, vm *impdevv1alpha1.ImpVM) (bool, error) {
	var pvcList corev1.PersistentVolumeClaimList
	if err := r.List(ctx, &pvcList, client.InNamespace(vm.Namespace)); err != nil {
		return false, err
	}
	for _, pvc := range pvcList.Items {
		for _, ref := range pvc.OwnerReferences {
			if ref.UID == vm.UID {
				return true, nil
			}
		}
	}
	return false, nil
}

func (r *ImpVMReconciler) globalHTTPCheck(ctx context.Context) *impdevv1alpha1.HTTPCheckSpec {
	cfg := &impdevv1alpha1.ClusterImpConfig{}
	if err := r.Get(ctx, client.ObjectKey{Name: "cluster"}, cfg); err != nil {
		return nil
	}
	return cfg.Spec.DefaultHttpCheck
}

func isNodeReady(node *corev1.Node) bool {
	for _, c := range node.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// SetupWithManager sets up the controller with the Manager.
func (r *ImpVMReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&impdevv1alpha1.ImpVM{}).
		Watches(
			&corev1.Node{},
			handler.EnqueueRequestsFromMapFunc(r.nodeToImpVMs),
		).
		Named("impvm").
		Complete(r)
}

// nodeToImpVMs maps a Node event to all ImpVMs assigned to that node.
func (r *ImpVMReconciler) nodeToImpVMs(ctx context.Context, obj client.Object) []reconcile.Request {
	allVMs := &impdevv1alpha1.ImpVMList{}
	if err := r.List(ctx, allVMs); err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for _, vm := range allVMs.Items {
		if vm.Spec.NodeName == obj.GetName() {
			reqs = append(reqs, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: vm.Name, Namespace: vm.Namespace},
			})
		}
	}
	return reqs
}
