import assert from 'node:assert/strict'
import { mkdtemp, readFile, rm, writeFile } from 'node:fs/promises'
import { createServer } from 'node:net'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { test } from 'node:test'
import { setTimeout as delay } from 'node:timers/promises'

import { startFixture } from '../superagent/web/tests/browser-fixtures.ts'

const fakeCore = `
const server = require('node:net').createServer()
server.listen(0, '127.0.0.1', () => process.send(server.address().port))
`

const fakeFixture = `#!/usr/bin/env node
const { spawn } = require('node:child_process')
const { writeFileSync } = require('node:fs')
const child = spawn(process.execPath, ['-e', ${JSON.stringify(fakeCore)}], {
  stdio: ['ignore', 'inherit', 'ignore', 'ipc'],
})
process.on('SIGUSR2', () => process.exit(17))
child.once('message', port => {
  const endpoint = 'http://127.0.0.1:' + port
  writeFileSync(process.env.MASS_FAULT_GROUP_FILE, JSON.stringify(process.pid))
  const extra = process.env.MASS_FAULT_EXTRA_LISTENER
  if (extra) console.log('browser fixture listener http://127.0.0.1:' + extra)
  console.log('routing browser fixture ready endpoint=' + endpoint)
})
process.stdin.on('end', () => {
  if (process.env.MASS_FAULT_HANG === '1') return
  child.once('close', () => process.exit(0))
  child.kill()
})
process.stdin.resume()
`

async function launch(context, { hang = false, extra = '', releaseTimeout = 2500 } = {}) {
  const directory = await mkdtemp(join(tmpdir(), 'mass-browser-fault-'))
  const executable = join(directory, 'fixture.cjs')
  const groupFile = join(directory, 'group.json')
  context.after(() => rm(directory, { recursive: true, force: true }))
  await writeFile(executable, fakeFixture, { mode: 0o700 })
  const environment = {
    SUPERAGENT_BROWSER_FIXTURE: executable,
    MASS_FAULT_GROUP_FILE: groupFile,
    MASS_FAULT_EXTRA_LISTENER: String(extra),
    MASS_FAULT_HANG: String(Number(hang)),
  }
  const previous = Object.fromEntries(Object.keys(environment).map(name => [name, process.env[name]]))
  Object.assign(process.env, environment)
  try {
    const fixture = await startFixture('metrics', { stopTimeout: 250, releaseTimeout })
    const group = JSON.parse(await readFile(groupFile, 'utf8'))
    context.after(() => {
      try {
        process.kill(-group, 'SIGKILL')
      } catch (error) {
        if (error.code !== 'ESRCH') throw error
      }
    })
    return { ...fixture, group }
  } finally {
    for (const [name, value] of Object.entries(previous)) {
      if (value === undefined) delete process.env[name]
      else process.env[name] = value
    }
  }
}

async function listener(context) {
  const server = createServer()
  await new Promise((resolve, reject) => {
    server.once('error', reject)
    server.listen(0, '127.0.0.1', resolve)
  })
  context.after(() => server.close())
  return server
}

async function released(fixture) {
  assert.throws(() => process.kill(-fixture.group, 0), { code: 'ESRCH' })
  const port = Number(new URL(fixture.endpoint).port)
  const server = createServer()
  await new Promise((resolve, reject) => {
    server.once('error', reject)
    server.listen(port, '127.0.0.1', resolve)
  })
  await new Promise(resolve => server.close(resolve))
}

async function waitForGroupRelease(group) {
  const deadline = performance.now() + 2000
  for (;;) {
    try {
      process.kill(-group, 0)
    } catch (error) {
      assert.equal(error.code, 'ESRCH')
      return
    }
    assert.ok(performance.now() < deadline, 'the process group is still present')
    await delay(25)
  }
}

test('normal shutdown waits for the fixture and its child', { timeout: 10000 }, async context => {
  const fixture = await launch(context)
  await fixture.stop()
  await released(fixture)
})

test('an unexpected exit confirms release without hiding the exit code', { timeout: 10000 }, async context => {
  const fixture = await launch(context)
  process.kill(fixture.group, 'SIGUSR2')
  await waitForGroupRelease(fixture.group)
  await assert.rejects(fixture.stop(), /exit 17; forced release confirmed/)
  await released(fixture)
})

test('a hung fixture is killed and its group and port are checked', { timeout: 10000 }, async context => {
  const fixture = await launch(context, { hang: true })
  await assert.rejects(fixture.stop(), /timed out after 250 ms; forced release confirmed/)
  await released(fixture)
})

test('forced shutdown waits for a known port to close', { timeout: 10000 }, async context => {
  const server = await listener(context)
  const fixture = await launch(context, { hang: true, extra: server.address().port })
  let finished = false
  const stopping = fixture.stop().then(() => undefined, error => error).finally(() => { finished = true })
  await waitForGroupRelease(fixture.group)
  await delay(150)
  const closedEarly = finished
  await new Promise(resolve => server.close(resolve))
  const error = await stopping
  assert.equal(closedEarly, false)
  assert.match(String(error), /forced release confirmed/)
  await released(fixture)
})

test('a port that remains occupied is reported without killing its owner', { timeout: 10000 }, async context => {
  const server = await listener(context)
  const port = server.address().port
  const fixture = await launch(context, { hang: true, extra: port, releaseTimeout: 600 })
  await assert.rejects(fixture.stop(), new RegExp(`timed out after 250 ms; forced release unconfirmed: .*127.0.0.1:${port}`))
  await released(fixture)
  assert.equal(server.listening, true)
})
