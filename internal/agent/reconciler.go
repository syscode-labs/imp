//go:build linux

package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/source"

	impdevv1alpha1 "github.com/syscode-labs/imp/api/v1alpha1"
	"github.com/syscode-labs/imp/internal/agent/network"
	"github.com/syscode-labs/imp/internal/agent/runnerlaunch"
	"github.com/syscode-labs/imp/internal/tracing"
)

// ImpVMReconciler watches ImpVM objects and drives VM lifecycle on this node.
// It filters to objects where spec.nodeName == NodeName — all others are ignored.
type ImpVMReconciler struct {
	client.Client
	APIReader client.Reader
	Scheme    *runtime.Scheme
	NodeName  string
	// NodeIP is the node's InternalIP used for VTEP registration and VXLAN setup.
	// Sourced from NODE_IP env var (downward API fieldRef status.hostIP).
	NodeIP  string
	Driver  VMDriver
	Metrics *VMMetricsCollector
	// Net is optional. When non-nil, used for VXLAN/FDB operations after VTEP sync.
	Net network.NetManager
	// Alloc is the in-memory IP allocator. When non-nil, Reserve is called during
	// lazy reattach to restore IP state after agent restart.
	Alloc *network.Allocator
	// StartTimeout is how long a VM may remain in Starting before being
	// transitioned to Failed. Defaults to 5 minutes when zero.
	StartTimeout time.Duration
	// RetryInterval is how long the agent waits before retrying high-churn
	// reconcile paths and checking running sandboxes. Defaults to 5s.
	RetryInterval time.Duration
	// Recorder emits lifecycle events for VM completion/failure.
	Recorder record.EventRecorder
	// SuspendDir is the node-local base directory under which suspend snapshots
	// are written (one subdir per VM). Defaults to /var/lib/imp/suspend when empty.
	SuspendDir string
	// SZ is optional. When non-nil it enables scale-to-zero: ScaleToZero VMs
	// auto-suspend on traffic idle and auto-resume on the first inbound packet.
	SZ *ScaleToZero
	// runnerLaunch is test-only injection for the asynchronous guest handoff.
	// Production reconciliation uses runnerlaunch.Launcher directly.
	runnerLaunch func(context.Context, *impdevv1alpha1.ImpVM) runnerlaunch.Result
}

// suspendBaseDir returns the configured suspend snapshot base directory,
// defaulting to /var/lib/imp/suspend.
func (r *ImpVMReconciler) suspendBaseDir() string {
	if r.SuspendDir != "" {
		return r.SuspendDir
	}
	return "/var/lib/imp/suspend"
}

// suspendDirFor returns the node-local directory holding vm's suspend snapshot.
func (r *ImpVMReconciler) suspendDirFor(vm *impdevv1alpha1.ImpVM) string {
	// Names can be reused while a previous stop is still completing.
	return filepath.Join(r.suspendBaseDir(), fmt.Sprintf("uid-%x", vm.UID))
}

// +kubebuilder:rbac:groups=imp.dev,resources=impvms,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=imp.dev,resources=impvms/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=imp.dev,resources=impnetworks,verbs=get;list;watch
// +kubebuilder:rbac:groups=imp.dev,resources=impnetworks/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;create;delete
// +kubebuilder:rbac:groups=imp.dev,resources=impnetworkattachments,verbs=get;list;watch
// +kubebuilder:rbac:groups=core,resources=secrets,verbs=get;delete

