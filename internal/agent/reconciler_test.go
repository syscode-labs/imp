//go:build linux

package agent

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	impdevv1alpha1 "github.com/syscode-labs/imp/api/v1alpha1"
	"github.com/syscode-labs/imp/internal/agent/runnerlaunch"
)

const testNode = "test-node"

func newReconciler(driver VMDriver) *ImpVMReconciler {
	return &ImpVMReconciler{
		Client:   k8sClient,
		NodeName: testNode,
		Driver:   driver,
	}
}

type vsockStubDriver struct{ *StubDriver }

func (*vsockStubDriver) GetVSockPath(string) (string, bool) { return "/tmp/test.vsock", true }

var _ = Describe("ImpVM Agent: Scheduled → Running", func() {
	ctx := context.Background()

	It("sets status.phase=Running, status.ip, status.runtimePID after Scheduled", func() {
		vm := &impdevv1alpha1.ImpVM{
			ObjectMeta: metav1.ObjectMeta{
				Name: "tc1-scheduled", Namespace: "default",
				Finalizers: []string{"imp/finalizer"},
			},
			Spec: impdevv1alpha1.ImpVMSpec{NodeName: testNode},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() { k8sClient.Delete(ctx, vm) }) //nolint:errcheck

		base := vm.DeepCopy()
		vm.Status.Phase = impdevv1alpha1.VMPhaseScheduled
		Expect(k8sClient.Status().Patch(ctx, vm, client.MergeFrom(base))).To(Succeed())

		_, err := newReconciler(NewStubDriver()).Reconcile(ctx, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: "tc1-scheduled", Namespace: "default"},
		})
		Expect(err).NotTo(HaveOccurred())

		updated := &impdevv1alpha1.ImpVM{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "tc1-scheduled", Namespace: "default"}, updated)).To(Succeed())
		Expect(updated.Status.Phase).To(Equal(impdevv1alpha1.VMPhaseRunning))
		Expect(updated.Status.IP).NotTo(BeEmpty())
		Expect(updated.Status.RuntimePID).To(BeNumerically(">", 0))
	})
})

var _ = Describe("ImpVM Agent: runner JIT handoff", func() {
	ctx := context.Background()

	It("marks the VM Failed when the VSOCK handoff fails", func() {
		vm := &impdevv1alpha1.ImpVM{
			ObjectMeta: metav1.ObjectMeta{Name: "tc-runner-handoff-failure", Namespace: "default"},
			Spec:       impdevv1alpha1.ImpVMSpec{NodeName: testNode, RunnerConfigSecret: "jitconfig"},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })
		base := vm.DeepCopy()
		vm.Status.Phase = impdevv1alpha1.VMPhaseRunning
		Expect(k8sClient.Status().Patch(ctx, vm, client.MergeFrom(base))).To(Succeed())

		r := newReconciler(&vsockStubDriver{StubDriver: NewStubDriver()})
		r.runnerLaunch = func(context.Context, *impdevv1alpha1.ImpVM) runnerlaunch.Result {
			return runnerlaunch.Result{Err: errors.New("vsock handoff failed")}
		}
		r.maybeLaunchRunner(ctx, vm)

		updated := &impdevv1alpha1.ImpVM{}
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(vm), updated)).To(Succeed())
			g.Expect(updated.Status.Phase).To(Equal(impdevv1alpha1.VMPhaseFailed))
		}).Should(Succeed())
	})

	It("marks the VM Succeeded when the one-time runner exits successfully", func() {
		vm := &impdevv1alpha1.ImpVM{
			ObjectMeta: metav1.ObjectMeta{Name: "tc-runner-handoff-success", Namespace: "default"},
			Spec:       impdevv1alpha1.ImpVMSpec{NodeName: testNode, RunnerConfigSecret: "jitconfig"},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })
		base := vm.DeepCopy()
		vm.Status.Phase = impdevv1alpha1.VMPhaseRunning
		Expect(k8sClient.Status().Patch(ctx, vm, client.MergeFrom(base))).To(Succeed())

		r := newReconciler(&vsockStubDriver{StubDriver: NewStubDriver()})
		r.runnerLaunch = func(context.Context, *impdevv1alpha1.ImpVM) runnerlaunch.Result {
			return runnerlaunch.Result{HandoffDone: true, ExitCode: 0}
		}
		r.maybeLaunchRunner(ctx, vm)

		updated := &impdevv1alpha1.ImpVM{}
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(vm), updated)).To(Succeed())
			g.Expect(updated.Status.Phase).To(Equal(impdevv1alpha1.VMPhaseSucceeded))
		}).Should(Succeed())
	})

	It("does not overwrite a terminal status with a late handoff failure", func() {
		vm := &impdevv1alpha1.ImpVM{
			ObjectMeta: metav1.ObjectMeta{Name: "tc-runner-handoff-late-failure", Namespace: "default"},
			Spec:       impdevv1alpha1.ImpVMSpec{NodeName: testNode, RunnerConfigSecret: "jitconfig"},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, vm) })

		base := vm.DeepCopy()
		vm.Status.Phase = impdevv1alpha1.VMPhaseSucceeded
		Expect(k8sClient.Status().Patch(ctx, vm, client.MergeFrom(base))).To(Succeed())

		r := newReconciler(NewStubDriver())
		_, err := r.finishRunnerLaunchFailed(ctx, vm.DeepCopy())
		Expect(err).NotTo(HaveOccurred())

		updated := &impdevv1alpha1.ImpVM{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(vm), updated)).To(Succeed())
		Expect(updated.Status.Phase).To(Equal(impdevv1alpha1.VMPhaseSucceeded))
	})
})

