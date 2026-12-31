package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	impv1alpha1 "github.com/syscode-labs/imp/api/v1alpha1"
	"github.com/syscode-labs/imp/internal/runner"
)

// The in-memory client ignores context cancellation. Model an API server
// request that never leaves the process if its context has already expired.
type runnerCleanupClient struct {
	client.Client
	reject  error
	bounded bool
	guarded bool
	deleted types.UID
}

func (c *runnerCleanupClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline, ok := ctx.Deadline()
	c.bounded = ok && time.Until(deadline) <= 5*time.Second
	c.deleted = obj.GetUID()
	params := (&client.DeleteOptions{}).ApplyOptions(opts)
	c.guarded = params.Preconditions != nil && params.Preconditions.UID != nil && *params.Preconditions.UID == obj.GetUID()
	if c.reject != nil {
		return c.reject
	}
	return c.Client.Delete(ctx, obj, opts...)
}

type interruptedRegistration struct {
	*fakeJITDriver
	cancel context.CancelFunc
}

func (d *interruptedRegistration) GetJITConfig(ctx context.Context) (*runner.JITConfig, error) {
	d.cancel()
	return d.fakeJITDriver.GetJITConfig(ctx)
}

func TestRunnerRecoveryInterruptedRegistration(t *testing.T) {
	for _, failure := range []error{nil, errors.New("cleanup unavailable")} {
		name := "cancelled"
		if failure != nil {
			name = "cleanup-error"
		}
		t.Run(name, func(t *testing.T) {
			pool, tpl := runnerPoolFixture()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			driver := &interruptedRegistration{&fakeJITDriver{err: context.Canceled}, cancel}
			r := jitReconciler(t, driver.fakeJITDriver, pool, tpl)
			c := &runnerCleanupClient{Client: r.Client, reject: failure}
			r.Client = c
			r.DriverFactory = func(context.Context, client.Client, *impv1alpha1.ImpVMRunnerPool) (runnerQueueDepthReader, error) {
				return driver, nil
			}
			err := r.createRunnerVM(ctx, pool, tpl)
			require.ErrorIs(t, err, context.Canceled)
			require.Equal(t, 1, driver.mint)
			var vms impv1alpha1.ImpVMList
			require.NoError(t, c.List(t.Context(), &vms))
			if failure != nil {
				require.ErrorIs(t, err, failure)
				require.Len(t, vms.Items, 1)
			} else {
				require.Empty(t, vms.Items)
			}
			require.True(t, c.bounded)
			require.True(t, c.guarded)
			var configs corev1.SecretList
			require.NoError(t, c.List(t.Context(), &configs))
			require.Empty(t, configs.Items)
			if failure == nil {
				// A later reconcile can request a fresh runner. Never mint
				// twice on the old VM after an ambiguous registration error.
				fresh := &stubRunnerQueueDepthReader{}
				r.DriverFactory = func(context.Context, client.Client, *impv1alpha1.ImpVMRunnerPool) (runnerQueueDepthReader, error) {
					return fresh, nil
				}
				require.NoError(t, r.createRunnerVM(t.Context(), pool, tpl))
				require.Equal(t, 1, fresh.jitCalls)
				require.NoError(t, c.List(t.Context(), &vms))
				require.Len(t, vms.Items, 1)
				require.NotEqual(t, c.deleted, vms.Items[0].UID)
				require.NoError(t, c.List(t.Context(), &configs))
				require.Len(t, configs.Items, 1)
				require.Equal(t, configs.Items[0].Name, vms.Items[0].Spec.RunnerConfigSecret)
			}
		})
	}
}

