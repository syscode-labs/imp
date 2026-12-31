# Writable root disks

The Firecracker driver keeps each VM's ext4 root disks under `$IMP_IMAGE_CACHE/vms/<hash of VM UID>/`. It builds each disk from the requested OCI layers, guest agent and build options. A new VM gets a fresh disk even when its namespace, name and image match a previous VM. Budget disk capacity and initial build time per VM.

A retry with the same UID and build inputs can reuse the disk. Suspend retains it. The driver records the original path in `vm.state.rootfs` alongside the snapshot and compares it with the independently resolved private disk before launch. A missing disk, changed build or missing binding blocks resume. The registry must remain available to resolve the build. The path check does not detect corruption or replacement of the underlying bytes. A snapshot does not include a copy of the disk.

The agent stores new suspend images in a separate directory for each VM UID. Before stopping a VM and again before acknowledging cleanup, the agent checks that the same UID is still terminating on this node. A delayed stop cannot clear the status or remove the suspend files of a new VM with the same name.

Termination removes only that UID's disk directory after process teardown. A recorded live PID blocks cleanup. If a node disappears or the runtime never receives a terminal stop, the disk can remain on that node. This change provides no background reclamation or secure erasure.

## Before upgrading

Finish existing workloads and recover any required suspended state with the previous runtime before switching versions. Older shared writable disks and name-based suspend directories stay untouched. The new driver never adopts them or clones an older unbound snapshot. An ordinary cold start creates a fresh disk. Existing data needs separate recovery and retention planning.

This addresses the disk boundary for independently created VMs. Reassigning one live VM to multiple tenants, snapshot cloning and transferring disks between nodes remain unsupported.
