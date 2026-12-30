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

package controller

import (
	"context"
	"slices"
	"sort"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	impdevv1alpha1 "github.com/syscode-labs/imp/api/v1alpha1"
	"github.com/syscode-labs/imp/internal/tracing"
)

const labelImpEnabled = "imp/enabled"

// defaultMemoryReserveMiB is applied when ClusterImpConfig does not set
// CapacityConfig.memoryReserveMiB. It keeps headroom for non-ImpVM consumers
// so scheduling decisions do not rely on a node being exactly at 100%.
const defaultMemoryReserveMiB = 512

// max64 returns the larger of two int64 values.
func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// applyMemoryReserve subtracts the scheduling reserve from a node's memory,
// clamped at zero. Used for every fit decision so non-ImpVM consumers and
// measurement lag cannot drive a node to exactly 100%.
func applyMemoryReserve(baseMiB, reserveMiB int64) int64 {
	return max64(0, baseMiB-reserveMiB)
}

// nodeResourceUsage holds per-node resident and reserved usage. Resident is the
// scheduling constraint; reserved is tracked for over-subscription visibility.
type nodeResourceUsage struct {
	unknownResident bool
	residentVCPU    int64
	residentMem     int64
	reservedVCPU    int64
	reservedMem     int64
}

// sumUsedResources returns per-node resident and reserved usage. VMs in Failed,
// Succeeded, or Terminating phase are excluded from both (vacating or gone).
// Suspended VMs are excluded from RESIDENT usage (their memory is freed to
// node-local disk, so they free schedulable capacity) but counted in RESERVED
// (they retain a logical claim on the node). The scheduler gates on resident to
// overcommit suspended capacity; reserved surfaces how oversubscribed a node is.
// An unresolved resident prevents a reliable fit decision on that node.
func sumUsedResources(ctx context.Context, c client.Reader, vms []impdevv1alpha1.ImpVM) map[string]nodeResourceUsage {
	result := make(map[string]nodeResourceUsage)
	for _, vm := range vms {
		switch vm.Status.Phase {
		case impdevv1alpha1.VMPhaseFailed,
			impdevv1alpha1.VMPhaseSucceeded,
			impdevv1alpha1.VMPhaseTerminating:
			continue
		}
		if vm.Spec.NodeName == "" {
			continue
		}
		cur := result[vm.Spec.NodeName]
		spec, err := resolveClassSpec(ctx, c, &vm)
		if err != nil {
			if vm.Status.Phase != impdevv1alpha1.VMPhaseSuspended {
				cur.unknownResident = true
				result[vm.Spec.NodeName] = cur
			}
			continue
		}
		cur.reservedVCPU += int64(spec.VCPU)
		cur.reservedMem += int64(spec.MemoryMiB)
		if vm.Status.Phase != impdevv1alpha1.VMPhaseSuspended {
			cur.residentVCPU += int64(spec.VCPU)
			cur.residentMem += int64(spec.MemoryMiB)
		}
		result[vm.Spec.NodeName] = cur
	}
	return result
}

func capacityForNode(node *corev1.Node, limits impdevv1alpha1.ClusterImpNodeProfileSpec,
	used nodeResourceUsage, fraction float64, reserveMiB int64) NodeInfo {
	if limits.CapacityFraction != "" {
		fraction = parseFraction(limits.CapacityFraction)
	}
	alloc := node.Status.Allocatable
	memBytes := applyMemoryReserve(alloc.Memory().Value(), reserveMiB*1024*1024)
	cpu, mem := fractionalCapacity(alloc.Cpu().MilliValue(), memBytes, fraction)
	if limits.VCPUCapacity > 0 {
		cpu = int64(limits.VCPUCapacity)
	}
	if limits.MemoryMiB > 0 {
		mem = applyMemoryReserve(limits.MemoryMiB, reserveMiB)
	}
	return NodeInfo{
		NodeName:          node.Name,
		VCPUCapacity:      cpu,
		MemoryMiB:         mem,
		ResidentVCPU:      used.residentVCPU,
		ResidentMemoryMiB: used.residentMem,
		ReservedVCPU:      used.reservedVCPU,
		ReservedMemoryMiB: used.reservedMem,
	}
}

