package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	imp "github.com/syscode-labs/imp/api/v1alpha1"
)

func TestMigrationPreservesSource(t *testing.T) {
	for _, tc := range []struct {
		name       string
		phase      string
		target     imp.VMPhase
		child      bool
		missing    bool
		wrongOwner bool
		profiles   map[string]string
		noMatch    bool
	}{
		{name: "new request", phase: "Pending"},
		{name: "automatic drain placement", phase: "Pending", profiles: map[string]string{"node-a": "cpu", "node-b": "cpu"}},
		{name: "missing source profile", phase: "Pending", profiles: map[string]string{"node-b": "cpu"}, noMatch: true},
		{name: "unknown source CPU", phase: "Pending", profiles: map[string]string{"node-a": "", "node-b": "cpu"}, noMatch: true},
		{name: "blank models", phase: "Pending", profiles: map[string]string{"node-a": " ", "node-b": " "}, noMatch: true},
		{name: "unknown target CPU", phase: "Pending", profiles: map[string]string{"node-a": "cpu", "node-b": ""}, noMatch: true},
		{name: "different models", phase: "Pending", profiles: map[string]string{"node-a": "cpu", "node-b": "other"}, noMatch: true},
		{name: "deleted execution", phase: "Snapshotting", child: true, missing: true},
		{name: "foreign execution", phase: "Snapshotting", child: true, wrongOwner: true},
		{name: "node local execution", phase: "Snapshotting"},
		{name: "completed child of pending parent", phase: "Snapshotting", child: true},
		{name: "previous target running", phase: "Restoring", target: imp.VMPhaseRunning},
		{name: "previous target failed", phase: "Restoring", target: imp.VMPhaseFailed},
		{name: "previous target gone", phase: "Restoring"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			scheme := newMigrationTestScheme(t)
			source := &imp.ImpVM{}
			source.Name, source.Namespace, source.UID = "source", "default", "source-uid"
			source.Spec.NodeName = "node-a"
			source.Status.Phase = imp.VMPhaseRunning
			mig := &imp.ImpVMMigration{}
			mig.Name, mig.Namespace, mig.UID = "move", source.Namespace, "move-uid"
			mig.Spec.SourceVMNamespace, mig.Spec.SourceVMName = source.Namespace, source.Name
			mig.Spec.TargetNode = "node-b"
			mig.Status.Phase = tc.phase
			objs := []client.Object{source, mig}
			if tc.profiles != nil {
				mig.Name = "drain-source"
				mig.Spec.TargetNode = ""
				for node, model := range tc.profiles {
					profile := &imp.ClusterImpNodeProfile{}
					profile.Name = node
					profile.Spec.CPUModel = model
					objs = append(objs, profile)
				}
			}
			if tc.noMatch {
				// A previous placement cannot stand in for a current match.
				mig.Status.SelectedNode = "stale-node"
			}
			if tc.phase != "Pending" {
				mig.Status.SelectedNode = "node-b"
				mig.Status.SnapshotRef = "mig-move"
				snap := &imp.ImpVMSnapshot{}
				snap.Name, snap.Namespace, snap.UID = mig.Status.SnapshotRef, mig.Namespace, "snap-uid"
				snap.Spec.Storage.Type = "node-local"
				snap.Spec.SourceVMNamespace, snap.Spec.SourceVMName = source.Namespace, source.Name
				objs = append(objs, snap)
				if tc.child {
					child := snap.DeepCopy()
					child.Name, child.UID = "execution", "execution-uid"
					child.Labels = map[string]string{imp.LabelSnapshotParent: snap.Name}
					child.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(snap, imp.GroupVersion.WithKind("ImpVMSnapshot"))}
					snap.Status.Phase = "Pending"
					snap.Status.LastExecutionRef = &corev1.LocalObjectReference{Name: child.Name}
					if tc.wrongOwner {
						child.OwnerReferences[0].UID = "other"
					}
					if !tc.missing {
						objs = append(objs, child)
					}
					snap = child
				}
				now := metav1.Now()
				snap.Status.TerminatedAt = &now
				snap.Status.Phase = "Succeeded"
				snap.Status.SnapshotPath = "/var/lib/imp/snapshots/source"
			}
			if tc.phase == "Restoring" {
				mig.Status.TargetVMName = "mig-move-target"
				if tc.target != "" {
					target := source.DeepCopy()
					target.Name, target.UID = mig.Status.TargetVMName, "target-uid"
					target.Spec.NodeName = mig.Spec.TargetNode
					target.Spec.SnapshotRef = mig.Status.SnapshotRef
					target.Status.Phase = tc.target
					target.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(mig, imp.GroupVersion.WithKind("ImpVMMigration"))}
					objs = append(objs, target)
				}
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithStatusSubresource(mig).Build()
			r := &ImpVMMigrationReconciler{Client: c, Scheme: scheme}
			for range 2 {
				_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(mig)})
				require.NoError(t, err)
			}
			var retained imp.ImpVM
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(source), &retained), "lost source without guest continuity proof")
			require.Equal(t, source.UID, retained.UID)
			require.Nil(t, retained.DeletionTimestamp)
			var updated imp.ImpVMMigration
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(mig), &updated))
			require.Equal(t, "Failed", updated.Status.Phase)
			require.NotNil(t, updated.Status.CompletedAt)
			require.Contains(t, updated.Status.Message, "source")
			if tc.wrongOwner {
				require.Contains(t, updated.Status.Message, "owner mismatch")
			}
			if tc.missing {
				require.Contains(t, updated.Status.Message, "execution missing")
			}
			if tc.noMatch {
				require.Contains(t, updated.Status.Message, "NoCPUCompatibleNode")
				require.Empty(t, updated.Status.SelectedNode)
			} else if tc.phase == "Pending" && tc.profiles == nil {
				require.Equal(t, "node-b", updated.Spec.TargetNode)
				require.Empty(t, updated.Status.SelectedNode)
			} else {
				require.Equal(t, "node-b", updated.Status.SelectedNode)
			}
			var vms imp.ImpVMList
			require.NoError(t, c.List(ctx, &vms))
			if tc.target == "" {
				require.Len(t, vms.Items, 1)
			} else {
				require.Len(t, vms.Items, 2)
			}
			if tc.phase == "Pending" {
				var snaps imp.ImpVMSnapshotList
				require.NoError(t, c.List(ctx, &snaps))
				require.Empty(t, snaps.Items)
			}
		})
	}
}