var _ = Describe("ImpVM Agent: suspend / resume", func() {
	ctx := context.Background()

	It("transitions Running(desiredState=Suspended) through Suspending to Suspended", func() {
		driver := NewStubDriver()
		r := &ImpVMReconciler{Client: k8sClient, NodeName: testNode, Driver: driver, SuspendDir: GinkgoT().TempDir()}

		vm := &impdevv1alpha1.ImpVM{
			ObjectMeta: metav1.ObjectMeta{Name: "tc-suspend", Namespace: "default", Finalizers: []string{"imp/finalizer"}},
			Spec:       impdevv1alpha1.ImpVMSpec{NodeName: testNode, DesiredState: impdevv1alpha1.VMDesiredStateSuspended},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() { k8sClient.Delete(ctx, vm) }) //nolint:errcheck

		// Prime: VM running in the driver + status.
		pid, err := driver.Start(ctx, vm)
		Expect(err).NotTo(HaveOccurred())
		base := vm.DeepCopy()
		vm.Status.Phase = impdevv1alpha1.VMPhaseRunning
		vm.Status.RuntimePID = pid
		vm.Status.IP = "192.168.100.50"
		Expect(k8sClient.Status().Patch(ctx, vm, client.MergeFrom(base))).To(Succeed())

		req := reconcile.Request{NamespacedName: types.NamespacedName{Name: "tc-suspend", Namespace: "default"}}

		// #1: Running(desired=Suspended) → Suspending.
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		updated := &impdevv1alpha1.ImpVM{}
		Expect(k8sClient.Get(ctx, req.NamespacedName, updated)).To(Succeed())
		Expect(updated.Status.Phase).To(Equal(impdevv1alpha1.VMPhaseSuspending))

		// #2: Suspending → snapshot + stop → Suspended.
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, req.NamespacedName, updated)).To(Succeed())
		Expect(updated.Status.Phase).To(Equal(impdevv1alpha1.VMPhaseSuspended))
		Expect(updated.Status.SuspendSnapshotPath).NotTo(BeEmpty())
		Expect(updated.Status.SuspendedAt).NotTo(BeNil())
		Expect(updated.Status.RuntimePID).To(BeZero())
	})

	It("transitions Suspended(desiredState=Running) through Resuming to Running and clears the snapshot ref", func() {
		driver := NewStubDriver()
		suspendDir := GinkgoT().TempDir()
		r := &ImpVMReconciler{Client: k8sClient, NodeName: testNode, Driver: driver, SuspendDir: suspendDir}

		vm := &impdevv1alpha1.ImpVM{
			ObjectMeta: metav1.ObjectMeta{Name: "tc-resume", Namespace: "default", Finalizers: []string{"imp/finalizer"}},
			Spec:       impdevv1alpha1.ImpVMSpec{NodeName: testNode, DesiredState: impdevv1alpha1.VMDesiredStateRunning},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() { k8sClient.Delete(ctx, vm) }) //nolint:errcheck

		base := vm.DeepCopy()
		vm.Status.Phase = impdevv1alpha1.VMPhaseSuspended
		vm.Status.SuspendSnapshotPath = filepath.Join(suspendDir, "default_tc-resume")
		now := metav1.Now()
		vm.Status.SuspendedAt = &now
		Expect(k8sClient.Status().Patch(ctx, vm, client.MergeFrom(base))).To(Succeed())

		req := reconcile.Request{NamespacedName: types.NamespacedName{Name: "tc-resume", Namespace: "default"}}

		// #1: Request and admit an explicit resume.
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		updated := &impdevv1alpha1.ImpVM{}
		Expect(k8sClient.Get(ctx, req.NamespacedName, updated)).To(Succeed())
		admitTestResume(ctx, updated)

		// #2: Resuming → start (restore) → Running, snapshot ref cleared.
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, req.NamespacedName, updated)).To(Succeed())
		Expect(updated.Status.Phase).To(Equal(impdevv1alpha1.VMPhaseRunning))
		Expect(updated.Status.IP).NotTo(BeEmpty())
		Expect(updated.Status.RuntimePID).To(BeNumerically(">", 0))
		Expect(updated.Status.SuspendSnapshotPath).To(BeEmpty())
		Expect(updated.Status.SuspendedAt).To(BeNil())
	})

	It("stays in Suspending when the snapshot fails — never frees memory without a durable snapshot", func() {
		driver := NewStubDriver() // VM never Started in the driver → Snapshot fails
		r := &ImpVMReconciler{Client: k8sClient, NodeName: testNode, Driver: driver, SuspendDir: GinkgoT().TempDir()}

		vm := &impdevv1alpha1.ImpVM{
			ObjectMeta: metav1.ObjectMeta{Name: "tc-suspend-fail", Namespace: "default", Finalizers: []string{"imp/finalizer"}},
			Spec:       impdevv1alpha1.ImpVMSpec{NodeName: testNode, DesiredState: impdevv1alpha1.VMDesiredStateSuspended},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() { k8sClient.Delete(ctx, vm) }) //nolint:errcheck

		base := vm.DeepCopy()
		vm.Status.Phase = impdevv1alpha1.VMPhaseSuspending
		Expect(k8sClient.Status().Patch(ctx, vm, client.MergeFrom(base))).To(Succeed())

		req := reconcile.Request{NamespacedName: types.NamespacedName{Name: "tc-suspend-fail", Namespace: "default"}}
		_, err := r.Reconcile(ctx, req)
		Expect(err).To(HaveOccurred())

		updated := &impdevv1alpha1.ImpVM{}
		Expect(k8sClient.Get(ctx, req.NamespacedName, updated)).To(Succeed())
		Expect(updated.Status.Phase).To(Equal(impdevv1alpha1.VMPhaseSuspending))
		Expect(updated.Status.SuspendSnapshotPath).To(BeEmpty())
	})

	It("post-resume: VTEP entry registered in ImpNetwork when NetworkRef and NodeIP are set", func() {
		const nodeIP = "10.0.0.1"
		driver := NewStubDriver()
		suspendDir := GinkgoT().TempDir()
		r := &ImpVMReconciler{
			Client:     k8sClient,
			NodeName:   testNode,
			Driver:     driver,
			SuspendDir: suspendDir,
			NodeIP:     nodeIP,
		}

		impNet := &impdevv1alpha1.ImpNetwork{
			ObjectMeta: metav1.ObjectMeta{Name: "vtep-net", Namespace: "default"},
			Spec:       impdevv1alpha1.ImpNetworkSpec{Subnet: "192.168.200.0/24"},
		}
		Expect(k8sClient.Create(ctx, impNet)).To(Succeed())
		DeferCleanup(func() { k8sClient.Delete(ctx, impNet) }) //nolint:errcheck

		vm := &impdevv1alpha1.ImpVM{
			ObjectMeta: metav1.ObjectMeta{Name: "tc-resume-vtep", Namespace: "default", Finalizers: []string{"imp/finalizer"}},
			Spec: impdevv1alpha1.ImpVMSpec{
				NodeName:     testNode,
				DesiredState: impdevv1alpha1.VMDesiredStateRunning,
				NetworkRef:   &impdevv1alpha1.LocalObjectRef{Name: "vtep-net"},
			},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() { k8sClient.Delete(ctx, vm) }) //nolint:errcheck

		base := vm.DeepCopy()
		vm.Status.Phase = impdevv1alpha1.VMPhaseSuspended
		vm.Status.SuspendSnapshotPath = filepath.Join(suspendDir, "default_tc-resume-vtep")
		now := metav1.Now()
		vm.Status.SuspendedAt = &now
		Expect(k8sClient.Status().Patch(ctx, vm, client.MergeFrom(base))).To(Succeed())

		req := reconcile.Request{NamespacedName: types.NamespacedName{Name: "tc-resume-vtep", Namespace: "default"}}

		// #1: Request and admit an explicit resume.
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		updated := &impdevv1alpha1.ImpVM{}
		Expect(k8sClient.Get(ctx, req.NamespacedName, updated)).To(Succeed())
		admitTestResume(ctx, updated)

		// #2: Resuming → Running; VTEP registered in ImpNetwork.
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, req.NamespacedName, updated)).To(Succeed())
		Expect(updated.Status.Phase).To(Equal(impdevv1alpha1.VMPhaseRunning))
		Expect(updated.Status.IP).NotTo(BeEmpty())
		Expect(updated.Status.SuspendSnapshotPath).To(BeEmpty())

		// Verify the VTEP entry was written to ImpNetwork.status.vtepTable.
		gotNet := &impdevv1alpha1.ImpNetwork{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "vtep-net", Namespace: "default"}, gotNet)).To(Succeed())
		Expect(gotNet.Status.VTEPTable).To(HaveLen(1))
		Expect(gotNet.Status.VTEPTable[0].NodeIP).To(Equal(nodeIP))
		Expect(gotNet.Status.VTEPTable[0].VMIP).To(Equal(updated.Status.IP))
	})
})