// schedule selects a node for vm using a capacity-aware least-loaded strategy.
// Returns "" and no error when no suitable node is available.
func (r *ImpVMReconciler) schedule(ctx context.Context, vm *impdevv1alpha1.ImpVM) (nodeName string, err error) {
	ctx, span := otel.Tracer("imp.operator").Start(ctx, "operator.impvm.schedule",
		trace.WithAttributes(
			attribute.String("vm.name", vm.Name),
			attribute.String("vm.namespace", vm.Namespace),
		))
	defer func() { tracing.RecordError(span, err); span.End() }()

	log := logf.FromContext(ctx)

	reader := r.capacityReader()
	// 1. List nodes with imp/enabled=true
	nodeList := &corev1.NodeList{}
	if err := reader.List(ctx, nodeList, client.MatchingLabels{labelImpEnabled: "true"}); err != nil {
		return "", err
	}

	// 2. Filter by spec.nodeSelector
	eligible := filterByNodeSelector(nodeList.Items, vm.Spec.NodeSelector)
	// Resumes can use only the node holding the original guest.
	if vm.Spec.NodeName != "" {
		i := slices.IndexFunc(eligible, func(n corev1.Node) bool { return n.Name == vm.Spec.NodeName })
		if i < 0 {
			return "", nil
		}
		eligible = eligible[i : i+1]
	}
	if len(eligible) == 0 {
		return "", nil
	}

	// 3. Filter out unready / unschedulable nodes
	eligible = filterSchedulable(eligible)
	if len(eligible) == 0 {
		return "", nil
	}

	// 4. Resolve VM class spec once (best-effort: tolerations + capacity)
	var classSpec *impdevv1alpha1.ImpVMClassSpec
	if cs, err := resolveClassSpec(ctx, reader, vm); err != nil {
		if vm.Spec.NodeName != "" {
			return "", err
		}
		log.V(1).Info("could not resolve class spec; using VM-only tolerations and skipping capacity check",
			"vm", vm.Name, "err", err)
	} else {
		classSpec = cs
	}

	if vm.Spec.NodeName != "" && (classSpec == nil || classSpec.VCPU <= 0 || classSpec.MemoryMiB <= 0) {
		return "", nil
	}
	// 5. Filter by taint tolerations
	tolerations := resolveTolerations(vm, classSpec)
	eligible = filterByTolerations(eligible, tolerations)
	if len(eligible) == 0 {
		return "", nil
	}

	// 6. Count running VMs per node
	allVMs := &impdevv1alpha1.ImpVMList{}
	if err := reader.List(ctx, allVMs); err != nil {
		return "", err
	}
	runningPerNode := countRunningVMs(allVMs.Items)

	// 7. Extract compute requirements
	var vmVCPU, vmMemMiB int32
	if classSpec != nil {
		vmVCPU = classSpec.VCPU
		vmMemMiB = classSpec.MemoryMiB
	}

	// 8. Fetch global capacity settings from ClusterImpConfig (best-effort)
	globalFraction := 0.9
	memoryReserveMiB := int64(defaultMemoryReserveMiB)
	cfg := &impdevv1alpha1.ClusterImpConfig{}
	if err := reader.Get(ctx, client.ObjectKey{Name: "cluster"}, cfg); err == nil {
		globalFraction = parseFraction(cfg.Spec.Capacity.DefaultFraction)
		if cfg.Spec.Capacity.MemoryReserveMiB != nil && *cfg.Spec.Capacity.MemoryReserveMiB >= 0 {
			memoryReserveMiB = int64(*cfg.Spec.Capacity.MemoryReserveMiB)
		}
	} else if !apierrors.IsNotFound(err) {
		return "", err
	}

	// 9. Evaluate each node once. Explicit limits override only their
	// own dimension and still obey the VM count cap.
	usedResources := sumUsedResources(ctx, reader, allVMs.Items)
	type candidate struct {
		name    string
		running int
	}
	var candidates []candidate
	var explicitNodes []NodeInfo
	for _, node := range eligible {
		running := runningPerNode[node.Name]
		profile := &impdevv1alpha1.ClusterImpNodeProfile{}
		if err := reader.Get(ctx, client.ObjectKey{Name: node.Name}, profile); err != nil && !apierrors.IsNotFound(err) {
			return "", err
		}
		limits := profile.Spec
		if limits.MaxImpVMs > 0 && running >= int(limits.MaxImpVMs) {
			continue
		}
		if vmVCPU > 0 {
			used := usedResources[node.Name]
			if used.unknownResident {
				log.V(1).Info("Skipping node with unresolved resident VM class", "node", node.Name)
				continue
			}
			info := capacityForNode(&node, limits, used, globalFraction, memoryReserveMiB)
			if limits.VCPUCapacity > 0 || limits.MemoryMiB > 0 {
				explicitNodes = append(explicitNodes, info)
				continue
			}
			if !info.fits(vmVCPU, int64(vmMemMiB)) {
				continue
			}
		}
		candidates = append(candidates, candidate{name: node.Name, running: running})
	}

	// Prefer explicit profiles. A rejected profile must never be reconsidered
	// against the host's potentially much larger allocatable resources.
	if len(explicitNodes) > 0 {
		if chosen, err := Schedule(log, vmVCPU, int64(vmMemMiB), explicitNodes); err == nil {
			return chosen, nil
		}
	}

	if len(candidates) == 0 {
		return "", nil
	}

	// 10. Least-loaded first; alphabetical tie-break
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].running != candidates[j].running {
			return candidates[i].running < candidates[j].running
		}
		return candidates[i].name < candidates[j].name
	})
	return candidates[0].name, nil
}

