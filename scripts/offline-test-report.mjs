import { existsSync, readFileSync, writeFileSync } from 'node:fs'
import { isDeepStrictEqual } from 'node:util'
import { join } from 'node:path'

import {
  levels, root, core, corePerformance, replay, smoke, superagentSystem, browserFixturePackage, browserFixtures,
  guardedOfflineTests, jobForLevel, packageLevel, integration, system, testJobs, groups, groupFor, selectGo, coreIntegration,
} from './offline-test-levels.mjs'
import { privateGoTests } from './offline-test-private.mjs'

const [directory, mode = 'offline'] = process.argv.slice(2)
const stageOnly = mode === 'build' || mode === 'static'
const job = Object.hasOwn(testJobs, mode) || Object.hasOwn(groups, mode) ? mode : undefined
const aggregate = mode === 'offline' && existsSync(join(directory, 'test-plan.json'))
const scale = 'massd/pkg/eventstore/file'
const requiredGo = {
  [superagentSystem]: ['TestSystemTicketQuotedReply', 'TestSystemIssueDirectCompletion', 'TestSystemIssueMixedDelegation'],
  [coreIntegration]: ['TestCutoverTriggerTicketAcrossRestart', 'TestTriggerDispatchPressure'],
  'massd/tests/system/entrypoints': ['TestEntrypointSuite', 'TestFileEntrypointSuite'],
  'massd/tests/componentintegration': ['TestTicket08ContinuousInputWithApproval'],
  [smoke]: ['TestControlledCandidateSmoke'],
  'massd/examples/sdkprobe': ['TestProbeSuite'],
  'massd/tests/testsupport/recordingtest/audit': ['TestRecordingGate'],
  [replay]: ['TestCodexBasicReplay', 'TestCodexPermissionReplay',
    'TestClaudeBasicReplay', 'TestClaudePermissionReplay', 'TestClaudeCapturedUUIDReplay'],
}
function offlineGuard(pkg, test) {
  const guards = guardedOfflineTests[pkg]
  return guards && Object.hasOwn(guards, test) ? guards[test] : undefined
}

const rows = []
const problems = []
const packages = []
const observedGoCases = new Set()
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

function goTerminal(log, test) {
  return log.match(new RegExp('--- (PASS|FAIL): ' + test + ' \\(([\\d.]+)s\\)'))
}

