// Install the packed SDK next to this test, outside the source checkout.
import assert from 'node:assert/strict'
import { execFile } from 'node:child_process'
import { randomUUID } from 'node:crypto'
import { readFileSync } from 'node:fs'
import { promisify } from 'node:util'
import { status } from '@grpc/grpc-js'
import * as sdk from '@syscode-labs/imp-sandbox'

const [authority, namespace, name] = process.argv.slice(2)
const kubectl = promisify(execFile)
const sessionPath = '/api/v1/namespaces/default/secrets/gateway-guest-session'
const allowed = new Set([
  '/apis/sandbox.imp.dev/v1alpha1/namespaces/default/impsandboxes/gateway-guest',
  '/apis/imp.dev/v1alpha1/namespaces/default/impvms/gateway-guest',
  '/api/v1/nodes/imp-e2e-control-plane',
  sessionPath,
])

// Hand the client only the four named reads from this disposable fixture.
async function get(path, signal) {
  assert(allowed.has(path))
  const { stdout } = await kubectl('kubectl', ['--context=kind-imp-e2e', 'get', '--raw', path], { signal })
  return JSON.parse(stdout)
}

// Preserve the owner metadata so discovery reaches the gateway with an invalid bearer.
async function invalidSession(path, signal) {
  const obj = await get(path, signal)
  if (path !== sessionPath) return obj
  return { ...obj, data: { token: Buffer.from('invalid').toString('base64') } }
}

async function exercise(base) {
  const out = { stdout: '', stderr: '' }
  const exit = await sdk.exec({
    ...base,
    command: ['/bin/sh', '-c', 'printf BEFORE && printf DIAG >&2 && exit 7'],
    onOutput(channel, text) { out[channel] += text },
  })
  assert.equal(exit, 7)
  assert.deepEqual(out, { stdout: 'BEFORE', stderr: 'DIAG' })

  const file = 'imp-' + randomUUID()
  const opts = { ...base, path: '/tmp/' + file }
  const bytes = Buffer.from('fixture bytes')
  assert.equal(await sdk.writeFile({ ...opts, content: bytes }), bytes.length)
  assert.deepEqual((await sdk.readFile(opts)).content, bytes)
  await assert.rejects(sdk.stat({ ...opts, get: invalidSession }), { code: status.UNAUTHENTICATED })
  assert.equal((await sdk.stat(opts)).size, String(bytes.length))
  const listing = await sdk.listDir({ ...base, path: '/tmp' })
  assert(listing.some(entry => entry.name === file))
  await sdk.remove(opts)
  await assert.rejects(sdk.stat(opts), { code: status.NOT_FOUND })

  const content = Buffer.alloc((1 << 20) + 1)
  for (let i = 0; i < content.length; i++) content[i] = i % 251
  assert.equal(await sdk.uploadFile({ ...opts, content }), content.length)
  await assert.rejects(sdk.uploadFile({ ...opts, content: bytes }), { code: status.ALREADY_EXISTS })
  assert(content.equals(await sdk.downloadFile(opts)))
  await sdk.remove(opts)

  let output = ''
  const code = await sdk.terminal({
    ...base, rows: 40, cols: 100,
    command: ['/bin/sh', '-ec', 'read -r text; stty size; echo "saw:$text"'],
    onReady(input) {
      input.resize(24, 80)
      input.write(Buffer.from('ready\n'))
    },
    onOutput(chunk) { output += chunk.toString() },
  })
  assert.equal(code, 0)
  assert(output.includes('24 80') && output.includes('saw:ready'))

  const started = Promise.withResolvers()
  const finished = sdk.runProcess({ ...base, command: ['/bin/sleep', '60'], onStart: started.resolve })
  const handle = await Promise.race([started.promise, finished])
  assert.equal(typeof handle, 'string')
  await sdk.cancelProcess({ ...base, handle })
  assert.deepEqual(await finished, { handle, canceled: true, exitCode: -1 })
  await assert.rejects(sdk.cancelProcess({ ...base, handle }), { code: status.NOT_FOUND })
}

await exercise({ get, namespace, name, authority, ca: readFileSync(0), timeoutSeconds: 30 })
process.stdout.write('ok')