var _ = Describe("ImpVM Agent: ephemeral exit → Succeeded", func() {
	ctx := context.Background()

	It("sets phase=Succeeded and retains spec.nodeName when ephemeral VM process exits", func() {
		driver := NewStubDriver()

		vm := &impdevv1alpha1.ImpVM{
			ObjectMeta: metav1.ObjectMeta{
				Name: "tc2-ephemeral", Namespace: "default",
				Finalizers: []string{"imp/finalizer"},
			},
			Spec: impdevv1alpha1.ImpVMSpec{
				NodeName:  testNode,
				Lifecycle: impdevv1alpha1.VMLifecycleEphemeral,
			},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() { k8sClient.Delete(ctx, vm) }) //nolint:errcheck

		// Prime driver + status as if VM was already started.
		pid, err := driver.Start(ctx, vm)
		Expect(err).NotTo(HaveOccurred())
		base := vm.DeepCopy()
		vm.Status.Phase = impdevv1alpha1.VMPhaseRunning
		vm.Status.RuntimePID = pid
		vm.Status.IP = "192.168.100.1"
		Expect(k8sClient.Status().Patch(ctx, vm, client.MergeFrom(base))).To(Succeed())

		// Simulate process exit.
		Expect(driver.Stop(ctx, vm)).To(Succeed())

		_, err = newReconciler(driver).Reconcile(ctx, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: "tc2-ephemeral", Namespace: "default"},
		})
		Expect(err).NotTo(HaveOccurred())

		updated := &impdevv1alpha1.ImpVM{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "tc2-ephemeral", Namespace: "default"}, updated)).To(Succeed())
		Expect(updated.Status.Phase).To(Equal(impdevv1alpha1.VMPhaseSucceeded))
		Expect(updated.Spec.NodeName).To(Equal(testNode))
	})

	It("treats empty lifecycle as ephemeral default and marks Succeeded", func() {
		driver := NewStubDriver()

		vm := &impdevv1alpha1.ImpVM{
			ObjectMeta: metav1.ObjectMeta{
				Name: "tc2-default-ephemeral", Namespace: "default",
				Finalizers: []string{"imp/finalizer"},
			},
			Spec: impdevv1alpha1.ImpVMSpec{
				NodeName: testNode,
				// Lifecycle intentionally omitted to verify default behavior on old/un-defaulted objects.
			},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() { k8sClient.Delete(ctx, vm) }) //nolint:errcheck

		pid, err := driver.Start(ctx, vm)
		Expect(err).NotTo(HaveOccurred())
		base := vm.DeepCopy()
		vm.Status.Phase = impdevv1alpha1.VMPhaseRunning
		vm.Status.RuntimePID = pid
		vm.Status.IP = "192.168.100.11"
		Expect(k8sClient.Status().Patch(ctx, vm, client.MergeFrom(base))).To(Succeed())

		Expect(driver.Stop(ctx, vm)).To(Succeed())

		_, err = newReconciler(driver).Reconcile(ctx, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: "tc2-default-ephemeral", Namespace: "default"},
		})
		Expect(err).NotTo(HaveOccurred())

		updated := &impdevv1alpha1.ImpVM{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "tc2-default-ephemeral", Namespace: "default"}, updated)).To(Succeed())
		Expect(updated.Status.Phase).To(Equal(impdevv1alpha1.VMPhaseSucceeded))
		Expect(updated.Spec.NodeName).To(Equal(testNode))
	})
})

