//go:build linux

package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	imp "github.com/syscode-labs/imp/api/v1alpha1"
)

type stoppingDriver struct {
	VMDriver
	stop func()
}

func (d stoppingDriver) Stop(context.Context, *imp.ImpVM) error {
	d.stop()
	return nil
}

func TestStopAfterNameReuse(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, imp.AddToScheme(scheme))
	for _, stage := range []string{"before stop", "during stop"} {
		t.Run(stage, func(t *testing.T) {
			ctx := t.Context()
			old := &imp.ImpVM{ObjectMeta: metav1.ObjectMeta{Namespace: "ci", Name: "worker", UID: "old", ResourceVersion: "10"}}
			old.Spec.NodeName = "node"
			old.Status.NodeName = "node"
			old.Status.IP = "192.0.2.1"
			old.Status.Phase = imp.VMPhaseTerminating
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(old).WithObjects(old).Build()
			r := ImpVMReconciler{Client: c, APIReader: c, NodeName: "node", SuspendDir: t.TempDir()}
			next := old.DeepCopy()
			next.UID = "new"
			next.ResourceVersion = ""
			next.Status.IP = "192.0.2.2"
			next.Status.Phase = imp.VMPhaseSuspended
			marker := filepath.Join(r.suspendDirFor(next), "vm.mem")
			replace := func() {
				require.NoError(t, c.Delete(ctx, old))
				require.NoError(t, c.Create(ctx, next))
				require.NoError(t, os.MkdirAll(filepath.Dir(marker), 0o700))
				require.NoError(t, os.WriteFile(marker, []byte("new"), 0o600))
			}
			if stage == "before stop" {
				replace()
				r.Driver = stoppingDriver{stop: func() { t.Fatal("sent stale stop") }}
			} else {
				r.Driver = stoppingDriver{stop: replace}
			}
			_, err := r.handleTerminating(ctx, old)
			require.NoError(t, err)
			got := &imp.ImpVM{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(next), got))
			require.Equal(t, next.Status, got.Status)
			require.FileExists(t, marker)
			require.NotEqual(t, r.suspendDirFor(old), r.suspendDirFor(next))
		})
	}
}
