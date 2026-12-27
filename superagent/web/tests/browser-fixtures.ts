import { spawn } from 'node:child_process'
import { createInterface } from 'node:readline'
import { test as base } from '@playwright/test'
import { auditPort, corePort, routingPort } from './endpoints.mjs'

type Scenario = 'observer' | 'routing' | 'message-path' | 'issue-block' | 'session-reuse' |
  'native-chat' | 'disabled' | 'metrics' | 'traces' | 'both'
type Endpoints = ReadonlyMap<Scenario, string>
type Fixture = { endpoint: string; stop: () => Promise<void> }

async function startFixture(scenario: Scenario): Promise<Fixture> {
  const executable = process.env.SUPERAGENT_BROWSER_FIXTURE
  if (!executable) throw new Error('Run browser tests via scripts/test-superagent-web.sh')
  const name = scenario === 'observer' ? 'TestObserverBrowserFixture' : 'TestRoutingObserverBrowserFixture'
  const child = spawn(executable, ['-test.run', `^${name}$`, '-test.count=1', '-test.v', '-test.timeout=30m'], {
    env: {
      ...process.env,
      SUPERAGENT_BROWSER_TEST: scenario === 'observer' ? '1' : '0',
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
  let stopping = false
  const killGroup = () => {
    if (!child.pid) return
    try {
      process.kill(-child.pid, 'SIGKILL')
    } catch (error) {
      if ((error as NodeJS.ErrnoException).code !== 'ESRCH') process.stderr.write(String(error) + '\n')
    }
  }
  const closed = new Promise<{ reason: string; clean: boolean }>(resolve => {
    let startupError: Error | undefined
    child.on('error', error => { startupError = error })
    child.once('close', (code, signal) => {
      const clean = stopping && code === 0
      if (!clean) killGroup()
      record(clean ? 'released' : 'failed')
      resolve({ clean, reason: startupError?.message ?? (signal || `exit ${code}`) })
    })
  })
  const ready = new Promise<string>(resolve => {
    createInterface({ input: child.stdout }).on('line', line => {
      process.stdout.write(line + '\n')
      const match = scenario === 'observer'
        ? line.match(/observer browser fixture ready at (http:\/\/127\.0\.0\.1:\d+)/)
        : scenario === 'routing'
          ? line.match(/routing browser fixture ready .* audit=(http:\/\/127\.0\.0\.1:\d+)/)
          : line.match(/routing browser fixture ready endpoint=(http:\/\/127\.0\.0\.1:\d+)/)
      if (match) {
        record('ready')
        resolve(match[1])
      }
    })
  })
  const stop = async () => {
    stopping = true
    child.stdin.end()
    const timeout = setTimeout(killGroup, 35000)
    try {
      const result = await closed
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
    const endpoint = await Promise.race([
      ready, deadline,
      closed.then(result => { throw new Error(`Browser fixture ${scenario} exited before ready: ${result.reason}`) }),
    ])
    return { endpoint, stop }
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
        return new Map([...active].map(([scenario, fixture]) => [scenario, fixture.endpoint]))
      })
    } finally {
      await stopUnused([])
    }
  }, { scope: 'worker', timeout: 60000 }],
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
  const endpoint = endpoints.get(scenario)
  if (!endpoint) throw new Error(`This test did not declare the ${scenario} browser fixture`)
  return endpoint
}
