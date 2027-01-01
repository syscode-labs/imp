#!/bin/sh
set -eu

tmp=$(mktemp -d "$PWD/.pack-XXXXXX")
trap 'rm -rf "$tmp"' EXIT

# Give the consumer its own package boundary so Node cannot import this checkout by name.
echo '{"private":true}' > "$tmp/package.json"
pkg="$tmp/node_modules/@syscode-labs/imp-sandbox"
mkdir -p "$pkg"
npm pack --loglevel=error --pack-destination "$tmp"
tar -xzf "$tmp"/*.tgz -C "$pkg" --strip-components 1
cmp ../../internal/proto/sandboxgateway/gateway.proto "$pkg/dist/.generated/gateway.proto"
if find "$pkg" \( -name '*.test.*' -o -name 'fixture.*' \) | grep -q .; then
  echo "The SDK tarball contains test files" >&2
  exit 1
fi

cat > "$tmp/consumer.mts" <<'EOF'
import assert from 'node:assert/strict'
import * as sdk from '@syscode-labs/imp-sandbox'
import type { GatewayOptions } from '@syscode-labs/imp-sandbox'

const expected = new URL('./node_modules/@syscode-labs/imp-sandbox/dist/gateway.js', import.meta.url)
assert.equal(import.meta.resolve('@syscode-labs/imp-sandbox'), expected.href)
const methods = ['exec', 'listDir', 'stat', 'readFile', 'writeFile', 'uploadFile',
  'downloadFile', 'remove', 'terminal', 'runProcess', 'cancelProcess'] as const
assert.equal(Object.keys(sdk.Gateway.service).length, methods.length)
for (const method of methods) assert.equal(typeof sdk[method], 'function', method)
EOF

tsc --strict --module nodenext --target es2024 --noEmit "$tmp/consumer.mts"
node "$tmp/consumer.mts"
