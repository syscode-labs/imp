import assert from 'node:assert/strict'
import test from 'node:test'
import { resolvePlacement } from './placement.ts'

const sandbox = '/apis/sandbox.imp.dev/v1alpha1/namespaces/demo/impsandboxes/build'
const vm = '/apis/imp.dev/v1alpha1/namespaces/demo/impvms/guest'
const node = '/api/v1/nodes/worker'
const session = '/api/v1/namespaces/demo/secrets/access'
const target = { namespace: 'demo', name: 'build' }
const signal = new AbortController().signal

function fixture() {
  const owner = { kind: 'ImpSandbox', apiVersion: 'sandbox.imp.dev/v1alpha1', name: 'build', uid: 'id1', controller: true }
  const ready = { type: 'Ready', status: 'True' }
  const objects = {
    [sandbox]: {
      metadata: { ...target, uid: 'id1' },
      status: { conditions: [ready], vmName: 'guest', sessionSecretRef: { name: 'access' } },
    },
    [vm]: {
      metadata: { namespace: 'demo', name: 'guest', ownerReferences: [{ ...owner }] },
      spec: { nodeName: 'worker' },
      status: { nodeName: 'worker', phase: 'Running', conditions: [ready, { type: 'NodeHealthy', status: 'True' }] },
    },
    [node]: {
      metadata: { name: 'worker' },
      status: { conditions: [ready], addresses: [{ type: 'ExternalIP', address: '192.0.2.1' }, { type: 'InternalIP', address: '2001:db8::1' }] },
    },
    [session]: {
      metadata: { namespace: 'demo', name: 'access', ownerReferences: [{ ...owner }] },
      data: { token: Buffer.from('synthetic').toString('base64') },
    },
  }
  const reads: string[] = []
  async function get(path: string, received: AbortSignal) {
    assert.equal(received, signal)
    reads.push(path)
    return objects[path as keyof typeof objects]
  }
  return { get, reads, box: objects[sandbox], machine: objects[vm], host: objects[node], secret: objects[session] }
}

test('reads only named objects, prefers InternalIP and refreshes placement and token', async () => {
  const f = fixture()
  const first = await resolvePlacement(f.get, target, signal)
  assert.deepEqual(f.reads, [sandbox, vm, node, session])
  assert.deepEqual(first, { namespace: 'demo', uid: 'id1', vmName: 'guest', ip: '2001:db8::1', token: 'synthetic' })
  f.host.status.addresses[1].address = '192.0.2.2'
  f.secret.data.token = Buffer.from('renewed').toString('base64')
  const renewed = await resolvePlacement(f.get, target, signal)
  assert.equal(renewed.ip, '192.0.2.2')
  assert.equal(renewed.token, 'renewed')
  assert.deepEqual(f.reads.slice(4), f.reads.slice(0, 4))
})

const bad: Record<string, (f: ReturnType<typeof fixture>) => void> = {
  'deleting sandbox': f => Object.assign(f.box.metadata, { deletionTimestamp: 'now' }),
  'sandbox UID missing': f => { f.box.metadata.uid = '' },
  'sandbox unready': f => { f.box.status.conditions = [] },
  'unsafe VM name': f => { f.box.status.vmName = '../other' },
  'VM outside namespace': f => { f.machine.metadata.namespace = 'other' },
  'stale VM controller': f => { f.machine.metadata.ownerReferences[0].uid = 'replaced' },
  'VM controller kind mismatch': f => { f.machine.metadata.ownerReferences[0].kind = 'Other' },
  'VM owner is not controller': f => { f.machine.metadata.ownerReferences[0].controller = false },
  'VM not running': f => { f.machine.status.phase = 'Suspended' },
  'VM unready': f => { f.machine.status.conditions.shift() },
  'unhealthy placement': f => { f.machine.status.conditions.pop() },
  'moved VM': f => { f.machine.spec.nodeName = 'elsewhere' },
  'wrong node': f => { f.host.metadata.name = 'other' },
  'node not ready': f => { f.host.status.conditions = [] },
  'network unavailable': f => { f.host.status.conditions.push({ type: 'NetworkUnavailable', status: 'True' }) },
  'only external address': f => { f.host.status.addresses.pop() },
  'non-IP address': f => { f.host.status.addresses[1].address = 'some.host' },
  'invalid session name': f => { f.box.status.sessionSecretRef.name = 'bad?query' },
}
for (const [reason, change] of Object.entries(bad)) {
  test(reason + ' prevents reading credentials', async () => {
    const f = fixture()
    change(f)
    await assert.rejects(resolvePlacement(f.get, target, signal))
    assert(!f.reads.some(path => path.includes('/secrets/')))
  })
}

const invalidSession: Record<string, (f: ReturnType<typeof fixture>) => void> = {
  'stale sandbox UID': f => { f.secret.metadata.ownerReferences[0].uid = 'different' },
  'other owner name': f => { f.secret.metadata.ownerReferences[0].name = 'other' },
  'wrong API group': f => { f.secret.metadata.ownerReferences[0].apiVersion = 'other/v1' },
  'foreign namespace': f => { f.secret.metadata.namespace = 'other' },
  'malformed token': f => { f.secret.data.token = 'invalid base64!' },
  'missing value': f => { f.secret.data.token = '' },
}
for (const [reason, change] of Object.entries(invalidSession)) {
  test('session rejected for ' + reason, async () => {
    const f = fixture()
    change(f)
    await assert.rejects(resolvePlacement(f.get, target, signal), (err: Error) => {
      assert.match(err.message, /session|secret/i)
      assert.doesNotMatch(err.message, /synthetic|invalid base64!/)
      if (f.secret.data.token) assert(!err.message.includes(f.secret.data.token))
      return true
    })
  })
}

test('invalid input and prior cancellation perform no reads', async () => {
  const f = fixture()
  await assert.rejects(resolvePlacement(f.get, { ...target, name: '..' }, signal))
  await assert.rejects(resolvePlacement(f.get, target, AbortSignal.abort()))
  assert.deepEqual(f.reads, [])
})