var _ = Describe("ImpVM Agent: persistent exit → Failed", func() {
	ctx := context.Background()

	It("sets phase=Failed and keeps spec.nodeName when persistent VM process exits", func() {
		driver := NewStubDriver()

		vm := &impdevv1alpha1.ImpVM{
			ObjectMeta: metav1.ObjectMeta{
				Name: "tc3-persistent", Namespace: "default",
				Finalizers: []string{"imp/finalizer"},
			},
			Spec: impdevv1alpha1.ImpVMSpec{
				NodeName:  testNode,
				Lifecycle: impdevv1alpha1.VMLifecyclePersistent,
			},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() { k8sClient.Delete(ctx, vm) }) //nolint:errcheck

		pid, err := driver.Start(ctx, vm)
		Expect(err).NotTo(HaveOccurred())
		base := vm.DeepCopy()
		vm.Status.Phase = impdevv1alpha1.VMPhaseRunning
		vm.Status.RuntimePID = pid
		vm.Status.IP = "192.168.100.2"
		Expect(k8sClient.Status().Patch(ctx, vm, client.MergeFrom(base))).To(Succeed())

		Expect(driver.Stop(ctx, vm)).To(Succeed())

		_, err = newReconciler(driver).Reconcile(ctx, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: "tc3-persistent", Namespace: "default"},
		})
		Expect(err).NotTo(HaveOccurred())

		updated := &impdevv1alpha1.ImpVM{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "tc3-persistent", Namespace: "default"}, updated)).To(Succeed())
		Expect(updated.Status.Phase).To(Equal(impdevv1alpha1.VMPhaseFailed))
		Expect(updated.Spec.NodeName).To(Equal(testNode)) // persistent: keep nodeName
	})
})

var _ = Describe("ImpVM Agent: Terminating → acknowledges stop", func() {
	ctx := context.Background()

	It("calls Stop, retains spec.nodeName, and clears status.nodeName, IP, and runtimePID", func() {
		driver := NewStubDriver()

		vm := &impdevv1alpha1.ImpVM{
			ObjectMeta: metav1.ObjectMeta{
				Name: "tc4-terminating", Namespace: "default",
				Finalizers: []string{"imp/finalizer"},
			},
			Spec: impdevv1alpha1.ImpVMSpec{NodeName: testNode},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() { k8sClient.Delete(ctx, vm) }) //nolint:errcheck

		pid, err := driver.Start(ctx, vm)
		Expect(err).NotTo(HaveOccurred())
		base := vm.DeepCopy()
		vm.Status.Phase = impdevv1alpha1.VMPhaseTerminating
		vm.Status.NodeName = testNode
		vm.Status.RuntimePID = pid
		vm.Status.IP = "192.168.100.3"
		Expect(k8sClient.Status().Patch(ctx, vm, client.MergeFrom(base))).To(Succeed())

		_, err = newReconciler(driver).Reconcile(ctx, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: "tc4-terminating", Namespace: "default"},
		})
		Expect(err).NotTo(HaveOccurred())

		updated := &impdevv1alpha1.ImpVM{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "tc4-terminating", Namespace: "default"}, updated)).To(Succeed())
		Expect(updated.Spec.NodeName).To(Equal(testNode))
		Expect(updated.Status.NodeName).To(BeEmpty())
		Expect(updated.Status.IP).To(BeEmpty())
		Expect(updated.Status.RuntimePID).To(BeZero())
	})
})

