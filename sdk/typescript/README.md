# Imp TypeScript client preview

This private source module covers the eleven [gateway RPCs](../../docs/sandbox/gateway-api.md).
It has no published package or supported cluster quickstart. The installed
gateway still requires verified guest socket access.

## Run the tests

Use Node.js 24 or newer, npm and OpenSSL with `req -addext` support. From
this directory run `npm ci --ignore-scripts` and `npm test`. Tests generate
types from the repository schema, check TypeScript, and use in-memory
Kubernetes objects and a local TLS server. No kubeconfig is needed.

## Client boundary

Each function in `gateway.ts` takes one options object. Include the sandbox
namespace and name, trusted gateway CA as a Buffer, DNS authority and
optional port (default 9443). Supply an authenticated `get(path, signal)`
function that reads the named Kubernetes object as JSON, rejects failed
requests and honors the abort signal. Bind it to one trusted API server.
It needs individual reads of the sandbox, VM, assigned Node and session
Secret. It never needs to list Secrets. Do not log responses or
authorization metadata.

Each call checks placement and reads a fresh session. It connects to the
Node's InternalIP with TLS 1.3, verifies the configured authority and
closes its channel when the operation ends. Set `signal` to abort a call.
The 1–60 second `timeoutSeconds` budget (default 60) includes discovery.
Aborting cannot undo changes already made. Inspect effects before retrying.

## Commands

- `exec` takes a command vector and synchronous `onOutput(channel, text)`
  callback. It returns the exit code after a final frame and successful RPC.
- `terminal` takes a command, `rows`, `cols`, `onOutput(buffer)` and
  `onReady(input)`. The input writer is available once the client sends
  the start request. This does not confirm guest launch. Use
  `input.write(buffer)` for 1–16,384 bytes or `input.resize(rows, cols)`
  for dimensions of 1–65,535. The client keeps input open until exit.
  Treat terminal output as untrusted bytes. It can contain control sequences.
- `runProcess` reports a live handle through `onStart(handle)`. Keep its
  promise pending while the command runs. `cancelProcess` takes that
  handle and independently checks the current session. Its success confirms
  acceptance. Await the original promise for `handle`, `exitCode` and
  `canceled`. There is no reattachment or captured output.

## Guest files

Use `path` on each operation. Make sure results belong to the expected
sandbox before using them.

- `readFile` returns a Buffer in `content`, the full `size` and a
  `truncated` flag. `writeFile` takes a Buffer, optional `append` and
  `mode`, and checks the byte count. Both use the 1 MiB unary limit.
- `listDir` returns entries and `stat` returns file metadata. The wire's
  64-bit sizes and modification times stay decimal strings. `remove`
  requires explicit `recursive: true` for recursive removal.
- `uploadFile` sends a Buffer in 64 KiB chunks and checks the receipt.
  The guest creates a new file only. `downloadFile` returns a Buffer
  after verifying every frame and successful completion. Both require
  a clean absolute path and keep the entire payload in client memory.
  Allow up to 64 MiB per transfer plus transport buffers.
