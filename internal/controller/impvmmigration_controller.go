package controller

import (
	"context"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	impv1alpha1 "github.com/syscode-labs/imp/api/v1alpha1"
	"github.com/syscode-labs/imp/internal/tracing"
)

// ImpVMMigrationReconciler reconciles ImpVMMigration objects.
type ImpVMMigrationReconciler struct {
	client.Client
	Scheme *runtime.Scheme
}

// +kubebuilder:rbac:groups=imp.dev,resources=impvmmigrations,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=imp.dev,resources=impvmmigrations/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=imp.dev,resources=impvmmigrations/finalizers,verbs=update
// +kubebuilder:rbac:groups=core,resources=nodes,verbs=get;list;watch

func (r *ImpVMMigrationReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	log := logf.FromContext(ctx)

	mig := &impv1alpha1.ImpVMMigration{}
	if err := r.Get(ctx, req.NamespacedName, mig); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	ctx, span := otel.Tracer("imp.operator").Start(ctx, "operator.impvmmigration.reconcile",
		trace.WithAttributes(
			attribute.String("mig.name", req.Name),
			attribute.String("mig.namespace", req.Namespace),
			attribute.String("mig.phase", string(mig.Status.Phase)),
		))
	defer func() { tracing.RecordError(span, err); span.End() }()

	switch mig.Status.Phase {
	case "":
		return r.handleEmpty(ctx, mig)
	case "Pending":
		return r.handlePending(ctx, mig)
	case "Snapshotting":
		return r.handleSnapshotting(ctx, mig)
	case "Restoring":
		// A previous controller may already have created a target. The
		// status has no continuity proof or original source UID. Never
		// delete either VM on the strength of a Running phase.
		return r.failMigration(ctx, mig, "cannot verify target memory and disk continuity, leaving source and target untouched")
	case "Succeeded", "Failed":
		return ctrl.Result{}, nil
	default:
		log.Info("unknown migration phase, ignoring", "phase", mig.Status.Phase)
		return ctrl.Result{}, nil
	}
}

// handleEmpty transitions Phase="" → "Pending" and requeues.
func (r *ImpVMMigrationReconciler) handleEmpty(ctx context.Context, mig *impv1alpha1.ImpVMMigration) (ctrl.Result, error) {
	base := mig.DeepCopy()
	mig.Status.Phase = "Pending"
	if err := r.Status().Patch(ctx, mig, client.MergeFrom(base)); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{Requeue: true}, nil
}

