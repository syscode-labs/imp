import { isIP } from 'node:net'
import { createSecureContext } from 'node:tls'
import { fileURLToPath } from 'node:url'
import * as grpc from '@grpc/grpc-js'
import { loadSync } from '@grpc/proto-loader'
import type { ReadFileResponse__Output as FileData } from './.generated/sandboxgateway/ReadFileResponse'
import type { WriteFileResponse__Output as Receipt } from './.generated/sandboxgateway/WriteFileResponse'
import type { ListDirResponse__Output as Directory } from './.generated/sandboxgateway/ListDirResponse'
import type { StatResponse__Output as FileStat } from './.generated/sandboxgateway/StatResponse'
import type { ProtoGrpcType } from './.generated/gateway'
import { resolvePlacement, type Get, type Sandbox } from './placement.ts'

const schema = fileURLToPath(new URL('../../internal/proto/sandboxgateway/gateway.proto', import.meta.url))
const definition = loadSync(schema, { defaults: true, oneofs: true, longs: String })
const api = grpc.loadPackageDefinition(definition) as unknown as ProtoGrpcType
export const Gateway = api.sandboxgateway.SandboxGateway

export type GatewayOptions = Sandbox & {
  get: Get
  ca: Buffer
  authority: string
  port?: number
  timeoutSeconds?: number
  signal?: AbortSignal
}

type Call = Pick<grpc.ClientUnaryCall, 'cancel'>
type Session = {
  client: InstanceType<typeof Gateway>
  vm: { namespace: string, vmName: string }
  metadata: grpc.Metadata
  rpc: { deadline: number }
  track<T extends Call>(call: T): T
}

// Resolve once per RPC. Do not reuse a stale session or replay an ambiguous operation.
async function request<T>(options: GatewayOptions, send: (session: Session) => Promise<T>): Promise<T> {
  const { ca, authority, port = 9443, timeoutSeconds = 60 } = options
  if (!Buffer.isBuffer(ca) || !ca.length || !authority || isIP(authority) ||
      !/^[a-z0-9.-]+$/i.test(authority) || !Number.isInteger(port) || port < 1 || port > 65535) {
    throw new Error('A gateway CA, DNS authority and valid port are required')
  }
  if (!Number.isInteger(timeoutSeconds) || timeoutSeconds < 1 || timeoutSeconds > 60) {
    throw new Error('Expected a timeout of 1 to 60 seconds')
  }
  const deadline = Date.now() + timeoutSeconds * 1000
  const timeout = AbortSignal.timeout(timeoutSeconds * 1000)
  const { signal } = options
  const discovery = signal ? AbortSignal.any([signal, timeout]) : timeout
  const tls = createSecureContext({ ca, minVersion: 'TLSv1.3' })
  const creds = grpc.ChannelCredentials.createFromSecureContext(tls, { rejectUnauthorized: true })
  const { namespace, vmName, uid, ip, token } = await resolvePlacement(options.get, options, discovery)
  discovery.throwIfAborted()
  const metadata = new grpc.Metadata()
  metadata.set('authorization', 'Bearer ' + token)
  metadata.set('imp-sandbox-uid', uid)
  metadata.set('imp-sandbox-namespace', namespace)
  metadata.set('imp-sandbox-vm-name', vmName)
  const address = isIP(ip) === 6 ? '[' + ip + ']' : ip
  const client = new Gateway(address + ':' + port, creds, {
    'grpc.ssl_target_name_override': authority,
    'grpc.default_authority': authority,
    'grpc.enable_retries': 0,
    'grpc.enable_http_proxy': 0,
  })
  let active: Call | undefined
  const cancel = () => active?.cancel()
  // gRPC owns the deadline after dispatch. A second timer races it and
  // can report a timeout as a caller cancellation.
  signal?.addEventListener('abort', cancel, { once: true })
  try {
    const result = await send({
      client, vm: { namespace, vmName }, metadata, rpc: { deadline },
      track(call) {
        active = call
        return call
      },
    })
    signal?.throwIfAborted()
    return result
  } finally {
    signal?.removeEventListener('abort', cancel)
    client.close()
  }
}

