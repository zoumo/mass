const component = 'Component Testing'
const integration = 'Component Integration Testing'
const system = 'System Testing'
const external = 'System Integration Testing'
const acceptance = 'Acceptance Testing'
const levels = [component, integration, system, external, acceptance]
const root = 'github.com/zoumo/mass/'
const coreIntegration = 'superagent/tests/componentintegration/core'
const core = 'superagent/core/pkg/server'
const superagentSystem = 'superagent/tests/system/core'
const browserFixturePackage = 'superagent/tests/system/browserfixture'
const replay = 'massd/tests/system/replay'
const smoke = 'massd/tests/componentintegration/smoke'
const corePerformance = 'superagent/tests/componentintegration/performance/triggers'
const codexDiagnosis = 'massd/tests/systemintegration/codex'
const watchdogClaude = 'superagent/tests/systemintegration/watchdog'
const browserFixtures = ['observer', 'routing', 'message-path', 'issue-block', 'session-reuse', 'native-chat',
  'disabled', 'traces', 'metrics', 'both', 'watchdog']
// These cases exercise the offline guards and keep their original skip reasons.
const guardedOfflineTests = {
  'massd/pkg/eventstore/file': {
    TestEventStoreScaleAcceptance: { reason: 'opt-in disk/memory acceptance' },
  },
  [codexDiagnosis]: {
    TestRecordingDiagnosticCodexMassSmoke: {
      job: 'component',
      reason: 'set MASS_DIAGNOSE_CODEX_MASS=1 for one real 60-second MASS/SDK smoke',
    },
  },
  [smoke]: {
    TestSmokePeerProcess: { reason: 'run as a controlled smoke child' },
  },
  [corePerformance]: {
    TestTriggerDispatchPerformance: { reason: 'run mise run superagent:test:perf with a candidate executable' },
  },
  [browserFixturePackage]: {
    TestObserverBrowserFixture: { reason: 'explicit browser fixture only' },
    TestRoutingObserverBrowserFixture: { reason: 'explicit routing browser fixture only' },
    TestWatchdogBrowserFixture: { reason: 'explicit Watchdog browser fixture only' },
    TestWatchdogBrowserFixtureCleanup: { reason: 'requires revision-matched offline Watchdog fixtures', optional: true },
  },
  [watchdogClaude]: {
    TestWatchdogRealClaude: {
      job: 'component-integration',
      reason: 'set SUPERAGENT_WATCHDOG_REAL_CLAUDE to the real Claude Code executable',
    },
  },
  [coreIntegration]: {
    TestStandaloneCoreOperatorViaDeploymentAddress: { reason: 'no non-loopback IPv4 interface available', optional: true },
  },
}

const packageTrees = {
  'massd/tests/componentintegration': integration,
  'superagent/tests/componentintegration': integration,
  'superagent/triggers/tests/componentintegration': integration,
  'massd/tests/system': system,
  'superagent/tests/system': system,
  'massd/tests/systemintegration': external,
  'superagent/tests/systemintegration': external,
  'massd/tests/acceptance': acceptance,
  'superagent/tests/acceptance': acceptance,
}

function packageLevel(pkg) {
  // The scheduled load driver is invoked by test:performance.
  const loadDriver = 'massd/tests/performance'
  if (pkg === loadDriver || pkg.startsWith(loadDriver + '/')) return undefined
  // Browser fixtures run as component guards in Go and as system fixtures in Playwright.
  if (pkg === browserFixturePackage) return component
  if (pkg === 'massd/examples/sdkprobe') return integration
  for (const [path, level] of Object.entries(packageTrees)) {
    if (pkg === path || pkg.startsWith(path + '/')) return level
  }
  return component
}

const testJobs = {
  'component': component,
  'component-integration': integration,
  'system': system,
}

function jobForLevel(level) {
  return Object.keys(testJobs).find(job => testJobs[job] === level)
}

// A layer is a reporting boundary. A CI group can span multiple layers.
const groups = {
  component,
  'massd-integration': 'massd Component Integration Testing',
  'core-integration': 'Superagent Core Component Integration Testing',
  'other-go': 'Other Component Integration and Go System Testing',
  web: 'Web System Testing',
}

function groupFor(layer, pkg) {
  if (layer === 'component') return 'component'
  if (layer === 'system') return 'other-go'
  if (pkg === 'cmd/massd' || pkg.startsWith('massd/')) return 'massd-integration'
  if (pkg.startsWith('superagent/core/') || pkg === coreIntegration || pkg.startsWith(coreIntegration + '/')) {
    return 'core-integration'
  }
  return 'other-go'
}

function selectGo(plan, target) {
  if (Object.hasOwn(testJobs, target)) return plan[target]
  if (!Object.hasOwn(groups, target)) throw new Error(`Unknown offline group ${target}`)
  return Object.keys(testJobs).flatMap(layer =>
    plan[layer].filter(entry => groupFor(layer, entry.package) === target))
}

export {
  groups, groupFor, selectGo, coreIntegration,
  levels, root, core, corePerformance, replay, smoke, superagentSystem, browserFixturePackage, browserFixtures,
  packageLevel, jobForLevel, testJobs, integration, system, guardedOfflineTests,
}