func (r *ImpVMReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	log := logf.FromContext(ctx).WithValues("node", r.NodeName)

	vm := &impdevv1alpha1.ImpVM{}
	err = r.Get(ctx, req.NamespacedName, vm)
	// The cache can still say Suspending after we registered a wake and
	// stopped the guest. Confirm before clearing a hit or snapshotting again.
	if err == nil && vm.Spec.NodeName == r.NodeName && vm.Status.Phase == impdevv1alpha1.VMPhaseSuspending && r.APIReader != nil {
		vm = &impdevv1alpha1.ImpVM{}
		err = r.APIReader.Get(ctx, req.NamespacedName, vm)
	}
	if err != nil {
		if r.SZ != nil && apierrors.IsNotFound(err) {
			r.SZ.reg.clear(req.NamespacedName)
			r.SZ.resetIdle(req.NamespacedName)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if r.SZ != nil {
		r.SZ.reg.syncVM(vm, r.NodeName)
	}

	// Filter: only reconcile VMs assigned to this node.
	if vm.Spec.NodeName != r.NodeName {
		return ctrl.Result{}, nil
	}
	ctx = logf.IntoContext(ctx, log.WithValues("vm", req.NamespacedName, "phase", vm.Status.Phase))

	ctx, span := otel.Tracer("imp.agent").Start(ctx, "agent.impvm.reconcile",
		trace.WithAttributes(
			attribute.String("vm.name", req.Name),
			attribute.String("vm.namespace", req.Namespace),
			attribute.String("vm.node", r.NodeName),
			attribute.String("vm.phase", string(vm.Status.Phase)),
		),
	)
	defer func() {
		tracing.RecordError(span, err)
		span.End()
	}()

	switch vm.Status.Phase {
	case impdevv1alpha1.VMPhaseTerminating:
		return r.handleTerminating(ctx, vm)
	case impdevv1alpha1.VMPhaseScheduled:
		return r.handleScheduled(ctx, vm)
	case impdevv1alpha1.VMPhaseRunning:
		return r.handleRunning(ctx, vm)
	case impdevv1alpha1.VMPhaseStarting:
		return r.handleStarting(ctx, vm)
	case impdevv1alpha1.VMPhaseSuspending:
		return r.handleSuspending(ctx, vm)
	case impdevv1alpha1.VMPhaseSuspended:
		return r.handleSuspended(ctx, vm)
	case impdevv1alpha1.VMPhaseResuming:
		return r.handleResuming(ctx, vm)
	default:
		// Pending, Succeeded, Failed — not our concern.
		return ctrl.Result{}, nil
	}
}

func (r *ImpVMReconciler) startTimeout() time.Duration {
	if r.StartTimeout > 0 {
		return r.StartTimeout
	}
	return 5 * time.Minute
}

func (r *ImpVMReconciler) retryInterval() time.Duration {
	if r.RetryInterval > 0 {
		return r.RetryInterval
	}
	return 5 * time.Second
}

func (r *ImpVMReconciler) handleStarting(ctx context.Context, vm *impdevv1alpha1.ImpVM) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	if vm.Status.StartedAt != nil {
		if elapsed := time.Since(vm.Status.StartedAt.Time); elapsed > r.startTimeout() {
			log.Info("VM stuck in Starting — timing out", "elapsed", elapsed, "timeout", r.startTimeout())
			return r.finishFailed(ctx, vm)
		}
	}
	return ctrl.Result{RequeueAfter: r.retryInterval()}, nil
}

func (r *ImpVMReconciler) handleScheduled(ctx context.Context, vm *impdevv1alpha1.ImpVM) (result ctrl.Result, err error) {
	log := logf.FromContext(ctx)

	ctx, span := tracing.SpanFromVM(ctx, vm, "agent.impvm.start",
		trace.WithAttributes(
			attribute.String("vm.name", vm.Name),
			attribute.String("vm.namespace", vm.Namespace),
			attribute.String("vm.node", r.NodeName),
		),
	)
	defer func() {
		tracing.RecordError(span, err)
		span.End()
	}()

	// Set phase=Starting before calling driver to make concurrent reconciles idempotent.
	base := vm.DeepCopy()
	vm.Status.Phase = impdevv1alpha1.VMPhaseStarting
	now := metav1.Now()
	vm.Status.StartedAt = &now
	if err := r.Status().Patch(ctx, vm, client.MergeFrom(base)); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, err
	}

	pid, err := r.Driver.Start(ctx, vm)
	if err != nil {
		log.Error(err, "Driver Start failed")
		return ctrl.Result{}, err
	}

	state, err := r.Driver.Inspect(ctx, vm)
	if err != nil {
		log.Error(err, "Driver Inspect after Start failed")
		return ctrl.Result{}, err
	}

	base = vm.DeepCopy()
	vm.Status.Phase = impdevv1alpha1.VMPhaseRunning
	vm.Status.StartedAt = nil
	vm.Status.IP = state.IP
	vm.Status.RuntimePID = pid
	if err := r.Status().Patch(ctx, vm, client.MergeFrom(base)); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, err
	}

	if r.Metrics != nil {
		r.Metrics.SetVMState(vm.Namespace+"/"+vm.Name, "Running", r.NodeName)
	}

	// Register VTEP entry so the operator and other nodes know where this VM lives.
	r.ensureVTEPAndFDB(ctx, vm, state.IP)

	// Runner pool VMs: hand the one-time runner config to the guest and
	// launch the runner. Fire-and-forget; exit handling stays with the
	// normal process-exit path (ephemeral → Succeeded).
	r.maybeLaunchRunner(ctx, vm)

	log.Info("VM started", "pid", pid, "ip", state.IP)
	return ctrl.Result{}, nil
}

// maybeLaunchRunner starts the runner handoff goroutine when the VM carries
// a runner config Secret reference. A terminal handoff failure marks the VM
// Failed so the pool can replace a runner that can never accept work.
func (r *ImpVMReconciler) maybeLaunchRunner(ctx context.Context, vm *impdevv1alpha1.ImpVM) {
	if vm.Spec.RunnerConfigSecret == "" {
		return
	}
	log := logf.FromContext(ctx)
	vsock, ok := r.Driver.(interface {
		GetVSockPath(string) (string, bool)
	})
	if !ok {
		log.Error(nil, "driver does not expose a guest VSOCK lookup; cannot launch runner",
			"secret", vm.Spec.RunnerConfigSecret)
		if _, err := r.finishRunnerLaunchFailed(context.Background(), vm); err != nil {
			log.Error(err, "failed to mark VM after missing guest VSOCK", "vm", vm.Name)
		}
		return
	}
	sockPath, found := vsock.GetVSockPath(vm.Namespace + "/" + vm.Name)
	if !found {
		log.Error(nil, "guest VSOCK is not available; cannot launch runner",
			"secret", vm.Spec.RunnerConfigSecret)
		if _, err := r.finishRunnerLaunchFailed(context.Background(), vm); err != nil {
			log.Error(err, "failed to mark VM after unavailable guest VSOCK", "vm", vm.Name)
		}
		return
	}
	launch := &runnerlaunch.Launcher{
		Client: r.Client,
		Reader: r.APIReader,
		Sock:   sockPath,
	}
	if r.Metrics != nil {
		key := vm.Namespace + "/" + vm.Name
		launch.OnStarted = func() {
			r.Metrics.RecordRunnerHandoffStarted(key, r.NodeName)
		}
		launch.OnFinished = func(res runnerlaunch.Result) {
			outcome := "success"
			if res.Err != nil || res.ExitCode != 0 {
				outcome = "failed"
			}
			r.Metrics.RecordRunnerHandoffFinished(key, r.NodeName, outcome)
		}
	}
	go func() {
		launchRunner := r.runnerLaunch
		if launchRunner == nil {
			launchRunner = launch.Run
		}
		res := launchRunner(context.Background(), vm)
		if res.Err != nil {
			log.Error(res.Err, "runner launch failed", "vm", vm.Name, "secret", vm.Spec.RunnerConfigSecret)
			if _, err := r.finishRunnerLaunchFailed(context.Background(), vm); err != nil {
				log.Error(err, "failed to mark VM after runner handoff failure", "vm", vm.Name)
			}
			if r.Recorder != nil {
				r.Recorder.Event(vm, corev1.EventTypeWarning, "RunnerLaunchFailed", res.Err.Error())
			}
			return
		}
		if res.HandoffDone && res.ExitCode == 0 {
			if _, err := r.finishRunnerLaunchSucceeded(context.Background(), vm); err != nil {
				log.Error(err, "failed to mark VM after runner exit", "vm", vm.Name)
			}
		}
	}()
}

