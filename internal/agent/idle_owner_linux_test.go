package agent

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	imp "github.com/syscode-labs/imp/api/v1alpha1"
)

func TestSuspendDecisionOwnership(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, imp.AddToScheme(scheme))
	for _, stage := range []string{"same process", "new UID", "new PID", "new generation", "stale idle", "stale manual"} {
		t.Run(stage, func(t *testing.T) {
			ctx := t.Context()
			vm := &imp.ImpVM{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "ci", UID: "original", ResourceVersion: "10", Generation: 1}}
			vm.Spec.NodeName = "node"
			vm.Spec.DesiredState = imp.VMDesiredStateScaleToZero
			vm.Status.Phase = imp.VMPhaseRunning
			vm.Status.RuntimePID = 123
			current := vm.DeepCopy()
			switch stage {
			case "new UID":
				current.UID = "replacement"
			case "new PID":
				current.Status.RuntimePID++
			case "new generation":
				current.Generation++
			case "stale manual", "stale idle":
				current.UID = "replacement"
				current.ResourceVersion = "11"
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(current).WithObjects(current).Build()
			sz := newScaleToZero(func(string) (uint64, error) { return 42, nil }, nil, time.Second, 1)
			r := ImpVMReconciler{Client: c, Driver: NewStubDriver(), NodeName: "node", SZ: sz}
			idle, err := r.maybeSuspendIdle(ctx, vm)
			require.NoError(t, err)
			require.False(t, idle)
			key := client.ObjectKeyFromObject(vm)
			sample := sz.samples[key]
			sample.since = time.Now().Add(-time.Hour)
			sz.samples[key] = sample
			switch stage {
			case "stale manual", "stale idle":
				if stage == "stale manual" {
					vm.Spec.DesiredState = imp.VMDesiredStateSuspended
				}
				result, err := r.handleRunning(ctx, vm)
				require.NoError(t, err)
				require.True(t, result.Requeue)
			default:
				idle, err = r.maybeSuspendIdle(ctx, current.DeepCopy())
				require.NoError(t, err)
				require.Equal(t, stage == "same process", idle)
			}
			got := &imp.ImpVM{}
			require.NoError(t, c.Get(ctx, key, got))
			if stage == "same process" {
				require.Equal(t, imp.VMPhaseSuspending, got.Status.Phase)
				require.NotNil(t, got.Status.LastActivityTime)
			} else {
				require.Equal(t, current.Status, got.Status)
			}
		})
	}
}
