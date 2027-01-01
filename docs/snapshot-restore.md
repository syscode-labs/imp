# Firecracker restore boundaries

A restore request must use the requested state or fail. A running process alone cannot prove guest continuity.

| Request | Memory and devices | Disk | Current boundary |
| --- | --- | --- | --- |
| Start with no snapshot | Fresh boot | Image-backed ext4 | No previous memory expected |
| Same-node resume | Load the current suspend directory and resume the saved VM | Reopen the original backing file | Requires the original device paths and contents |
| Named child for the same namespace and VM name | Load a successful node-local execution | Reopen the original backing file | Preview only. Matching names do not establish the original VM UID or disk identity |
| Missing, empty, non-regular or incomplete local artifacts | Reject before launch | No replacement boot | Keep the original artifacts for diagnosis |
| OCI digest without local files | Reject | No download or disk transfer | Registry publication alone does not enable restore |
| Different VM, warm-pool clone or migration target | Reject a different source name or namespace | No independent copy | Requires a separate device, identity and storage design |

The driver requires both `vm.state` and `vm.mem`. A resume with a missing suspend directory cannot use an older base snapshot. The SDK sends one load request with resume enabled. It must not attach a second VSOCK device to a restored VM. Existing guest connections can break across suspend. Reconnect before making a new request.

## Consistency and verification

Firecracker records memory and device state. The two artifacts do not include the bytes of the root disk. Keep the original backing file available, unchanged and exclusive to the guest. A shared path or a reused name cannot establish those conditions. This flow provides no general disk backup, point-in-time rollback, tenant-safe cloning or cross-node recovery. Do not delete the source on the strength of target process status.

The manual **E2E Tests** workflow accepts `restore_only=true`. On an isolated hosted KVM node the test records the guest boot ID in a tmpfs and on ext4, syncs the disk, requests suspend, waits for the suspended phase and requests resume. A new guest connection must read all three original values on the same node. This exercises a single guest and a synced disk. Packet delivery, shared storage and crash consistency require separate tests.

The hosted job repeats the cycle with new markers and temporarily moves the second memory file inside the disposable Kind node. The agent must reject that restore, retain the snapshot path and recover when the file returns. A new boot ID, first-cycle markers or another desired-state write would invalidate this check. This tests a missing local artifact on an intact node. Loss of the node or its backing disk remains outside the recovery contract.

### Network wake verification

Select `wake_review` to run the restore and network wake tests together on the checked-out revision. Selecting `restore_only` as well runs the restore test once. You can also select `gateway_guest` or `egress_only` to run those checks in separate jobs. The guest test waits for a sleeping target, makes one HTTP request from a caller with a cached neighbor, waits for suspension again and repeats with a fresh caller. It checks the cache before each attempt, the original boot ID in the response and the target’s request log. Both callers use the same image and must retain different disk markers. After another suspension, the test replaces only the agent pod on the disposable Kind node. It reconnects to the two callers and releases one HTTP request from each together. Each route must appear once in the original guest’s log. This counts completed application requests. It does not count internal restore attempts.

The test creates a profile for three guests on the disposable node. After a fourth suspension it reduces the limit to the two running callers, sends one HTTP request and checks that the target stays suspended with a pending request and no reported PID for more than one scheduler retry interval. It restores the third slot and requires the original response, boot ID and exactly one entry for that route. The test does not overwrite an existing node profile.

The wake test also repeats the missing-memory test with a one-slot limit. A rejected start must return to `Suspended` with a retry time. A different VM must then be able to start. The test returns the memory file while that VM occupies the slot, checks the original guest stays suspended for eight seconds, then suspends the occupant. The original guest must recover its second set of memory and disk markers without another request.

This measures a same-node primary IPv4 network. TCP can retransmit packets within a connection. A successful HTTP request does not imply delivery of the first packet, recovery of existing connections or availability through the sandbox gateway. A longer queue can exceed the client timeout.