// finishRunnerLaunchSucceeded makes a completed one-time runner terminal so the
// pool controller can delete it and restore idle capacity. The handoff runs
// asynchronously, so fetch a fresh object rather than patching a stale copy.
func (r *ImpVMReconciler) finishRunnerLaunchSucceeded(ctx context.Context, vm *impdevv1alpha1.ImpVM) (ctrl.Result, error) {
	return r.finishRunnerLaunch(ctx, vm, impdevv1alpha1.VMPhaseSucceeded)
}

func (r *ImpVMReconciler) finishRunnerLaunchFailed(ctx context.Context, vm *impdevv1alpha1.ImpVM) (ctrl.Result, error) {
	return r.finishRunnerLaunch(ctx, vm, impdevv1alpha1.VMPhaseFailed)
}

// A runner callback can outlive its VM. Always recheck ownership after
// a conflict, including when a replacement now occupies the same name.
func (r *ImpVMReconciler) finishRunnerLaunch(ctx context.Context, vm *impdevv1alpha1.ImpVM, phase impdevv1alpha1.VMPhase) (ctrl.Result, error) {
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	key := client.ObjectKeyFromObject(vm)
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest := &impdevv1alpha1.ImpVM{}
		if err := reader.Get(ctx, key, latest); err != nil {
			return client.IgnoreNotFound(err)
		}
		if vm.UID == "" || latest.UID != vm.UID || !latest.DeletionTimestamp.IsZero() {
			return nil
		}
		switch latest.Status.Phase {
		case impdevv1alpha1.VMPhaseFailed, impdevv1alpha1.VMPhaseSucceeded, impdevv1alpha1.VMPhaseRetryExhausted, impdevv1alpha1.VMPhaseTerminating:
			return nil
		}
		base := latest.DeepCopy()
		latest.Status.Phase = phase
		latest.Status.StartedAt = nil
		if phase == impdevv1alpha1.VMPhaseSucceeded {
			latest.Status.IP = ""
			latest.Status.RuntimePID = 0
		}
		return r.Status().Patch(ctx, latest, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
	})
	return ctrl.Result{}, err
}

// ensureVTEPAndFDB registers vm's VTEP entry (under a child span) and syncs the
// local FDB so the operator and other nodes route to it. No-op when the VM has
// no network, no IP, or this node has no IP. Best-effort: errors are logged.
func (r *ImpVMReconciler) ensureVTEPAndFDB(ctx context.Context, vm *impdevv1alpha1.ImpVM, ip string) {
	if vm.Spec.NetworkRef == nil || ip == "" || r.NodeIP == "" {
		return
	}
	log := logf.FromContext(ctx)
	macAddr := network.MACAddr(vm.Namespace + "/" + vm.Name)
	vCtx, vSpan := otel.Tracer("imp.agent").Start(ctx, "agent.impvm.vtep_register",
		trace.WithAttributes(
			attribute.String("vm.name", vm.Name),
			attribute.String("vm.ip", ip),
		),
	)
	vtepErr := r.registerVTEP(vCtx, vm, ip, macAddr)
	tracing.RecordError(vSpan, vtepErr)
	vSpan.End()
	if vtepErr != nil {
		log.Error(vtepErr, "Failed to register VTEP — FDB sync may be incomplete")
		return
	}
	if err := r.syncFDB(ctx, vm); err != nil {
		log.Error(err, "Failed to sync FDB after registering VTEP")
	}
}

