//go:build linux

package agent

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	impdevv1alpha1 "github.com/syscode-labs/imp/api/v1alpha1"
)

// Simulate an informer still returning the previous phase after suspension.
type suspendingCache struct{ client.Client }

func (c suspendingCache) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := c.Client.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	if vm, ok := obj.(*impdevv1alpha1.ImpVM); ok && vm.Status.Phase == impdevv1alpha1.VMPhaseSuspended {
		vm.Status.Phase = impdevv1alpha1.VMPhaseSuspending
	}
	return nil
}

var _ = Describe("ImpVM Agent: scale-to-zero", func() {
	ctx := context.Background()

	// szWith builds a ScaleToZero whose idle detector reads *bytes (so a test can
	// simulate traffic) and has no real packet source.
	szWith := func(bytes *uint64) *ScaleToZero {
		return newScaleToZero(func(string) (uint64, error) { return *bytes, nil }, nil, time.Second, 16)
	}

	It("auto-suspends a Running ScaleToZero VM after it goes idle", func() {
		driver := NewStubDriver()
		var bytes uint64 = 100
		sz := szWith(&bytes)
		r := &ImpVMReconciler{Client: k8sClient, NodeName: testNode, Driver: driver, SuspendDir: GinkgoT().TempDir(), SZ: sz}

		vm := &impdevv1alpha1.ImpVM{
			ObjectMeta: metav1.ObjectMeta{Name: "tc-sz-idle", Namespace: "default", Finalizers: []string{"imp/finalizer"}},
			Spec:       impdevv1alpha1.ImpVMSpec{NodeName: testNode, DesiredState: impdevv1alpha1.VMDesiredStateScaleToZero},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() { k8sClient.Delete(ctx, vm) }) //nolint:errcheck

		pid, err := driver.Start(ctx, vm)
		Expect(err).NotTo(HaveOccurred())
		base := vm.DeepCopy()
		vm.Status.Phase = impdevv1alpha1.VMPhaseRunning
		vm.Status.RuntimePID = pid
		vm.Status.IP = "192.168.100.60"
		Expect(k8sClient.Status().Patch(ctx, vm, client.MergeFrom(base))).To(Succeed())

		key := types.NamespacedName{Name: "tc-sz-idle", Namespace: "default"}
		req := reconcile.Request{NamespacedName: key}

		// Seed the idle sample as if traffic last moved an hour ago, so the probe
		// (default 5m idleTimeout) sees the VM as idle immediately.
		sz.samples[key] = idleSample{uid: vm.UID, pid: vm.Status.RuntimePID, generation: vm.Generation, bytes: bytes, since: time.Now().Add(-time.Hour)}

		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		updated := &impdevv1alpha1.ImpVM{}
		Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
		Expect(updated.Status.Phase).To(Equal(impdevv1alpha1.VMPhaseSuspending))
	})

	It("keeps a Running ScaleToZero VM running while it has traffic", func() {
		driver := NewStubDriver()
		var bytes uint64 = 100
		sz := szWith(&bytes)
		r := &ImpVMReconciler{Client: k8sClient, NodeName: testNode, Driver: driver, SZ: sz}

		vm := &impdevv1alpha1.ImpVM{
			ObjectMeta: metav1.ObjectMeta{Name: "tc-sz-busy", Namespace: "default", Finalizers: []string{"imp/finalizer"}},
			Spec:       impdevv1alpha1.ImpVMSpec{NodeName: testNode, DesiredState: impdevv1alpha1.VMDesiredStateScaleToZero},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() { k8sClient.Delete(ctx, vm) }) //nolint:errcheck

		pid, err := driver.Start(ctx, vm)
		Expect(err).NotTo(HaveOccurred())
		base := vm.DeepCopy()
		vm.Status.Phase = impdevv1alpha1.VMPhaseRunning
		vm.Status.RuntimePID = pid
		vm.Status.IP = "192.168.100.61"
		Expect(k8sClient.Status().Patch(ctx, vm, client.MergeFrom(base))).To(Succeed())

		key := types.NamespacedName{Name: "tc-sz-busy", Namespace: "default"}
		req := reconcile.Request{NamespacedName: key}

		// First reconcile establishes a baseline (never idle). Result requeues.
		res, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(Equal(sz.interval))
		updated := &impdevv1alpha1.ImpVM{}
		Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
		Expect(updated.Status.Phase).To(Equal(impdevv1alpha1.VMPhaseRunning))
	})

	It("drops stale IPs, manual suspensions and deleted VMs from the wake registry", func() {
		var bytes uint64
		sz := szWith(&bytes)
		r := &ImpVMReconciler{Client: k8sClient, NodeName: testNode, Driver: NewStubDriver(), SZ: sz}
		vm := &impdevv1alpha1.ImpVM{
			ObjectMeta: metav1.ObjectMeta{Name: "tc-sz-cleanup", Namespace: "default"},
			Spec:       impdevv1alpha1.ImpVMSpec{NodeName: testNode, DesiredState: impdevv1alpha1.VMDesiredStateScaleToZero},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, vm))).To(Succeed()) })
		key := client.ObjectKeyFromObject(vm)
		check := func() {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
		}
		vm.Status.Phase = impdevv1alpha1.VMPhaseSuspended
		vm.Status.IP = "192.0.2.1"
		Expect(k8sClient.Status().Update(ctx, vm)).To(Succeed())
		check()
		sz.reg.onDstIP(ctx, vm.Status.IP)
		Expect(sz.reg.pending(key)).To(BeTrue())

		oldIP := vm.Status.IP
		vm.Status.IP = "192.0.2.2"
		Expect(k8sClient.Status().Update(ctx, vm)).To(Succeed())
		check()
		sz.reg.onDstIP(ctx, oldIP)
		Expect(sz.reg.pending(key)).To(BeFalse())
		sz.reg.onDstIP(ctx, vm.Status.IP)
		Expect(sz.reg.pending(key)).To(BeTrue())

		vm.Spec.DesiredState = impdevv1alpha1.VMDesiredStateSuspended
		Expect(k8sClient.Update(ctx, vm)).To(Succeed())
		check()
		sz.reg.onDstIP(ctx, vm.Status.IP)
		Expect(sz.reg.pending(key)).To(BeFalse())
		vm.Spec.DesiredState = impdevv1alpha1.VMDesiredStateScaleToZero
		Expect(k8sClient.Update(ctx, vm)).To(Succeed())
		check()
		sz.reg.onDstIP(ctx, vm.Status.IP)
		Expect(sz.reg.pending(key)).To(BeTrue())
		Expect(k8sClient.Delete(ctx, vm)).To(Succeed())
		check()
		sz.reg.onDstIP(ctx, vm.Status.IP)
		Expect(sz.reg.pending(key)).To(BeFalse())
	})

	It("resumes an already suspended VM after restart and a single hit with the queue full", func() {
		driver := NewStubDriver()
		var bytes uint64 = 100
		sz := szWith(&bytes)
		sz.reg = newWakeRegistry(1)
		suspendDir := GinkgoT().TempDir()
		r := &ImpVMReconciler{Client: k8sClient, NodeName: testNode, Driver: driver, SuspendDir: suspendDir, SZ: sz}

		vm := &impdevv1alpha1.ImpVM{
			ObjectMeta: metav1.ObjectMeta{Name: "tc-sz-wake", Namespace: "default", Finalizers: []string{"imp/finalizer"}},
			Spec:       impdevv1alpha1.ImpVMSpec{NodeName: testNode, DesiredState: impdevv1alpha1.VMDesiredStateScaleToZero},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() { k8sClient.Delete(ctx, vm) }) //nolint:errcheck

		base := vm.DeepCopy()
		vm.Status.Phase = impdevv1alpha1.VMPhaseSuspended
		vm.Status.SuspendSnapshotPath = suspendDir
		now := metav1.Now()
		vm.Status.SuspendedAt = &now
		vm.Status.IP = "192.168.100.62"
		Expect(k8sClient.Status().Patch(ctx, vm, client.MergeFrom(base))).To(Succeed())

		key := types.NamespacedName{Name: "tc-sz-wake", Namespace: "default"}
		req := reconcile.Request{NamespacedName: key}

		// A new agent must rediscover this already-suspended VM on its first reconcile.
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		updated := &impdevv1alpha1.ImpVM{}
		Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
		Expect(updated.Status.Phase).To(Equal(impdevv1alpha1.VMPhaseSuspended))

		// A single observation must survive until the event consumer catches up.
		sz.reg.events <- event.GenericEvent{}
		wakeCtx, stop := context.WithCancel(ctx)
		defer stop()
		go sz.reg.onDstIP(wakeCtx, vm.Status.IP)
		Eventually(func() bool { return sz.reg.pending(key) }).Should(BeTrue())
		<-sz.reg.events
		var wake event.GenericEvent
		Eventually(sz.reg.events).Should(Receive(&wake))
		Expect(client.ObjectKeyFromObject(wake.Object)).To(Equal(key))
		// A stale Suspending read must not clear this hit or snapshot a stopped VM.
		r.Client = suspendingCache{k8sClient}
		r.APIReader = k8sClient

		// Request and admit a packet wake.
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
		admitTestResume(ctx, updated)

		// Resuming → Running; wake state cleared.
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
		Expect(updated.Status.Phase).To(Equal(impdevv1alpha1.VMPhaseRunning))
		Expect(sz.reg.pending(key)).To(BeFalse())
	})
})
