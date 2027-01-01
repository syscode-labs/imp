// Install the packed SDK next to this test, outside the source checkout.
import assert from 'node:assert/strict'
import { execFileSync } from 'node:child_process'
import { randomUUID } from 'node:crypto'
import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { guestOptions } from './kubectl.mjs'
import { status } from '@grpc/grpc-js'
import * as sdk from '@syscode-labs/imp-sandbox'

const [authority, namespace, name] = process.argv.slice(2)
assert.equal(namespace, 'default')
assert.equal(name, 'gateway-guest')
const args = ['kind-imp-e2e', authority, namespace, name, name, 'imp-e2e-control-plane', name + '-session']
const ca = readFileSync(0)
const quickstart = fileURLToPath(new URL('./quickstart.mjs', import.meta.url))
const marker = execFileSync(process.execPath, [quickstart, ...args], {
  input: ca, encoding: 'utf8', stdio: 'pipe', timeout: 35_000,
})
assert.equal(marker, 'imp-ready\n')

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

await exercise(guestOptions(args, ca))
process.stdout.write('ok')
