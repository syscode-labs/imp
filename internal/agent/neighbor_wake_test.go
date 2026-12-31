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

func TestNeighborWakeSharedIP(t *testing.T) {
	const ip = "192.0.2.2"
	a, b := sztVM("one", "guest"), sztVM("two", "guest")
	a.Spec.NetworkRef = &imp.LocalObjectRef{Name: "net"}
	b.Spec.NetworkRef = &imp.LocalObjectRef{Name: "net"}
	first, second := client.ObjectKeyFromObject(a), client.ObjectKeyFromObject(b)
	hit := func(reg *wakeRegistry, name string) {
		reg.onNeighbor(t.Context(), network.NeighborRequest{Bridge: network.BridgeName(name), Target: ip})
	}
	t.Run("ambiguous IPv4", func(t *testing.T) {
		reg := newWakeRegistry(2)
		reg.register(ip, a)
		reg.register(ip, b)
		reg.onDstIP(t.Context(), ip)
		if reg.pending(first) || reg.pending(second) || len(reg.events) != 0 {
			t.Fatal("an unscoped packet chose a VM by registration order")
		}
		reg.clear(second)
		reg.onDstIP(t.Context(), ip)
		if !reg.pending(first) || len(reg.events) != 1 {
			t.Fatal("clearing one owner lost the remaining registration")
		}
	})
	t.Run("bridge selects each guest", func(t *testing.T) {
		reg := newWakeRegistry(2)
		reg.register(ip, a)
		reg.register(ip, b)
		hit(reg, "one/net")
		if !reg.pending(first) || reg.pending(second) || len(reg.events) != 1 {
			t.Fatal("the second registration displaced the first bridge")
		}
		reg.register(ip, b)
		reg.onDstIP(t.Context(), ip)
		if !reg.pending(first) || reg.pending(second) || len(reg.events) != 1 {
			t.Fatal("pending guest was excluded from the ambiguity check")
		}
		hit(reg, "two/net")
		hit(reg, "one/net")
		if !reg.pending(first) || !reg.pending(second) || len(reg.events) != 2 {
			t.Fatal("expected one wake per bridge")
		}
	})
	t.Run("ambiguous bridge", func(t *testing.T) {
		reg := newWakeRegistry(2)
		other := sztVM("one", "other")
		other.Spec.NetworkRef = a.Spec.NetworkRef
		reg.register(ip, other)
		reg.register(ip, a)
		hit(reg, "one/net")
		if len(reg.events) != 0 {
			t.Fatal("bridge and IP matched multiple VMs")
		}
		reg.register("192.0.2.3", a)
		hit(reg, "one/net")
		if !reg.pending(client.ObjectKeyFromObject(other)) || reg.pending(first) || len(reg.events) != 1 {
			t.Fatal("moving one VM erased its peer")
		}
	})
}
