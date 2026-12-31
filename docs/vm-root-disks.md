# Writable root disks

The Firecracker driver keeps each VM's ext4 root disks under `$IMP_IMAGE_CACHE/vms/<hash of VM UID>/`. It builds each disk from the requested OCI layers, guest agent and build options. A new VM gets a fresh disk even when its namespace, name and image match a previous VM. Budget disk capacity and initial build time per VM.

A retry with the same UID and build inputs can reuse the disk. Suspend retains it. The driver records the original path in `vm.state.rootfs` alongside the snapshot and compares it with the independently resolved private disk before launch. A missing disk, changed build or missing binding blocks resume. The registry must remain available to resolve the build. The path check does not detect corruption or replacement of the underlying bytes. A snapshot does not include a copy of the disk.

The agent stores new suspend images in a separate directory for each VM UID. Before stopping a VM and again before acknowledging cleanup, the agent checks that the same UID is still terminating on this node. A delayed stop cannot clear the status or remove the suspend files of a new VM with the same name. During suspension, the agent checks the VM UID, node, phase and recorded process ID after capture and after stop. If an unrelated edit races the final status write, the agent retries that write without stopping the VM again.

Termination removes only that UID's disk directory after process teardown. A recorded live PID blocks cleanup. If a node disappears or the runtime never receives a terminal stop, the disk can remain on that node. This change provides no background reclamation or secure erasure.

## Named node-local snapshots

The runtime checks the VM UID before pausing it. The agent publishes `vm.state`, `vm.mem` and `vm.state.rootfs` together. An incomplete capture or an occupied destination fails without replacing an earlier capture. If publication succeeds but the status write fails, inspect the directory before retrying with a fresh snapshot name.

The agent's temporary directory (`TMPDIR`) and the destination must be on the same filesystem with support for atomic no-replace rename. The agent and runtime must see the staging and final paths at the same absolute locations. The default split deployment does not share `/tmp` or `/var/lib/imp/snapshots`. Verify storage visibility and access before relying on named captures. The shared suspend directory is a separate path.

The binding records a path, not a point-in-time disk image. Later writes can change the disk. OCI export includes only memory and machine state and cannot restore this private disk on another node.

## Before upgrading

Finish existing workloads and recover any required suspended state with the previous runtime before switching versions. Older shared writable disks and name-based suspend directories stay untouched. The new driver never adopts them or clones an older unbound snapshot. An ordinary cold start creates a fresh disk. Existing data needs separate recovery and retention planning.

This addresses the disk boundary for independently created VMs. Reassigning one live VM to multiple tenants, snapshot cloning and transferring disks between nodes remain unsupported.
