//go:build linux

package agent

import (
	"testing"

	"github.com/stretchr/testify/require"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	imp "github.com/syscode-labs/imp/api/v1alpha1"
)

func TestLateRunnerStatus(t *testing.T) {
	for _, event := range []string{"success", "failure"} {
		t.Run(event, func(t *testing.T) {
			ctx := t.Context()
			scheme := runtime.NewScheme()
			require.NoError(t, imp.AddToScheme(scheme))
			live := &imp.ImpVM{ObjectMeta: meta.ObjectMeta{Name: "runner", Namespace: "ci", UID: "replacement"}}
			live.Status.Phase = imp.VMPhaseRunning
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(live).WithStatusSubresource(live).Build()
			old := live.DeepCopy()
			old.UID = "retired"
			r := &ImpVMReconciler{Client: c, APIReader: c}
			finish := r.finishRunnerLaunchSucceeded
			if event == "failure" {
				finish = r.finishRunnerLaunchFailed
			}
			_, err := finish(ctx, old)
			require.NoError(t, err)
			got := &imp.ImpVM{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(live), got))
			require.Equal(t, live.Status.Phase, got.Status.Phase)
			require.Empty(t, got.Status.RunnerFailureReason)
			require.False(t, got.Status.RunnerHandoffAccepted)
			require.Nil(t, got.Status.RunnerExitCode)
		})
	}
}