func (r *ImpVMReconciler) handleRunning(ctx context.Context, vm *impdevv1alpha1.ImpVM) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	// The runner Secret reference may be patched after the VM reaches Running.
	// Retry the handoff from the Running reconcile path as well as the initial
	// start path; the launcher is idempotent because the Secret is one-time.
	r.maybeLaunchRunner(ctx, vm)

	// Suspend requested: transition to Suspending so the VM is snapshotted and
	// its memory freed. The Suspending handler does the actual work.
	if vm.Spec.DesiredState == impdevv1alpha1.VMDesiredStateSuspended {
		base := vm.DeepCopy()
		vm.Status.Phase = impdevv1alpha1.VMPhaseSuspending
		if err := r.Status().Patch(ctx, vm, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{Requeue: true}, nil
			}
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	// ScaleToZero: poll TAP traffic and auto-suspend after idleTimeout of silence.
	if vm.Spec.DesiredState == impdevv1alpha1.VMDesiredStateScaleToZero && r.SZ != nil {
		suspended, err := r.maybeSuspendIdle(ctx, vm)
		if apierrors.IsConflict(err) {
			// Re-evaluate the current VM before probing liveness or changing its phase.
			return ctrl.Result{Requeue: true}, nil
		}
		if err != nil {
			log.Error(err, "ScaleToZero idle probe failed; will retry")
			return ctrl.Result{RequeueAfter: r.SZ.interval}, nil
		}
		if suspended {
			return ctrl.Result{}, nil
		}
		// Not idle — fall through to the liveness check; runningResult requeues.
	}

	state, err := r.Driver.Inspect(ctx, vm)
	if err != nil {
		log.Error(err, "Driver Inspect failed")
		return ctrl.Result{}, err
	}

	if state.Running {
		return r.runningResult(vm), nil
	}

	// Inspect returned Running=false. Before declaring the VM dead, check whether
	// the Firecracker process is still alive (procs map may be empty after an
	// agent pod restart). If PID is alive, reattach and restore allocator state.
	if pid := vm.Status.RuntimePID; pid > 0 && r.Driver.IsAlive(pid) {
		rCtx, rSpan := otel.Tracer("imp.agent").Start(ctx, "agent.impvm.reattach",
			trace.WithAttributes(
				attribute.String("vm.name", vm.Name),
				attribute.String("vm.namespace", vm.Namespace),
				attribute.String("vm.pid", strconv.FormatInt(pid, 10)),
			),
		)
		reattachErr := r.Driver.Reattach(rCtx, vm)
		if reattachErr != nil {
			tracing.RecordError(rSpan, reattachErr)
			rSpan.End()
			log.Error(reattachErr, "Reattach failed — treating VM as dead")
		} else {
			// Restore in-memory IP allocation so Release works correctly later.
			if r.Alloc != nil && vm.Spec.NetworkRef != nil && vm.Status.IP != "" {
				netKey := vm.Namespace + "/" + vm.Spec.NetworkRef.Name
				r.Alloc.Reserve(netKey, vm.Status.IP)
			}
			// Re-publish VTEP entry and sync FDB in case they were lost.
			if vm.Spec.NetworkRef != nil && vm.Status.IP != "" && r.NodeIP != "" {
				macAddr := network.MACAddr(vm.Namespace + "/" + vm.Name)
				{
					vCtx, vSpan := otel.Tracer("imp.agent").Start(rCtx, "agent.impvm.vtep_register",
						trace.WithAttributes(
							attribute.String("vm.name", vm.Name),
							attribute.String("vm.ip", vm.Status.IP),
						),
					)
					vtepErr := r.registerVTEP(vCtx, vm, vm.Status.IP, macAddr)
					tracing.RecordError(vSpan, vtepErr)
					vSpan.End()
					if vtepErr != nil {
						log.Error(vtepErr, "registerVTEP after reattach failed")
					} else {
						fCtx, fSpan := otel.Tracer("imp.agent").Start(rCtx, "agent.impvm.fdb_sync",
							trace.WithAttributes(
								attribute.String("vm.name", vm.Name),
								attribute.String("net.name", vm.Spec.NetworkRef.Name),
							),
						)
						fdbErr := r.syncFDB(fCtx, vm)
						tracing.RecordError(fSpan, fdbErr)
						fSpan.End()
						if fdbErr != nil {
							log.Error(fdbErr, "syncFDB after reattach failed")
						}
					}
				}
			}
			rSpan.End()
			log.Info("VM reattached after agent restart", "pid", pid)
			return r.runningResult(vm), nil
		}
	}

	lifecycle := vmLifecycleOrDefault(vm)
	log.Info("VM process exited", "lifecycle", lifecycle)
	if lifecycle == impdevv1alpha1.VMLifecycleEphemeral {
		return r.finishSucceeded(ctx, vm)
	}
	return r.finishFailed(ctx, vm)
}

// Runtime replacement does not change the VM object. Recheck persistent
// sandbox guests so a lost process cannot leave discovery waiting for a watch event.
func (r *ImpVMReconciler) runningResult(vm *impdevv1alpha1.ImpVM) ctrl.Result {
	if r.SZ != nil && vm.Spec.DesiredState == impdevv1alpha1.VMDesiredStateScaleToZero {
		return ctrl.Result{RequeueAfter: r.SZ.interval}
	}
	if vm.Spec.Lifecycle == impdevv1alpha1.VMLifecyclePersistent && vm.DeletionTimestamp == nil &&
		vm.Spec.RunnerConfigSecret == "" && sandboxOwner(vm, r.NodeName) != "" {
		return ctrl.Result{RequeueAfter: r.retryInterval()}
	}
	return ctrl.Result{}
}

