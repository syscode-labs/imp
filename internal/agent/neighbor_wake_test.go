package agent

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	imp "github.com/syscode-labs/imp/api/v1alpha1"
	"github.com/syscode-labs/imp/internal/agent/network"
)

func TestNeighborWakeIsScopedToCurrentNetwork(t *testing.T) {
	reg := newWakeRegistry(2)
	vm := &imp.ImpVM{ObjectMeta: metav1.ObjectMeta{Name: "target", Namespace: "demo", UID: "uid"},
		Spec:   imp.ImpVMSpec{NodeName: "node", DesiredState: imp.VMDesiredStateScaleToZero, NetworkRef: &imp.LocalObjectRef{Name: "a"}},
		Status: imp.ImpVMStatus{IP: "192.0.2.2", Phase: imp.VMPhaseSuspended}}
	key := client.ObjectKeyFromObject(vm)
	hit := func(net string) {
		reg.onNeighbor(t.Context(), network.NeighborRequest{Bridge: network.BridgeName(net), Target: vm.Status.IP})
	}
	reg.syncVM(vm, "node")
	hit("other/a")
	hit("demo/b")
	if reg.pending(key) || len(reg.events) != 0 {
		t.Fatal("different network woke target")
	}
	hit("demo/a")
	hit("demo/a")
	if !reg.pending(key) || len(reg.events) != 1 {
		t.Fatal("missing neighbor wake")
	}
	reg.onDstIP(t.Context(), vm.Status.IP)
	if !reg.pending(key) || len(reg.events) != 1 {
		t.Fatal("neighbor and IP did not coalesce")
	}
	<-reg.events
	next := vm.DeepCopy()
	next.Spec.NetworkRef.Name = "b"
	reg.syncVM(next, "node")
	hit("demo/a")
	if reg.pending(key) || len(reg.events) != 0 {
		t.Fatal("stale network kept wake")
	}
	hit("demo/b")
	if !reg.pending(key) || len(reg.events) != 1 {
		t.Fatal("current network lost wake")
	}
	<-reg.events
	next.Spec.DesiredState = imp.VMDesiredStateSuspended
	reg.syncVM(next, "node")
	hit("demo/b")
	if reg.pending(key) || len(reg.events) != 0 {
		t.Fatal("woke explicit suspension")
	}
}
