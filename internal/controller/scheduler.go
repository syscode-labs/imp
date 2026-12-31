package controller

import (
	"errors"
	"sort"

	"github.com/go-logr/logr"
)

// ErrUnschedulable is returned by Schedule when no node has sufficient capacity.
var ErrUnschedulable = errors.New("no node has sufficient capacity")

// NodeInfo holds capacity and current load for a candidate node.
type NodeInfo struct {
	NodeName     string
	VCPUCapacity int64
	MemoryMiB    int64
	// ResidentVCPU/ResidentMemoryMiB is the RESIDENT usage: capacity consumed by
	// VMs whose memory is actually present on the node. Suspended VMs are excluded
	// (their memory is freed to node-local disk). This is the hard scheduling
	// constraint and the basis of overcommit — new VMs pack into capacity freed by
	// suspension.
	ResidentVCPU      int64
	ResidentMemoryMiB int64
	// ReservedVCPU/ReservedMemoryMiB additionally includes Suspended VMs, which
	// retain a logical claim on the node. Tracked for observability only; it may
	// exceed capacity (intentional, accepted overcommit — see the Phase 2 plan
	// risk table). The scheduler does NOT gate on reserved.
	ReservedVCPU      int64
	ReservedMemoryMiB int64
}

func (n NodeInfo) fits(vcpu int32, memMiB int64) bool {
	return n.VCPUCapacity-n.ResidentVCPU >= int64(vcpu) && n.MemoryMiB-n.ResidentMemoryMiB >= memMiB
}

// Schedule picks the best-fit node for a VM requiring vcpu vCPUs and memMiB MiB of RAM.
// Selection criteria:
//  1. Filter: freeVCPU >= vcpu AND freeMemMiB >= memMiB
//  2. Log each candidate with fit result at debug level (V(1))
//  3. Tie-break: highest free memory
//
// Returns ("", ErrUnschedulable) when no node has sufficient capacity.
func Schedule(log logr.Logger, vcpu int32, memMiB int64, nodes []NodeInfo) (string, error) {
	type candidate struct {
		name       string
		freeMemMiB int64
	}

	var candidates []candidate
	for _, n := range nodes {
		freeVCPU := n.VCPUCapacity - n.ResidentVCPU
		freeMemMiB := n.MemoryMiB - n.ResidentMemoryMiB
		fits := n.fits(vcpu, memMiB)
		log.V(1).Info("Scheduling candidate",
			"node", n.NodeName,
			"freeVCPU", freeVCPU,
			"freeMemMiB", freeMemMiB,
			"reservedVCPU", n.ReservedVCPU,
			"reservedMemMiB", n.ReservedMemoryMiB,
			// oversubscribed is informational: reserved (incl. suspended VMs) exceeds
			// capacity, so a mass resume could exhaust the node.
			"oversubscribed", n.ReservedMemoryMiB > n.MemoryMiB || n.ReservedVCPU > n.VCPUCapacity,
			"required.vcpu", vcpu,
			"required.memMiB", memMiB,
			"fits", fits,
		)
		if fits {
			candidates = append(candidates, candidate{
				name:       n.NodeName,
				freeMemMiB: freeMemMiB,
			})
		}
	}

	if len(candidates) == 0 {
		return "", ErrUnschedulable
	}

	// Tie-break: highest free memory.
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].freeMemMiB > candidates[j].freeMemMiB
	})
	return candidates[0].name, nil
}