// Exercise the pool's response to VM state changes, independent of the provider.
func TestRunnerRecovery(t *testing.T) {
	for _, tc := range []struct {
		name   string
		phase  impv1alpha1.VMPhase
		cancel bool
	}{
		{name: "failed-runner", phase: impv1alpha1.VMPhaseFailed},
		{name: "exhausted-runner", phase: impv1alpha1.VMPhaseRetryExhausted},
		{name: "cancelled-runner", phase: impv1alpha1.VMPhaseRunning, cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			pool := &impv1alpha1.ImpVMRunnerPool{
				ObjectMeta: metav1.ObjectMeta{Name: "recovery", Namespace: "ci", UID: "current"},
				Spec: impv1alpha1.ImpVMRunnerPoolSpec{
					TemplateName: "recovery-template",
					Scaling: &impv1alpha1.RunnerScalingSpec{
						Mode:          impv1alpha1.RunnerScalingModeWebhook,
						MinIdle:       ptrInt32(1),
						MaxConcurrent: ptrInt32(1),
						ScaleUpStep:   ptrInt32(1),
					},
				},
			}
			tpl := &impv1alpha1.ImpVMTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: pool.Spec.TemplateName, Namespace: pool.Namespace},
				Spec:       impv1alpha1.ImpVMTemplateSpec{ClassRef: impv1alpha1.ClusterObjectRef{Name: "standard"}},
			}
			vm := &impv1alpha1.ImpVM{
				ObjectMeta: metav1.ObjectMeta{
					Name:            tc.name,
					UID:             "runner",
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(pool, impv1alpha1.GroupVersion.WithKind("ImpVMRunnerPool"))},
					Namespace:       pool.Namespace,
					Labels:          map[string]string{impv1alpha1.LabelRunnerPool: pool.Name},
				},
			}
			// A stale owner and a matching label alone must convey no pool membership.
			previous := vm.DeepCopy()
			previous.Name, previous.UID = "old-runner", "old"
			previous.OwnerReferences[0].UID = "previous"
			previous.Status.Phase = impv1alpha1.VMPhaseSucceeded
			unowned := vm.DeepCopy()
			unowned.Name, unowned.UID = "other-runner", "other"
			unowned.OwnerReferences = nil
			unowned.Status.Phase = impv1alpha1.VMPhaseRunning

			vm.Status.Phase = tc.phase
			if tc.cancel {
				vm.Finalizers = []string{"test.example.com/cleanup"}
			}

			scheme := newRunnerPoolTestScheme(t)
			c := runnerClientBuilder().WithScheme(scheme).
				WithObjects(pool, tpl, vm, previous, unowned).WithStatusSubresource(pool).Build()
			r := &ImpVMRunnerPoolReconciler{
				Client: c, Scheme: scheme,
				DriverFactory: func(context.Context, client.Client, *impv1alpha1.ImpVMRunnerPool) (runnerQueueDepthReader, error) {
					return &stubRunnerQueueDepthReader{}, nil
				},
			}
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(pool)}
			reconcileOne := func() *impv1alpha1.ImpVM {
				t.Helper()
				if _, err := r.Reconcile(ctx, req); err != nil {
					t.Fatal(err)
				}
				var list impv1alpha1.ImpVMList
				if err := c.List(ctx, &list, client.InNamespace(pool.Namespace)); err != nil {
					t.Fatal(err)
				}
				require.Len(t, list.Items, 3)
				for _, other := range []*impv1alpha1.ImpVM{previous, unowned} {
					var current impv1alpha1.ImpVM
					require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(other), &current))
					require.Equal(t, other.UID, current.UID)
					require.Nil(t, current.DeletionTimestamp)
				}
				for i := range list.Items {
					if metav1.IsControlledBy(&list.Items[i], pool) {
						return &list.Items[i]
					}
				}
				t.Fatal("missing runner owned by the current pool")
				return nil
			}

			if tc.cancel {
				if err := c.Delete(ctx, vm); err != nil {
					t.Fatal(err)
				}
				// A terminating runner still occupies the sole slot until cleanup completes.
				pending := reconcileOne()
				if pending.Name != vm.Name || pending.DeletionTimestamp == nil {
					t.Fatalf("expected %s to remain pending cleanup, got %s", vm.Name, pending.Name)
				}
				pending.Finalizers = nil
				if err := c.Update(ctx, pending); err != nil {
					t.Fatal(err)
				}
			}

			replacement := reconcileOne()
			if replacement.Name == vm.Name || replacement.DeletionTimestamp != nil ||
				replacement.Labels[impv1alpha1.LabelRunnerPool] != pool.Name {
				t.Fatalf("expected a fresh member of pool %s after losing %s, got %s", pool.Name, vm.Name, replacement.Name)
			}
			if next := reconcileOne(); next.Name != replacement.Name {
				t.Fatalf("replaced healthy pool member %s with %s", replacement.Name, next.Name)
			}
			if err := c.Get(ctx, req.NamespacedName, pool); err != nil {
				t.Fatal(err)
			}
			if pool.Status.ActiveCount != 1 {
				t.Fatalf("expected one active runner after recovery, got %d", pool.Status.ActiveCount)
			}
		})
	}
}

