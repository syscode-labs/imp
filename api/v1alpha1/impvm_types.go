/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ImpVMSpec defines the desired state of an ImpVM.
// Exactly one of TemplateRef or ClassRef must be set.
type ImpVMSpec struct {
	// TemplateRef references an ImpVMTemplate. Mutually exclusive with ClassRef.
	// +optional
	TemplateRef *LocalObjectRef `json:"templateRef,omitempty"`

	// ClassRef references an ImpVMClass directly. Mutually exclusive with TemplateRef.
	// +optional
	ClassRef *ClusterObjectRef `json:"classRef,omitempty"`

	// NetworkRef references the ImpNetwork to attach this VM to.
	// +optional
	NetworkRef *LocalObjectRef `json:"networkRef,omitempty"`

	// Image is the OCI image used as the VM rootfs. CMD/ENTRYPOINT from the
	// manifest become the VM's init command. Required when ClassRef is set directly.
	// +optional
	Image string `json:"image,omitempty"`

	// Lifecycle controls VM behaviour after the workload exits.
	// +optional
	// +kubebuilder:default=ephemeral
	Lifecycle VMLifecycle `json:"lifecycle,omitempty"`

	// NodeName pins the VM to a specific node. Set by the operator scheduler;
	// do not set manually unless you know what you're doing.
	// +optional
	NodeName string `json:"nodeName,omitempty"`

	// SnapshotRef names the child ImpVMSnapshot execution to restore this VM from.
	// When set, the agent configures Firecracker to boot from the snapshot files
	// rather than a fresh image. The snapshot must be in the same namespace as the VM.
	// Used by ImpWarmPool (pool members boot from elected base snapshot) and
	// ImpVMMigration (target VM restores source VM state).
	// +optional
	SnapshotRef string `json:"snapshotRef,omitempty"`

	// NodeSelector constrains scheduling to nodes matching all labels.
	// Same semantics as Pod.spec.nodeSelector.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// Tolerations allow this VM to be scheduled onto nodes with matching taints.
	// Class tolerations are merged (additive union) with VM tolerations at schedule time.
	// Same semantics as Pod.spec.tolerations.
	// +optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// Env sets environment variables inside the VM via the guest agent.
	// +optional
	Env []corev1.EnvVar `json:"env,omitempty"`

	// EnvFrom populates env vars from ConfigMaps or Secrets.
	// +optional
	EnvFrom []corev1.EnvFromSource `json:"envFrom,omitempty"`

	// UserData is an optional cloud-init user-data payload. Off by default;
	// use the guest agent + VSOCK for env injection instead.
	// +optional
	UserData *UserDataSource `json:"userData,omitempty"`

	// Probes override probe settings inherited from ImpVMTemplate or ImpVMClass.
	// +optional
	Probes *ProbeSpec `json:"probes,omitempty"`

	// GuestAgent controls guest agent injection. Overrides defaults when set.
	// +optional
	GuestAgent *GuestAgentConfig `json:"guestAgent,omitempty"`

	// RestartPolicy overrides restart policy for this specific VM.
	// Resolved inheritance: class → template → VM (VM wins).
	// +optional
	RestartPolicy *RestartPolicy `json:"restartPolicy,omitempty"`

	// NetworkGroup places this VM in a named group within its ImpNetwork.
	// Members of the same group share a subnet (see ImpNetworkSpec.groups).
	// +optional
	NetworkGroup string `json:"networkGroup,omitempty"`

	// RunnerLayer is an optional OCI image whose filesystem layers are composited
	// on top of the base image before building the ext4 rootfs. Used to inject
	// CI runner binaries (GitHub Actions runner, gitlab-runner, etc.) without
	// modifying the base image.
	// +optional
	RunnerLayer string `json:"runnerLayer,omitempty"`

	// RunnerConfigSecret names a Secret in the VM namespace carrying the
	// platform's one-time runner registration payload (key: "jitconfig").
	// When set, the node agent launches /usr/local/bin/runner in the guest
	// after boot, passing the payload via the guest agent; the Secret is
	// deleted after handoff. Set by the ImpVMRunnerPool controller; do not
	// set manually.
	// +optional
	RunnerConfigSecret string `json:"runnerConfigSecret,omitempty"`

	// CiliumLayer is an optional OCI image whose filesystem layers are composited
	// on top of the base image (after RunnerLayer if also set) before building
	// the ext4 rootfs. Used to inject the cilium-agent binary for Cilium mesh
	// enrollment.
	// +optional
	CiliumLayer string `json:"ciliumLayer,omitempty"`

	// ExpireAfter is the maximum wall-clock runtime from first Running transition.
	// 0 or unset disables automatic expiration. Minimum enabled value is 60s.
	// +optional
	// +kubebuilder:validation:XValidation:rule="duration(self) == duration('0s') || duration(self) >= duration('60s')",message="expireAfter must be 0 (disabled) or at least 60s"
	ExpireAfter *metav1.Duration `json:"expireAfter,omitempty"`

	// RescheduleOnNodeLoss opts this VM into automatic rescheduling when its
	// assigned node becomes unhealthy. Only takes effect when spec.lifecycle is
	// "persistent". The VM is NOT rescheduled if any PersistentVolumeClaim is
	// owned by it (PVCs cannot follow the VM to a new node).
	// +optional
	RescheduleOnNodeLoss bool `json:"rescheduleOnNodeLoss,omitempty"`

	// DesiredState is the requested run state. When set to "Suspended" the agent
	// snapshots the VM to node-local storage and frees its memory; setting it back
	// to "Running" resumes it from that snapshot on the same node. "ScaleToZero"
	// makes suspension automatic: idle → suspend, first packet → resume.
	// +optional
	// +kubebuilder:default=Running
	DesiredState VMDesiredState `json:"desiredState,omitempty"`

	// IdleTimeout is how long a ScaleToZero VM must see no traffic before the agent
	// auto-suspends it. Ignored unless desiredState is "ScaleToZero". Defaults to 5m.
	// +optional
	IdleTimeout *metav1.Duration `json:"idleTimeout,omitempty"`
}