// maybeSuspendIdle probes vm's TAP traffic. If the VM has been idle for its
// idleTimeout it stamps lastActivityTime and transitions to Suspending, returning
// true; otherwise it returns false without touching status. We deliberately do NOT
// write lastActivityTime on every busy probe — a genuinely active VM changes bytes
// each interval, so that would be a status write every interval per VM (churn at the
// density this feature targets). The field records when the VM last had traffic
// before suspending; live activity is observable via /metrics.
func (r *ImpVMReconciler) maybeSuspendIdle(ctx context.Context, vm *impdevv1alpha1.ImpVM) (bool, error) {
	tap := network.TAPName(vmKey(vm))
	idle, lastActivity, err := r.SZ.observe(vm, tap, idleTimeoutOrDefault(vm), time.Now())
	if err != nil {
		return false, err
	}
	if !idle {
		return false, nil
	}
	base := vm.DeepCopy()
	t := metav1.NewTime(lastActivity)
	vm.Status.LastActivityTime = &t
	vm.Status.Phase = impdevv1alpha1.VMPhaseSuspending
	if err := r.Status().Patch(ctx, vm, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return false, err
	}
	return true, nil
}

// A forced finalizer timeout can release this name before or during Stop.
// Use a fresh object for each read to avoid retaining fields omitted by the API.
func (r *ImpVMReconciler) vmInPhase(ctx context.Context, vm *impdevv1alpha1.ImpVM, phase impdevv1alpha1.VMPhase) (*impdevv1alpha1.ImpVM, error) {
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	live := &impdevv1alpha1.ImpVM{}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(vm), live); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if live.UID == "" || live.UID != vm.UID || live.Spec.NodeName != r.NodeName ||
		live.Status.Phase != phase {
		return nil, nil
	}
	if phase == impdevv1alpha1.VMPhaseSuspending &&
		(live.DeletionTimestamp != nil || live.Status.RuntimePID != vm.Status.RuntimePID) {
		return nil, nil
	}
	return live, nil
}

func (r *ImpVMReconciler) handleTerminating(ctx context.Context, vm *impdevv1alpha1.ImpVM) (result ctrl.Result, err error) {
	log := logf.FromContext(ctx)

	ctx, span := otel.Tracer("imp.agent").Start(ctx, "agent.impvm.stop",
		trace.WithAttributes(
			attribute.String("vm.name", vm.Name),
			attribute.String("vm.namespace", vm.Namespace),
		),
	)
	defer func() {
		tracing.RecordError(span, err)
		span.End()
	}()

	vm, err = r.vmInPhase(ctx, vm, impdevv1alpha1.VMPhaseTerminating)
	if err != nil || vm == nil {
		return ctrl.Result{}, err
	}
	if err = r.Driver.Stop(ctx, vm); err != nil {
		log.Error(err, "Driver Stop failed — will retry")
		return ctrl.Result{RequeueAfter: r.retryInterval()}, err
	}

	vm, err = r.vmInPhase(ctx, vm, impdevv1alpha1.VMPhaseTerminating)
	if err != nil || vm == nil {
		return ctrl.Result{}, err
	}

	if r.Metrics != nil {
		r.Metrics.ClearVM(vm.Namespace + "/" + vm.Name)
	}

	// Deregister VTEP entry so other nodes stop routing to this (now stopped) VM.
	if vm.Spec.NetworkRef != nil && vm.Status.IP != "" {
		if err := r.deregisterVTEP(ctx, vm); err != nil {
			log.Error(err, "deregisterVTEP failed — stale entry will be GC'd by operator")
		}
	}

	// Remove any node-local suspend snapshot so it does not outlive the VM.
	dir := r.suspendDirFor(vm)
	if err := os.RemoveAll(dir); err != nil {
		log.Error(err, "Failed to remove suspend snapshot dir", "dir", dir)
	}

	return r.clearOwnership(ctx, vm)
}

