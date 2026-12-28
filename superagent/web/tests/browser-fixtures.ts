import { spawn } from 'node:child_process'
import { createConnection } from 'node:net'
import { createInterface } from 'node:readline'
import { setTimeout as delay } from 'node:timers/promises'
import { test as base } from '@playwright/test'
import { auditPort, corePort, routingPort } from './endpoints.mjs'

type Scenario = 'observer' | 'routing' | 'message-path' | 'issue-block' | 'session-reuse' |
  'native-chat' | 'disabled' | 'metrics' | 'traces' | 'both' | 'watchdog'
type Connection = { endpoint: string; token?: string }
type Endpoints = ReadonlyMap<Scenario, Connection>
type Fixture = Connection & { stop: () => Promise<void> }
type StopResult = { reason: string; clean: boolean }

function groupGone(pid: number): boolean {
  try {
    process.kill(-pid, 0)
    return false
  } catch (error) {
    return (error as NodeJS.ErrnoException).code === 'ESRCH'
  }
}

function portClosed(port: number, timeout: number): Promise<boolean> {
  return new Promise(resolve => {
    const socket = createConnection({ host: '127.0.0.1', port })
    const finish = (closed: boolean) => {
      socket.destroy()
      resolve(closed)
    }
    socket.once('connect', () => finish(false))
    socket.once('error', error => finish((error as NodeJS.ErrnoException).code === 'ECONNREFUSED'))
    socket.setTimeout(timeout, () => finish(false))
  })
}

async function pendingRelease(pid: number, closed: () => boolean, ports: ReadonlySet<number>, timeout: number): Promise<string[]> {
  const deadline = performance.now() + timeout
  for (;;) {
    const handlesClosed = closed()
    const gone = groupGone(pid)
    const known = [...ports]
    const probeTimeout = Math.max(1, Math.min(200, Math.ceil(deadline - performance.now())))
    const results = await Promise.all(known.map(port => portClosed(port, probeTimeout)))
    const pending = [
      ...(!handlesClosed ? ['fixture stdio still open'] : []),
      ...(!gone ? [`process group ${pid} still present`] : []),
      ...known.flatMap((port, index) => results[index] ? [] : [`listener 127.0.0.1:${port} not confirmed closed`]),
    ]
    if (pending.length === 0 || performance.now() >= deadline) return pending
    await delay(Math.min(50, Math.max(0, deadline - performance.now())))
  }
}

