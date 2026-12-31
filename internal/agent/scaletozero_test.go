package agent

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	impdevv1alpha1 "github.com/syscode-labs/imp/api/v1alpha1"
)

func sztVM(ns, name string) *impdevv1alpha1.ImpVM {
	return &impdevv1alpha1.ImpVM{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}
}

func TestWakeRegistry_MatchAndDedup(t *testing.T) {
	reg := newWakeRegistry(8)
	vm := sztVM("ns", "web")
	key := client.ObjectKeyFromObject(vm)
	reg.register("10.0.0.5", vm)

	reg.onDstIP(t.Context(), "10.0.0.5")
	select {
	case ev := <-reg.events:
		if ev.Object.GetName() != "web" {
			t.Fatalf("event for wrong object: %s", ev.Object.GetName())
		}
	default:
		t.Fatal("expected a wake event, got none")
	}
	if !reg.pending(key) {
		t.Fatal("expected pending after wake")
	}

	// Second packet for the same VM must not enqueue a duplicate.
	reg.onDstIP(t.Context(), "10.0.0.5")
	select {
	case <-reg.events:
		t.Fatal("expected dedup, got a second event")
	default:
	}
}

func TestWakeRegistry_UnknownIP(t *testing.T) {
	reg := newWakeRegistry(8)
	reg.register("10.0.0.5", sztVM("ns", "web"))
	reg.onDstIP(t.Context(), "10.0.0.9") // not registered
	select {
	case <-reg.events:
		t.Fatal("unexpected event for unregistered IP")
	default:
	}
}

func TestWakeRegistry_Clear(t *testing.T) {
	reg := newWakeRegistry(8)
	vm := sztVM("ns", "web")
	key := client.ObjectKeyFromObject(vm)
	reg.register("10.0.0.5", vm)
	reg.onDstIP(t.Context(), "10.0.0.5")
	<-reg.events

	reg.clear(key)
	if reg.pending(key) {
		t.Fatal("pending should be false after clear")
	}
	// IP mapping is gone: a later packet must not wake.
	reg.onDstIP(t.Context(), "10.0.0.5")
	select {
	case <-reg.events:
		t.Fatal("cleared IP should not wake")
	default:
	}
}

func TestWakeRegistry_FullChannelPreservesSingleHit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg := newWakeRegistry(1)
		a, b := sztVM("ns", "a"), sztVM("ns", "b")
		reg.register("ip-a", a)
		reg.register("ip-b", b)
		reg.onDstIP(t.Context(), "ip-a")
		go reg.onDstIP(t.Context(), "ip-b")
		synctest.Wait()
		<-reg.events
		synctest.Wait()
		select {
		case ev := <-reg.events:
			if ev.Object.GetName() != "b" || !reg.pending(client.ObjectKeyFromObject(b)) {
				t.Fatal("wrong VM signalled after backpressure")
			}
		default:
			t.Fatal("single hit lost when queue filled")
		}
	})
}

func TestWakeRegistry_ShutdownUnblocksFullQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		reg := newWakeRegistry(1)
		a, b := sztVM("ns", "a"), sztVM("ns", "b")
		reg.register("a", a)
		reg.register("b", b)
		reg.onDstIP(ctx, "a")
		done := make(chan struct{})
		go func() {
			reg.onDstIP(ctx, "b")
			close(done)
		}()
		synctest.Wait()
		stop()
		<-done
		if reg.pending(client.ObjectKeyFromObject(b)) {
			t.Fatal("canceled notification left pending")
		}
	})
}

