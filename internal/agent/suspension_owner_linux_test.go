//go:build linux

package agent

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	imp "github.com/syscode-labs/imp/api/v1alpha1"
)

type afterSuspensionRead struct {
	client.Reader
	after func()
}

func (r afterSuspensionRead) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := r.Reader.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	r.after()
	return nil
}

func TestSuspensionAfterNameReuse(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, imp.AddToScheme(scheme))
	for _, stage := range []string{"after snapshot", "during stop", "before status patch", "unrelated edit"} {
		t.Run(stage, func(t *testing.T) {
			ctx := t.Context()
			vm := &imp.ImpVM{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "ci", UID: "first", ResourceVersion: "10"}}
			vm.Spec.NodeName = "here"
			vm.Status.NodeName = "here"
			vm.Status.Phase = imp.VMPhaseSuspending
			vm.Status.RuntimePID = 123
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(vm).WithObjects(vm).Build()
			r := ImpVMReconciler{Client: c, APIReader: c, NodeName: "here", SuspendDir: t.TempDir()}
			next := vm.DeepCopy()
			next.UID, next.ResourceVersion = "new", ""
			next.Status.Phase = imp.VMPhaseRunning
			next.Status.RuntimePID = 321
			replace := func() {
				require.NoError(t, c.Delete(ctx, vm))
				require.NoError(t, c.Create(ctx, next))
			}
			stub := NewStubDriver()
			_, err := stub.Start(ctx, vm)
			require.NoError(t, err)
			stops := 0
			d := stoppingDriver{VMDriver: stub, stop: func() {
				stops++
				if stage == "during stop" {
					replace()
				}
			}}
			r.Driver = d
			if stage == "after snapshot" {
				r.Driver = replacingSnapshotDriver{VMDriver: d, afterCapture: replace}
			}
			edited := false
			r.APIReader = afterSuspensionRead{Reader: c, after: func() {
				if stops == 0 || edited {
					return
				}
				edited = true
				switch stage {
				case "before status patch":
					replace()
				case "unrelated edit":
					update := vm.DeepCopy()
					update.Labels = map[string]string{"edited": "yes"}
					require.NoError(t, c.Update(ctx, update))
				}
			}}
			_, err = r.handleSuspending(ctx, vm)
			require.NoError(t, err)
			current := &imp.ImpVM{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(next), current))
			if stage == "after snapshot" {
				require.Zero(t, stops)
			} else {
				require.Equal(t, 1, stops)
			}
			if stage == "unrelated edit" {
				require.Equal(t, "yes", current.Labels["edited"])
				require.Equal(t, imp.VMPhaseSuspended, current.Status.Phase)
				require.Equal(t, r.suspendDirFor(vm), current.Status.SuspendSnapshotPath)
				require.Zero(t, current.Status.RuntimePID)
				return
			}
			require.Equal(t, next.UID, current.UID)
			require.Equal(t, next.Status, current.Status)
		})
	}
}