// handleSuspending snapshots the running VM to node-local storage, then stops its
// runtime process to free memory. The snapshot MUST succeed before the process is
// stopped, otherwise the VM state would be lost.
func (r *ImpVMReconciler) handleSuspending(ctx context.Context, vm *impdevv1alpha1.ImpVM) (result ctrl.Result, err error) {
	log := logf.FromContext(ctx)

	ctx, span := tracing.SpanFromVM(ctx, vm, "agent.impvm.suspend",
		trace.WithAttributes(
			attribute.String("vm.name", vm.Name),
			attribute.String("vm.namespace", vm.Namespace),
			attribute.String("vm.node", r.NodeName),
		),
	)
	defer func() {
		tracing.RecordError(span, err)
		span.End()
	}()

	if vm.UID == "" {
		return ctrl.Result{}, errors.New("suspension requires a VM UID")
	}
	destDir := r.suspendDirFor(vm)
	if err = os.MkdirAll(destDir, 0o750); err != nil {
		return ctrl.Result{}, err
	}

	// Snapshot first — never stop the process before the snapshot is durable.
	if _, err = r.Driver.Snapshot(ctx, vm, destDir); err != nil {
		log.Error(err, "Snapshot failed during suspend — will retry")
		return ctrl.Result{RequeueAfter: r.retryInterval()}, err
	}

	// Capture can outlive the original VM. Check before changing routing or stopping it.
	vm, err = r.vmInPhase(ctx, vm, impdevv1alpha1.VMPhaseSuspending)
	if err != nil || vm == nil {
		return ctrl.Result{}, err
	}

	// Deregister VTEP so other nodes stop routing to the VM about to be stopped —
	// EXCEPT for ScaleToZero, which keeps the VTEP so the overlay still delivers
	// the wake packet to this node while the VM is suspended.
	if vm.Spec.NetworkRef != nil && vm.Status.IP != "" &&
		vm.Spec.DesiredState != impdevv1alpha1.VMDesiredStateScaleToZero {
		if derr := r.deregisterVTEP(ctx, vm); derr != nil {
			log.Error(derr, "Failed to deregister VTEP during suspend")
		}
	}

	// Stop the runtime process — frees memory and tears down the TAP. The
	// snapshot files on disk persist for resume.
	if err = r.Driver.Stop(ctx, vm); err != nil {
		log.Error(err, "Driver Stop failed during suspend — will retry")
		return ctrl.Result{RequeueAfter: r.retryInterval()}, err
	}

	// Retry only the acknowledgement. The process has stopped and cannot be snapshotted again.
	source := vm
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		live, readErr := r.vmInPhase(ctx, source, impdevv1alpha1.VMPhaseSuspending)
		vm = live
		if readErr != nil || live == nil {
			return readErr
		}
		return r.markSuspended(ctx, live, destDir)
	})
	if err != nil || vm == nil {
		return ctrl.Result{}, err
	}

	if r.Metrics != nil {
		r.Metrics.SetVMState(vm.Namespace+"/"+vm.Name, "Suspended", r.NodeName)
	}

	// ScaleToZero: register the VM's IP so the activator wakes it on the first
	// inbound packet. Reset any idle sample so a fresh window applies on resume.
	if vm.Spec.DesiredState == impdevv1alpha1.VMDesiredStateScaleToZero && r.SZ != nil && vm.Status.IP != "" {
		r.SZ.reg.syncVM(vm, r.NodeName)
		r.SZ.resetIdle(client.ObjectKeyFromObject(vm))
	}

	log.Info("VM suspended", "snapshotPath", destDir)
	return ctrl.Result{}, nil
}