func TestWakeRegistry_ReconcileEligibility(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*impdevv1alpha1.ImpVM)
	}{
		{"manual", func(vm *impdevv1alpha1.ImpVM) { vm.Spec.DesiredState = impdevv1alpha1.VMDesiredStateSuspended }},
		{"moved", func(vm *impdevv1alpha1.ImpVM) { vm.Spec.NodeName = "other" }},
		{"deleted", func(vm *impdevv1alpha1.ImpVM) { now := metav1.Now(); vm.DeletionTimestamp = &now }},
		{"running", func(vm *impdevv1alpha1.ImpVM) { vm.Status.Phase = impdevv1alpha1.VMPhaseRunning }},
		{"address removed", func(vm *impdevv1alpha1.ImpVM) { vm.Status.IP = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := newWakeRegistry(2)
			vm := sztVM("ns", "target")
			vm.Spec.NodeName = "here"
			vm.Spec.DesiredState = impdevv1alpha1.VMDesiredStateScaleToZero
			vm.Status.IP = "target-ip"
			vm.Status.Phase = impdevv1alpha1.VMPhaseSuspended
			key := client.ObjectKeyFromObject(vm)
			reg.syncVM(vm, "here")
			reg.onDstIP(t.Context(), vm.Status.IP)
			reg.syncVM(vm.DeepCopy(), "here")
			if !reg.pending(key) {
				t.Fatal("repeated reconcile lost the hit")
			}
			tc.change(vm)
			reg.syncVM(vm, "here")
			reg.onDstIP(t.Context(), "target-ip")
			if reg.pending(key) || len(reg.events) != 1 {
				t.Fatal("stale mapping after eligibility changed")
			}
		})
	}
}

func TestWakeRegistry_NewSuspensionDoesNotInheritHit(t *testing.T) {
	for _, change := range []string{"time", "snapshot"} {
		t.Run(change, func(t *testing.T) {
			reg := newWakeRegistry(2)
			vm := sztVM("ns", "vm")
			vm.UID = "same"
			when := metav1.NewTime(time.Unix(1, 0))
			vm.Status.SuspendedAt = &when
			vm.Status.SuspendSnapshotPath = "/saved"
			key := client.ObjectKeyFromObject(vm)
			reg.register("same-ip", vm)
			reg.onDstIP(t.Context(), "same-ip")
			// An unrelated status write must preserve the first hit.
			vm.ResourceVersion = "2"
			reg.register("same-ip", vm.DeepCopy())
			if !reg.pending(key) {
				t.Fatal("same suspension lost the hit")
			}
			// A reconnect can miss intermediate Running and Suspending events.
			if change == "time" {
				vm.Status.SuspendedAt = &metav1.Time{Time: time.Unix(2, 0)}
			} else {
				vm.Status.SuspendSnapshotPath = "/other"
			}
			reg.register("same-ip", vm.DeepCopy())
			if reg.pending(key) {
				t.Fatal("new suspension inherited the previous wake")
			}
			reg.onDstIP(t.Context(), "same-ip")
			if !reg.pending(key) || len(reg.events) != 2 {
				t.Fatal("new suspension could not wake independently")
			}
		})
	}
}

func TestWakeRegistry_ReplacementDoesNotInheritHit(t *testing.T) {
	reg := newWakeRegistry(2)
	vm := sztVM("ns", "vm")
	vm.UID = "old"
	reg.register("same-ip", vm)
	reg.onDstIP(t.Context(), "same-ip")
	next := vm.DeepCopy()
	next.UID = "new"
	reg.register("same-ip", next)
	if reg.pending(client.ObjectKeyFromObject(next)) {
		t.Fatal("replacement inherited a stale wake")
	}
}

func TestWakeRegistry_ReassignedIPSurvivesOldCleanup(t *testing.T) {
	reg := newWakeRegistry(2)
	old, next := sztVM("ns", "old"), sztVM("ns", "next")
	reg.register("shared", old)
	reg.register("shared", next)
	reg.clear(client.ObjectKeyFromObject(old))
	reg.onDstIP(t.Context(), "shared")
	if !reg.pending(client.ObjectKeyFromObject(next)) {
		t.Fatal("old cleanup removed replacement mapping")
	}
}