var _ = Describe("ImpVM Agent: VMPhaseStarting → RequeueAfter", func() {
	ctx := context.Background()

	It("returns RequeueAfter=5s by default and does not mutate status", func() {
		vm := &impdevv1alpha1.ImpVM{
			ObjectMeta: metav1.ObjectMeta{
				Name: "tc5-starting", Namespace: "default",
				Finalizers: []string{"imp/finalizer"},
			},
			Spec: impdevv1alpha1.ImpVMSpec{NodeName: testNode},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() { k8sClient.Delete(ctx, vm) }) //nolint:errcheck

		base := vm.DeepCopy()
		vm.Status.Phase = impdevv1alpha1.VMPhaseStarting
		Expect(k8sClient.Status().Patch(ctx, vm, client.MergeFrom(base))).To(Succeed())

		result, err := newReconciler(NewStubDriver()).Reconcile(ctx, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: "tc5-starting", Namespace: "default"},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(5 * time.Second))

		updated := &impdevv1alpha1.ImpVM{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "tc5-starting", Namespace: "default"}, updated)).To(Succeed())
		Expect(updated.Status.Phase).To(Equal(impdevv1alpha1.VMPhaseStarting))
	})

	It("uses explicit RetryInterval when configured", func() {
		vm := &impdevv1alpha1.ImpVM{
			ObjectMeta: metav1.ObjectMeta{
				Name: "tc5-starting-override", Namespace: "default",
				Finalizers: []string{"imp/finalizer"},
			},
			Spec: impdevv1alpha1.ImpVMSpec{NodeName: testNode},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() { k8sClient.Delete(ctx, vm) }) //nolint:errcheck

		base := vm.DeepCopy()
		vm.Status.Phase = impdevv1alpha1.VMPhaseStarting
		Expect(k8sClient.Status().Patch(ctx, vm, client.MergeFrom(base))).To(Succeed())

		r := newReconciler(NewStubDriver())
		r.RetryInterval = 9 * time.Second
		result, err := r.Reconcile(ctx, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: "tc5-starting-override", Namespace: "default"},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(9 * time.Second))
	})
})

var _ = Describe("ImpVM Agent: nodeName filter", func() {
	ctx := context.Background()

	It("ignores VMs assigned to a different node", func() {
		vm := &impdevv1alpha1.ImpVM{
			ObjectMeta: metav1.ObjectMeta{
				Name: "tc6-other-node", Namespace: "default",
				Finalizers: []string{"imp/finalizer"},
			},
			Spec: impdevv1alpha1.ImpVMSpec{NodeName: "other-node"},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() { k8sClient.Delete(ctx, vm) }) //nolint:errcheck

		base := vm.DeepCopy()
		vm.Status.Phase = impdevv1alpha1.VMPhaseScheduled
		Expect(k8sClient.Status().Patch(ctx, vm, client.MergeFrom(base))).To(Succeed())

		result, err := newReconciler(NewStubDriver()).Reconcile(ctx, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: "tc6-other-node", Namespace: "default"},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeZero())

		// Phase must remain Scheduled — reconciler did nothing.
		updated := &impdevv1alpha1.ImpVM{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "tc6-other-node", Namespace: "default"}, updated)).To(Succeed())
		Expect(updated.Status.Phase).To(Equal(impdevv1alpha1.VMPhaseScheduled))
	})
})

var _ = Describe("ImpVM Agent: handleScheduled driver.Start error", func() {
	ctx := context.Background()

	It("returns error when driver.Start fails", func() {
		driver := NewStubDriver()
		driver.InjectStartError(errors.New("firecracker exploded"))

		vm := &impdevv1alpha1.ImpVM{
			ObjectMeta: metav1.ObjectMeta{
				Name: "tc7-start-err", Namespace: "default",
				Finalizers: []string{"imp/finalizer"},
			},
			Spec: impdevv1alpha1.ImpVMSpec{NodeName: testNode},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() { k8sClient.Delete(ctx, vm) }) //nolint:errcheck

		base := vm.DeepCopy()
		vm.Status.Phase = impdevv1alpha1.VMPhaseScheduled
		Expect(k8sClient.Status().Patch(ctx, vm, client.MergeFrom(base))).To(Succeed())

		_, err := newReconciler(driver).Reconcile(ctx, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: "tc7-start-err", Namespace: "default"},
		})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("firecracker exploded"))
	})
})

var _ = Describe("ImpVM Agent: handleRunning driver.Inspect error", func() {
	ctx := context.Background()

	It("returns error when driver.Inspect fails during Running phase", func() {
		driver := NewStubDriver()

		vm := &impdevv1alpha1.ImpVM{
			ObjectMeta: metav1.ObjectMeta{
				Name: "tc8-inspect-err", Namespace: "default",
				Finalizers: []string{"imp/finalizer"},
			},
			Spec: impdevv1alpha1.ImpVMSpec{NodeName: testNode},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() { k8sClient.Delete(ctx, vm) }) //nolint:errcheck

		// Inject inspect error before setting Running phase.
		driver.InjectInspectError(errors.New("vsock timeout"))

		base := vm.DeepCopy()
		vm.Status.Phase = impdevv1alpha1.VMPhaseRunning
		Expect(k8sClient.Status().Patch(ctx, vm, client.MergeFrom(base))).To(Succeed())

		_, err := newReconciler(driver).Reconcile(ctx, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: "tc8-inspect-err", Namespace: "default"},
		})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("vsock timeout"))
	})
})