func TestMigrationProfileRetry(t *testing.T) {
	ctx := t.Context()
	source := &imp.ImpVM{}
	source.Name, source.Namespace, source.Spec.NodeName = "source", "default", "node-a"
	mig := &imp.ImpVMMigration{}
	mig.Name, mig.Namespace, mig.Status.Phase = "drain-source", source.Namespace, "Pending"
	mig.Spec.SourceVMName, mig.Spec.SourceVMNamespace = source.Name, source.Namespace
	key := client.ObjectKeyFromObject(mig)
	scheme := newMigrationTestScheme(t)
	fail := true
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(source, mig).WithStatusSubresource(mig).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, profile := obj.(*imp.ClusterImpNodeProfile); profile && fail {
					return context.DeadlineExceeded
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()
	r := &ImpVMMigrationReconciler{Client: c, Scheme: scheme}
	req := reconcile.Request{NamespacedName: key}
	_, err := r.Reconcile(ctx, req)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	var pending imp.ImpVMMigration
	require.NoError(t, c.Get(ctx, key, &pending))
	require.Equal(t, "Pending", pending.Status.Phase)
	require.Nil(t, pending.Status.CompletedAt)

	// A concurrent operator edit must win over a stale placement decision.
	fail = false
	changed := pending.DeepCopy()
	changed.Spec.TargetNode = "node-c"
	require.NoError(t, c.Update(ctx, changed))
	_, err = r.handlePending(ctx, &pending)
	require.True(t, apierrors.IsConflict(err))
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, c.Get(ctx, key, &pending))
	require.Equal(t, "Failed", pending.Status.Phase)
	require.Equal(t, unsupportedHandoff, pending.Status.Message)
	require.Empty(t, pending.Status.SelectedNode)
}
