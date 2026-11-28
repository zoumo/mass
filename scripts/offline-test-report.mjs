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
  TestObserverBrowserFixture: /observer browser fixture ready at [^\r\n]*/g,
  TestRoutingObserverBrowserFixture: /routing browser fixture ready endpoint=[^\r\n]*/g,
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
const fixtures = []
let playwrightSeconds
const read = name => readFileSync(join(directory, name), 'utf8')
const json = name => JSON.parse(read(name))

function optionalLog(name) {
  try {
    return read(name)
  } catch {
    return ''
  }
}

function hasSeconds(seconds) {
  return Number.isFinite(seconds) && seconds >= 0
}

function goDurationSeconds(duration) {
  if (!duration || !/^(?:[\d.]+(?:ns|[uµμ]s|ms|s|m|h))+$/.test(duration)) return undefined
  const scale = { ns: 1e-9, us: 1e-6, 'µs': 1e-6, 'μs': 1e-6, ms: 1e-3, s: 1, m: 60, h: 3600 }
  return [...duration.matchAll(/([\d.]+)(ns|[uµμ]s|ms|s|m|h)/g)]
    .reduce((total, [, value, unit]) => total + Number(value) * scale[unit], 0)
}

function goTerminal(log, test) {
  return log.match(new RegExp('--- (PASS|FAIL): ' + test + ' \\(([\\d.]+)s\\)'))
}

function readGo(file, configuration, required) {
  const cases = new Map()
  const packageStarts = new Map()
  const firstTests = new Map()
  for (const line of read(file).trim().split('\n').filter(Boolean)) {
    const { Package, Test, Action, Elapsed, Time } = JSON.parse(line)
    if (!Package) continue
    const pkg = Package.replace(root, '')
    if (!Test) {
      if (Action === 'start' && Number.isFinite(Date.parse(Time))) packageStarts.set(pkg, Date.parse(Time))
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
        const seconds = (Date.parse(Time) - packageStarts.get(pkg)) / 1000
        if (hasSeconds(seconds)) firstTests.set(pkg, seconds)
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
  const log = optionalLog('playwright.log')
  for (const [test, readyPattern] of Object.entries(browserFixtures)) {
    const starts = [...log.matchAll(new RegExp(`=== RUN\\s+${test}\\b`, 'g'))].length
    const passes = [...log.matchAll(new RegExp(`--- PASS: ${test} \\(([\\d.]+)s\\)`, 'g'))]
    const readiness = [...log.matchAll(readyPattern)]
    const ready = readiness.length
    const status = starts === 1 && ready === 1 && passes.length === 1 ? 'pass' : 'fail'
    const terminal = goTerminal(log, test)
    const seconds = terminal ? Number(terminal[2]) : undefined
    const readySeconds = goDurationSeconds(readiness[0]?.[0].match(/\belapsed=(\S+)/)?.[1])
    fixtures.push({ configuration: 'playwright-fixture', package: core, test, status,
      readySeconds: hasSeconds(readySeconds) ? readySeconds : undefined,
      lifetimeSeconds: hasSeconds(seconds) ? seconds : undefined })
    rows.push({ configuration: 'playwright-fixture', level: system, package: core, test, status, seconds })
    if (status === 'fail') problems.push(`${test}: expected one fixture start, readiness, and clean exit, got ${starts} starts, ${ready} ready, and ${passes.length} passes`)
  }

  const browser = optionalLog('browser').trim()
  const report = json('playwright.json')
  if (hasSeconds(report.stats?.duration)) playwrightSeconds = report.stats.duration / 1000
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
        rows.push({ configuration: browser ? `playwright-${browser}` : 'playwright', level: system, package: spec.file,
          test: [...titles, spec.title].join(' > '), project: test.projectName, projectId: test.projectId, specId: spec.id,
          status, seconds: result?.status !== 'skipped' && hasSeconds(result?.duration)
            ? result.duration / 1000 : undefined })
      }
    }
    for (const child of suite.suites ?? []) visit(child, titles)
  }

  for (const suite of report.suites) visit(suite)
  if (!seen.size) problems.push('No Playwright cases reported')
  if (report.errors.length) problems.push('Playwright reported runner errors')
}

