package controller

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	imp "github.com/syscode-labs/imp/api/v1alpha1"
)

type resumeOnScheduleRecorder struct {
	record.EventRecorder
	onScheduled func()
}

func (rec resumeOnScheduleRecorder) Event(obj runtime.Object, eventType, reason, message string) {
	rec.EventRecorder.Event(obj, eventType, reason, message)
	if reason == EventReasonScheduled {
		rec.onScheduled()
	}
}

func TestResumeAdmissionAfterPlacement(t *testing.T) {
	r, c, vms := admissionFixture(t, 2)
	vm := vms[0]
	key := client.ObjectKeyFromObject(vm)
	require.NoError(t, c.Get(t.Context(), key, vm))
	vm.Spec.NodeName = ""
	require.NoError(t, c.Update(t.Context(), vm))

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	// Placement currently returns before syncStatus. At the scheduled event,
	// try a resume before Reconcile returns to catch a function-scoped unlock.
	var resume ctrl.Result
	var resumeErr error
	r.Recorder = resumeOnScheduleRecorder{r.Recorder, func() {
		resume, resumeErr = r.syncStatus(ctx, vms[1])
	}}
	done := make(chan error, 1)
	go func() {
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		done <- err
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-ctx.Done():
		require.FailNow(t, "Reconcile timed out during resume admission after placement")
	}

	require.NoError(t, c.Get(t.Context(), key, vm))
	require.Equal(t, "home", vm.Spec.NodeName)
	require.Equal(t, imp.VMPhaseScheduled, vm.Status.Phase)
	require.NoError(t, resumeErr)
	require.Positive(t, resume.RequeueAfter, "placement should have claimed the only slot")
}
