import { readFileSync, writeFileSync } from 'node:fs'
import { join } from 'node:path'

const [directory, mode = 'offline'] = process.argv.slice(2)
const component = 'Component Testing'
const integration = 'Component Integration Testing'
const system = 'System Testing'
const external = 'System Integration Testing'
const acceptance = 'Acceptance Testing'
const levels = [component, integration, system, external, acceptance]
const root = 'github.com/zoumo/mass/'
const core = 'superagent/pkg/core'
const replay = 'massd/tests/simulation'
const massIntegration = 'massd/tests/integration'
const scale = 'massd/pkg/eventstore/file'
const smoke = 'internal/testpeer/cmd/massd-smoke'
const browserFixtures = {
  TestObserverBrowserFixture: /observer browser fixture ready at /g,
  TestRoutingObserverBrowserFixture: /routing browser fixture ready endpoint=/g,
}
const requiredGo = {
  [core]: ['TestSystemIssueQuotedReply', 'TestCutoverTriggerIssueAcrossRestart', 'TestTriggerDispatchPressure'],
  [massIntegration]: ['TestEntrypointSuite', 'TestFileEntrypointSuite', 'TestTicket08ContinuousInputWithApproval'],
  [smoke]: ['TestControlledCandidateSmoke'],
  'massd/examples/sdkprobe': ['TestProbeSuite'],
  [replay]: ['TestRecordingGate', 'TestCodexBasicReplay', 'TestCodexPermissionReplay',
    'TestClaudeBasicReplay', 'TestClaudePermissionReplay', 'TestClaudeCapturedUUIDReplay'],
}
const expectedSkips = new Map([
  ['TestWatchdogRealCodex', 'real Agent on demand'],
  ['TestRecordingDiagnosticCodexMassSmoke', 'real Agent diagnostic on demand'],
  ['TestSmokePeerProcess', 'child of the controlled smoke harness'],
  ['TestEventStoreScaleAcceptance', 'scheduled performance suite'],
  ['TestTriggerDispatchPerformance', 'scheduled performance suite'],
  ...Object.keys(browserFixtures).map(name => [name, 'Playwright fixture configuration']),
])

function goLevel(pkg, test) {
  const top = test.split('/')[0]
  if (top === 'TestWatchdogRealCodex' || top === 'TestRecordingDiagnosticCodexMassSmoke') return external
  if (pkg === smoke && top !== 'TestSmokeRejectsInvalidCandidate') return integration
  if (pkg === replay) {
    return /^TestRecording(Gate|Audit|Rejects)/.test(top) ? component : system
  }
  if (pkg === massIntegration) {
    return /^Test((File)?EntrypointSuite|WebSocketAuthSuite|InjectNativeDaemon|StructuredInputThroughNativeDaemon|MetadataBackendStartupFailures|DataDirectoryHasOneWriterAcrossPathAliases|DefaultRuntime|Ticket14ExplicitCreateCLI|Ticket06CLILoadRPCHistoryAndFutureEvents)/.test(top)
      ? system : integration
  }
  if (pkg === core) {
    if (top === 'TestSystemIssueQuotedReply' || Object.hasOwn(browserFixtures, top)) return system
    return /^Test(PermanentHandshakeRejection|CoreProbesWithoutAdmission|IssueSubmissionReceipt|IssueDeliveredWithoutLiveObservation|ScheduledTaskRules?|ScheduledTaskNewYorkLeapYearEnd|EventCandidates|SessionReuseRequiresMatchingProfileAndLocation|RoleMCPEndpointDefaultsToLoopback|StartupQueryIndexNamesMatchSchema|ReadAllowedHostsConfig|MCPHTTPRouteContract)/.test(top)
      ? component : integration
  }
  if (pkg === 'massd' || pkg === 'massd/pkg/service' || pkg === 'massd/examples/sdkprobe' ||
      /^superagent\/(pkg\/watchdog|triggers\/(dws|github))(\/|$)/.test(pkg) ||
      pkg === 'cmd/superagent/subcommand') return integration
  return component
}

const rows = []
const problems = []
const packages = []
const read = name => readFileSync(join(directory, name), 'utf8')
const json = name => JSON.parse(read(name))