type runnerOwnerChangeClient struct{ client.Client }

func (c runnerOwnerChangeClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	changed := obj.(*impv1alpha1.ImpVM).DeepCopy()
	changed.OwnerReferences = nil
	if err := c.Client.Update(ctx, changed); err != nil {
		return err
	}
	return c.Client.Delete(ctx, obj, opts...)
}

func TestRunnerRecoveryRejectsStaleDelete(t *testing.T) {
	ctx := context.Background()
	pool, tpl := runnerPoolFixture()
	pool.UID = "current"
	vm := &impv1alpha1.ImpVM{ObjectMeta: metav1.ObjectMeta{
		Name: "finished", Namespace: pool.Namespace, UID: "runner",
		Labels:          map[string]string{impv1alpha1.LabelRunnerPool: pool.Name},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(pool, impv1alpha1.GroupVersion.WithKind("ImpVMRunnerPool"))},
	}}
	vm.Status.Phase = impv1alpha1.VMPhaseSucceeded
	r := jitReconciler(t, &fakeJITDriver{}, pool, tpl, vm)
	r.Client = runnerOwnerChangeClient{r.Client}
	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(pool)})
	require.True(t, apierrors.IsConflict(err), "expected a conflict after owner change, got %v", err)
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(vm), vm))
	require.Empty(t, vm.OwnerReferences)
	require.Nil(t, vm.DeletionTimestamp)
}

func TestRunnerRecoveryDelayedHandoff(t *testing.T) {
	ctx := context.Background()
	for name, replace := range map[string]bool{"same VM updated": false, "same name reused": true} {
		t.Run(name, func(t *testing.T) {
			vm := &impv1alpha1.ImpVM{ObjectMeta: metav1.ObjectMeta{Name: "runner", Namespace: "ci", UID: "original"}}
			r := jitReconciler(t, &fakeJITDriver{}, vm)
			key := client.ObjectKeyFromObject(vm)
			require.NoError(t, r.Get(ctx, key, vm))
			current := vm.DeepCopy()
			if replace {
				require.NoError(t, r.Delete(ctx, current))
				current.UID = "replacement"
				current.ResourceVersion = ""
				require.NoError(t, r.Create(ctx, current))
			} else {
				current.Annotations = map[string]string{"example.com/observed": "yes"}
				require.NoError(t, r.Update(ctx, current))
			}
			err := r.patchRunnerSecretReference(ctx, vm, "original-config")
			var found impv1alpha1.ImpVM
			require.NoError(t, r.Get(ctx, key, &found))
			require.Equal(t, current.UID, found.UID)
			if replace {
				require.Empty(t, found.Spec.RunnerConfigSecret)
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, "original-config", found.Spec.RunnerConfigSecret)
				require.Equal(t, current.Annotations, found.Annotations)
			}
		})
	}
}

// A lagging informer can omit the runner created by the preceding reconcile.
type emptyRunnerCache struct{ client.Client }

func (c emptyRunnerCache) List(ctx context.Context, out client.ObjectList, opts ...client.ListOption) error {
	if vms, ok := out.(*impv1alpha1.ImpVMList); ok {
		vms.Items = nil
		return nil
	}
	return c.Client.List(ctx, out, opts...)
}

