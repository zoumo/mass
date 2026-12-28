import assert from 'node:assert/strict'
import { spawnSync } from 'node:child_process'
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { dirname, join } from 'node:path'
import { test } from 'node:test'
import { fileURLToPath } from 'node:url'
import { planTests } from './offline-ci-go.mjs'
import { privateGoTests } from './offline-test-private.mjs'
import {
  root, smoke, groups, selectGo, guardedOfflineTests, integration, system, replay,
  superagentSystem, coreIntegration, browserFixturePackage,
} from './offline-test-levels.mjs'

const reportScript = fileURLToPath(new URL('./offline-test-report.mjs', import.meta.url))
const deploymentTest = 'TestStandaloneCoreOperatorViaDeploymentAddress'
const interfaceReason = 'no non-loopback IPv4 interface available'
const required = {
  [coreIntegration]: ['TestCutoverTriggerTicketAcrossRestart', 'TestTriggerDispatchPressure'],
  'massd/tests/componentintegration': ['TestTicket08ContinuousInputWithApproval'],
  [smoke]: ['TestControlledCandidateSmoke'],
  'massd/examples/sdkprobe': ['TestProbeSuite'],
}

const scenarios = [
  { name: 'accepts the registered deployment interface skip', testName: deploymentTest, status: 'skip',
    reason: interfaceReason, expectedReason: interfaceReason, exitCode: 0 },
  { name: 'rejects an unregistered optional skip', testName: 'TestUnregisteredOptionalSkip', status: 'skip',
    reason: interfaceReason, exitCode: 1 },
  { name: 'rejects a registered skip with a different reason', testName: deploymentTest, status: 'skip',
    reason: 'a different interface error', exitCode: 1 },
  { name: 'accepts a passing run when a deployment interface is available', testName: deploymentTest, status: 'pass',
    exitCode: 0 },
]

for (const { name, testName, status, reason, expectedReason, exitCode } of scenarios) {
  test(name, context => {
    const directory = mkdtempSync(join(tmpdir(), 'mass-offline-report-'))
    context.after(() => rmSync(directory, { recursive: true, force: true }))
    const selection = Object.entries(required).map(([pkg, tests]) => ({
      package: pkg,
      tests: pkg === coreIntegration ? [...tests, testName] : tests,
    }))
    const events = selection.flatMap(({ package: pkg, tests }) => {
      const Package = root + pkg
      return [
        { Package, Action: 'start' },
        ...tests.flatMap(Test => {
          const isScenario = pkg === coreIntegration && Test === testName
          return [
            { Package, Test, Action: 'run' },
            ...(isScenario && reason ? [
              { Package, Test, Action: 'output', Output: `    massd_mount_process_test.go:171: ${reason}\n` },
            ] : []),
            { Package, Test, Action: isScenario ? status : 'pass', Elapsed: 0 },
          ]
        }),
        { Package, Action: 'pass', Elapsed: 0.01 },
      ]
    })
    writeFileSync(join(directory, 'source-sha'), 'synthetic\n')
    writeFileSync(join(directory, 'selection.json'), JSON.stringify(selection))
    writeFileSync(join(directory, 'go.jsonl'), events.map(event => JSON.stringify(event)).join('\n') + '\n')

    const report = spawnSync(process.execPath, [reportScript, directory, 'component-integration'], { encoding: 'utf8' })
    assert.ifError(report.error)
    assert.equal(report.status, exitCode, report.stderr || report.stdout)
    const cases = JSON.parse(readFileSync(join(directory, 'cases.json'), 'utf8'))
    const row = cases.find(row => row.package === coreIntegration && row.test === testName)
    assert.equal(row?.status, status)
    assert.equal(row.skipReason, expectedReason)
    if (exitCode !== 0) {
      assert.ok(report.stdout.includes(`${coreIntegration} ${testName}: unexpected skip or skip reason`), report.stdout)
    }
  })
}

const trigger = 'superagent/triggers/tests/componentintegration'
const mixed = {
  [trigger]: ['TestDispatch'],
  [superagentSystem]: ['TestSystemTicketQuotedReply', 'TestSystemIssueDirectCompletion', 'TestSystemIssueMixedDelegation'],
  'massd/tests/system/entrypoints': ['TestEntrypointSuite', 'TestFileEntrypointSuite'],
  [replay]: ['TestCodexBasicReplay', 'TestCodexPermissionReplay',
    'TestClaudeBasicReplay', 'TestClaudePermissionReplay', 'TestClaudeCapturedUUIDReplay'],
}