func (r *ImpVMReconciler) markSuspended(ctx context.Context, vm *impdevv1alpha1.ImpVM, destDir string) error {
	base := vm.DeepCopy()
	vm.Status.Phase = impdevv1alpha1.VMPhaseSuspended
	vm.Status.SuspendSnapshotPath = destDir
	vm.Status.ResumeRequest = nil
	now := metav1.Now()
	vm.Status.SuspendedAt = &now
	vm.Status.RuntimePID = 0
	return r.Status().Patch(ctx, vm, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

// A wake requests capacity. Only the operator can reserve it by changing
// the phase to Resuming. Persist the request across agent restarts.
func (r *ImpVMReconciler) handleSuspended(ctx context.Context, vm *impdevv1alpha1.ImpVM) (ctrl.Result, error) {
	if vm.Status.ResumeRequest.CurrentFor(vm) || vm.Spec.DesiredState == impdevv1alpha1.VMDesiredStateSuspended {
		return ctrl.Result{}, nil
	}
	if vm.Spec.DesiredState == impdevv1alpha1.VMDesiredStateScaleToZero &&
		(r.SZ == nil || !r.SZ.reg.pending(client.ObjectKeyFromObject(vm))) {
		return ctrl.Result{}, nil
	}
	if vm.Status.SuspendedAt == nil || vm.Status.SuspendSnapshotPath == "" {
		return ctrl.Result{}, errors.New("resume requires a saved suspension")
	}
	base := vm.DeepCopy()
	vm.Status.ResumeRequest = &impdevv1alpha1.ResumeRequest{
		Generation: vm.Generation, NodeName: r.NodeName, SuspendedAt: *vm.Status.SuspendedAt,
	}
	return ctrl.Result{}, patchResume(ctx, r.Client, vm, base)
}

func patchResume(ctx context.Context, c client.Client, vm, base *impdevv1alpha1.ImpVM) error {
	return c.Status().Patch(ctx, vm, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

// handleResuming restores the VM from its node-local suspend snapshot and brings
// it back to Running, re-establishing VTEP/FDB network state.
func (r *ImpVMReconciler) handleResuming(ctx context.Context, vm *impdevv1alpha1.ImpVM) (result ctrl.Result, err error) {
	log := logf.FromContext(ctx)

	ctx, span := tracing.SpanFromVM(ctx, vm, "agent.impvm.resume",
		trace.WithAttributes(
			attribute.String("vm.name", vm.Name),
			attribute.String("vm.namespace", vm.Namespace),
			attribute.String("vm.node", r.NodeName),
		),
	)
	defer func() {
		tracing.RecordError(span, err)
		span.End()
	}()

	// A cached reconcile event can outlive its assignment or suspend cycle.
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	live := &impdevv1alpha1.ImpVM{}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(vm), live); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if live.UID != vm.UID || live.Spec.NodeName != r.NodeName || live.Status.Phase != impdevv1alpha1.VMPhaseResuming ||
		live.Status.SuspendSnapshotPath != vm.Status.SuspendSnapshotPath || !live.Status.SuspendedAt.Equal(vm.Status.SuspendedAt) {
		return ctrl.Result{}, nil
	}
	if !live.Status.ResumeRequest.CurrentFor(live) {
		return ctrl.Result{}, errors.New("restore needs current operator admission")
	}
	// Admission can outlive the deadline. Leave the slot and snapshot for
	// expiry cleanup, even if an earlier Start lost its reply.
	if ttl := live.Spec.ExpireAfter; ttl != nil && ttl.Duration > 0 && live.Status.RunningAt != nil {
		deadline := live.Status.RunningAt.Add(ttl.Duration)
		if expiry := live.Status.ExpiresAt; expiry != nil {
			deadline = expiry.Time
		}
		if !time.Now().Before(deadline) {
			return ctrl.Result{}, nil
		}
	}
	vm = live

	// Start restores from status.suspendSnapshotPath (set on suspend).
	pid, err := r.Driver.Start(ctx, vm)
	if err != nil {
		// A lost RPC response may hide a live VM. Keep the reservation
		// until the runtime positively confirms a failed start left no guest.
		var failure interface{ RestoreStopped() bool }
		if errors.As(err, &failure) && failure.RestoreStopped() {
			base := vm.DeepCopy()
			retry := metav1.NewTime(time.Now().Add(r.retryInterval()))
			vm.Status.Phase = impdevv1alpha1.VMPhaseSuspended
			vm.Status.ResumeRequest.RetryAfter = &retry
			if patchErr := patchResume(ctx, r.Client, vm, base); patchErr != nil {
				return ctrl.Result{}, errors.Join(err, patchErr)
			}
		}
		log.Error(err, "Driver Start failed during resume")
		return ctrl.Result{}, err
	}

	state, err := r.Driver.Inspect(ctx, vm)
	if err != nil {
		log.Error(err, "Driver Inspect after resume failed")
		return ctrl.Result{}, err
	}
	// Start and Inspect are separate calls. Keep the grant and snapshot
	// until the runtime confirms the same live process.
	if !state.Running || pid <= 0 || state.PID != pid {
		return ctrl.Result{}, errors.New("restore not confirmed: runtime must report the same live PID returned by Start")
	}

	base := vm.DeepCopy()
	vm.Status.Phase = impdevv1alpha1.VMPhaseRunning
	vm.Status.IP = state.IP
	vm.Status.RuntimePID = pid
	// Clear the suspend snapshot reference so a later crash-restart cold-boots
	// rather than resuming from a now-stale snapshot.
	vm.Status.SuspendSnapshotPath = ""
	vm.Status.SuspendedAt = nil
	vm.Status.ResumeRequest = nil
	if err = patchResume(ctx, r.Client, vm, base); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{Requeue: true}, nil
		}
		return ctrl.Result{}, err
	}

	if r.Metrics != nil {
		r.Metrics.SetVMState(vm.Namespace+"/"+vm.Name, "Running", r.NodeName)
	}

	// Clear scale-to-zero wake state now that the VM is running again.
	if r.SZ != nil {
		key := client.ObjectKeyFromObject(vm)
		r.SZ.reg.clear(key)
		r.SZ.resetIdle(key)
	}

	// Re-register VTEP + sync FDB so other nodes route to the resumed VM.
	r.ensureVTEPAndFDB(ctx, vm, state.IP)

	log.Info("VM resumed", "pid", pid, "ip", state.IP)
	return ctrl.Result{}, nil
}

// finishSucceeded marks the VM terminal; the operator deletes ephemeral terminal VMs.
func (r *ImpVMReconciler) finishSucceeded(ctx context.Context, vm *impdevv1alpha1.ImpVM) (ctrl.Result, error) {
	base := vm.DeepCopy()
	vm.Status.Phase = impdevv1alpha1.VMPhaseSucceeded
	vm.Status.StartedAt = nil
	vm.Status.IP = ""
	vm.Status.RuntimePID = 0
	if err := r.Status().Patch(ctx, vm, client.MergeFrom(base)); err != nil {
		return ctrl.Result{}, err
	}
	if r.Recorder != nil {
		r.Recorder.Event(vm, corev1.EventTypeNormal, "Completed", "VM exited and was marked Succeeded")
	}
	return ctrl.Result{}, nil
}

// finishFailed sets phase=Failed; keeps spec.nodeName (operator handles cleanup for persistent VMs).
func (r *ImpVMReconciler) finishFailed(ctx context.Context, vm *impdevv1alpha1.ImpVM) (ctrl.Result, error) {
	base := vm.DeepCopy()
	vm.Status.Phase = impdevv1alpha1.VMPhaseFailed
	vm.Status.StartedAt = nil // clear so a future restart doesn't immediately re-timeout
	if err := r.Status().Patch(ctx, vm, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return ctrl.Result{}, err
	}
	if r.Recorder != nil {
		r.Recorder.Event(vm, corev1.EventTypeWarning, "ProcessExited", "VM process exited and was marked Failed")
	}
	return ctrl.Result{}, nil
}

func vmLifecycleOrDefault(vm *impdevv1alpha1.ImpVM) impdevv1alpha1.VMLifecycle {
	if vm.Spec.Lifecycle == "" {
		return impdevv1alpha1.VMLifecycleEphemeral
	}
	return vm.Spec.Lifecycle
}

// clearOwnership clears the agent acknowledgement and runtime state after a
// successful Terminating stop and local cleanup.
func (r *ImpVMReconciler) clearOwnership(ctx context.Context, vm *impdevv1alpha1.ImpVM) (ctrl.Result, error) {
	base := vm.DeepCopy()
	vm.Status.NodeName = ""
	vm.Status.IP = ""
	vm.Status.RuntimePID = 0
	if err := r.Status().Patch(ctx, vm, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// metricsServer is a controller-runtime Runnable that serves Prometheus metrics.
// Registered with the manager so it shuts down cleanly when the manager stops.
type metricsServer struct{ handler http.Handler }

func (s *metricsServer) Start(ctx context.Context) error {
	srv := &http.Server{Addr: metricsPort, Handler: s.handler, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		_ = srv.Shutdown(context.Background()) //nolint:errcheck
	}()
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// SetupWithManager registers the reconciler with the controller-runtime manager.
func (r *ImpVMReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Metrics != nil {
		mux := http.NewServeMux()
		mux.Handle("/metrics", NewMetricsHandlerWithCollector(r.Metrics))
		if err := mgr.Add(&metricsServer{handler: mux}); err != nil {
			return err
		}
	}

	// Detect and patch CPU model onto ClusterImpNodeProfile once the manager
	// cache is live (best-effort). A raw goroutine here races informer startup
	// and every lookup fails with "cache is not started".
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		if mgr.GetCache().WaitForCacheSync(ctx) {
			detectAndPatchCPUModel(ctx, r.Client, r.NodeName)
		}
		return nil //nolint:nilerr // best-effort: cache shutdown must not fail agent start
	})); err != nil {
		return err
	}

	b := ctrl.NewControllerManagedBy(mgr).
		For(&impdevv1alpha1.ImpVM{}).
		Named("agent-impvm")

	// Scale-to-zero: let the activator fire reconciles via a channel, and run the
	// packet source as a per-node runnable.
	if r.SZ != nil {
		b = b.WatchesRawSource(source.Channel(r.SZ.reg.events, &handler.EnqueueRequestForObject{}))
		if r.SZ.src != nil {
			if err := mgr.Add(&activator{src: r.SZ.src, reg: r.SZ.reg, reader: mgr.GetCache(), node: r.NodeName}); err != nil {
				return err
			}
		}
	}

	return b.Complete(r)
}

// registerVTEP adds or updates the VTEPEntry for vm in ImpNetwork.status.vtepTable.
// It uses optimistic-lock retries to handle concurrent patches from multiple agents.
func (r *ImpVMReconciler) registerVTEP(ctx context.Context, vm *impdevv1alpha1.ImpVM, vmIP, vmMAC string) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		var impNet impdevv1alpha1.ImpNetwork
		if err := r.Get(ctx, client.ObjectKey{
			Namespace: vm.Namespace,
			Name:      vm.Spec.NetworkRef.Name,
		}, &impNet); err != nil {
			return err
		}

		// Check if an up-to-date entry already exists.
		for _, e := range impNet.Status.VTEPTable {
			if e.VMIP == vmIP && e.VMMAC == vmMAC && e.NodeIP == r.NodeIP {
				return nil // already registered
			}
		}

		base := impNet.DeepCopy()

		// Replace or append entry for this VM IP.
		found := false
		for i, e := range impNet.Status.VTEPTable {
			if e.VMIP == vmIP {
				impNet.Status.VTEPTable[i] = impdevv1alpha1.VTEPEntry{
					NodeIP: r.NodeIP,
					VMIP:   vmIP,
					VMMAC:  vmMAC,
				}
				found = true
				break
			}
		}
		if !found {
			impNet.Status.VTEPTable = append(impNet.Status.VTEPTable, impdevv1alpha1.VTEPEntry{
				NodeIP: r.NodeIP,
				VMIP:   vmIP,
				VMMAC:  vmMAC,
			})
		}

		return r.Status().Patch(ctx, &impNet,
			client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
	})
}