var _ = Describe("ImpVM Agent: handleScheduled Inspect error after Start succeeds", func() {
	ctx := context.Background()

	It("returns error when Inspect fails after a successful Start", func() {
		driver := NewStubDriver()
		// Start will succeed; Inspect will fail.
		driver.InjectInspectError(errors.New("inspect fail after start"))

		vm := &impdevv1alpha1.ImpVM{
			ObjectMeta: metav1.ObjectMeta{
				Name: "tc10-sched-inspect-err", Namespace: "default",
				Finalizers: []string{"imp/finalizer"},
			},
			Spec: impdevv1alpha1.ImpVMSpec{NodeName: testNode},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() { k8sClient.Delete(ctx, vm) }) //nolint:errcheck

		base := vm.DeepCopy()
		vm.Status.Phase = impdevv1alpha1.VMPhaseScheduled
		Expect(k8sClient.Status().Patch(ctx, vm, client.MergeFrom(base))).To(Succeed())

		_, err := newReconciler(driver).Reconcile(ctx, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: "tc10-sched-inspect-err", Namespace: "default"},
		})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("inspect fail after start"))
	})
})

var _ = Describe("ImpVM Agent: handleRunning VM still running (steady state)", func() {
	ctx := context.Background()

	It("returns no error and no mutation when VM process is still running", func() {
		driver := NewStubDriver()

		vm := &impdevv1alpha1.ImpVM{
			ObjectMeta: metav1.ObjectMeta{
				Name: "tc11-still-running", Namespace: "default",
				Finalizers: []string{"imp/finalizer"},
			},
			Spec: impdevv1alpha1.ImpVMSpec{NodeName: testNode},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() { k8sClient.Delete(ctx, vm) }) //nolint:errcheck

		// Prime driver so Inspect returns Running=true.
		_, err := driver.Start(ctx, vm)
		Expect(err).NotTo(HaveOccurred())

		base := vm.DeepCopy()
		vm.Status.Phase = impdevv1alpha1.VMPhaseRunning
		Expect(k8sClient.Status().Patch(ctx, vm, client.MergeFrom(base))).To(Succeed())

		result, err := newReconciler(driver).Reconcile(ctx, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: "tc11-still-running", Namespace: "default"},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeZero())

		updated := &impdevv1alpha1.ImpVM{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "tc11-still-running", Namespace: "default"}, updated)).To(Succeed())
		Expect(updated.Status.Phase).To(Equal(impdevv1alpha1.VMPhaseRunning))
	})
})

var _ = Describe("ImpVM Agent: Reconcile default phase (Pending)", func() {
	ctx := context.Background()

	It("does nothing for Pending phase (not this node's concern)", func() {
		vm := &impdevv1alpha1.ImpVM{
			ObjectMeta: metav1.ObjectMeta{
				Name: "tc12-pending", Namespace: "default",
				Finalizers: []string{"imp/finalizer"},
			},
			Spec: impdevv1alpha1.ImpVMSpec{NodeName: testNode},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() { k8sClient.Delete(ctx, vm) }) //nolint:errcheck

		// Phase is empty/Pending (default zero value) — falls through to default case.
		result, err := newReconciler(NewStubDriver()).Reconcile(ctx, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: "tc12-pending", Namespace: "default"},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeZero())
	})
})

var _ = Describe("ImpVM Agent: Reconcile non-existent VM (NotFound)", func() {
	ctx := context.Background()

	It("returns no error when VM not found (IgnoreNotFound path)", func() {
		result, err := newReconciler(NewStubDriver()).Reconcile(ctx, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: "does-not-exist", Namespace: "default"},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeZero())
	})
})

