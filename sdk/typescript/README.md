# Imp TypeScript client preview

This private module exercises sandbox placement and streaming `Exec` from
the Imp source tree. It has no published package or supported cluster
quickstart. See the [gateway contract](../../docs/sandbox/gateway-api.md).

## Run the tests

Use Node.js 24 or newer, npm and OpenSSL with `req -addext` support. From
this directory run `npm ci --ignore-scripts` and `npm test`. Tests generate
types from the repository schema, check TypeScript, and use in-memory
Kubernetes objects and a local TLS server. No kubeconfig is needed.

## Client boundary

`exec` in `gateway.ts` takes the sandbox namespace and name, the trusted
gateway CA as a Buffer, its DNS authority, and an optional port (default
9443). Supply an authenticated `get(path, signal)` function that reads the
named Kubernetes object as JSON, rejects failed requests and honors the
abort signal. Bind it to one trusted API server. It needs individual reads
of the sandbox, VM, assigned Node and session Secret. It never needs to
list Secrets. Do not log responses or authorization metadata.

Pass a command vector, a synchronous `onOutput(channel, text)` callback
and optionally an AbortSignal and a timeout of 1–60 seconds (default 60).
The budget includes discovery. Each call checks placement and reads a
fresh session. It connects to the Node's InternalIP with TLS 1.3, verifies
the configured authority and closes the channel after the call.

A successful RPC returns the command's exit code, including nonzero
codes. The client rejects a missing final frame, output after exit and
RPC failures. Output can be partial. Inspect effects before retrying.
Aborting a call cannot undo a command that already ran.

Only streaming execution is exposed here. Generated bindings for other
methods are internal. The installed gateway still requires verified guest
socket access.