function readGo(file, configuration, required) {
  const cases = new Map()
  const packageStarts = new Map()
  const firstTests = new Map()
  for (const line of read(file).trim().split('\n').filter(Boolean)) {
    const { Package, Test, Action, Elapsed, Time } = JSON.parse(line)
    if (!Package) continue
    const pkg = Package.replace(root, '')
    if (!Test) {
      if (Action === 'start') packageStarts.set(pkg, Date.parse(Time))
      if (['pass', 'fail', 'skip'].includes(Action)) {
        packages.push({ package: pkg, configuration, status: Action, seconds: Elapsed,
          secondsBeforeFirstTest: firstTests.get(pkg) })
      }
      if (Action === 'fail') problems.push(`${pkg}: Go package failed (see ${file})`)
      continue
    }
    if (!['run', 'pass', 'fail', 'skip'].includes(Action)) continue
    const identity = `${pkg} ${Test}`
    if (Action === 'run') {
      if (!firstTests.has(pkg) && packageStarts.has(pkg)) {
        firstTests.set(pkg, (Date.parse(Time) - packageStarts.get(pkg)) / 1000)
      }
      if (cases.has(identity)) problems.push(`${identity}: ran more than once in ${configuration}`)
      const row = { configuration, level: goLevel(pkg, Test), package: pkg, test: Test, status: 'incomplete' }
      cases.set(identity, row)
      rows.push(row)
    } else {
      const row = cases.get(identity)
      if (!row || row.status !== 'incomplete') {
        problems.push(`${identity}: unexpected ${Action} event`)
        continue
      }
      row.status = Action
      row.seconds = Elapsed
    }
  }

  for (const [pkg, tests] of Object.entries(required)) {
    for (const test of tests) {
      const row = cases.get(`${pkg} ${test}`)
      if (row?.status !== 'pass') problems.push(`${pkg} ${test}: ${row?.status ?? 'missing'}`)
    }
  }
  for (const row of cases.values()) {
    if (configuration === 'go-race' && expectedSkips.has(row.test)) {
      if (row.status !== 'skip') problems.push(`${row.test}: expected to skip in the race suite`)
    } else if (row.status === 'skip' && row.test !== 'TestOperatorAndEmbeddedMASSViaDeploymentAddress') {
      problems.push(`${row.package} ${row.test}: unexpected skip`)
    }
    if (row.status === 'incomplete') problems.push(`${row.package} ${row.test}: missing terminal event`)
  }
}

function readPlaywright() {
  const log = read('playwright.log')
  for (const [test, readyPattern] of Object.entries(browserFixtures)) {
    const starts = [...log.matchAll(new RegExp(`=== RUN\\s+${test}\\b`, 'g'))].length
    const passes = [...log.matchAll(new RegExp(`--- PASS: ${test} \\(([\\d.]+)s\\)`, 'g'))]
    const ready = [...log.matchAll(readyPattern)].length
    const status = starts === 1 && ready === 1 && passes.length === 1 ? 'pass' : 'fail'
    rows.push({ configuration: 'playwright-fixture', level: system, package: core,
      test, status, seconds: Number(passes[0]?.[1] ?? 0) })
    if (status === 'fail') problems.push(`${test}: expected one fixture start, readiness, and clean exit, got ${starts} starts, ${ready} ready, and ${passes.length} passes`)
  }

  const browser = read('browser').trim()
  const report = json('playwright.json')
  const seen = new Set()
  function visit(suite, parents = []) {
    const titles = [...parents, suite.title].filter(Boolean)
    for (const spec of suite.specs ?? []) {
      for (const test of spec.tests) {
        const identity = `${test.projectName} ${spec.file} ${[...titles, spec.title].join(' > ')}`
        const [result] = test.results
        const status = result?.status === 'passed' ? 'pass' : 'fail'
        if (seen.has(identity) || test.results.length !== 1 || status !== 'pass') {
          problems.push(`${identity}: expected one passing Playwright attempt`)
        }
        seen.add(identity)
        rows.push({ configuration: `playwright-${browser}`, level: system, package: spec.file,
          test: [...titles, spec.title].join(' > '), project: test.projectName,
          status, seconds: (result?.duration ?? 0) / 1000 })
      }
    }
    for (const child of suite.suites ?? []) visit(child, titles)
  }

  for (const suite of report.suites) visit(suite)
  if (!seen.size) problems.push('No Playwright cases reported')
  if (report.errors.length) problems.push('Playwright reported runner errors')
}