func TestWakeRegistry_ReregisterDropsOldIP(t *testing.T) {
	reg := newWakeRegistry(8)
	vm := sztVM("ns", "web")
	reg.register("10.0.0.5", vm)
	reg.register("10.0.0.6", vm) // VM came back with a new IP

	reg.onDstIP(t.Context(), "10.0.0.5") // stale IP must not wake
	select {
	case <-reg.events:
		t.Fatal("stale IP should have been dropped on re-register")
	default:
	}
	reg.onDstIP(t.Context(), "10.0.0.6")
	if !reg.pending(client.ObjectKeyFromObject(vm)) {
		t.Fatal("new IP should wake")
	}
}

func TestObserve_IdleAfterTimeout(t *testing.T) {
	var bytes uint64 = 100
	sz := newScaleToZero(func(string) (uint64, error) { return bytes, nil }, nil, time.Second, 8)
	key := client.ObjectKeyFromObject(sztVM("ns", "web"))
	t0 := time.Now()

	if idle, _, _ := sz.observe(key, "tap0", time.Minute, t0); idle {
		t.Fatal("first sample must never be idle (grace window)")
	}
	// Same byte count, within timeout → still not idle.
	if idle, _, _ := sz.observe(key, "tap0", time.Minute, t0.Add(30*time.Second)); idle {
		t.Fatal("within idleTimeout should not be idle")
	}
	// Same byte count, past timeout → idle.
	if idle, _, _ := sz.observe(key, "tap0", time.Minute, t0.Add(90*time.Second)); !idle {
		t.Fatal("past idleTimeout with no traffic should be idle")
	}
}

func TestObserve_TrafficResetsClock(t *testing.T) {
	var bytes uint64 = 100
	sz := newScaleToZero(func(string) (uint64, error) { return bytes, nil }, nil, time.Second, 8)
	key := client.ObjectKeyFromObject(sztVM("ns", "web"))
	t0 := time.Now()

	sz.observe(key, "tap0", time.Minute, t0)
	bytes = 500 // traffic happened
	idle, lastActivity, _ := sz.observe(key, "tap0", time.Minute, t0.Add(90*time.Second))
	if idle {
		t.Fatal("traffic must reset the idle clock")
	}
	if !lastActivity.Equal(t0.Add(90 * time.Second)) {
		t.Fatalf("lastActivity should be the traffic time, got %v", lastActivity)
	}
	// Now idle from the reset point.
	if idle, _, _ := sz.observe(key, "tap0", time.Minute, t0.Add(90*time.Second).Add(2*time.Minute)); !idle {
		t.Fatal("should be idle a full timeout after the reset")
	}
}

func TestIdleTimeoutOrDefault(t *testing.T) {
	if got := idleTimeoutOrDefault(sztVM("ns", "a")); got != defaultIdleTimeout {
		t.Errorf("unset: got %v, want %v", got, defaultIdleTimeout)
	}
	vm := sztVM("ns", "a")
	vm.Spec.IdleTimeout = &metav1.Duration{Duration: 2 * time.Minute}
	if got := idleTimeoutOrDefault(vm); got != 2*time.Minute {
		t.Errorf("set: got %v, want 2m", got)
	}
}

// Run with -race: concurrent activator (onDstIP) vs reconcile (register/clear/pending).
func TestWakeRegistry_ConcurrentAccess(t *testing.T) {
	reg := newWakeRegistry(2000) // Room for every hit even if the goroutines alternate.
	vm := sztVM("ns", "web")
	key := client.ObjectKeyFromObject(vm)
	done := make(chan struct{})
	go func() {
		for i := 0; i < 2000; i++ {
			reg.onDstIP(t.Context(), "10.0.0.5")
		}
		close(done)
	}()
	for i := 0; i < 2000; i++ {
		reg.register("10.0.0.5", vm)
		reg.pending(key)
		reg.clear(key)
	}
	<-done
}