// UserDataSource references a ConfigMap containing cloud-init user-data.
type UserDataSource struct {
	ConfigMapRef LocalObjectRef `json:"configMapRef"`
}

// ResumeRequest identifies one request for compute on a suspended VM.
// The request belongs to the containing VM UID. A new suspend clears it.
type ResumeRequest struct {
	// Generation binds the request to the current VM specification.
	Generation int64 `json:"generation"`
	// NodeName is the node that holds the suspended guest.
	NodeName string `json:"nodeName"`
	// SuspendedAt identifies the suspend cycle even when the path is reused.
	SuspendedAt metav1.Time `json:"suspendedAt"`
	// RetryAfter delays re-admission following a confirmed failed launch.
	// +optional
	RetryAfter *metav1.Time `json:"retryAfter,omitempty"`
}

// CurrentFor checks the VM and suspension that produced this request.
func (r *ResumeRequest) CurrentFor(vm *ImpVM) bool {
	return r != nil && vm.UID != "" && vm.DeletionTimestamp.IsZero() && vm.Spec.NodeName != "" &&
		r.NodeName == vm.Spec.NodeName && r.Generation == vm.Generation &&
		vm.Status.SuspendSnapshotPath != "" && vm.Status.SuspendedAt != nil && r.SuspendedAt.Equal(vm.Status.SuspendedAt) &&
		vm.Spec.DesiredState != VMDesiredStateSuspended
}