// tolerationMatchesTaint checks whether a single toleration covers a taint.
func tolerationMatchesTaint(t corev1.Toleration, taint corev1.Taint) bool {
	// Effect must match, unless toleration effect is empty (matches all effects).
	if t.Effect != "" && t.Effect != taint.Effect {
		return false
	}
	if t.Operator == corev1.TolerationOpExists {
		// Empty key = wildcard; matches any taint key.
		return t.Key == "" || t.Key == taint.Key
	}
	// TolerationOpEqual (default)
	return t.Key == taint.Key && t.Value == taint.Value
}

// toleratesTaint returns true if any toleration in the list covers the taint.
func toleratesTaint(taint corev1.Taint, tolerations []corev1.Toleration) bool {
	for _, t := range tolerations {
		if tolerationMatchesTaint(t, taint) {
			return true
		}
	}
	return false
}

// nodeToleratedBy returns true when all NoSchedule and NoExecute taints on
// the node are covered by tolerations. PreferNoSchedule is always allowed.
// System node-lifecycle taints (node.kubernetes.io/*) are skipped because
// their corresponding conditions are already enforced by filterSchedulable.
func nodeToleratedBy(node corev1.Node, tolerations []corev1.Toleration) bool {
	for _, taint := range node.Spec.Taints {
		if taint.Effect == corev1.TaintEffectPreferNoSchedule {
			continue
		}
		// Skip well-known system taints managed by the node lifecycle controller;
		// filterSchedulable already gates on the underlying node conditions.
		if strings.HasPrefix(taint.Key, "node.kubernetes.io/") {
			continue
		}
		if !toleratesTaint(taint, tolerations) {
			return false
		}
	}
	return true
}

func filterByTolerations(nodes []corev1.Node, tolerations []corev1.Toleration) []corev1.Node {
	var result []corev1.Node
	for _, n := range nodes {
		if nodeToleratedBy(n, tolerations) {
			result = append(result, n)
		}
	}
	return result
}

// resolveTolerations returns the additive union of class-level and VM-level tolerations.
func resolveTolerations(vm *impdevv1alpha1.ImpVM, classSpec *impdevv1alpha1.ImpVMClassSpec) []corev1.Toleration {
	var result []corev1.Toleration
	if classSpec != nil {
		result = append(result, classSpec.Tolerations...)
	}
	result = append(result, vm.Spec.Tolerations...)
	return result
}

func filterByNodeSelector(nodes []corev1.Node, selector map[string]string) []corev1.Node {
	if len(selector) == 0 {
		return nodes
	}
	var result []corev1.Node
	for _, node := range nodes {
		match := true
		for k, v := range selector {
			if node.Labels[k] != v {
				match = false
				break
			}
		}
		if match {
			result = append(result, node)
		}
	}
	return result
}

// nodeIsSchedulable returns false when the node should not receive new workloads.
// Composes isNodeReady and additionally checks Spec.Unschedulable and pressure conditions.
func nodeIsSchedulable(node corev1.Node) bool {
	if node.Spec.Unschedulable {
		return false
	}
	if !isNodeReady(&node) {
		return false
	}
	for _, c := range node.Status.Conditions {
		switch c.Type {
		case corev1.NodeMemoryPressure, corev1.NodeDiskPressure, corev1.NodePIDPressure:
			if c.Status == corev1.ConditionTrue {
				return false
			}
		}
	}
	return true
}

func filterSchedulable(nodes []corev1.Node) []corev1.Node {
	var result []corev1.Node
	for _, n := range nodes {
		if nodeIsSchedulable(n) {
			result = append(result, n)
		}
	}
	return result
}

// countRunningVMs counts VMs per node that are actively occupying capacity.
// Excludes Failed, Succeeded, and Terminating (vacating or already gone) and
// Suspended (memory freed to disk), so suspended VMs do not count against the
// per-node VM cap and the scheduler can overcommit into their freed capacity.
func countRunningVMs(vms []impdevv1alpha1.ImpVM) map[string]int {
	counts := make(map[string]int)
	for _, vm := range vms {
		switch vm.Status.Phase {
		case impdevv1alpha1.VMPhaseFailed,
			impdevv1alpha1.VMPhaseSucceeded,
			impdevv1alpha1.VMPhaseTerminating,
			impdevv1alpha1.VMPhaseSuspended:
			continue
		}
		if vm.Spec.NodeName != "" {
			counts[vm.Spec.NodeName]++
		}
	}
	return counts
}