func TestRunnerPoolScaleDuringCleanup(t *testing.T) {
	for _, scenario := range []string{"finalizer", "lagging cache", "deleting pool", "deleted during poll", "missing template"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			pool, tpl := runnerPoolFixture()
			pool.UID = "current"
			pool.Spec.Scaling.MinIdle = ptrInt32(1)
			pool.Finalizers = []string{"test.example.com/hold"}
			driver := &stubRunnerQueueDepthReader{}
			scheme := newRunnerPoolTestScheme(t)
			c := runnerClientBuilder().WithScheme(scheme).WithObjects(pool, tpl).WithStatusSubresource(pool).Build()
			r := &ImpVMRunnerPoolReconciler{Client: c, Scheme: scheme, DriverFactory: func(context.Context, client.Client, *impv1alpha1.ImpVMRunnerPool) (runnerQueueDepthReader, error) {
				if scenario == "deleted during poll" && driver.queueCalls == 0 {
					require.NoError(t, c.Delete(ctx, pool))
				}
				return driver, nil
			}}
			reconcilePool := func() {
				t.Helper()
				_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(pool)})
				require.NoError(t, err)
			}
			members := func() []impv1alpha1.ImpVM {
				t.Helper()
				var list impv1alpha1.ImpVMList
				require.NoError(t, c.List(ctx, &list))
				return list.Items
			}

			switch scenario {
			case "deleting pool", "deleted during poll":
				if scenario == "deleting pool" {
					require.NoError(t, c.Delete(ctx, pool))
				}
				reconcilePool()
				require.Zero(t, driver.jitCalls)
				require.Empty(t, members())
				if scenario == "deleting pool" {
					require.Zero(t, driver.queueCalls)
				}
				return
			case "lagging cache":
				reconcilePool()
				require.Len(t, members(), 1)
				r.Client = emptyRunnerCache{c}
				r.apiReader = c
			default:
				vm := &impv1alpha1.ImpVM{ObjectMeta: metav1.ObjectMeta{
					Name: "finished", Namespace: pool.Namespace, UID: "old",
					Labels:          map[string]string{impv1alpha1.LabelRunnerPool: pool.Name},
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(pool, impv1alpha1.GroupVersion.WithKind("ImpVMRunnerPool"))},
					Finalizers:      []string{"test.example.com/hold"},
				}}
				vm.Status.Phase = impv1alpha1.VMPhaseFailed
				require.NoError(t, c.Create(ctx, vm))
				if scenario == "missing template" {
					require.NoError(t, c.Delete(ctx, tpl))
				}
				reconcilePool()
				reconcilePool()
				require.Zero(t, driver.jitCalls)
				held := members()
				require.Len(t, held, 1)
				require.NotNil(t, held[0].DeletionTimestamp)
				held[0].Finalizers = nil
				require.NoError(t, c.Update(ctx, &held[0]))
				if scenario == "missing template" {
					reconcilePool()
					require.Empty(t, members())
					return
				}
			}
			reconcilePool()
			reconcilePool()
			require.Equal(t, 1, driver.jitCalls)
			require.Len(t, members(), 1)
		})
	}
}

func TestRunnerPoolRejectsStaleCounts(t *testing.T) {
	ctx := t.Context()
	pool, tpl := runnerPoolFixture()
	pool.Status.ActiveCount = 1
	scheme := newRunnerPoolTestScheme(t)
	c := runnerClientBuilder().WithScheme(scheme).WithObjects(pool, tpl).WithStatusSubresource(pool).Build()
	key := client.ObjectKeyFromObject(pool)
	r := &ImpVMRunnerPoolReconciler{Client: c, Scheme: scheme, DriverFactory: func(context.Context, client.Client, *impv1alpha1.ImpVMRunnerPool) (runnerQueueDepthReader, error) {
		require.NoError(t, c.Get(ctx, key, pool))
		pool.Status.ActiveCount = 2
		require.NoError(t, c.Status().Update(ctx, pool))
		return &stubRunnerQueueDepthReader{}, nil
	}}
	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	require.NoError(t, c.Get(ctx, key, pool))
	require.EqualValues(t, 2, pool.Status.ActiveCount)
	require.True(t, apierrors.IsConflict(err), "expected a conflict after a newer status write, got %v", err)
}