function readLoad(name, level, test, passed) {
  const status = passed ? 'pass' : 'fail'
  rows.push({ configuration: name, level, package: '', test, status })
  if (!passed) problems.push(`${name}: workload or cleanup checks did not pass`)
}

function readMassd(mode) {
  const name = `massd-${mode}`
  const report = json(`${name}.json`)
  const cleanup = report.daemon_cleanup
  readLoad(name, system, mode, report.config.mode === mode && report.phases?.length > 0 &&
    !report.error && !report.peer_error && cleanup.graceful && cleanup.processGone &&
    cleanup.groupGone && cleanup.listenerClosed && report.owned_peer_gone)
}

function check(label, inspect) {
  try {
    inspect()
  } catch (error) {
    problems.push(`${label}: ${error.message}`)
  }
}

if (mode === 'performance') {
  const test = 'TestEventStoreScaleAcceptance'
  const sizes = ['1024-1024', '8192-1024', '32768-1024', '1024-16384', '1024-65536']
  check('EventStore', () => readGo('eventstore.jsonl', 'eventstore-scale', {
    [scale]: [test, ...sizes.map(size => `${test}/${size}`)],
  }))
  for (const mode of ['steady', 'stress']) check(`massd ${mode}`, () => readMassd(mode))
  check('Superagent', () => readLoad('superagent-load', integration, 'TestTriggerDispatchPerformance',
    json('superagent.json').cleanup_verified &&
    /^--- PASS: TestTriggerDispatchPerformance\b/m.test(read('superagent.log'))))
} else {
  check('Go race suite', () => readGo('go.jsonl', 'go-race', requiredGo))
  check('Playwright', readPlaywright)
}

writeFileSync(join(directory, 'cases.json'), JSON.stringify(rows, null, 2) + '\n')
writeFileSync(join(directory, 'packages.json'), JSON.stringify(packages, null, 2) + '\n')

const summary = [
  `## ${mode === 'performance' ? 'Offline performance' : 'Offline tests'}`,
  '',
  `Commit \`${read('source-sha').trim()}\`. Counts include test and subtest identities.`,
  '',
  '| ISTQB level | Passed | Failed | Skipped | Incomplete |',
  '| --- | ---: | ---: | ---: | ---: |',
]
for (const level of levels) {
  const counts = ['pass', 'fail', 'skip', 'incomplete'].map(status =>
    rows.filter(row => row.level === level && row.status === status).length)
  summary.push(`| ${level} | ${counts.join(' | ')} |`)
}
summary.push('', '### Selected cases', '', '| Configuration | Case | Result | Seconds |',
  '| --- | --- | --- | ---: |')
for (const row of rows.filter(row => row.configuration === 'playwright-fixture' ||
    mode === 'performance' || requiredGo[row.package]?.includes(row.test) ||
    row.status === 'skip' || row.status === 'incomplete' ||
    (row.status === 'fail' && !row.test.includes('/')))) {
  const note = row.status === 'skip' && expectedSkips.has(row.test) ? ` (${expectedSkips.get(row.test)})` : ''
  summary.push(`| ${row.configuration} | ${row.test.replaceAll('|', '\\|')} | ${row.status}${note} | ${row.seconds ?? ''} |`)
}
summary.push('', 'Real Agents, models, external Triggers and channels, recording generation, and release acceptance are on demand.')
summary.push('', 'See the job artifacts or local report directory for full identities, suite times, and logs.')
if (problems.length) summary.push('', '### Report errors', '', ...problems.map(problem => `- ${problem}`))
const markdown = summary.join('\n') + '\n'
writeFileSync(join(directory, 'summary.md'), markdown)
process.stdout.write(markdown)
if (problems.length) process.exitCode = 1