test('CI groups partition the local layers including private tests and guard-only packages', () => {
  const additions = [
    [coreIntegration, 'core-integration'],
    [coreIntegration + '/newfeature', 'core-integration'],
    ['massd/tests/componentintegration/newfeature', 'massd-integration'],
    ['superagent/tests/componentintegration/supervisor', 'other-go'],
    [trigger + '/newfeature', 'other-go'],
    ['massd/tests/system/newfeature', 'other-go'],
    ['superagent/tests/system/newfeature', 'other-go'],
    ['superagent/core/pkg/newfeature', 'component'],
  ]
  const packages = new Map(Object.entries({ ...required, ...mixed }))
  for (const [pkg] of additions) packages.set(pkg, [...(packages.get(pkg) ?? []), 'TestNewBehavior'])
  for (const [pkg, guards] of Object.entries(guardedOfflineTests)) {
    packages.set(pkg, [...(packages.get(pkg) ?? []), ...Object.keys(guards)])
  }
  for (const { package: pkg, test } of privateGoTests) {
    packages.set(pkg, [...(packages.get(pkg) ?? ['TestOrdinary']), test])
  }
  const inventory = [...packages].map(([pkg, tests]) => JSON.stringify({ importPath: root + pkg, tests })).join('\n')
  const { plan } = planTests(inventory)
  assert.ok(plan.system.some(entry => entry.package === 'superagent/tests/system/newfeature'))
  assert.ok(plan.component.some(entry => entry.package === browserFixturePackage))
  const owners = new Map()
  for (const group of Object.keys(groups)) {
    for (const entry of selectGo(plan, group)) {
      for (const name of entry.tests) {
        const id = entry.package + ' ' + name
        assert.ok(!owners.has(id), id)
        owners.set(id, group)
      }
    }
  }
  const expected = [...packages].flatMap(([pkg, tests]) => tests.map(name => pkg + ' ' + name))
  assert.deepEqual([...owners.keys()].sort(), expected.sort())
  for (const [pkg, group] of additions) assert.equal(owners.get(pkg + ' TestNewBehavior'), group, pkg)
  for (const { package: pkg, test } of privateGoTests) {
    assert.equal(owners.get(pkg + ' TestOrdinary'), 'component')
    assert.equal(owners.get(pkg + ' ' + test), pkg === 'cmd/massd' || pkg.startsWith('massd/') ? 'massd-integration' : 'core-integration')
  }
  assert.equal(owners.get('massd/examples/sdkprobe TestProbeSuite'), 'massd-integration')
  assert.equal(owners.get('massd/tests/systemintegration/codex TestRecordingDiagnosticCodexMassSmoke'), 'component')
  assert.equal(owners.get('superagent/tests/systemintegration/watchdog TestWatchdogRealClaude'), 'other-go')
  assert.equal(owners.get(coreIntegration + ' ' + deploymentTest), 'core-integration')
})

function reportFixture(context, group) {
  const directory = mkdtempSync(join(tmpdir(), 'mass-offline-group-'))
  context.after(() => rmSync(directory, { recursive: true, force: true }))
  writeFileSync(join(directory, 'source-sha'), 'synthetic\n')
  return {
    write(name, value) {
      mkdirSync(dirname(join(directory, name)), { recursive: true })
      writeFileSync(join(directory, name), typeof value === 'string' ? value : JSON.stringify(value))
    },
    run(error) {
      const result = spawnSync(process.execPath, [reportScript, directory, group], { encoding: 'utf8' })
      assert.ifError(result.error)
      assert.equal(result.status, error ? 1 : 0, result.stderr || result.stdout)
      if (error) assert.match(result.stdout, error)
      return JSON.parse(readFileSync(join(directory, 'cases.json'), 'utf8'))
    },
  }
}

function passingEvents(selection) {
  return selection.flatMap(({ package: pkg, tests }) => {
    const Package = root + pkg
    return [
      { Package, Action: 'start' },
      ...tests.flatMap(Test => [{ Package, Test, Action: 'run' }, { Package, Test, Action: 'pass' }]),
      { Package, Action: 'pass' },
    ]
  })
}

test('mixed group reports both levels and rejects lost, repeated, failed and misselected tests', context => {
  const report = reportFixture(context, 'other-go')
  const selection = Object.entries(mixed).map(([pkg, tests]) => ({ package: pkg, tests }))
  report.write('test-plan.json', { component: [], 'component-integration': selection.slice(0, 1), system: selection.slice(1) })
  report.write('selection.json', selection)
  const events = passingEvents(selection)
  const log = entries => report.write('go.jsonl', entries.map(entry => JSON.stringify(entry)).join('\n'))
  log(events)
  assert.deepEqual(new Set(report.run().map(row => row.level)), new Set([integration, system]))
  log(events.filter(event => event.Test !== 'TestDispatch'))
  report.run(/missing planned test/)
  log([...events, ...events.slice(1, 3)])
  report.run(/ran more than once/)
  events[2].Action = 'fail'
  log(events)
  const rows = report.run(/TestDispatch: Go test failed/)
  assert.ok(rows.some(row => row.level === system && row.status === 'pass'))
  report.write('selection.json', selection.slice(1))
  report.run(/selection differs from the shared test plan/)
})