// deregisterVTEP removes the VTEPEntry for vm.Status.IP from ImpNetwork.status.vtepTable.
func (r *ImpVMReconciler) deregisterVTEP(ctx context.Context, vm *impdevv1alpha1.ImpVM) error {
	var impNet impdevv1alpha1.ImpNetwork
	if err := r.Get(ctx, client.ObjectKey{
		Namespace: vm.Namespace,
		Name:      vm.Spec.NetworkRef.Name,
	}, &impNet); err != nil {
		return client.IgnoreNotFound(err)
	}

	// Filter out the entry for this VM.
	base := impNet.DeepCopy()
	filtered := make([]impdevv1alpha1.VTEPEntry, 0, len(impNet.Status.VTEPTable))
	for _, e := range impNet.Status.VTEPTable {
		if e.VMIP != vm.Status.IP {
			filtered = append(filtered, e)
		}
	}
	if len(filtered) == len(impNet.Status.VTEPTable) {
		return nil // nothing to remove
	}

	impNet.Status.VTEPTable = filtered
	return r.Status().Patch(ctx, &impNet, client.MergeFrom(base))
}

// syncFDB fetches the ImpNetwork for vm and reconciles the local VXLAN FDB.
// Only remote entries (not on this node) are passed to SyncFDB.
func (r *ImpVMReconciler) syncFDB(ctx context.Context, vm *impdevv1alpha1.ImpVM) error {
	if r.Net == nil || r.NodeIP == "" {
		return nil
	}

	var impNet impdevv1alpha1.ImpNetwork
	if err := r.Get(ctx, client.ObjectKey{
		Namespace: vm.Namespace,
		Name:      vm.Spec.NetworkRef.Name,
	}, &impNet); err != nil {
		return client.IgnoreNotFound(err)
	}
	return syncNetworkFDB(ctx, &impNet, r.NodeIP, r.Net)
}
