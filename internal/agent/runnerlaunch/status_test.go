//go:build linux

package runnerlaunch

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
	for _, event := range []string{"accepted", "failure", "exit"} {
		t.Run(event, func(t *testing.T) {
			ctx := t.Context()
			scheme := runtime.NewScheme()
			require.NoError(t, imp.AddToScheme(scheme))
			live := &imp.ImpVM{ObjectMeta: meta.ObjectMeta{Name: "runner", Namespace: "ci", UID: "replacement"}}
			live.Status.Phase = imp.VMPhaseRunning
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(live).WithStatusSubresource(live).Build()
			old := live.DeepCopy()
			old.UID = "retired"
			launcher := &Launcher{Client: c, Reader: c}
			switch event {
			case "accepted":
				require.Error(t, launcher.recordAccepted(ctx, old))
			case "failure":
				launcher.recordFailure(ctx, old, "aborted", "")
			case "exit":
				require.Error(t, launcher.recordOutcome(ctx, old, 17, "exit"))
			}
			got := &imp.ImpVM{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(live), got))
			require.Equal(t, live.Status.Phase, got.Status.Phase)
			require.Empty(t, got.Status.RunnerFailureReason)
			require.False(t, got.Status.RunnerHandoffAccepted)
			require.Nil(t, got.Status.RunnerExitCode)
		})
	}
}

func TestLateRunnerStatusCannotRepeatAcceptance(t *testing.T) {
	ctx := t.Context()
	scheme := runtime.NewScheme()
	require.NoError(t, imp.AddToScheme(scheme))
	vm := &imp.ImpVM{ObjectMeta: meta.ObjectMeta{Name: "runner", Namespace: "ci", UID: "original"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(vm).WithStatusSubresource(vm).Build()
	launcher := &Launcher{Client: c, Reader: c}
	stale := vm.DeepCopy()
	require.NoError(t, launcher.recordAccepted(ctx, vm))
	require.Error(t, launcher.recordAccepted(ctx, stale))
	// A stale snapshot of the same VM can still record the outcome.
	require.NoError(t, launcher.recordOutcome(ctx, stale, 0, ""))
	got := &imp.ImpVM{}
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(vm), got))
	require.True(t, got.Status.RunnerHandoffAccepted)
	require.NotNil(t, got.Status.RunnerExitCode)
	require.Zero(t, *got.Status.RunnerExitCode)
}