function writeBrowserReport(report) {
  const scenarios = ['observer', 'routing', 'message-path', 'issue-block', 'session-reuse', 'native-chat',
    'disabled', 'traces', 'metrics', 'both', 'routing', 'watchdog']
  const log = scenarios.flatMap((scenario, index) => ['start', 'ready', 'released'].map(
    (state, elapsed) => `MASS_BROWSER_FIXTURE ${scenario} ${index + 1} ${state} ${elapsed}`,
  )).join('\n')
  report.write('playwright.log', log)
  const browser = { projectId: '', projectName: '', results: [{ status: 'passed' }] }
  const spec = { id: 'case', file: 'example.spec.ts', title: 'example', tests: [browser] }
  report.write('playwright.json', {
    suites: [{ specs: [spec] }], errors: [], stats: { expected: 1, unexpected: 0, skipped: 0, flaky: 0 },
  })
  return log
}

test('Web group checks browser inventory and clean exit of every fixture instance without Go race logs', context => {
  const report = reportFixture(context, 'web')
  const log = writeBrowserReport(report)
  report.write('test-plan.json', { web: [['case', '']] })
  const rows = report.run()
  assert.equal(rows.length, 12)
  assert.ok(rows.some(row => row.configuration === 'playwright-fixture' && row.test === 'watchdog' && row.status === 'pass'))
  report.write('test-plan.json', { web: [['case', ''], ['missing', '']] })
  report.run(/Missing planned Playwright case/)
  report.write('test-plan.json', { web: [['case', ''], ['case', '']] })
  report.run(/Duplicate planned Playwright case/)
  report.write('test-plan.json', { web: [['case', '']] })
  report.write('playwright.log', log.replace('routing 11 released', 'routing 11 failed'))
  report.run(/routing: expected every fixture instance to start, become ready and exit cleanly, got 1\/2/)
  report.write('playwright.log', log.replace('message-path 3 ready 1\n', ''))
  report.run(/message-path PID 3: invalid fixture lifecycle/)
  report.write('playwright.log', log.replace(/^MASS_BROWSER_FIXTURE issue-block .*\n/gm, ''))
  report.run(/issue-block: expected every fixture instance to start, become ready and exit cleanly, got 0\/0/)
  report.write('playwright.log', log.replace('watchdog 12 released', 'watchdog 12 failed'))
  report.run(/watchdog: expected every fixture instance to start, become ready and exit cleanly, got 0\/1/)
})

test('local aggregates enforce shared plans and accept legacy Go-only reports', context => {
  const report = reportFixture(context, 'offline')
  const layers = {
    component: { 'massd/tests/testsupport/recordingtest/audit': ['TestRecordingGate'] },
    'component-integration': { ...required, [trigger]: mixed[trigger] },
    system: Object.fromEntries(Object.entries(mixed).filter(([pkg]) => pkg !== trigger)),
  }
  const plan = {}
  for (const [layer, packages] of Object.entries(layers)) {
    const selection = Object.entries(packages).map(([pkg, tests]) => ({ package: pkg, tests }))
    plan[layer] = selection
    report.write(layer + '/selection.json', selection)
    report.write(layer + '/go.jsonl', passingEvents(selection).map(event => JSON.stringify(event)).join('\n'))
  }
  report.write('test-plan.json', plan)
  writeBrowserReport(report)
  assert.ok(report.run().some(row => row.configuration === 'playwright'))
  const shared = { ...plan, web: [['case', '']] }
  report.write('component/test-plan.json', shared)
  report.run(/Missing Playwright inventory/)
  report.write('test-plan.json', shared)
  report.run(/system.*test-plan.json/)
  for (const layer of Object.keys(plan)) report.write(layer + '/test-plan.json', shared)
  report.run()
  report.write('component/test-plan.json', { ...shared, system: [] })
  report.run(/component: layer plan differs from the shared test plan/)
  report.write('component/test-plan.json', shared)
  report.write('system/test-plan.json', { ...shared, web: [['other', '']] })
  report.run(/system: layer plan differs from the shared test plan/)
  report.write('system/test-plan.json', shared)
  report.write('system/selection.json', [])
  report.run(/selection differs from the shared test plan/)
})
