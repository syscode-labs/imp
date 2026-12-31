package controller

import (
	"context"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	impv1alpha1 "github.com/syscode-labs/imp/api/v1alpha1"
)

func newMigrationTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(s))
	require.NoError(t, impv1alpha1.AddToScheme(s))
	return s
}

func TestMigrationReconciler_snapshottingFailsWithoutWaiting(t *testing.T) {
	ctx := t.Context()
	scheme := newMigrationTestScheme(t)
	mig := &impv1alpha1.ImpVMMigration{}
	mig.Name, mig.Namespace = "mig-1", "default"
	mig.Status.Phase, mig.Status.SnapshotRef = "Snapshotting", "mig-1-snap"
	snap := &impv1alpha1.ImpVMSnapshot{}
	snap.Name, snap.Namespace = mig.Status.SnapshotRef, mig.Namespace
	snap.Status.Phase = "Running"

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mig, snap).WithStatusSubresource(mig).Build()
	r := &ImpVMMigrationReconciler{Client: c, Scheme: scheme}
	key := client.ObjectKeyFromObject(mig)
	result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	require.NoError(t, err)
	require.Zero(t, result)

	var updated impv1alpha1.ImpVMMigration
	require.NoError(t, c.Get(ctx, key, &updated))
	require.Equal(t, "Failed", updated.Status.Phase)
	require.Equal(t, unsupportedHandoff, updated.Status.Message)
}

func TestMigrationReconciler_requeueWhenSourceVMUnscheduled(t *testing.T) {
	// Source VM has no NodeName yet → should requeue, not fail
	mig := &impv1alpha1.ImpVMMigration{}
	mig.Name, mig.Namespace = "mig-unsched", "default"
	mig.Spec.SourceVMName = "vm-unsched"
	mig.Spec.SourceVMNamespace = "default"
	mig.Status.Phase = "Pending"

	vm := &impv1alpha1.ImpVM{}
	vm.Name, vm.Namespace = "vm-unsched", "default"
	// NodeName is empty — VM not yet scheduled

	scheme := newMigrationTestScheme(t)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mig, vm).WithStatusSubresource(mig).Build()
	// Push status into the fake store.
	migWithStatus := mig.DeepCopy()
	require.NoError(t, c.Status().Update(context.Background(), migWithStatus))

	r := &ImpVMMigrationReconciler{Client: c, Scheme: scheme}

	res, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Name: "mig-unsched", Namespace: "default"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.RequeueAfter == 0 && !res.Requeue {
		t.Error("expected requeue when source VM has no NodeName")
	}

	var updated impv1alpha1.ImpVMMigration
	_ = c.Get(context.Background(), types.NamespacedName{Name: "mig-unsched", Namespace: "default"}, &updated)
	if updated.Status.Phase == "Failed" {
		t.Error("migration should not be Failed when source VM is simply unscheduled")
	}
}

func newMigrationReconciler() *ImpVMMigrationReconciler {
	return &ImpVMMigrationReconciler{
		Client: k8sClient,
		Scheme: k8sClient.Scheme(),
	}
}

var _ = Describe("ImpVMMigration controller", func() {
	ctx := context.Background()

	It("sets phase to Failed when source VM is missing", func() {
		mig := &impv1alpha1.ImpVMMigration{
			ObjectMeta: metav1.ObjectMeta{Name: "mig-ctrl-test", Namespace: "default"},
			Spec: impv1alpha1.ImpVMMigrationSpec{
				SourceVMName:      "vm-that-does-not-exist",
				SourceVMNamespace: "default",
			},
		}
		Expect(k8sClient.Create(ctx, mig)).To(Succeed())
		DeferCleanup(func() { k8sClient.Delete(ctx, mig) }) //nolint:errcheck

		r := newMigrationReconciler()
		req := reconcile.Request{
			NamespacedName: types.NamespacedName{Name: "mig-ctrl-test", Namespace: "default"},
		}
		// First reconcile: "" → "Pending" (requeues).
		_, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		// Second reconcile: "Pending" → "Failed" (source VM missing).
		_, err = r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())

		updated := &impv1alpha1.ImpVMMigration{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "mig-ctrl-test", Namespace: "default"}, updated)).To(Succeed())
		Expect(updated.Status.Phase).To(Equal("Failed"))
		Expect(updated.Status.Message).To(ContainSubstring("source VM not found"))
	})
})
