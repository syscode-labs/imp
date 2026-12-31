export const sandbox = '/apis/sandbox.imp.dev/v1alpha1/namespaces/demo/impsandboxes/build'
export const vm = '/apis/imp.dev/v1alpha1/namespaces/demo/impvms/guest'
export const node = '/api/v1/nodes/worker'
export const session = '/api/v1/namespaces/demo/secrets/access'
export const target = { namespace: 'demo', name: 'build' }

export function fixture(signal?: AbortSignal) {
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
  async function get(path: string, received?: AbortSignal) {
    if (signal && received !== signal) throw new Error('Signal was not forwarded')
    reads.push(path)
    return objects[path as keyof typeof objects]
  }
  return { get, reads, box: objects[sandbox], machine: objects[vm], host: objects[node], secret: objects[session] }
}
