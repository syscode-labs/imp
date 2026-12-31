# Capacity during a wake

A suspended VM keeps its node and snapshot. It releases its CPU, memory
and VM slot. A wake from traffic or a change to the running state records
`status.resumeRequest` on that VM. A pending request still shows
`Suspended`. It survives an agent restart.

The elected operator checks the original node using the same capacity
limits as a new placement. It serializes both decisions and reads current
assignments directly from the API server. A node marked for deletion or
reporting `NetworkUnavailable=True` cannot receive a new placement or a
resume grant, even if it still reports `Ready=True`. Every label in
`spec.nodeSelector` must exist and match its requested value. For example,
`node-role.kubernetes.io/worker: ""` requires the label with an empty value.

If a required label disappears during suspension, the request stays on
the original node. The operator checks again after two seconds
when the node is full or ineligible. A status update to `Resuming` reserves
capacity before the agent can start the guest. A stale write conflicts
and must be reconciled again. The agent checks the live VM identity, node,
generation and suspension before asking the runtime to start it.

After startup, the agent checks that the runtime still reports the same
positive PID and a live process. If the process has stopped, the PID is
missing or the two observations disagree, the VM stays in `Resuming`.
The agent keeps the snapshot reference and reservation for reconciliation.
A live process alone does not establish application readiness.

During deletion, the scheduler continues charging the VM until the agent
clears its node and PID after local cleanup. A forced finalizer timeout
can still remove the object without confirming the process has stopped.
Reconcile any orphaned processes before returning an affected node to use.

A confirmed failed start with no remaining guest releases the reservation.
The VM returns to `Suspended` with a retry time. An ambiguous result such
as a lost RPC reply keeps the reservation. Investigate a stuck `Resuming`
VM against the original node's runtime before attempting recovery. The VM
validating webhook rejects spec changes while a restore is in progress.
With that webhook disabled, changing the spec during a restore can
invalidate admission and require recovery.
Do not clear a reservation while the guest may still be alive.

## Rollout and limits

Finish active restores before upgrading. Install the updated ImpVM CRD
before the operator and agents. Keep a single elected scheduler, upgrade
the operator before the agents, and use the runtime with idempotent restore
and confirmed-stop reporting. Older agents can bypass admission. An older
runtime can leave an ambiguous failure reserved. A legacy `Resuming` VM
without a matching request cannot start through this path.

If a requested class or template cannot be read, the scheduler retries
without making an assignment. Legacy empty cold specs still lack a size.
Serialization is local to the elected scheduler. This does not fence
overlapping leaders or coordinate independent writers that assign nodes
directly. Pending requests have no guaranteed ordering or upper bound on
wait time. Clients can time out while a node remains full.