function readLoad(name, level, test, passed, details = {}) {
  const status = passed ? 'pass' : 'fail'
  rows.push({ configuration: name, level, package: '', test, status, ...details })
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

function stageTimings() {
  const stages = []
  function add(id, source, seconds, parent) {
    if (hasSeconds(seconds)) stages.push({ id, source, seconds, parent })
  }

  function shellTime(id, file, fixtureBuild) {
    const log = optionalLog(file)
    const seconds = [...log.matchAll(/^real[ \t]+(?:(\d+)m)?(\d+(?:[.,]\d+)?)s\r?$/gm)]
      .map(([, minutes, seconds]) => Number(minutes ?? 0) * 60 + Number(seconds.replace(',', '.')))
    if (fixtureBuild && log.includes(fixtureBuild.marker)) {
      add(fixtureBuild.id, file, seconds[0], id)
      // A partial log can end after the inner timer. The outer timer is last.
      if (seconds.length < 2) return
    }
    add(id, file, seconds.at(-1))
  }

  if (mode === 'performance') {
    shellTime('release-build', 'build.log')
    shellTime('eventstore-scale', 'eventstore.log')
    shellTime('massd-steady', 'massd-steady.log')
    shellTime('massd-stress', 'massd-stress.log')
    shellTime('superagent-load', 'superagent.log')
  } else {
    shellTime('massd-build', 'massd-build.log')
    shellTime('go-race', 'go-setup.log', { id: 'go-fixture-build', marker: 'Preparing Go race fixtures' })
    shellTime('web-build', 'web-build.log')
    shellTime('playwright', 'playwright.log', { id: 'playwright-fixture-build', marker: 'Preparing Playwright fixtures' })
    add('playwright-runner', 'playwright.json', playwrightSeconds, 'playwright')
  }
  return stages
}

function slowestFirst(left, right) {
  const elapsed = (right.seconds ?? -1) - (left.seconds ?? -1)
  if (elapsed) return elapsed
  const identity = ({ configuration, package: pkg, projectId, project, test, specId }) =>
    JSON.stringify([configuration, pkg, projectId, project, test, specId])
  const a = identity(left)
  const b = identity(right)
  if (a === b) return 0
  return a < b ? -1 : 1
}

function sumSeconds(entries) {
  return entries.length ? Number(entries.reduce((total, row) => total + row.seconds, 0).toFixed(3)) : undefined
}

function timingReport(sourceSha) {
  const stages = stageTimings()
  const measuredStages = stages.filter(stage => stage.parent === undefined)
  const cases = rows.filter(row => row.status !== 'skip' && row.configuration !== 'playwright-fixture' &&
    hasSeconds(row.seconds)).sort(slowestFirst)
  const totals = levels.map(level => {
    const included = cases.filter(row => row.level === level &&
      (row.configuration.startsWith('playwright') || !row.test.includes('/')))
    return { level, timedCases: included.length, caseSeconds: sumSeconds(included) }
  })
  return {
    sourceSha,
    mode,
    recordedStageWallSeconds: sumSeconds(measuredStages),
    stages,
    levels: totals,
    goPackages: packages.filter(pkg => pkg.status !== 'skip' &&
      (hasSeconds(pkg.seconds) || hasSeconds(pkg.secondsBeforeFirstTest))).sort(slowestFirst),
    cases,
    fixtures,
  }
}

function appendTimingSummary(summary, timings) {
  const seconds = value => hasSeconds(value) ? value.toFixed(3) : '—'
  const cell = value => value.replaceAll('|', '\\|')
  const wall = hasSeconds(timings.recordedStageWallSeconds)
    ? `Recorded stage wall time: **${seconds(timings.recordedStageWallSeconds)} s**. The total sums only measured outer stages.`
    : 'Recorded stage wall time is unavailable.'
  summary.push('', '### Timing', '',
    wall,
    'Case time sums top-level Go tests and browser cases with elapsed times. Parallel cases can overlap.',
    'Go subtests appear in the ranking. Fixture lifetimes overlap the Playwright run.',
    '', '| Stage | Wall seconds | Parent stage |', '| --- | ---: | --- |')
  for (const stage of timings.stages) {
    summary.push(`| ${stage.id} | ${seconds(stage.seconds)} | ${stage.parent ?? ''} |`)
  }
  summary.push('', '| ISTQB level | Timed cases | Case seconds |', '| --- | ---: | ---: |')
  for (const row of timings.levels) {
    summary.push(`| ${row.level} | ${row.timedCases} | ${seconds(row.caseSeconds)} |`)
  }
  if (timings.fixtures.length) {
    summary.push('', '| Playwright fixture | Ready seconds | Lifetime seconds |', '| --- | ---: | ---: |')
    for (const fixture of timings.fixtures) {
      summary.push(`| ${fixture.test} | ${seconds(fixture.readySeconds)} | ${seconds(fixture.lifetimeSeconds)} |`)
    }
  }
  const goPackages = timings.goPackages.filter(pkg => hasSeconds(pkg.seconds))
  const goCases = timings.cases.filter(row => !row.configuration.startsWith('playwright'))
  const browserCases = timings.cases.filter(row => row.configuration.startsWith('playwright'))
  for (const [label, entries] of [['Go packages', goPackages], ['Go cases', goCases], ['Playwright cases', browserCases]]) {
    if (!entries.length) continue
    summary.push('', `#### Slowest ${label}`, '', '| Configuration | Identity | Seconds |', '| --- | --- | ---: |')
    for (const row of entries.slice(0, 5)) {
      const identity = [row.package, row.project, row.test].filter(Boolean).join(' · ')
      summary.push(`| ${row.configuration} | ${cell(identity)} | ${seconds(row.seconds)} |`)
    }
  }
}

if (mode === 'performance') {
  const test = 'TestEventStoreScaleAcceptance'
  const sizes = ['1024-1024', '8192-1024', '32768-1024', '1024-16384', '1024-65536']
  check('EventStore', () => readGo('eventstore.jsonl', 'eventstore-scale', {
    [scale]: [test, ...sizes.map(size => `${test}/${size}`)],
  }))
  for (const mode of ['steady', 'stress']) check(`massd ${mode}`, () => readMassd(mode))
  const superagentTest = 'TestTriggerDispatchPerformance'
  const superagentLog = optionalLog('superagent.log')
  const terminal = goTerminal(superagentLog, superagentTest)
  const packageResult = superagentLog.match(/^(ok|FAIL)[ \t]+(\S+)[ \t]+([\d.]+)s[ \t]*$/m)
  if (packageResult?.[2] === root + core) {
    packages.push({ package: core, configuration: 'superagent-load',
      status: packageResult[1] === 'ok' ? 'pass' : 'fail', seconds: Number(packageResult[3]) })
  }
  let passed = false
  check('Superagent', () => {
    passed = json('superagent.json').cleanup_verified && /^--- PASS: TestTriggerDispatchPerformance\b/m.test(superagentLog)
  })
  readLoad('superagent-load', integration, superagentTest, passed,
    { package: core, seconds: terminal ? Number(terminal[2]) : undefined })
} else {
  check('Go race suite', () => readGo('go.jsonl', 'go-race', requiredGo))
  check('Playwright', readPlaywright)
}

const sourceSha = read('source-sha').trim()
const writeJSON = (name, value) => writeFileSync(join(directory, name), JSON.stringify(value, null, 2) + '\n')
writeJSON('cases.json', rows)
writeJSON('packages.json', packages)
const timings = timingReport(sourceSha)
writeJSON('timings.json', timings)

const summary = [
  `## ${mode === 'performance' ? 'Offline performance' : 'Offline tests'}`,
  '',
  `Commit \`${sourceSha}\`. Counts include test and subtest identities.`,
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
appendTimingSummary(summary, timings)
if (problems.length) summary.push('', '### Report errors', '', ...problems.map(problem => `- ${problem}`))
const markdown = summary.join('\n') + '\n'
writeFileSync(join(directory, 'summary.md'), markdown)
process.stdout.write(markdown)
if (problems.length) process.exitCode = 1
