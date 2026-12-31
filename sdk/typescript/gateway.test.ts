import { execFileSync } from 'node:child_process'
import { mkdtempSync, readFileSync, rmSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import assert from 'node:assert/strict'
import { after, before, test } from 'node:test'
import * as grpc from '@grpc/grpc-js'
import type { SandboxGatewayHandlers } from './.generated/sandboxgateway/SandboxGateway'
import { exec, Gateway } from './gateway.ts'

const dir = mkdtempSync(join(tmpdir(), 'imp-client-'))
const server = new grpc.Server()
const authority = 'gateway.test'
let ca: Buffer
let port: number
let started = 0
let serve: SandboxGatewayHandlers['Exec']

before(async () => {
  execFileSync('openssl', ['req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-days', '1',
    '-subj', '/CN=' + authority, '-addext', 'subjectAltName=DNS:' + authority,
    '-keyout', 'key.pem', '-out', 'cert.pem'], { cwd: dir, stdio: 'ignore' })
  ca = readFileSync(join(dir, 'cert.pem'))
  const tls = grpc.ServerCredentials.createSsl(null, [{
    private_key: readFileSync(join(dir, 'key.pem')), cert_chain: ca,
  }], false)
  server.addService(Gateway.service, {
    Exec(call: Parameters<typeof serve>[0]) {
      started++
      serve(call)
    },
  })
  port = await new Promise<number>((resolve, reject) => {
    server.bindAsync('127.0.0.1:0', tls, (err, n) => err ? reject(err) : resolve(n))
  })
})
after(() => {
  server.forceShutdown()
  rmSync(dir, { recursive: true, force: true })
})

function options() {
  const ready = { type: 'Ready', status: 'True' }
  const ownerReferences = [{ apiVersion: 'sandbox.imp.dev/v1alpha1', kind: 'ImpSandbox', name: 'box', uid: 'id', controller: true }]
  const namespace = 'test'
  const get = async (path: string) => {
    switch (path.split('/').pop()) {
      case 'box': return {
        metadata: { namespace, name: 'box', uid: 'id' },
        status: { conditions: [ready], vmName: 'vm', sessionSecretRef: { name: 'session' } },
      }
      case 'vm': return {
        metadata: { namespace, name: 'vm', ownerReferences },
        spec: { nodeName: 'worker' },
        status: { nodeName: 'worker', phase: 'Running', conditions: [ready, { type: 'NodeHealthy', status: 'True' }] },
      }
      case 'worker': return {
        metadata: { name: 'worker' },
        status: { conditions: [ready], addresses: [{ type: 'InternalIP', address: '127.0.0.1' }] },
      }
      case 'session': return {
        metadata: { namespace, name: 'session', ownerReferences },
        data: { token: Buffer.from('fixture').toString('base64') },
      }
      default: throw new Error('Unexpected API read')
    }
  }
  return { get, namespace, name: 'box', ca, authority, port, command: ['test'], timeoutSeconds: 5, onOutput() {} }
}

test('streamed output releases the command before exit', async () => {
  let release: () => void
  serve = call => {
    assert.deepEqual(call.request.vm, { namespace: 'test', vmName: 'vm' })
    assert.deepEqual(call.request.command, ['test'])
    assert.equal(call.request.timeoutSeconds, 5)
    assert.deepEqual(call.metadata.get('authorization'), ['Bearer fixture'])
    assert.deepEqual(call.metadata.get('imp-sandbox-uid'), ['id'])
    assert.deepEqual(call.metadata.get('imp-sandbox-namespace'), ['test'])
    assert.deepEqual(call.metadata.get('imp-sandbox-vm-name'), ['vm'])
    release = () => {
      call.write({ stderr: 'warning' })
      call.write({ final: true, exitCode: 7 })
      call.end()
    }
    call.write({ stdout: 'ready' })
  }
  const received: string[] = []
  const code = await exec({ ...options(), onOutput(channel, text) {
    received.push(channel + ':' + text)
    if (text === 'ready') release()
  } })
  assert.equal(code, 7)
  assert.deepEqual(received, ['stdout:ready', 'stderr:warning'])
})

test('rejects wrong TLS authority and missing trust before dispatch', async () => {
  const initial = started
  await assert.rejects(exec({ ...options(), authority: 'other.test' }), { code: grpc.status.UNAVAILABLE })
  await assert.rejects(exec({ ...options(), ca: Buffer.alloc(0) }))
  assert.equal(started, initial)
})

test('lost exit and late RPC errors never replay the command', async () => {
  const initial = started
  serve = call => {
    call.write({ stdout: 'partial' })
    call.end()
  }
  await assert.rejects(exec(options()), /exit/)
  serve = call => {
    call.write({ final: true })
    call.emit('error', { code: grpc.status.UNAVAILABLE, details: 'lost reply' })
  }
  await assert.rejects(exec(options()), { code: grpc.status.UNAVAILABLE })
  assert.equal(started, initial + 2)
})

test('the RPC deadline expires without a retry', async () => {
  const initial = started
  serve = () => {}
  await assert.rejects(exec({ ...options(), timeoutSeconds: 1 }), { code: grpc.status.DEADLINE_EXCEEDED })
  assert.equal(started, initial + 1)
})

test('invalid options fail before any API call', async () => {
  let reads = 0
  const base = { ...options(), get: async () => { ++reads } }
  for (const change of [
    { ca: Buffer.alloc(0) }, { authority: '127.0.0.1' }, { port: 65536 },
    { command: [] }, { timeoutSeconds: 61 }, { timeoutSeconds: 0 },
  ]) await assert.rejects(exec({ ...base, ...change }))
  assert.equal(reads, 0)
})

test('cancellation during lookup prevents dispatch', async () => {
  const initial = started
  const stop = new AbortController()
  const base = options()
  await assert.rejects(exec({ ...base, signal: stop.signal, async get(path) {
    stop.abort()
    return base.get(path)
  } }), { name: 'AbortError' })
  assert.equal(started, initial)
})

test('rejects output after the final frame', async () => {
  serve = call => {
    call.write({ final: true, exitCode: 0 })
    call.write({ stdout: 'late' })
    call.end()
  }
  await assert.rejects(exec(options()), /after exit/)
})

test('cancel from an output handler reaches the server', { timeout: 5000 }, async () => {
  const stop = new AbortController()
  const canceled = Promise.withResolvers<void>()
  serve = call => {
    call.on('cancelled', () => canceled.resolve())
    call.write({ stdout: 'ready' })
  }
  await assert.rejects(exec({ ...options(), signal: stop.signal, onOutput: () => stop.abort() }))
  await canceled.promise
})