// handlePending records placement diagnostics, then rejects a handoff that
// the current node-local snapshot backend cannot perform safely.
func (r *ImpVMMigrationReconciler) handlePending(ctx context.Context, mig *impv1alpha1.ImpVMMigration) (result ctrl.Result, err error) {
	ctx, span := otel.Tracer("imp.operator").Start(ctx, "operator.impvmmigration.pending",
		trace.WithAttributes(
			attribute.String("mig.name", mig.Name),
			attribute.String("mig.namespace", mig.Namespace),
		))
	defer func() { tracing.RecordError(span, err); span.End() }()

	// Validate source VM exists.
	vm := &impv1alpha1.ImpVM{}
	err = r.Get(ctx, client.ObjectKey{
		Namespace: mig.Spec.SourceVMNamespace,
		Name:      mig.Spec.SourceVMName,
	}, vm)
	if apierrors.IsNotFound(err) {
		return r.failMigration(ctx, mig, "source VM not found")
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	if vm.Spec.NodeName == "" {
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	// Select target node.
	if mig.Status.SelectedNode == "" {
		if mig.Spec.TargetNode != "" {
			base := mig.DeepCopy()
			mig.Status.SelectedNode = mig.Spec.TargetNode
			if err := r.Status().Patch(ctx, mig, client.MergeFrom(base)); err != nil {
				return ctrl.Result{}, err
			}
		} else {
			selectedNode, selErr := r.selectMigrationTarget(ctx, vm)
			if selErr != nil {
				return ctrl.Result{}, selErr
			}
			if selectedNode == "" {
				return r.failMigration(ctx, mig, "no CPU-compatible node available (NoCPUCompatibleNode)")
			}
			base := mig.DeepCopy()
			mig.Status.SelectedNode = selectedNode
			if err := r.Status().Patch(ctx, mig, client.MergeFrom(base)); err != nil {
				return ctrl.Result{}, err
			}
		}
	}

	// A node-local execution names host paths. It neither transfers the
	// backing disk nor remaps the original devices for a new VM.
	return r.failMigration(ctx, mig, unsupportedHandoff)
}

const unsupportedHandoff = "stateful migration requires disk transfer and device remapping, source VM left untouched"

// handleSnapshotting observes snapshots started by an older controller.
// The parent records the execution reference. Its child owns terminal status.
func (r *ImpVMMigrationReconciler) handleSnapshotting(ctx context.Context, mig *impv1alpha1.ImpVMMigration) (result ctrl.Result, err error) {
	ctx, span := otel.Tracer("imp.operator").Start(ctx, "operator.impvmmigration.snapshotting",
		trace.WithAttributes(
			attribute.String("mig.name", mig.Name),
			attribute.String("mig.namespace", mig.Namespace),
		))
	defer func() { tracing.RecordError(span, err); span.End() }()

	if mig.Status.SnapshotRef == "" {
		return r.failMigration(ctx, mig, "internal error: Snapshotting phase without SnapshotRef")
	}

	snap := &impv1alpha1.ImpVMSnapshot{}
	if err := r.Get(ctx, client.ObjectKey{
		Namespace: mig.Namespace,
		Name:      mig.Status.SnapshotRef,
	}, snap); err != nil {
		if apierrors.IsNotFound(err) {
			return r.failMigration(ctx, mig, "snapshot missing, source VM left untouched")
		}
		return ctrl.Result{}, err
	}

	if ref := snap.Status.LastExecutionRef; ref != nil {
		child := &impv1alpha1.ImpVMSnapshot{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: mig.Namespace, Name: ref.Name}, child); err != nil {
			if apierrors.IsNotFound(err) {
				return r.failMigration(ctx, mig, "snapshot execution missing, source VM left untouched")
			}
			return ctrl.Result{}, err
		}
		if !metav1.IsControlledBy(child, snap) {
			return r.failMigration(ctx, mig, "snapshot execution owner mismatch, source VM left untouched")
		}
		snap = child
	}
	if snap.Status.TerminatedAt == nil {
		// Snapshot still in progress.
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	if snap.Status.Phase != "Succeeded" {
		return r.failMigration(ctx, mig, "snapshot failed: phase="+snap.Status.Phase)
	}

	return r.failMigration(ctx, mig, unsupportedHandoff)
}

// failMigration patches the migration to Phase="Failed" with the given message.
func (r *ImpVMMigrationReconciler) failMigration(ctx context.Context, mig *impv1alpha1.ImpVMMigration, msg string) (ctrl.Result, error) {
	now := metav1.Now()
	base := mig.DeepCopy()
	mig.Status.Phase = "Failed"
	mig.Status.Message = msg
	mig.Status.CompletedAt = &now
	if err := r.Status().Patch(ctx, mig, client.MergeFrom(base)); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// selectMigrationTarget finds a node with a CPU model compatible with the source VM's node.
// Returns "" when no compatible node is found.
func (r *ImpVMMigrationReconciler) selectMigrationTarget(ctx context.Context, vm *impv1alpha1.ImpVM) (string, error) {
	log := logf.FromContext(ctx)
	if vm.Spec.NodeName == "" {
		return "", nil
	}

	// Get source node CPU model
	sourceProfile := &impv1alpha1.ClusterImpNodeProfile{}
	if err := r.Get(ctx, client.ObjectKey{Name: vm.Spec.NodeName}, sourceProfile); err != nil {
		log.V(1).Info("no ClusterImpNodeProfile for source node", "node", vm.Spec.NodeName)
		return "", nil
	}
	sourceCPU := sourceProfile.Spec.CPUModel

	// Find all profiles, pick first with matching CPU model on a different node
	profiles := &impv1alpha1.ClusterImpNodeProfileList{}
	if err := r.List(ctx, profiles); err != nil {
		return "", err
	}
	for i := range profiles.Items {
		p := &profiles.Items[i]
		if p.Name == vm.Spec.NodeName {
			continue // skip source
		}
		if sourceCPU == "" || p.Spec.CPUModel == sourceCPU {
			log.V(1).Info("selected migration target", "node", p.Name, "cpuModel", p.Spec.CPUModel)
			return p.Name, nil
		}
	}
	return "", nil
}

// nodeDrainMapper creates ImpVMMigration resources for all VMs on a node
// when it is tainted as unschedulable (node drain).
func (r *ImpVMMigrationReconciler) nodeDrainMapper(ctx context.Context, obj client.Object) []reconcile.Request {
	log := logf.FromContext(ctx)
	k8sNode := &corev1.Node{}
	if err := r.Get(ctx, client.ObjectKey{Name: obj.GetName()}, k8sNode); err != nil {
		return nil
	}
	// Only act on nodes with the unschedulable taint
	draining := false
	for _, t := range k8sNode.Spec.Taints {
		if t.Key == "node.kubernetes.io/unschedulable" {
			draining = true
			break
		}
	}
	if !draining {
		return nil
	}

	vmList := &impv1alpha1.ImpVMList{}
	if err := r.List(ctx, vmList); err != nil {
		log.Error(err, "failed to list ImpVMs for drain migration")
		return nil
	}
	for i := range vmList.Items {
		vm := &vmList.Items[i]
		if vm.Spec.NodeName != obj.GetName() {
			continue
		}
		mig := &impv1alpha1.ImpVMMigration{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "drain-" + vm.Name,
				Namespace: vm.Namespace,
			},
			Spec: impv1alpha1.ImpVMMigrationSpec{
				SourceVMName:      vm.Name,
				SourceVMNamespace: vm.Namespace,
			},
		}
		if err := r.Create(ctx, mig); err != nil && !apierrors.IsAlreadyExists(err) {
			log.Error(err, "failed to create drain migration", "vm", vm.Name)
		}
	}
	return nil // migrations trigger their own reconcile via Create events
}

func (r *ImpVMMigrationReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&impv1alpha1.ImpVMMigration{}).
		Watches(&corev1.Node{},
			handler.EnqueueRequestsFromMapFunc(r.nodeDrainMapper)).
		Complete(r)
}