// ImpVMStatus reflects the observed state of an ImpVM.
type ImpVMStatus struct {
	// Phase is the current lifecycle phase.
	// +optional
	Phase VMPhase `json:"phase,omitempty"`

	// NodeName is the node where the VM is running.
	// +optional
	NodeName string `json:"nodeName,omitempty"`

	// IP is the IP address assigned to the VM by the ImpNetwork.
	// +optional
	IP string `json:"ip,omitempty"`

	// RuntimePID is the PID of the VM runtime process on the node (informational).
	// +optional
	RuntimePID int64 `json:"runtimePID,omitempty"`

	// ScheduledAt is the time the VM was first assigned to a node.
	// +optional
	ScheduledAt *metav1.Time `json:"scheduledAt,omitempty"`

	// RunningAt is the time the VM first reached Running phase.
	// +optional
	RunningAt *metav1.Time `json:"runningAt,omitempty"`

	// ExpiresAt is the computed expiration timestamp (RunningAt + Spec.ExpireAfter).
	// Empty when expiration is disabled or VM has not reached Running yet.
	// +optional
	ExpiresAt *metav1.Time `json:"expiresAt,omitempty"`

	// StartedAt is the time the VM last transitioned to phase Starting.
	// Used to detect and time out stuck start attempts.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// SuspendSnapshotPath is the node-local directory holding the VM's suspend
	// snapshot (vm.state + vm.mem). Set when the VM is Suspended; the resume path
	// restores from here. Empty when the VM is not suspended.
	// +optional
	SuspendSnapshotPath string `json:"suspendSnapshotPath,omitempty"`

	// SuspendedAt is the time the VM last transitioned to phase Suspended.
	// +optional
	SuspendedAt *metav1.Time `json:"suspendedAt,omitempty"`

	// ResumeRequest waits for operator admission while phase is Suspended.
	// Resuming reserves resident capacity until launch or confirmed failure.
	// +optional
	ResumeRequest *ResumeRequest `json:"resumeRequest,omitempty"`

	// LastActivityTime is the most recent time the agent observed traffic on the
	// VM's interface. Used by ScaleToZero idle detection; observability only.
	// +optional
	LastActivityTime *metav1.Time `json:"lastActivityTime,omitempty"`

	// RestartCount is the cumulative number of times this VM has been restarted.
	// +optional
	RestartCount int32 `json:"restartCount,omitempty"`

	// NextRetryAfter is the earliest time the controller will attempt the next restart.
	// +optional
	NextRetryAfter *metav1.Time `json:"nextRetryAfter,omitempty"`

	// ExhaustedAt is the time restart retries were exhausted (informational).
	// +optional
	ExhaustedAt *metav1.Time `json:"exhaustedAt,omitempty"`

	// CiliumEndpointID is set once the VM is enrolled in Cilium as an external workload.
	// Empty if Cilium is absent or the VM has no network.
	// +optional
	CiliumEndpointID int64 `json:"ciliumEndpointID,omitempty"`

	// RunnerHandoffAccepted records that the one-time runner payload was handed
	// to the guest Exec boundary. It is also the durable ambiguity marker: an
	// agent restart must not replay a payload after this is set.
	// +optional
	RunnerHandoffAccepted bool `json:"runnerHandoffAccepted,omitempty"`

	// RunnerExitCode is the non-secret exit result returned by the guest runner.
	// +optional
	RunnerExitCode *int32 `json:"runnerExitCode,omitempty"`

	// RunnerFailureReason is a bounded, non-secret handoff failure summary.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	RunnerFailureReason string `json:"runnerFailureReason,omitempty"`

	// Conditions follow the standard k8s condition convention.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=impvm,categories=imp
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Node",type=string,JSONPath=`.status.nodeName`
// +kubebuilder:printcolumn:name="IP",type=string,JSONPath=`.status.ip`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// ImpVM is the Schema for the impvms API.
type ImpVM struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ImpVMSpec   `json:"spec,omitempty"`
	Status ImpVMStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ImpVMList contains a list of ImpVM.
type ImpVMList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ImpVM `json:"items"`
}

func init() {
	SchemeBuilder.Register(&ImpVM{}, &ImpVMList{})
}
