# Sandbox Gateway API

Status: internal preview. Not a supported external API yet.

The Sandbox Gateway is the data-plane boundary for executing commands and
managing files in an `ImpSandbox` guest. It is implemented as a node-local
gRPC service that proxies requests to the guest agent over the host's VSOCK
socket.

This page records the current wire contract and its safety requirements.
The [TypeScript preview](../../sdk/typescript/README.md) is a private,
source-only module. The installed guest path still needs verification
before a supported SDK quickstart can be published.

## Release Status

The chart requires TLS 1.3 for the gateway. The controller and gateway derive
a separate guest credential bound to each sandbox. The caller authenticates
with a VM-scoped bearer token. Keep the host port on a trusted network.

The internal Go and TypeScript clients resolve placement. The TypeScript
preview covers all eleven RPCs. It takes an authenticated Kubernetes reader
and checks placement and session ownership on each call, including process
cancellation. It requires a trusted CA and DNS authority. File streams use
bounded in-memory Buffers in this client. A supported release still requires
execution against a chart-installed gateway and a real guest, plus a versioned
TypeScript SDK with a tested quickstart. The guestless Kind smoke test covers
transport, authorization and the handover between expiring credentials.

## Contract Source

The authoritative API definition is
[`internal/proto/sandboxgateway/gateway.proto`](../../internal/proto/sandboxgateway/gateway.proto).
Generated names, field numbers, and service paths come from that file. The
current service name is `sandboxgateway.SandboxGateway`.

The gateway implements native gRPC with server reflection and the standard
gRPC health service. It does **not** implement Connect RPC or a JSON/REST
surface today. Those are design proposals, not current behavior.

## Data Path

```
client -> node-local gRPC gateway -> /run/imp/sockets/<namespace>-<vm>.vsock -> guest agent
```

The gateway and runtime must agree on the socket directory. The chart
mounts `gateway.socketDir` read-only. Match it to the runtime setting
`FC_SOCK_DIR` if you override the default. The gateway negotiates a
Firecracker connection to guest port 10000 before starting gRPC.

