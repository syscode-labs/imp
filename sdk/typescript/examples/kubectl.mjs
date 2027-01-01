import { execFile } from 'node:child_process'
import { promisify } from 'node:util'

const kubectl = promisify(execFile)

// Pin all four named reads to the intended context, including the session Secret.
export function guestOptions(args, ca) {
  if (args.length !== 7 || args.some(value => !value?.trim()) || !Buffer.isBuffer(ca) || !ca.length) {
    throw new Error('Expected seven arguments and a gateway CA')
  }
  const [context, authority, namespace, name, vm, node, session] = args
  const allowed = new Set([
    `/apis/sandbox.imp.dev/v1alpha1/namespaces/${namespace}/impsandboxes/${name}`,
    `/apis/imp.dev/v1alpha1/namespaces/${namespace}/impvms/${vm}`,
    `/api/v1/nodes/${node}`,
    `/api/v1/namespaces/${namespace}/secrets/${session}`,
  ])

  async function get(path, signal) {
    if (!allowed.has(path)) throw new Error('Unexpected object path')
    try {
      const { stdout } = await kubectl('kubectl', [`--context=${context}`, 'get', '--raw', path], { signal })
      return JSON.parse(stdout)
    } catch {
      // Neither kubectl errors nor JSON parsing diagnostics may expose response bodies.
      signal.throwIfAborted()
      throw new Error('Cannot read the requested Kubernetes object')
    }
  }
  return { get, authority, namespace, name, ca, timeoutSeconds: 30 }
}