type Command = GatewayOptions & { command: string[] }
export type ExecOptions = Command & {
  onOutput(channel: 'stdout' | 'stderr', text: string): void
}

async function readExit<T extends { final: boolean, exitCode: number }>(
  stream: AsyncIterable<T>, output: (frame: T) => void, signal?: AbortSignal,
) {
  let exit: number | undefined
  for await (const frame of stream) {
    signal?.throwIfAborted()
    if (exit !== undefined) throw new Error('Unexpected frame after exit')
    output(frame)
    if (frame.final) exit = frame.exitCode
  }
  if (exit === undefined) throw new Error('Missing command exit status')
  return exit
}

export async function exec(options: ExecOptions) {
  const { command, timeoutSeconds = 60 } = options
  if (!command[0]) throw new Error('Expected a command')
  return request(options, async ({ client, track, vm, metadata, rpc }) => {
    const call = track(client.exec({ vm, command, timeoutSeconds }, metadata, rpc))
    return readExit(call, frame => {
      if (frame.payload) options.onOutput(frame.payload, frame[frame.payload])
    }, options.signal)
  })
}

type FileOptions = GatewayOptions & { path: string }

function unary<T>(options: GatewayOptions, send: (session: Session, done: grpc.requestCallback<T>) => Call) {
  return request(options, session => new Promise<T>((resolve, reject) => {
    session.track(send(session, (error, value) => {
      if (error) reject(error)
      else if (value === undefined) reject(new Error('Missing gateway response'))
      else resolve(value)
    }))
  }))
}

export function readFile(options: FileOptions) {
  return unary<FileData>(options, ({ client, vm, metadata, rpc }, done) =>
    client.readFile({ vm, path: options.path }, metadata, rpc, done))
}

type Write = FileOptions & { content: Buffer }
export async function writeFile(options: Write & { append?: boolean, mode?: number }) {
  const { content, path, append, mode } = options
  if (content.length > (1 << 20)) throw new Error('Write exceeds 1 MiB')
  const receipt = await unary<Receipt>(options, ({ client, vm, metadata, rpc }, done) =>
    client.writeFile({ vm, path, content, append, mode }, metadata, rpc, done))
  return written(receipt, content.length)
}

export async function listDir(options: FileOptions) {
  const dir = await unary<Directory>(options, ({ client, vm, metadata, rpc }, done) =>
    client.listDir({ vm, path: options.path }, metadata, rpc, done))
  return dir.entries
}

export function stat(options: FileOptions) {
  return unary<FileStat>(options, ({ client, vm, metadata, rpc }, done) =>
    client.stat({ vm, path: options.path }, metadata, rpc, done))
}

export async function remove(options: FileOptions & { recursive?: boolean }) {
  await unary(options, ({ client, vm, metadata, rpc }, done) =>
    client.remove({ vm, path: options.path, recursive: options.recursive === true }, metadata, rpc, done))
}

function written(receipt: Receipt, expected: number) {
  if (receipt.bytesWritten !== String(expected)) throw new Error('Invalid file write receipt')
  return expected
}

const chunkSize = 64 << 10
const maxSize = 64 << 20

export async function uploadFile(options: Write) {
  const { path, content } = options
  const size = content.length
  if (size > maxSize) throw new Error('Upload exceeds 64 MiB')
  const receipt = await request(options, ({ client, vm, track, metadata, rpc }) =>
    new Promise<Receipt>((resolve, reject) => {
      let sent = 0
      let finished = false
      const call = track(client.uploadFile(metadata, rpc, (error, value) => {
        call.off('drain', pump)
        if (error) reject(error)
        else if (!value || !finished) reject(new Error('Missing upload receipt'))
        else resolve(value)
      }))
      function pump() {
        while (sent < size) {
          const part = content.subarray(sent, sent + chunkSize)
          sent += part.length
          if (!call.write({ content: part })) {
            call.once('drain', pump)
            return
          }
        }
        finished = true
        call.end()
      }
      call.write({ vm, path, size })
      pump()
    }))
  return written(receipt, size)
}

