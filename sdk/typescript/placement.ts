import { isIP } from 'node:net'

export type Sandbox = { namespace: string, name: string }
// The caller supplies authenticated, read-only access to its Kubernetes API.
export type Get = (path: string, signal: AbortSignal) => Promise<unknown>

type Resource = {
  metadata?: {
    name?: string, namespace?: string, uid?: string, deletionTimestamp?: string,
    ownerReferences?: Array<{ apiVersion: string, kind: string, name: string, uid: string, controller?: boolean }>
  }
  spec?: { nodeName?: string }
  status?: {
    vmName?: string, nodeName?: string, phase?: string, sessionSecretRef?: { name?: string },
    conditions?: Array<{ type: string, status: string }>,
    addresses?: Array<{ type: string, address: string }>
  }
  data?: { token?: string }
}

function checkedName(value: unknown): string {
  if (typeof value !== 'string' || value.length > 253 ||
      !value.split('.').every(label => /^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?$/.test(label))) {
    throw new Error('Invalid Kubernetes resource name')
  }
  return value
}

function condition(obj: Resource, type: string) {
  return obj.status?.conditions?.some(c => c.type === type && c.status === 'True')
}

export async function resolvePlacement(get: Get, target: Sandbox, signal: AbortSignal) {
  const namespace = checkedName(target.namespace)
  const name = checkedName(target.name)
  async function read(collection: string, key: string, ns?: string): Promise<Resource> {
    signal.throwIfAborted()
    const obj = await get(collection + '/' + key, signal) as Resource
    signal.throwIfAborted()
    const meta = obj?.metadata
    if (!meta || meta.name !== key || meta.namespace !== ns || meta.deletionTimestamp) {
      throw new Error('Mismatched or deleting resource in ' + collection)
    }
    return obj
  }

  const box = await read('/apis/sandbox.imp.dev/v1alpha1/namespaces/' + namespace + '/impsandboxes', name, namespace)
  const uid = box.metadata?.uid
  if (!uid || !condition(box, 'Ready')) throw new Error('Sandbox is not ready')
  const vmName = checkedName(box.status?.vmName)
  const sessionName = checkedName(box.status?.sessionSecretRef?.name)

  function owned(obj: Resource) {
    const controllers = obj.metadata?.ownerReferences?.filter(ref => ref.controller === true)
    if (controllers?.length !== 1) return false
    const ref = controllers[0]
    return ref.kind === 'ImpSandbox' && ref.apiVersion === 'sandbox.imp.dev/v1alpha1' &&
      ref.uid === uid && ref.name === name
  }

  const vm = await read('/apis/imp.dev/v1alpha1/namespaces/' + namespace + '/impvms', vmName, namespace)
  const nodeName = checkedName(vm.spec?.nodeName)
  if (!owned(vm) || vm.status?.phase !== 'Running' || vm.status.nodeName !== nodeName ||
      !condition(vm, 'Ready') || !condition(vm, 'NodeHealthy')) {
    throw new Error('VM placement is not ready for this sandbox')
  }

  const node = await read('/api/v1/nodes', nodeName)
  const ip = node.status?.addresses?.find(a => a.type === 'InternalIP')?.address
  if (!condition(node, 'Ready') || condition(node, 'NetworkUnavailable') || !ip || !isIP(ip) || ip.includes('%')) {
    throw new Error('No ready internal gateway address')
  }

  const session = await read('/api/v1/namespaces/' + namespace + '/secrets', sessionName, namespace)
  const value = session.data?.token
  if (!owned(session) || typeof value !== 'string') throw new Error('Invalid sandbox session')
  const bytes = Buffer.from(value, 'base64')
  const token = bytes.toString('utf8')
  if (bytes.toString('base64') !== value || !/^[!-~]+$/.test(token)) throw new Error('Invalid session token')
  return { namespace, vmName, uid, ip, token }
}