export async function startFixture(scenario: Scenario, { stopTimeout = scenario === 'watchdog' ? 105000 : 35000, releaseTimeout = 5000 } = {}): Promise<Fixture> {
  const executable = process.env.SUPERAGENT_BROWSER_FIXTURE
  if (!executable) throw new Error('Run browser tests via scripts/test-superagent-web.sh')
  const name = scenario === 'observer' ? 'TestObserverBrowserFixture'
    : scenario === 'watchdog' ? 'TestWatchdogBrowserFixture' : 'TestRoutingObserverBrowserFixture'
  const child = spawn(executable, ['-test.run', `^${name}$`, '-test.count=1', '-test.v', '-test.timeout=30m'], {
    env: {
      ...process.env,
      SUPERAGENT_BROWSER_TEST: scenario === 'observer' ? '1' : '0',
      SUPERAGENT_WATCHDOG_BROWSER_TEST: scenario === 'watchdog' ? '1' : '0',
      SUPERAGENT_ROUTING_BROWSER_TEST: scenario === 'observer' ? '0' : '1',
      SUPERAGENT_ROUTING_BROWSER_SCENARIO: scenario,
      SUPERAGENT_BROWSER_PORT: corePort,
      SUPERAGENT_ROUTING_BROWSER_PORT: routingPort,
      SUPERAGENT_OBSERVER_AUDIT_PORT: auditPort,
    },
    detached: true,
    stdio: ['pipe', 'pipe', 'pipe'],
  })
  const started = performance.now()
  const record = (state: string) => {
    process.stdout.write(`MASS_BROWSER_FIXTURE ${scenario} ${child.pid} ${state} ${((performance.now() - started) / 1000).toFixed(3)}\n`)
  }
  child.once('spawn', () => record('start'))
  child.stderr.on('data', chunk => process.stderr.write(chunk))
  child.stdin.on('error', () => child.stdin.destroy())
  const ports = new Set<number>()
  const notePort = (value: string) => {
    const port = Number(value)
    if (Number.isInteger(port) && port > 0 && port <= 65535) ports.add(port)
  }
  if (scenario === 'observer') notePort(corePort)
  if (scenario === 'routing') {
    notePort(routingPort)
    notePort(auditPort)
  }
  let stopping = false
  let closed = false
  let forced = false
  let leaseReleased = false
  let complete!: (result: StopResult) => void
  const finished = new Promise<StopResult>(resolve => { complete = resolve })
  const forceStop = async (reason: string) => {
    if (forced) return
    forced = true
    if (scenario === 'watchdog') {
      child.stdin.end()
      if (!closed) {
        child.stdout.destroy()
        child.stderr.destroy()
        child.unref()
      }
      record('failed')
      complete({ clean: false, reason: `${reason}; independent Go lease did not confirm release` })
      return
    }
    const pid = child.pid
    let status = 'no fixture process spawned'
    if (pid) {
      let killError: string | undefined
      try {
        process.kill(-pid, 'SIGKILL')
      } catch (error) {
        if ((error as NodeJS.ErrnoException).code !== 'ESRCH') killError = String(error)
      }
      const pending = await pendingRelease(pid, () => closed, ports, releaseTimeout)
      if (pending.length) {
        if (killError) pending.push(killError)
        status = `forced release unconfirmed: ${pending.join(', ')}`
        if (!closed) {
          child.stdin.destroy()
          child.stdout.destroy()
          child.stderr.destroy()
          child.unref()
        }
      } else {
        status = `forced release confirmed (process group ${pid}; loopback ports: ${[...ports].join(', ') || 'none known'})`
      }
    }
    record('failed')
    complete({ clean: false, reason: `${reason}; ${status}` })
  }
  let startupError: Error | undefined
  child.on('error', error => { startupError = error })
  child.once('exit', (code, signal) => {
    if (scenario === 'watchdog') return
    if (!stopping || code !== 0) void forceStop(signal || `exit ${code}`)
  })
  child.once('close', (code, signal) => {
    closed = true
    if (forced) return
    if (stopping && code === 0 && (scenario !== 'watchdog' || leaseReleased)) {
      record('released')
      complete({ clean: true, reason: 'exit 0' })
    } else {
      void forceStop(startupError?.message ?? (signal || `exit ${code}`))
    }
  })
  const ready = new Promise<Connection>((resolve, reject) => {
    createInterface({ input: child.stdout }).on('line', line => {
      if (scenario === 'watchdog' && line.startsWith('WATCHDOG_BROWSER_READY ')) {
        if (forced) return
        try {
          const value = JSON.parse(line.slice('WATCHDOG_BROWSER_READY '.length)) as Connection
          if (!/^http:\/\/127\.0\.0\.1:\d+$/.test(value.endpoint) || !value.token) {
            throw new Error('invalid Watchdog fixture readiness frame')
          }
          record('ready')
          resolve(value)
        } catch {
          reject(new Error('invalid Watchdog fixture readiness frame'))
        }
        return
      }
      if (scenario === 'watchdog' && line.includes('Watchdog fixture release confirmed mode=browser:')) leaseReleased = true
      process.stdout.write(line + '\n')
      const listener = line.match(/browser fixture listener http:\/\/127\.0\.0\.1:(\d+)\b/)
      if (listener) notePort(listener[1])
      const match = scenario === 'observer'
        ? line.match(/observer browser fixture ready at (http:\/\/127\.0\.0\.1:\d+)/)
        : scenario === 'routing'
          ? line.match(/routing browser fixture ready .* audit=(http:\/\/127\.0\.0\.1:\d+)/)
          : line.match(/routing browser fixture ready endpoint=(http:\/\/127\.0\.0\.1:\d+)/)
      if (match) {
        notePort(new URL(match[1]).port)
        if (forced) return
        record('ready')
        resolve({ endpoint: match[1] })
      }
    })
  })
  const stop = async () => {
    stopping = true
    child.stdin.end()
    const timeout = setTimeout(() => { void forceStop(`stop timed out after ${stopTimeout} ms`) }, stopTimeout)
    try {
      const result = await finished
      if (!result.clean) throw new Error(`Browser fixture ${scenario} failed to stop cleanly: ${result.reason}`)
    } finally {
      clearTimeout(timeout)
    }
  }
  let timer: NodeJS.Timeout | undefined
  const deadline = new Promise<never>((_, reject) => {
    timer = setTimeout(() => reject(new Error(`Browser fixture ${scenario} did not become ready`)), 90000)
  })
  try {
    const connection = await Promise.race([
      ready, deadline,
      finished.then(result => { throw new Error(`Browser fixture ${scenario} exited before ready: ${result.reason}`) }),
    ])
    return { ...connection, stop }
  } catch (error) {
    await stop().catch(stopError => process.stderr.write(String(stopError) + '\n'))
    throw error
  } finally {
    clearTimeout(timer)
  }
}

const fixtures = base.extend<{ fixtureEndpoints: Endpoints; scenarios: readonly Scenario[] }, {
  activate: (scenarios: readonly Scenario[]) => Promise<Endpoints>
}>({
  activate: [async ({}, use, workerInfo) => {
    if (workerInfo.config.workers !== 1) throw new Error('Browser fixtures require one Playwright worker')
    const active = new Map<Scenario, Fixture>()
    const stopUnused = async (needed: readonly Scenario[]) => {
      const unused = [...active].filter(([scenario]) => !needed.includes(scenario))
      for (const [scenario] of unused) active.delete(scenario)
      const results = await Promise.allSettled(unused.map(([, fixture]) => fixture.stop()))
      const failures = results.flatMap(result => result.status === 'rejected' ? [result.reason] : [])
      if (failures.length) throw new AggregateError(failures, 'Could not release browser fixtures')
    }
    try {
      await use(async scenarios => {
        await stopUnused(scenarios)
        for (const scenario of scenarios) {
          if (!active.has(scenario)) active.set(scenario, await startFixture(scenario))
        }
        return new Map([...active].map(([scenario, { endpoint, token }]) => [scenario, { endpoint, token }]))
      })
    } finally {
      await stopUnused([])
    }
  }, { scope: 'worker', timeout: 115000 }],
  scenarios: [['observer'], { option: true }],
  fixtureEndpoints: [async ({ scenarios, activate }, use) => {
    await use(await activate(scenarios))
  }, { auto: true, timeout: 240000 }],
})

export function usingFixtures(...scenarios: Scenario[]) {
  return fixtures.extend({ scenarios })
}

export const observerTest = usingFixtures('observer')
export const routingTest = usingFixtures('routing')
export const messagePathTest = usingFixtures('message-path')
export const sessionReuseTest = usingFixtures('session-reuse')
export const nativeChatTest = usingFixtures('native-chat')

export function fixtureEndpoint(endpoints: Endpoints, scenario: Scenario): string {
  const connection = endpoints.get(scenario)
  if (!connection) throw new Error(`This test did not declare the ${scenario} browser fixture`)
  return connection.endpoint
}