function readGo(file, configuration, required, selection, target) {
  const cases = new Map()
  const packageStarts = new Map()
  const completedPackages = new Set()
  const firstTests = new Map()
  const guardOutput = new Map()
  for (const line of read(file).trim().split('\n').filter(Boolean)) {
    const { Package, Test, Action, Elapsed, Time, Output } = JSON.parse(line)
    if (!Package) continue
    const pkg = Package.replace(root, '')
    if (!Test) {
      if (Action === 'start' && Number.isFinite(Date.parse(Time))) packageStarts.set(pkg, Date.parse(Time))
      if (['pass', 'fail', 'skip'].includes(Action)) {
        if (completedPackages.has(pkg)) problems.push(`${pkg}: duplicate package completion`)
        completedPackages.add(pkg)
        packages.push({ package: pkg, configuration, ...(target && { job: target }), status: Action, seconds: Elapsed,
          secondsBeforeFirstTest: firstTests.get(pkg) })
      }
      if (Action === 'fail') problems.push(`${pkg}: Go package failed (see ${file})`)
      continue
    }
    const identity = `${pkg} ${Test}`
    const guard = configuration === 'go-race' ? offlineGuard(pkg, Test) : undefined
    if (Action === 'output' && guard) {
      const message = Output?.trimEnd().match(/^\s*.*\.go:\d+: (.*)$/)?.[1]
      if (message === guard.reason) guardOutput.set(identity, message)
    }
    if (!['run', 'pass', 'fail', 'skip'].includes(Action)) continue
    if (Action === 'run') {
      if (!firstTests.has(pkg) && packageStarts.has(pkg)) {
        const seconds = (Date.parse(Time) - packageStarts.get(pkg)) / 1000
        if (hasSeconds(seconds)) firstTests.set(pkg, seconds)
      }
      const configuredIdentity = JSON.stringify([configuration, pkg, Test])
      if (observedGoCases.has(configuredIdentity)) problems.push(`${identity}: ran more than once in ${configuration}`)
      observedGoCases.add(configuredIdentity)
      const top = Test.split('/')[0]
      const level = privateGoTests.find(entry => entry.package === pkg && entry.test === top)?.level ?? packageLevel(pkg)
      const row = { configuration, level, package: pkg, test: Test, status: 'incomplete' }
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

  if (selection) {
    const expectedPackages = new Set()
    const expectedCases = new Set()
    for (const { package: pkg, tests } of selection) {
      if (expectedPackages.has(pkg)) problems.push(`${pkg}: duplicate package in the selection`)
      expectedPackages.add(pkg)
      for (const test of tests) {
        const identity = `${pkg} ${test}`
        if (expectedCases.has(identity)) problems.push(`${identity}: duplicate planned test`)
        expectedCases.add(identity)
      }
    }
    for (const pkg of expectedPackages) {
      if (!completedPackages.has(pkg)) problems.push(`${pkg}: missing package completion`)
    }
    for (const pkg of completedPackages) {
      if (!expectedPackages.has(pkg)) problems.push(`${pkg}: unexpected package completion`)
    }
    for (const identity of expectedCases) {
      if (!cases.has(identity)) problems.push(`${identity}: missing planned test`)
    }
    for (const identity of cases.keys()) {
      const [pkg, test] = identity.split(' ')
      if (!expectedCases.has(`${pkg} ${test.split('/')[0]}`)) problems.push(`${identity}: ran outside its test job`)
    }
  }

  for (const [pkg, tests] of Object.entries(required)) {
    for (const test of tests) {
      const row = cases.get(`${pkg} ${test}`)
      if (row?.status !== 'pass') problems.push(`${pkg} ${test}: ${row?.status ?? 'missing'}`)
    }
  }
  for (const row of cases.values()) {
    const guard = configuration === 'go-race' ? offlineGuard(row.package, row.test) : undefined
    const identity = `${row.package} ${row.test}`
    if (row.status === 'skip') {
      if (guard && guardOutput.has(identity)) {
        row.skipReason = guardOutput.get(identity)
      } else {
        problems.push(`${identity}: unexpected skip or skip reason`)
      }
    } else if (guard && !guard.optional) {
      problems.push(`${identity}: expected to skip in the race suite`)
    }
    if (row.status === 'incomplete') problems.push(`${row.package} ${row.test}: missing terminal event`)
    if (row.status === 'fail') problems.push(`${row.package} ${row.test}: Go test failed`)
  }
}

function readPlaywright(planned) {
  const log = optionalLog('playwright.log')
  const leases = new Map(browserFixtures.map(scenario => [scenario, new Map()]))
  for (const [, scenario, pid, state, elapsed] of log.matchAll(/MASS_BROWSER_FIXTURE (\S+) (\d+) (\S+) ([\d.]+)/g)) {
    const processes = leases.get(scenario)
    if (!processes) {
      problems.push(`Unexpected Playwright fixture scenario: ${scenario}`)
      continue
    }
    const events = processes.get(pid) ?? []
    events.push({ state, seconds: Number(elapsed) })
    processes.set(pid, events)
    if (state === 'released' && (events.map(event => event.state).join(' ') !== 'start ready released' ||
      !events.every((event, index) => hasSeconds(event.seconds) && (!index || event.seconds >= events[index - 1].seconds)))) {
      problems.push(`Playwright fixture ${scenario} PID ${pid}: invalid fixture lifecycle`)
    }
  }
  for (const [test, processes] of leases) {
    const instances = [...processes.values()]
    const clean = instances.filter(events => events.map(event => event.state).join(' ') === 'start ready released')
    const status = instances.length > 0 && clean.length === instances.length ? 'pass' : 'fail'
    const readySeconds = clean.reduce((total, events) => total + events[1].seconds, 0)
    const seconds = clean.reduce((total, events) => total + events[2].seconds, 0)
    fixtures.push({ configuration: 'playwright-fixture', package: browserFixturePackage, test, status,
      instances: instances.length, readySeconds, lifetimeSeconds: seconds })
    rows.push({ configuration: 'playwright-fixture', level: system, package: browserFixturePackage, test, status, seconds })
    if (status === 'fail') problems.push(`${test}: expected every fixture instance to start, become ready and exit cleanly, got ${clean.length}/${instances.length}`)
  }

  const browser = optionalLog('browser').trim()
  const report = json('playwright.json')
  if (hasSeconds(report.stats?.duration)) playwrightSeconds = report.stats.duration / 1000
  const seen = new Set()
  const remaining = new Set(planned?.map(id => JSON.stringify(id)))
  if (planned && remaining.size !== planned.length) problems.push('Duplicate planned Playwright case')
  function visit(suite, parents = []) {
    const titles = [...parents, suite.title].filter(Boolean)
    for (const spec of suite.specs ?? []) {
      for (const test of spec.tests) {
        const identity = `${test.projectName} ${spec.file} ${[...titles, spec.title].join(' > ')}`
        if (planned && !remaining.delete(JSON.stringify([spec.id, test.projectId]))) {
          problems.push(`${identity}: ran outside the Playwright plan`)
        }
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
  for (const id of remaining) problems.push(`Missing planned Playwright case: ${id}`)
  if (!seen.size) problems.push('No Playwright cases reported')
  const { expected, unexpected, flaky, skipped } = report.stats ?? {}
  if (seen.size !== expected || unexpected !== 0 || flaky !== 0 || skipped !== 0) {
    problems.push('Playwright case results do not match the runner totals')
  }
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
  } else if (stageOnly) {
    shellTime('massd-build', 'massd-build.log')
    shellTime('web-build', 'web-build.log')
    shellTime('static-checks-and-release-builds', 'static-checks.log')
    shellTime('shared-go-fixture-build', 'go-fixture-build.log')
  } else if (aggregate) {
    shellTime('shared-go-fixture-build', 'go-fixture-build.log')
    for (const layer of Object.keys(testJobs)) shellTime(`go-race-${layer}`, `${layer}/go-setup.log`)
    shellTime('playwright', 'playwright.log')
    add('playwright-runner', 'playwright.json', playwrightSeconds, 'playwright')
  } else {
    shellTime('shared-go-fixture-build', 'go-fixture-build.log')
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
  summary.push('', '### Timing', '', wall)
  if (!stageOnly) {
    summary.push('Case time sums top-level Go tests and browser cases with elapsed times. Parallel cases can overlap.',
      'Go subtests appear in the ranking. Fixture lifetimes overlap the Playwright run.')
  }
  summary.push('', '| Stage | Wall seconds | Parent stage |', '| --- | ---: | --- |')
  for (const stage of timings.stages) {
    summary.push(`| ${stage.id} | ${seconds(stage.seconds)} | ${stage.parent ?? ''} |`)
  }
  if (stageOnly) return
  summary.push('', '| ISTQB level | Timed cases | Case seconds |', '| --- | ---: | ---: |')
  for (const row of timings.levels) {
    summary.push(`| ${row.level} | ${row.timedCases} | ${seconds(row.caseSeconds)} |`)
  }
  if (timings.fixtures.length) {
    summary.push('', '| Playwright fixture | Instances | Total ready seconds | Total lifetime seconds |', '| --- | ---: | ---: | ---: |')
    for (const fixture of timings.fixtures) {
      summary.push(`| ${fixture.test} | ${fixture.instances} | ${seconds(fixture.readySeconds)} | ${seconds(fixture.lifetimeSeconds)} |`)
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

function readSelection(target, plan, path = '') {
  const selection = json(path + 'selection.json')
  if (!selection.length) problems.push(`${target}: empty selection`)
  if (plan && !isDeepStrictEqual(selection, selectGo(plan, target))) {
    problems.push(`${target}: report selection differs from the shared test plan`)
  }
  const required = Object.fromEntries(Object.entries(requiredGo).filter(([pkg]) => {
    const layer = jobForLevel(packageLevel(pkg))
    return layer === target || groupFor(layer, pkg) === target
  }))
  readGo(path + 'go.jsonl', 'go-race', required, selection, target)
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
  const performancePackage = packageResult?.[2] === root + core ? core : corePerformance
  if (packageResult?.[2] === root + performancePackage) {
    packages.push({ package: performancePackage, configuration: 'superagent-load',
      status: packageResult[1] === 'ok' ? 'pass' : 'fail', seconds: Number(packageResult[3]) })
  }
  let passed = false
  check('Superagent', () => {
    passed = json('superagent.json').cleanup_verified && /^--- PASS: TestTriggerDispatchPerformance\b/m.test(superagentLog)
  })
  readLoad('superagent-load', integration, superagentTest, passed,
    { package: performancePackage, seconds: terminal ? Number(terminal[2]) : undefined })
} else if (stageOnly) {
  // These reports track stage timings without a test execution inventory.
} else if (job || aggregate) {
  const plan = existsSync(join(directory, 'test-plan.json')) ? json('test-plan.json') : undefined
  // Older layer reports saved only their selection. Older aggregates had a Go-only plan.
  const legacyLayer = !plan && Object.hasOwn(testJobs, job) && !existsSync(join(directory, 'top-level.jsonl'))
  const layers = Object.keys(testJobs)
  const legacyAggregate = aggregate && !Object.hasOwn(plan, 'web') &&
    layers.every(layer => !existsSync(join(directory, layer, 'test-plan.json')))
  if (!plan && !legacyLayer) problems.push('Missing shared test plan')
  if (aggregate) {
    for (const layer of layers) {
      check(layer, () => {
        if (!legacyAggregate && !isDeepStrictEqual(json(layer + '/test-plan.json'), plan)) {
          problems.push(`${layer}: layer plan differs from the shared test plan`)
        }
      })
      check(layer, () => readSelection(layer, plan, layer + '/'))
    }
  } else if (job !== 'web') {
    check('Go race suite', () => readSelection(job, plan))
  }
  if (aggregate || job === 'system' || job === 'web') {
    if (!legacyLayer && !legacyAggregate && !plan?.web?.length) problems.push('Missing Playwright inventory')
    check('Playwright', () => readPlaywright(plan?.web))
  }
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

const title = mode === 'build' ? 'Build shared fixtures' :
  mode === 'static' ? 'Static checks and release builds' :
  mode === 'performance' ? 'Offline performance' : job ? (groups[job] ?? testJobs[job]) : 'Offline tests'
const summary = [`## ${title}`, '', `Commit \`${sourceSha}\`.`]
if (!stageOnly) {
  summary.push('Counts include test and subtest identities.', '',
    '| ISTQB level | Passed | Failed | Skipped | Incomplete |', '| --- | ---: | ---: | ---: | ---: |')
  for (const level of levels) {
    const counts = ['pass', 'fail', 'skip', 'incomplete'].map(status =>
      rows.filter(row => row.level === level && row.status === status).length)
    summary.push(`| ${level} | ${counts.join(' | ')} |`)
  }
  summary.push('', '### Selected cases', '', '| ISTQB level | Configuration | Case | Result | Seconds |',
    '| --- | --- | --- | --- | ---: |')
  for (const row of rows.filter(row => row.configuration === 'playwright-fixture' ||
      mode === 'performance' || requiredGo[row.package]?.includes(row.test) ||
      row.status === 'skip' || row.status === 'incomplete' ||
      (row.status === 'fail' && !row.test.includes('/')))) {
    const note = row.skipReason ? ` (${row.skipReason})` : ''
    const identity = [row.package, row.test].filter(Boolean).join(' · ')
    summary.push(`| ${row.level} | ${row.configuration} | ${identity.replaceAll('|', '\\|')} | ${row.status}${note} | ${row.seconds ?? ''} |`)
  }
  summary.push('', 'Real Agents, models, external Triggers and channels, recording generation, and release acceptance are on demand.')
  summary.push('', 'See the job artifacts or local report directory for full identities, suite times, and logs.')
}
appendTimingSummary(summary, timings)
if (problems.length) summary.push('', '### Report errors', '', ...problems.map(problem => `- ${problem}`))
const markdown = summary.join('\n') + '\n'
writeFileSync(join(directory, 'summary.md'), markdown)
process.stdout.write(markdown)
if (problems.length) process.exitCode = 1
