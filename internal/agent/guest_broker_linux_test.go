package agent

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	sandbox "github.com/syscode-labs/imp/api/sandbox/v1alpha1"
	imp "github.com/syscode-labs/imp/api/v1alpha1"
)

func TestSandboxGuestRuntimeBinding(t *testing.T) {
	vm := &imp.ImpVM{ObjectMeta: metav1.ObjectMeta{Name: "box", Namespace: "team", UID: "vm"}}
	vm.Spec.NodeName = "host"
	owner := metav1.NewControllerRef(&sandbox.ImpSandbox{ObjectMeta: metav1.ObjectMeta{Name: "box", Namespace: "team", UID: "box-id"}}, sandbox.GroupVersion.WithKind("ImpSandbox"))
	vm.OwnerReferences = []metav1.OwnerReference{*owner}
	d := &FirecrackerDriver{NodeName: "host", procs: map[string]*fcProc{}}
	proc := &fcProc{uid: vm.UID, pid: int64(os.Getpid()), vsockPath: "guest.vsock", sandboxUID: sandboxOwner(vm, d.NodeName)}
	d.procs[vmKey(vm)] = proc
	path, ok := d.SandboxGuest("box-id", "team", "box", "vm")
	require.True(t, ok)
	require.Equal(t, "guest.vsock", path)
	for _, args := range [][4]string{{"foreign", "team", "box", "vm"}, {"box-id", "other", "box", "vm"}, {"box-id", "team", "box", "old"}, {"box-id", "team", "other", "vm"}, {"box-id", "team", "box", ""}} {
		_, found := d.SandboxGuest(args[0], args[1], args[2], args[3])
		require.False(t, found)
	}
	proc.uid = "replacement"
	_, ok = d.SandboxGuest("box-id", "team", "box", "vm")
	require.False(t, ok)
	vm.Spec.NodeName = "elsewhere"
	require.Empty(t, sandboxOwner(vm, d.NodeName))
	vm.Spec.NodeName = "host"
	vm.OwnerReferences = nil
	vm.Labels = map[string]string{sandbox.SandboxOwnerLabel: "box"}
	require.Empty(t, sandboxOwner(vm, d.NodeName))
}