The gateway must also be able to connect as its non-root user. In the
[hosted KVM check](https://github.com/syscode-labs/imp/actions/runs/52823146222/job/163513727910)
the VM booted but Linux denied access to the root-owned VSOCK socket.
Waiting longer for guest startup cannot resolve a socket access denial.
Do not grant access to the entire directory. It includes management sockets.

The chart targets nodes labeled `imp/enabled=true` by default. The
[internal client](../../internal/sandboxclient/client.go) reads a Ready
sandbox and the VM named by `status.vmName`. It checks the VM and session
Secret controller references against the sandbox UID, name and kind. A
running VM must have matching desired and observed node names and report
both `Ready=True` and `NodeHealthy=True`. The assigned Node must itself
report `Ready=True` and must not report `NetworkUnavailable=True`. These
checks apply when resolving the endpoint. Without an application probe,
VM readiness alone cannot prove that the guest service is accepting calls.
The client selects an InternalIP on that Node and uses the configured
gateway DNS authority for the TLS handshake. It accepts no external address
fallback.

The returned connection is lazy. Set RPC deadlines. Close the connection and
resolve again if placement changes. Do not replay an operation with unknown
side effects automatically.

## Gateway trust and rotation

An enabled chart gateway listens on port 9443 by default. Remove any stored
`gateway.tls.enabled=false` setting before upgrading. Check port overrides,
network policy and client trust. The standalone binary still supports
plaintext for isolated development. The chart and client require TLS.

The default issuer uses a dedicated cert-manager CA, independent of the
webhook. Its serving certificate covers `{{ fullname }}-gateway.<namespace>.svc`
and the corresponding `.cluster.local` name. The authority must match a DNS
SAN. Set `gateway.tls.certManager.issuerRef` for an existing issuer or
disable `gateway.tls.certManager.enabled` and provide a serving Secret via
`gateway.tls.secretName`.

Supply the client a trusted PEM bundle through operator-controlled
configuration. For a chart-generated CA, distribute only the public CA
certificate. Keep the CA and serving key Secrets private. When rotating a
CA, distribute both trust anchors first, renew the serving certificate,
roll the gateway pods and verify fresh connections before retiring the old
anchor. The server loads its key pair at startup. A renewed serving Secret
also requires a rolling restart. Monitor both expiry dates.

## Authentication And Authorization

Each sandbox controller mints a session token into the Secret named by
`ImpSandbox.status.sessionSecretRef`, in the sandbox's namespace. Kubernetes
RBAC controls who may read that Secret. Treat the bearer as opaque.
The controller signs sandbox UID, namespace, VM name, audience and expiry.
The gateway checks the signature, scope and deadline at the start of every
RPC. It verifies the bearer again before and after opening a guest session.
Expiration blocks a pending request. An operation already sent to the
guest can finish.

The default lifetime is 15 minutes. Set `gateway.sessionTTL` between `30s`
and `15m`. The controller renews after two thirds of the lifetime. With the
default settings a replacement is available after 10 minutes and the
previous bearer works until minute 15. Synchronize clocks on controller and
gateway nodes. Changing the configured lifetime affects newly issued tokens.

The internal client reads the Secret when constructing a connection. On
`Unauthenticated`, close it and resolve again to fetch the current bearer.
Do not automatically replay a command or a write. Deleting the Secret or
sandbox does not immediately revoke a copied credential. Rotating the
shared signing key affects all sandboxes and their guest credentials.

For upgrades, roll the controller and gateway together. Earlier releases
use a non-expiring token format that the updated gateway rejects. Clients
must reload the renewed Secret. Sessions may be unavailable while the
components use different formats.

Every gateway request requires exactly one value for each gRPC metadata key:

| Metadata key | Value |
| --- | --- |
| `authorization` | `Bearer <session-token>` |
| `imp-sandbox-uid` | `ImpSandbox.metadata.uid` |
| `imp-sandbox-namespace` | sandbox namespace |
| `imp-sandbox-vm-name` | backing VM name |

The gateway compares the authenticated scope with the
request's `VMRef` before opening a VSOCK connection. A valid token for one
sandbox cannot access a different sandbox, including one scheduled on the same
node.

Never log session tokens or attach them to URLs. Treat them as short-scope
bearer credentials and grant read access to the session Secret only to the
workload or principal operating that sandbox.

## RPC Reference

Every request contains `VMRef`:

```proto
message VMRef {
  string namespace = 1;
  string vm_name = 2;
}
```

| RPC | Type | Purpose |
| --- | --- | --- |
| `Exec` | Server streaming | Returns stdout and stderr as the command writes them. A completed command ends with `final=true` and `exit_code`. |
| `RunProcess` | Server streaming | Reports a background handle at launch and an exit result at completion. |
| `CancelProcess` | Unary | Requests cancellation of one active handle in the authorized guest. |
| `Terminal` | Bidirectional streaming | Runs one foreground PTY command with input and resize. |
| `ReadFile` | Unary | Reads a guest file, returning content, total size, and truncation state. |
| `WriteFile` | Unary | Writes or appends guest file content; returns bytes written. |
| `UploadFile` | Client streaming | Creates one new file in the guest. |
| `DownloadFile` | Server streaming | Returns one regular guest file in chunks. |
| `ListDir` | Unary | Lists one directory level. |
| `Stat` | Unary | Returns size, mode, type, and modification time. |
| `Remove` | Unary | Deletes a file or empty directory; `recursive=true` permits recursive removal. |

## Foreground command output

Upgrade the gateway and guest agent for incremental output. The gateway chooses
the guest RPC when it opens the session. Older guests still return buffered
output at exit. Older gateways can use the new guest's unary RPC.

Read frames until the final exit status. A frame can contain part of a line
or several lines. Each channel preserves its own order. A program that buffers
its own output must flush it before the client can see it.

The gateway never retries a dispatched command. On a stream error, output may
be partial and the command may already have changed state. Check the result
before running it again. On cancellation or timeout the updated Linux guest
signals the foreground process group. Processes that start a separate session
or leave the group can outlive it. `Exec` does not return a process handle.
Use [RunProcess](#background-process-handles) to cancel by handle.

## Background process handles

`RunProcess` runs a command while the caller does other work. Keep its
server stream open. The stream owns the command. The guest can track up
to 32 active handles across all its sessions. Upgrade both the gateway and
guest agent. Older peers can return `Unimplemented`.

1. Send an `ExecRequest` with the authorized `vm`, argument vector and
   optional `timeout_seconds`. Zero selects 60 seconds. Values outside
   0 through 60 are invalid. Guest setup uses the same time budget.
2. Read the first `ProcessEvent`. It contains an opaque `handle` and
   `final=false`. This confirms launch. The command has no terminal,
   stdin or captured output. Have it write results to a guest file if
   needed.
3. To stop the command, call `CancelProcess` with the same VM and handle.
   Another client with current authorization for that sandbox can do
   this too. The handle alone grants no access. A successful response
   acknowledges the request. Check the original stream for completion.
4. Require a second event with the same handle, `final=true`, and a
   successful RPC status. `exit_code` is the command status or `-1` for
   a signal. `canceled=true` records a cancellation accepted before
   retirement. The command may have completed concurrently.

The guest retires the handle after reaping the leader. A later cancellation
returns `NotFound`. There is no retained history or reattachment.
Caller cancellation, loss of the owning connection, guest session closure,
the earlier caller deadline or bearer expiry can stop the command without
delivering a final event. Inspect effects before retrying. The gateway
never automatically replays a launch.

The Linux guest stops the original process group on interruption and when
the leader exits. A process that starts a separate group or session may
outlive it. Do not use this preview to supervise detached services.

## Foreground terminal

`Terminal` runs one command on a Linux pseudo-terminal (PTY) over one
bidirectional stream. Upgrade both the gateway and guest agent. The guest
needs `/dev/ptmx` and a mounted devpts filesystem at `/dev/pts`. A missing
terminal can return `FailedPrecondition`. An older peer can return
`Unimplemented`. The gateway never retries the command as `Exec`.

1. Authenticate as for `Exec`. Set a deadline of 60 seconds or less before
   opening the stream. A shorter deadline allows for transport rounding.
   Send one `TerminalRequest` with `vm`, an argument vector in `command`,
   and nonzero `rows` and `cols` up to 65,535. Leave `input` empty.
2. Read continuously while writing. Send either nonempty `input` bytes or
   a new pair of dimensions in each later frame. Omit `vm` and `command`.
   The terminal controls echo and line discipline. A program reading a
   line usually needs a newline.
3. Treat `output` as bytes. The PTY combines stdout and stderr and can
   include carriage returns, escape sequences and non-UTF-8 data. Keep
   the sending side open until the response with `final=true`. Check
   `exit_code` and the final RPC status. A signal can produce exit code
   `-1`.

Closing the sending side hangs up the terminal. Cancellation, a lost
connection, the caller deadline, bearer expiry or guest session closure
can interrupt the command. The Linux guest stops the original process
group on interruption and after its leader exits. A program that starts a
separate process group or session can outlive it. Do not use this RPC to
manage background jobs. There is no reattachment or automatic replay.
Check any effects before running a command again.

The first frame shares the gateway's 32 waiting slots. The input limit is
16 KiB per frame and 1 MiB in total. At most 4,096 input and resize frames
may follow the start. Terminal output has its own 1 MiB limit. A limit
error can follow partial output.

## Unary file errors

Upgrade the guest agent to get consistent gRPC file errors. Older agents can
return `Unknown` for filesystem failures. Check the status code instead of
parsing the server message. A missing file or parent returns `NotFound`.
A write can create a file in an existing directory. Recursive removal of an
absent path still succeeds. Reading a directory as a file, listing a file as
a directory or removing a nonempty directory without recursion returns
`FailedPrecondition`. A protected directory cannot be removed under a
different spelling of its path.

## Streaming files

Upgrade both the gateway and guest agent to use these two methods. An older
peer can return `Unimplemented`. The gateway never retries a transfer as a
unary write. Send the usual sandbox metadata and set an RPC deadline of
60 seconds or less before opening either stream. A 30-second deadline
leaves room for transport rounding.

Use a clean absolute path inside the guest. The parent must already exist.
The streaming methods reject links, relative paths, `..`, duplicate
separators and paths in `/dev`, `/proc` or `/sys`. They use Linux
`openat2` to resolve the directory without following symbolic links.
They do not restrict what an authorized guest command can do.

### UploadFile

1. Send one `UploadFileRequest` with `vm`, `path` and the total byte count
   in `size`. Leave `content` empty.
2. Send only `content` in subsequent frames. Send 65,536 bytes per frame
   except for the last frame, which contains the remaining bytes. For a
   zero-byte file, skip this step.
3. Close the sending side and wait for `WriteFileResponse`. Require a
   successful status and `bytes_written` equal to the declared size.

The guest writes a private temporary file in the destination directory.
Only after the full stream arrives does it rename the file into place
with `RENAME_NOREPLACE`. An existing destination is preserved. This
operation creates a file with mode 0600 subject to the guest umask.
Cancellation before commit discards the temporary file. A guest crash can
leave a file named `.imp-upload-*`. If the response is lost, check the
destination before deciding whether to retry.

### DownloadFile

Send a `ReadFileRequest`. Each `ReadFileResponse` carries the total size,
a chunk of the same length as above and `truncated=false`. An empty file
returns one empty frame. Count the bytes and require a successful end of
stream. Discard partial data on any error. Read a stable regular file.
The guest holds the file open but does not snapshot concurrent changes.

## Limits And Timeouts

| Concern | Current behavior |
| --- | --- |
| Unary file payload | Reads return up to 1 MiB and set `truncated` for larger files. Larger writes return `ResourceExhausted`. |
| Guest setup | After checking identity and VM, each gateway waits up to 5 seconds for transport readiness and a guest session. An earlier caller deadline takes precedence. The connection wait also ends at bearer expiry. |
| Waiting requests | Up to 32 concurrent requests and 8 MiB total encoded protobuf size per gateway during setup. An upload or terminal waiting for its first frame occupies one slot. Guest setup charges the encoded size of the first request. These limits exclude active operations and gRPC transport buffers. |
| Exec timeout | `timeout_seconds` includes guest setup. The default and maximum are 60 seconds. Zero or out-of-range values use the maximum. An earlier caller deadline wins. |
| Exec output | 1 MiB of UTF-8 text across stdout and stderr combined. The updated guest enforces the limit while running. The gateway can check an older guest's output only after execution. |
| Background processes | Up to 32 active handles per guest. A command can run for up to 60 seconds including setup. Keep its owner stream open. |
| Terminal | One stream per command. A deadline of at most 60 seconds is required. See [foreground terminal](#foreground-terminal) for input, resize and output limits. |
| File transfer | 64 MiB per stream, 64 KiB per chunk. A caller deadline of at most 60 seconds is required. |
| Paths | The guest agent enforces file-operation behavior. The gateway mounts the host socket directory read-only. |

## Errors And Retries

The gateway retries a VSOCK handshake while a guest boots. If the bearer
expires before HTTP/2 is ready, the gateway frees the waiting capacity
and returns `Unauthenticated`. If the guest returns a session ID after
expiry, the gateway attempts to close it and skips the operation.
An updated guest agent also retires sessions when it detects that their
gateway connection closed, even if the gateway never received the session
ID. Reconnecting requires a fresh session. A stalled connection can remain
open until the transport detects a disconnect.
A wait cannot start a suspended VM. The gateway never retries a command
or file operation after dispatch.
Check whether a write or command ran before deciding to retry.

| Code | Meaning | Caller action |
| --- | --- | --- |
| `Unauthenticated` | Missing, invalid or expired bearer metadata. | Refresh credentials and verify all metadata values. |
| `PermissionDenied` | The VM is outside the authenticated sandbox or the guest denied the path. | Check the target and path before retrying. |
| `InvalidArgument` | Missing VM identity, command, or other malformed request data. | Correct the request. |
| `Unavailable` | The socket is missing or guest transport is unavailable. | Re-resolve placement. Retry only safe operations with bounded backoff. |
| `FailedPrecondition` | The gateway lacks socket access, the guest rejected setup or a file operation is incompatible with the target. | Check access, setup and the target file type. |
| `ResourceExhausted` | The guest filesystem, gateway queue or guest process limit is full, a unary write exceeds 1 MiB, a stream exceeds 64 MiB or command output exceeds 1 MiB. | Back off on overload. Reduce file size or command output. Check command effects before retrying. |
| `NotFound` | No active process matches the handle or a file path is missing. | Check the original stream or verify the path. |
| `AlreadyExists` | The upload destination exists. | Check its contents before choosing another path. |
| `Canceled` | The caller canceled or closed terminal input. | Inspect the result before restarting. |
| `Unimplemented` | A peer lacks the requested RPC. | Upgrade both peers. |
| `DataLoss` | A file stream was incomplete, output contained invalid UTF-8 or the guest stream ended without an exit status. | Treat the result as incomplete. Check command effects before retrying. |
| `DeadlineExceeded` | The caller, setup or execution deadline expired. | Determine whether the operation may have completed before retrying. |

Reference: [gRPC status codes](https://grpc.io/docs/guides/status-codes/).

## Kubernetes Prerequisites

The internal client needs individual Kubernetes GET permissions for these objects.

1. The target `ImpSandbox`, to read its UID and `status.sessionSecretRef`.
2. The referenced Secret's `data.token` in the same namespace.
3. The backing `ImpVM`, to resolve its node placement.
4. The assigned Node, a cluster-scoped resource, to read its InternalIP.

Grant these permissions narrowly by namespace and resource name where your RBAC
model permits it. A client must never receive cluster-wide Secret list access
solely to operate a sandbox.

## Support And Compatibility

The proto package is internal and may change without compatibility guarantees
until an SDK release declares a versioned public surface. The following are
not available in this preview:

- Published TypeScript or Go SDK packages.
- Public ingress, browser access, REST, JSON, or Connect RPC.
- Detached jobs, reattachment or process history.
- Resumable transfers or streaming overwrites.
- Automatic trust distribution, key reload or mutual TLS.

When the SDK is released, this page will define its supported version range,
deprecation policy, migration notes, and runnable examples.
