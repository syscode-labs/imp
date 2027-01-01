import { readFileSync } from 'node:fs'
import { exec } from '@syscode-labs/imp-sandbox'
import { guestOptions } from './kubectl.mjs'

if (process.argv.length !== 9 || process.stdin.isTTY) {
  console.error('Usage: node quickstart.mjs CONTEXT DNS NAMESPACE SANDBOX VM NODE SESSION_NAME < ca.crt')
  process.exit(1)
}

try {
  const options = guestOptions(process.argv.slice(2), readFileSync(0))
  const out = { stdout: '', stderr: '' }
  const exit = await exec({
    ...options,
    command: ['/bin/echo', 'imp-ready'],
    onOutput(channel, text) { out[channel] += text },
  })
  if (exit !== 0 || out.stdout !== 'imp-ready\n' || out.stderr) throw new Error('Unexpected guest reply')
  console.log('imp-ready')
} catch {
  console.error('Quickstart failed. Check the context, object names, gateway certificate and guest readiness.')
  process.exitCode = 1
}
