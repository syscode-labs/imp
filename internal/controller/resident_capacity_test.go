package controller

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	imp "github.com/syscode-labs/imp/api/v1alpha1"
)

func TestResidentCapacity(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := imp.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	node := func(name string) *corev1.Node {
		return &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{labelImpEnabled: "true"}},
			Status: corev1.NodeStatus{
				Allocatable: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("8"),
					corev1.ResourceMemory: resource.MustParse("8Gi"),
				},
				Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
			},
		}
	}
	class := func(name string, cpu, mem int32) *imp.ImpVMClass {
		return &imp.ImpVMClass{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       imp.ImpVMClassSpec{VCPU: cpu, MemoryMiB: mem},
		}
	}
	vm := func(name, className string) *imp.ImpVM {
		return &imp.ImpVM{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name},
			Spec:       imp.ImpVMSpec{ClassRef: &imp.ClusterObjectRef{Name: className}},
		}
	}
	type profile = imp.ClusterImpNodeProfileSpec
	for _, tc := range []struct {
		name     string
		profile  *profile
		occupied string
		phase    imp.VMPhase
		request  string
		fallback bool
		want     string
	}{
		{name: "resuming CPU counts", occupied: "cpu", phase: imp.VMPhaseResuming, request: "small"},
		{name: "resuming memory counts", occupied: "mem", phase: imp.VMPhaseResuming, request: "small"},
		{name: "suspended frees compute and slot", profile: &profile{MaxImpVMs: 1}, occupied: "mem", phase: imp.VMPhaseSuspended, request: "small", want: "a"},
		{name: "mixed classes fit exactly", occupied: "small", phase: imp.VMPhaseRunning, request: "large", want: "a"},
		{name: "explicit CPU does not fall through", profile: &profile{VCPUCapacity: 1, MemoryMiB: 8192}, occupied: "small", phase: imp.VMPhaseResuming, request: "small"},
		{name: "explicit node respects slot cap", profile: &profile{VCPUCapacity: 8, MemoryMiB: 8192, MaxImpVMs: 1}, occupied: "small", phase: imp.VMPhaseRunning, request: "small"},
		{name: "memory override keeps reserve", profile: &profile{MemoryMiB: 1023}, request: "small"},
		{name: "CPU override keeps fractional memory", profile: &profile{VCPUCapacity: 8, CapacityFraction: "0.5"}, request: "mem"},
		{name: "memory override keeps fractional CPU", profile: &profile{MemoryMiB: 8192, CapacityFraction: "0.5"}, request: "cpu"},
		{name: "other node still eligible", profile: &profile{VCPUCapacity: 1, MemoryMiB: 8192}, request: "large", fallback: true, want: "b"},
		{name: "CPU override replaces fractional CPU", profile: &profile{VCPUCapacity: 7, CapacityFraction: "0.5"}, request: "cpu", want: "a"},
		{name: "memory override replaces fractional memory", profile: &profile{MemoryMiB: 7012, CapacityFraction: "0.5"}, request: "mem", want: "a"},
		{name: "explicit fit keeps priority", profile: &profile{VCPUCapacity: 8, MemoryMiB: 8192}, occupied: "small", phase: imp.VMPhaseRunning, request: "small", fallback: true, want: "a"},
		{name: "unknown resident blocks node", occupied: "missing", phase: imp.VMPhaseResuming, request: "small"},
		{name: "unknown suspended does not block node", occupied: "missing", phase: imp.VMPhaseSuspended, request: "small", want: "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// 90% of 8 CPUs and (8192 - 512) MiB admits 7 vCPUs and 6912 MiB.
			objs := []client.Object{node("a"), class("small", 1, 512), class("large", 6, 6400), class("cpu", 7, 512), class("mem", 1, 6500)}
			if tc.profile != nil {
				objs = append(objs, &imp.ClusterImpNodeProfile{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: *tc.profile})
			}
			if tc.occupied != "" {
				resident := vm("resident", tc.occupied)
				resident.Spec.NodeName = "a"
				resident.Status.Phase = tc.phase
				objs = append(objs, resident)
			}
			if tc.fallback {
				objs = append(objs, node("b"))
			}
			r := &ImpVMReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()}
			got, err := r.schedule(t.Context(), vm("new", tc.request))
			if err != nil || got != tc.want {
				t.Fatalf("schedule = %q, %v, want %q, nil", got, err, tc.want)
			}
		})
	}
}