var _ = Describe("ImpVM Agent: Running — lazy reattach on agent restart", func() {
	ctx := context.Background()

	It("reattaches and stays Running when PID is alive", func() {
		driver := NewStubDriver()
		driver.IsAliveResult = true

		vm := &impdevv1alpha1.ImpVM{
			ObjectMeta: metav1.ObjectMeta{
				Name: "tc-reattach-alive", Namespace: "default",
				Finalizers: []string{"imp/finalizer"},
			},
			Spec: impdevv1alpha1.ImpVMSpec{NodeName: testNode},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() { k8sClient.Delete(ctx, vm) }) //nolint:errcheck

		base := vm.DeepCopy()
		vm.Status.Phase = impdevv1alpha1.VMPhaseRunning
		vm.Status.RuntimePID = 99999
		Expect(k8sClient.Status().Patch(ctx, vm, client.MergeFrom(base))).To(Succeed())

		// Inspect returns Running=false (no entry in states map — simulates restart)
		// IsAliveResult=true means the PID check passes

		_, err := newReconciler(driver).Reconcile(ctx, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: "tc-reattach-alive", Namespace: "default"},
		})
		Expect(err).NotTo(HaveOccurred())

		updated := &impdevv1alpha1.ImpVM{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "tc-reattach-alive", Namespace: "default"}, updated)).To(Succeed())
		Expect(updated.Status.Phase).To(Equal(impdevv1alpha1.VMPhaseRunning))
		Expect(driver.ReattachCalls).To(HaveLen(1))
		Expect(driver.ReattachCalls[0]).To(Equal("default/tc-reattach-alive"))
	})

	It("transitions to Failed when PID is dead", func() {
		driver := NewStubDriver()
		driver.IsAliveResult = false

		vm := &impdevv1alpha1.ImpVM{
			ObjectMeta: metav1.ObjectMeta{
				Name: "tc-reattach-dead", Namespace: "default",
				Finalizers: []string{"imp/finalizer"},
			},
			Spec: impdevv1alpha1.ImpVMSpec{NodeName: testNode, Lifecycle: impdevv1alpha1.VMLifecyclePersistent},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() { k8sClient.Delete(ctx, vm) }) //nolint:errcheck

		base := vm.DeepCopy()
		vm.Status.Phase = impdevv1alpha1.VMPhaseRunning
		vm.Status.RuntimePID = 99999
		Expect(k8sClient.Status().Patch(ctx, vm, client.MergeFrom(base))).To(Succeed())

		_, err := newReconciler(driver).Reconcile(ctx, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: "tc-reattach-dead", Namespace: "default"},
		})
		Expect(err).NotTo(HaveOccurred())

		updated := &impdevv1alpha1.ImpVM{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "tc-reattach-dead", Namespace: "default"}, updated)).To(Succeed())
		Expect(updated.Status.Phase).To(Equal(impdevv1alpha1.VMPhaseFailed))
		Expect(driver.ReattachCalls).To(BeEmpty())
	})

	It("transitions to Failed when RuntimePID is zero", func() {
		driver := NewStubDriver()
		driver.IsAliveResult = true // shouldn't matter — PID is 0

		vm := &impdevv1alpha1.ImpVM{
			ObjectMeta: metav1.ObjectMeta{
				Name: "tc-reattach-nopid", Namespace: "default",
				Finalizers: []string{"imp/finalizer"},
			},
			Spec: impdevv1alpha1.ImpVMSpec{NodeName: testNode, Lifecycle: impdevv1alpha1.VMLifecyclePersistent},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() { k8sClient.Delete(ctx, vm) }) //nolint:errcheck

		base := vm.DeepCopy()
		vm.Status.Phase = impdevv1alpha1.VMPhaseRunning
		vm.Status.RuntimePID = 0
		Expect(k8sClient.Status().Patch(ctx, vm, client.MergeFrom(base))).To(Succeed())

		_, err := newReconciler(driver).Reconcile(ctx, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: "tc-reattach-nopid", Namespace: "default"},
		})
		Expect(err).NotTo(HaveOccurred())

		updated := &impdevv1alpha1.ImpVM{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "tc-reattach-nopid", Namespace: "default"}, updated)).To(Succeed())
		Expect(updated.Status.Phase).To(Equal(impdevv1alpha1.VMPhaseFailed))
		Expect(driver.ReattachCalls).To(BeEmpty())
	})
})

var _ = Describe("ImpVM Agent: registerVTEP — concurrent writes", func() {
	ctx := context.Background()

	It("preserves both entries when two goroutines register simultaneously", func() {
		impNet := &impdevv1alpha1.ImpNetwork{
			ObjectMeta: metav1.ObjectMeta{Name: "test-net-concurrent", Namespace: "default"},
			Spec:       impdevv1alpha1.ImpNetworkSpec{Subnet: "10.200.0.0/24"},
		}
		Expect(k8sClient.Create(ctx, impNet)).To(Succeed())
		DeferCleanup(func() { k8sClient.Delete(ctx, impNet) }) //nolint:errcheck

		r1 := &ImpVMReconciler{Client: k8sClient, NodeIP: "10.0.0.1"}
		r2 := &ImpVMReconciler{Client: k8sClient, NodeIP: "10.0.0.2"}

		vm1 := &impdevv1alpha1.ImpVM{
			ObjectMeta: metav1.ObjectMeta{Name: "vm1-conc", Namespace: "default"},
			Spec:       impdevv1alpha1.ImpVMSpec{NetworkRef: &impdevv1alpha1.LocalObjectRef{Name: "test-net-concurrent"}},
		}
		vm2 := &impdevv1alpha1.ImpVM{
			ObjectMeta: metav1.ObjectMeta{Name: "vm2-conc", Namespace: "default"},
			Spec:       impdevv1alpha1.ImpVMSpec{NetworkRef: &impdevv1alpha1.LocalObjectRef{Name: "test-net-concurrent"}},
		}

		var wg sync.WaitGroup
		var err1, err2 error
		wg.Add(2)
		go func() {
			defer wg.Done()
			err1 = r1.registerVTEP(ctx, vm1, "10.200.0.2", "02:00:00:00:00:01")
		}()
		go func() {
			defer wg.Done()
			err2 = r2.registerVTEP(ctx, vm2, "10.200.0.3", "02:00:00:00:00:02")
		}()
		wg.Wait()

		Expect(err1).NotTo(HaveOccurred())
		Expect(err2).NotTo(HaveOccurred())

		updated := &impdevv1alpha1.ImpNetwork{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "test-net-concurrent", Namespace: "default"}, updated)).To(Succeed())
		vmIPs := make([]string, 0, len(updated.Status.VTEPTable))
		for _, e := range updated.Status.VTEPTable {
			vmIPs = append(vmIPs, e.VMIP)
		}
		Expect(vmIPs).To(ConsistOf("10.200.0.2", "10.200.0.3"))
	})
})

