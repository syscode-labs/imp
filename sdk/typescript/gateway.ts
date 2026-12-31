import { isIP } from 'node:net'
import { createSecureContext } from 'node:tls'
import { fileURLToPath } from 'node:url'
import * as grpc from '@grpc/grpc-js'
import { loadSync } from '@grpc/proto-loader'
import type { ProtoGrpcType } from './.generated/gateway'
import { resolvePlacement, type Get, type Sandbox } from './placement.ts'

const schema = fileURLToPath(new URL('../../internal/proto/sandboxgateway/gateway.proto', import.meta.url))
const definition = loadSync(schema, { defaults: true, oneofs: true, longs: String })
const api = grpc.loadPackageDefinition(definition) as unknown as ProtoGrpcType
export const Gateway = api.sandboxgateway.SandboxGateway

export type ExecOptions = Sandbox & {
  get: Get
  ca: Buffer
  authority: string
  port?: number
  command: string[]
  timeoutSeconds?: number
  signal?: AbortSignal
  onOutput(channel: 'stdout' | 'stderr', text: string): void
}

// Resolve and authorize once per command. Never replay an ambiguous launch.
export async function exec(options: ExecOptions): Promise<number> {
  const { ca, authority, port = 9443, command, timeoutSeconds = 60 } = options
  if (!Buffer.isBuffer(ca) || !ca.length || !authority || isIP(authority) ||
      !/^[a-z0-9.-]+$/i.test(authority) || !Number.isInteger(port) || port < 1 || port > 65535) {
    throw new Error('A gateway CA, DNS authority and valid port are required')
  }
  if (!command[0] || !Number.isInteger(timeoutSeconds) || timeoutSeconds < 1 || timeoutSeconds > 60) {
    throw new Error('Expected a command and a timeout of 1 to 60 seconds')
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
  try {
    const call = client.exec({ vm: { namespace, vmName }, command, timeoutSeconds }, metadata, { deadline })
    const cancel = () => call.cancel()
    // gRPC owns the deadline after dispatch. A second timer races it and
    // can report a timeout as a caller cancellation.
    signal?.addEventListener('abort', cancel, { once: true })
    try {
      let exit: number | undefined
      for await (const frame of call) {
        signal?.throwIfAborted()
        if (exit !== undefined) throw new Error('Unexpected frame after exit')
        if (frame.payload) options.onOutput(frame.payload, frame[frame.payload])
        if (frame.final) exit = frame.exitCode
      }
      signal?.throwIfAborted()
      if (exit === undefined) throw new Error('Missing command exit status')
      return exit
    } finally {
      signal?.removeEventListener('abort', cancel)
    }
  } finally {
    client.close()
  }
}