export async function downloadFile(options: FileOptions) {
  return request(options, async ({ client, vm, track, metadata, rpc }) => {
    const call = track(client.downloadFile({ vm, path: options.path }, metadata, rpc))
    let file: Buffer | undefined
    let received = 0
    for await (const part of call) {
      const size = Number(part.size)
      if (!Number.isSafeInteger(size) || size < 0 || size > maxSize || part.truncated ||
          (file && (size !== file.length || received === size)) ||
          part.content.length !== Math.min(chunkSize, size - received)) {
        throw new Error('Invalid download frame')
      }
      file ??= Buffer.alloc(size)
      received += part.content.copy(file, received)
    }
    if (!file || received !== file.length) throw new Error('Incomplete download')
    return file
  })
}

export async function runProcess(options: Command & { onStart(handle: string): void }) {
  const { command, timeoutSeconds = 60 } = options
  if (!command[0]) throw new Error('Expected a command')
  return request(options, async ({ client, track, vm, metadata, rpc }) => {
    const call = track(client.runProcess({ vm, command, timeoutSeconds }, metadata, rpc))
    let handle = ''
    let result: { handle: string, exitCode: number, canceled: boolean } | undefined
    for await (const event of call) {
      options.signal?.throwIfAborted()
      if (!handle) {
        if (!event.handle || event.final || event.exitCode || event.canceled) throw new Error('Invalid process start')
        handle = event.handle
        options.onStart(handle)
      } else {
        if (result || !event.final || event.handle !== handle) throw new Error('Invalid process exit')
        result = { handle, exitCode: event.exitCode, canceled: event.canceled }
      }
    }
    if (!result) throw new Error('Missing process exit')
    return result
  })
}

export async function cancelProcess(options: GatewayOptions & { handle: string }) {
  if (!options.handle) throw new Error('Expected a process handle')
  await unary(options, ({ client, vm, metadata, rpc }, done) =>
    client.cancelProcess({ vm, handle: options.handle }, metadata, rpc, done))
}

type TerminalInput = {
  write(input: Buffer): void
  resize(rows: number, cols: number): void
}

function dimensions(rows: number, cols: number) {
  if (![rows, cols].every(n => Number.isInteger(n) && n >= 1 && n <= 65535)) {
    throw new Error('Invalid terminal dimensions')
  }
  return { rows, cols }
}

export async function terminal(options: Command & {
  rows: number, cols: number, onReady(input: TerminalInput): void, onOutput(data: Buffer): void
}) {
  const initial = dimensions(options.rows, options.cols)
  if (!options.command[0]) throw new Error('Expected a command')
  return request(options, async ({ client, track, vm, metadata, rpc }) => {
    const call = track(client.terminal(metadata, rpc))
    let remaining = 1 << 20
    let frames = 4096
    let open = true
    function send(frame: { rows: number, cols: number } | { input: Buffer }) {
      if (!open || !frames) throw new Error('Terminal closed or input frame limit reached')
      --frames
      call.write(frame)
    }
    const result = readExit(call, frame => {
      if (frame.final === Boolean(frame.output.length)) throw new Error('Invalid terminal frame')
      if (frame.output.length) options.onOutput(frame.output)
    }, options.signal)
    try {
      call.write({ vm, command: options.command, ...initial })
      options.onReady({
        write(input) {
          if (!input.length || input.length > 16384 || input.length > remaining) throw new Error('Invalid terminal input')
          send({ input })
          remaining -= input.length
        },
        resize(rows, cols) { send(dimensions(rows, cols)) },
      })
      return await result
    } catch (err) {
      call.cancel()
      await result.catch(() => {})
      throw err
    } finally {
      open = false
    }
  })
}
