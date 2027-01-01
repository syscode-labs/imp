package controller

import (
	"context"
	"time"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	imp "github.com/syscode-labs/imp/api/v1alpha1"
)

func (r *ImpVMReconciler) capacityReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// Only the elected operator moves a queued guest to Resuming. Once the
// optimistic patch commits, every subsequent live capacity read charges it.
func (r *ImpVMReconciler) admitResume(ctx context.Context, vm *imp.ImpVM) (ctrl.Result, error) {
	req := vm.Status.ResumeRequest
	base := vm.DeepCopy()
	patch := client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})
	if !req.CurrentFor(vm) {
		vm.Status.ResumeRequest = nil
		return ctrl.Result{}, r.Status().Patch(ctx, vm, patch)
	}
	if req.RetryAfter != nil {
		if wait := req.RetryAfter.Sub(r.now()); wait > 0 {
			return ctrl.Result{RequeueAfter: wait}, nil
		}
	}
	r.admissionMu.Lock()
	defer r.admissionMu.Unlock()
	node, err := r.schedule(ctx, vm)
	if err != nil {
		return ctrl.Result{}, err
	}
	if node == "" {
		return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
	}
	vm.Status.Phase = imp.VMPhaseResuming
	vm.Status.ResumeRequest.RetryAfter = nil
	setNodeHealthy(vm)
	setScheduled(vm, node)
	setReadyFromPhase(vm)
	return ctrl.Result{}, r.Status().Patch(ctx, vm, patch)
}
