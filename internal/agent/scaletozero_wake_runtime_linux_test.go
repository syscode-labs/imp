//go:build linux

package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	impdevv1alpha1 "github.com/syscode-labs/imp/api/v1alpha1"
	"github.com/syscode-labs/imp/internal/runtimeapi"
)

func TestRuntimeWakeSourcePacing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		call := 0
		next := runtimeWakeSource(func(_ context.Context, ack uint64) (runtimeapi.WakeHitsReply, error) {
			elapsed := time.Since(start)
			call++
			switch call {
			case 1:
				time.Sleep(time.Second) // idle long poll
			case 2:
				if elapsed != time.Second || ack != 0 {
					t.Errorf("after idle poll: elapsed=%v ack=%d", elapsed, ack)
				}
				return runtimeapi.WakeHitsReply{Sequence: 7, IPs: []string{"192.0.2.1"}}, nil
			case 3:
				if elapsed != 1100*time.Millisecond || ack != 7 {
					t.Errorf("after blocked handoff: elapsed=%v ack=%d", elapsed, ack)
				}
				// A legacy runtime can return an empty batch immediately.
			case 4:
				if elapsed != 1150*time.Millisecond || ack != 0 {
					t.Errorf("after immediate reply: elapsed=%v ack=%d", elapsed, ack)
				}
				cancel()
			default:
				t.Fatal("read after cancellation")
			}
			return runtimeapi.WakeHitsReply{}, nil
		})
		if err := next.Run(ctx, func(string) { time.Sleep(100 * time.Millisecond) }, nil); err != nil {
			t.Fatal(err)
		}
	})
}

func TestScaleToZeroRuntimeWakeSourceWakesOnRuntimeObservedFrame(t *testing.T) {
	t.Parallel()

	const overlayIP = "10.45.0.3"
	key := types.NamespacedName{Namespace: "default", Name: "target"}
	vm := &impdevv1alpha1.ImpVM{
		ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name},
		Spec:       impdevv1alpha1.ImpVMSpec{NodeName: "local", DesiredState: impdevv1alpha1.VMDesiredStateScaleToZero},
		Status:     impdevv1alpha1.ImpVMStatus{Phase: impdevv1alpha1.VMPhaseSuspended, IP: "old-ip"},
	}
	scheme := runtime.NewScheme()
	if err := impdevv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cache := fake.NewClientBuilder().WithScheme(scheme).WithObjects(vm).Build()
	dir, err := os.MkdirTemp("/tmp", "imp-runtime-")
	if err != nil {
		t.Fatalf("MkdirTemp() error = %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	endpoint := filepath.Join(dir, "runtime.sock")
	source := NewLinuxScaleToZeroWithRuntime(runtimeapi.NewClient(endpoint), 1, 15*time.Second)
	reg := source.reg
	var calls atomic.Int32
	server := runtimeapi.NewServer(runtimeapi.BackendFuncs{
		LinkStatsFunc: func(_ context.Context, _ string) (uint64, error) {
			return 42, nil // constant: observe() never reports idle
		},
		WakeHitsFunc: func(_ context.Context) ([]string, error) {
			switch calls.Add(1) {
			case 1:
				// Before reading any traffic, the activator must know the VM.
				reg.mu.Lock()
				ip := reg.ipByKey[key]
				reg.mu.Unlock()
				if ip != "old-ip" {
					t.Errorf("initial registration = %q", ip)
				}
				if err := cache.Get(t.Context(), key, vm); err != nil {
					t.Error(err)
				}
				vm.Status.IP = overlayIP
				if err := cache.Update(t.Context(), vm); err != nil {
					t.Error(err)
				}
				return nil, errors.New("runtime disconnected")
			case 2:
				return []string{"old-ip"}, nil
			case 3:
				return []string{overlayIP, overlayIP}, nil
			default:
				return nil, nil
			}
		},
	})
	if err := server.Start(endpoint); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	t.Cleanup(func() { _ = server.Close() })

	a := activator{reg: reg, src: source.src, reader: cache, node: "local"}
	if _, _, err = source.observe(sztVM(key.Namespace, key.Name), "imptap-x", time.Minute, time.Now()); err != nil {
		t.Fatalf("observe() error = %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- a.Start(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	select {
	case ev := <-reg.events:
		if calls.Load() < 3 || client.ObjectKeyFromObject(ev.Object) != key || !reg.pending(key) {
			t.Fatal("stale or unexpected wake after reconnect")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("new address did not wake the suspended VM")
	}
}

func TestWakeRebuildSuspendingCache(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := impdevv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	const node = "local"
	vm := sztVM("ns", "guest")
	vm.UID = "first"
	vm.Spec.NodeName = node
	vm.Spec.DesiredState = impdevv1alpha1.VMDesiredStateScaleToZero
	vm.Status.Phase = impdevv1alpha1.VMPhaseSuspended
	vm.Status.IP = "target-ip"
	stale := vm.DeepCopy()
	stale.Status.Phase = impdevv1alpha1.VMPhaseSuspending
	key := client.ObjectKeyFromObject(vm)
	reg := newWakeRegistry(1)
	a := activator{node: node, reg: reg}
	rebuild := func() {
		t.Helper()
		a.reader = fake.NewClientBuilder().WithScheme(scheme).WithObjects(stale).Build()
		if err := a.rebuild(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	rebuild()
	reg.onDstIP(t.Context(), vm.Status.IP)
	if reg.pending(key) {
		t.Fatal("armed an unconfirmed suspension")
	}
	reg.syncVM(vm, node)
	reg.onDstIP(t.Context(), vm.Status.IP)
	rebuild()
	if !reg.pending(key) {
		t.Fatal("reconnect lost the only hit before live reconciliation")
	}
	stale.UID = "second"
	rebuild()
	if reg.pending(key) {
		t.Fatal("replacement inherited a pending hit")
	}
}