var _ = Describe("ImpVM Agent: Starting — stuck timeout", func() {
	ctx := context.Background()

	It("transitions to Failed when StartedAt exceeds StartTimeout", func() {
		r := &ImpVMReconciler{
			Client:       k8sClient,
			NodeName:     testNode,
			Driver:       NewStubDriver(),
			StartTimeout: 5 * time.Minute,
		}

		sixMinsAgo := metav1.NewTime(time.Now().Add(-6 * time.Minute))
		vm := &impdevv1alpha1.ImpVM{
			ObjectMeta: metav1.ObjectMeta{
				Name: "tc-starting-timeout", Namespace: "default",
				Finalizers: []string{"imp/finalizer"},
			},
			Spec: impdevv1alpha1.ImpVMSpec{NodeName: testNode},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() { k8sClient.Delete(ctx, vm) }) //nolint:errcheck

		base := vm.DeepCopy()
		vm.Status.Phase = impdevv1alpha1.VMPhaseStarting
		vm.Status.StartedAt = &sixMinsAgo
		Expect(k8sClient.Status().Patch(ctx, vm, client.MergeFrom(base))).To(Succeed())

		_, err := r.Reconcile(ctx, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: "tc-starting-timeout", Namespace: "default"},
		})
		Expect(err).NotTo(HaveOccurred())

		updated := &impdevv1alpha1.ImpVM{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "tc-starting-timeout", Namespace: "default"}, updated)).To(Succeed())
		Expect(updated.Status.Phase).To(Equal(impdevv1alpha1.VMPhaseFailed))
	})

	It("stays in Starting when StartedAt is within StartTimeout", func() {
		r := &ImpVMReconciler{
			Client:       k8sClient,
			NodeName:     testNode,
			Driver:       NewStubDriver(),
			StartTimeout: 5 * time.Minute,
		}

		oneMinsAgo := metav1.NewTime(time.Now().Add(-1 * time.Minute))
		vm := &impdevv1alpha1.ImpVM{
			ObjectMeta: metav1.ObjectMeta{
				Name: "tc-starting-notimeout", Namespace: "default",
				Finalizers: []string{"imp/finalizer"},
			},
			Spec: impdevv1alpha1.ImpVMSpec{NodeName: testNode},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() { k8sClient.Delete(ctx, vm) }) //nolint:errcheck

		base := vm.DeepCopy()
		vm.Status.Phase = impdevv1alpha1.VMPhaseStarting
		vm.Status.StartedAt = &oneMinsAgo
		Expect(k8sClient.Status().Patch(ctx, vm, client.MergeFrom(base))).To(Succeed())

		result, err := r.Reconcile(ctx, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: "tc-starting-notimeout", Namespace: "default"},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(r.retryInterval()))

		updated := &impdevv1alpha1.ImpVM{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "tc-starting-notimeout", Namespace: "default"}, updated)).To(Succeed())
		Expect(updated.Status.Phase).To(Equal(impdevv1alpha1.VMPhaseStarting))
	})

	It("stays in Starting when StartedAt is nil (timeout not yet set)", func() {
		r := &ImpVMReconciler{
			Client:       k8sClient,
			NodeName:     testNode,
			Driver:       NewStubDriver(),
			StartTimeout: 5 * time.Minute,
		}

		vm := &impdevv1alpha1.ImpVM{
			ObjectMeta: metav1.ObjectMeta{
				Name: "tc-starting-nostartedat", Namespace: "default",
				Finalizers: []string{"imp/finalizer"},
			},
			Spec: impdevv1alpha1.ImpVMSpec{NodeName: testNode},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() { k8sClient.Delete(ctx, vm) }) //nolint:errcheck

		base := vm.DeepCopy()
		vm.Status.Phase = impdevv1alpha1.VMPhaseStarting
		// StartedAt intentionally not set
		Expect(k8sClient.Status().Patch(ctx, vm, client.MergeFrom(base))).To(Succeed())

		result, err := r.Reconcile(ctx, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: "tc-starting-nostartedat", Namespace: "default"},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(r.retryInterval()))
	})
})

var _ = Describe("ImpVM Agent: handleTerminating driver.Stop error", func() {
	ctx := context.Background()

	It("returns error when driver.Stop fails", func() {
		driver := NewStubDriver()
		driver.InjectStopError(errors.New("cannot stop: process gone"))

		vm := &impdevv1alpha1.ImpVM{
			ObjectMeta: metav1.ObjectMeta{
				Name: "tc9-stop-err", Namespace: "default",
				Finalizers: []string{"imp/finalizer"},
			},
			Spec: impdevv1alpha1.ImpVMSpec{NodeName: testNode},
		}
		Expect(k8sClient.Create(ctx, vm)).To(Succeed())
		DeferCleanup(func() { k8sClient.Delete(ctx, vm) }) //nolint:errcheck

		base := vm.DeepCopy()
		vm.Status.Phase = impdevv1alpha1.VMPhaseTerminating
		Expect(k8sClient.Status().Patch(ctx, vm, client.MergeFrom(base))).To(Succeed())

		_, err := newReconciler(driver).Reconcile(ctx, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: "tc9-stop-err", Namespace: "default"},
		})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("cannot stop: process gone"))
	})
})

// admitTestResume emulates the operator status transition in the agent-only suite.
func admitTestResume(ctx context.Context, vm *impdevv1alpha1.ImpVM) {
	Expect(vm.Status.Phase).To(Equal(impdevv1alpha1.VMPhaseSuspended))
	Expect(vm.Status.ResumeRequest.CurrentFor(vm)).To(BeTrue())
	vm.Status.Phase = impdevv1alpha1.VMPhaseResuming
	Expect(k8sClient.Status().Update(ctx, vm)).To(Succeed())
}
