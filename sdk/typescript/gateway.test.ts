import { execFileSync } from 'node:child_process'
import { mkdtempSync, readFileSync, rmSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import assert from 'node:assert/strict'
import { after, before, test } from 'node:test'
import * as grpc from '@grpc/grpc-js'
import type { SandboxGatewayHandlers } from './.generated/sandboxgateway/SandboxGateway'
import { fixture, target } from './fixture.ts'
import {
  exec, Gateway, readFile, writeFile, listDir, stat, remove, uploadFile, downloadFile,
  terminal, runProcess, cancelProcess,
} from './gateway.ts'

const dir = mkdtempSync(join(tmpdir(), 'imp-client-'))
const server = new grpc.Server()
const authority = 'gateway.test'
let ca: Buffer
let port: number
let started = 0
let serve: SandboxGatewayHandlers['Exec']
let download: SandboxGatewayHandlers['DownloadFile']
let upload: SandboxGatewayHandlers['UploadFile']
let run: SandboxGatewayHandlers['RunProcess']
let pty: SandboxGatewayHandlers['Terminal']

before(async () => {
  execFileSync('openssl', ['req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-days', '1',
    '-subj', '/CN=' + authority, '-addext', 'subjectAltName=DNS:' + authority,
    '-keyout', 'key.pem', '-out', 'cert.pem'], { cwd: dir, stdio: 'ignore' })
  ca = readFileSync(join(dir, 'cert.pem'))
  const tls = grpc.ServerCredentials.createSsl(null, [{
    private_key: readFileSync(join(dir, 'key.pem')), cert_chain: ca,
  }], false)
  const handlers: SandboxGatewayHandlers = {
    ReadFile: (call, reply) => reply(null, { content: Buffer.from([255]), size: '4294967300', truncated: true }),
    WriteFile: (call, reply) => reply(null, { bytesWritten: call.request.content.length }),
    ListDir: (call, reply) => reply(null, { entries: [{ name: 'leaf', size: '24' }] }),
    Stat: (call, reply) => reply(null, { size: '9223372036854775807' }),
    Remove(call, reply) {
      assert.equal(call.request.recursive, false)
      reply(null, {})
    },
    DownloadFile: call => download(call),
    UploadFile: (call, reply) => upload(call, reply),
    RunProcess: call => run(call),
    CancelProcess(call, reply) {
      assert.equal(call.request.handle, 'handle')
      reply(null, {})
    },
    Terminal: call => pty(call),
    Exec(call: Parameters<typeof serve>[0]) {
      started++
      serve(call)
    },
  }
  server.addService(Gateway.service, handlers)
  port = await new Promise<number>((resolve, reject) => {
    server.bindAsync('127.0.0.1:0', tls, (err, n) => err ? reject(err) : resolve(n))
  })
})
after(() => {
  server.forceShutdown()
  rmSync(dir, { recursive: true, force: true })
})

function options() {
  const { get, host } = fixture()
  host.status.addresses[1].address = '127.0.0.1'
  return { get, ...target, ca, authority, port, command: ['test'], timeoutSeconds: 5, onOutput() {} }
}

test('streamed output releases the command before exit', async () => {
  let release: () => void
  serve = call => {
    assert.deepEqual(call.request.vm, { namespace: 'demo', vmName: 'guest' })
    assert.deepEqual(call.request.command, ['test'])
    assert.equal(call.request.timeoutSeconds, 5)
    assert.deepEqual(call.metadata.get('authorization'), ['Bearer synthetic'])
    assert.deepEqual(call.metadata.get('imp-sandbox-uid'), ['id1'])
    assert.deepEqual(call.metadata.get('imp-sandbox-namespace'), ['demo'])
    assert.deepEqual(call.metadata.get('imp-sandbox-vm-name'), ['guest'])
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

test('unary files preserve truncation and exact sizes, and removal is nonrecursive by default', async () => {
  const opts = { ...options(), path: '/tmp/file' }
  const file = await readFile(opts)
  assert(file.truncated)
  assert.equal(file.size, '4294967300')
  assert.deepEqual(file.content, Buffer.from([255]))
  assert.equal(await writeFile({ ...opts, content: Buffer.from([0, 255]) }), 2)
  assert.equal((await listDir(opts))[0].name, 'leaf')
  assert.equal((await stat(opts)).size, '9223372036854775807')
  await remove(opts)
})

test('upload uses one header, complete chunks and an exact receipt', async () => {
  const content = Buffer.alloc(20 * 65536 + 1, 253)
  const opts = { ...options(), path: '/tmp/upload', content }
  upload = (call, reply) => {
    const frames: Buffer[] = []
    let header = false
    call.on('data', part => {
      if (!header) {
        assert.equal(part.path, opts.path)
        assert.equal(part.size, String(content.length))
        assert.equal(part.content.length, 0)
        header = true
      } else frames.push(part.content)
    })
    call.on('end', () => {
      assert.equal(frames.length, 21)
      assert(frames.slice(0, -1).every(p => p.length === 65536))
      assert.equal(frames.at(-1)?.length, 1)
      assert.deepEqual(Buffer.concat(frames), content)
      reply(null, { bytesWritten: content.length })
    })
  }
  assert.equal(await uploadFile(opts), content.length)
  upload = (call, reply) => {
    call.resume()
    call.on('end', () => reply(null, { bytesWritten: 1 }))
  }
  await assert.rejects(uploadFile({ ...opts, content: Buffer.alloc(0) }), /receipt/)
})

test('early upload refusal rejects without waiting for drain or retrying', async () => {
  let attempts = 0
  upload = (call, reply) => {
    attempts++
    reply({ code: grpc.status.ALREADY_EXISTS, details: 'exists' })
  }
  await assert.rejects(uploadFile({ ...options(), path: '/tmp/exists', content: Buffer.alloc(4 << 20) }),
    { code: grpc.status.ALREADY_EXISTS })
  assert.equal(attempts, 1)
})

test('download validates every chunk and requires an empty file frame', async () => {
  const opts = { ...options(), path: '/tmp/download' }
  const chunk = Buffer.alloc(65536, 128)
  download = call => {
    call.write({ size: 65537, content: chunk })
    call.write({ size: 65537, content: Buffer.from([255]) })
    call.end()
  }
  assert.deepEqual(await downloadFile(opts), Buffer.concat([chunk, Buffer.from([255])]))
  download = call => {
    call.write({ size: 0 })
    call.end()
  }
  assert.equal((await downloadFile(opts)).length, 0)
  for (const frames of [
    [], [{ size: 0 }, { size: 0 }], [{ size: -1 }], [{ size: (64 << 20) + 1 }],
    [{ size: 65537, content: chunk }], [{ size: 4, content: Buffer.alloc(2) }],
    [{ size: 1, content: Buffer.alloc(1), truncated: true }],
    [{ size: 65537, content: chunk }, { size: 65536, content: Buffer.alloc(1) }],
  ]) {
    download = call => {
      for (const frame of frames) call.write(frame)
      call.end()
    }
    await assert.rejects(downloadFile(opts), /download/)
  }
})

test('a process requires start, matching exit and successful completion', async () => {
  const handles: string[] = []
  const opts = { ...options(), onStart(handle: string) { handles.push(handle) } }
  run = call => {
    call.write({ handle: 'handle' })
    call.write({ handle: 'handle', final: true, exitCode: 8 })
    call.end()
  }
  assert.deepEqual(await runProcess(opts), { handle: 'handle', exitCode: 8, canceled: false })
  assert.deepEqual(handles, ['handle'])
  await cancelProcess({ ...options(), handle: 'handle' })
  for (const frames of [[], [{}], [{ handle: 'a' }], [{ handle: 'a', final: true }],
    [{ handle: 'a' }, { handle: 'b', final: true }]]) {
    run = call => {
      for (const frame of frames) call.write(frame)
      call.end()
    }
    await assert.rejects(runProcess(opts), /process/)
  }
})

test('terminal stays open through input, resize and byte output', async () => {
  const messages: Buffer[] = []
  pty = call => {
    let i = 0
    call.on('data', frame => {
      if (++i === 1) {
        assert.equal(frame.vm?.vmName, 'guest')
        assert.equal(frame.rows, 24)
        assert.equal(frame.cols, 80)
      }
      if (i === 2) assert.equal(frame.rows, 32)
      if (i === 3) {
        assert.equal(frame.input.toString(), 'line\n')
        call.write({ output: Buffer.from([0, 255]) })
        call.write({ final: true, exitCode: 3 })
        call.end()
      }
    })
  }
  const code = await terminal({ ...options(), rows: 24, cols: 80,
    onReady(term) {
      term.resize(32, 120)
      term.write(Buffer.from('line\n'))
    },
    onOutput(data) { messages.push(data) },
  })
  assert.deepEqual(messages, [Buffer.from([0, 255])])
  assert.equal(code, 3)
})

test('invalid local operations are rejected without reading a session', async () => {
  let reads = 0
  const opts = { ...options(), path: '/file', get: async () => { reads++ } }
  await assert.rejects(writeFile({ ...opts, content: Buffer.alloc((1 << 20) + 1) }), /1 MiB/)
  await assert.rejects(uploadFile({ ...opts, content: Buffer.alloc((64 << 20) + 1) }), /64 MiB/)
  await assert.rejects(cancelProcess({ ...opts, handle: '' }), /handle/)
  await assert.rejects(runProcess({ ...opts, command: [], onStart() {} }), /command/)
  await assert.rejects(terminal({ ...opts, rows: 0, cols: 80, onReady() {} }), /dimensions/)
  assert.equal(reads, 0)
})

test('abort releases an upload that is waiting for the server', { timeout: 5000 }, async () => {
  const stop = new AbortController()
  const canceled = Promise.withResolvers<void>()
  upload = call => {
    call.on('cancelled', () => canceled.resolve())
    call.once('data', () => {
      call.pause()
      stop.abort()
    })
  }
  await assert.rejects(uploadFile({ ...options(), path: '/wait', signal: stop.signal, content: Buffer.alloc(8 << 20) }))
  await canceled.promise
})

test('terminal bounds input and invalidates the writer when the call ends', async () => {
  let afterExit: () => void
  pty = call => call.once('data', () => {
    call.write({ final: true })
    call.end()
  })
  await terminal({ ...options(), rows: 25, cols: 100, onReady(io) {
    assert.throws(() => io.write(Buffer.alloc(0)), /input/)
    assert.throws(() => io.write(Buffer.alloc(16385)), /input/)
    assert.throws(() => io.resize(1, 65536), /dimensions/)
    afterExit = () => io.resize(24, 80)
  } })
  assert.throws(() => afterExit(), /closed/)
})

test('a failing terminal setup callback closes the call', { timeout: 5000 }, async () => {
  pty = () => {}
  await assert.rejects(terminal({ ...options(), rows: 24, cols: 80,
    onReady() { throw new Error('writer failed') } }), /writer failed/)
})

test('rejects a terminal exit with unverified trailing bytes', async () => {
  pty = call => call.once('data', () => {
    call.write({ final: true, output: Buffer.from([1]) })
    call.end()
  })
  await assert.rejects(terminal({ ...options(), rows: 24, cols: 80, onReady() {} }), /terminal frame/)
})
