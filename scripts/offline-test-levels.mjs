const component = 'Component Testing'
const integration = 'Component Integration Testing'
const system = 'System Testing'
const external = 'System Integration Testing'
const acceptance = 'Acceptance Testing'
const levels = [component, integration, system, external, acceptance]
const root = 'github.com/zoumo/mass/'
const core = 'superagent/pkg/core'
const superagentSystem = 'superagent/tests/system'
const browserFixturePackage = superagentSystem + '/browserfixture'
const replay = 'massd/tests/system/replay'
const smoke = 'massd/tests/componentintegration/smoke'
const corePerformance = 'superagent/tests/componentintegration/performance'
const codexDiagnosis = 'massd/tests/systemintegration/codex'
const watchdogClaude = 'superagent/tests/systemintegration/watchdog'
const browserFixtures = {
  TestObserverBrowserFixture: /observer browser fixture ready at [^\r\n]*/g,
  TestRoutingObserverBrowserFixture: /routing browser fixture ready endpoint=[^\r\n]*/g,
}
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
  },
  [watchdogClaude]: {
    TestWatchdogRealClaude: {
      job: 'component-integration',
      reason: 'set SUPERAGENT_WATCHDOG_REAL_CLAUDE to the real Claude Code executable',
    },
  },
  'superagent/tests/componentintegration/core': {
    TestOperatorAndEmbeddedMASSViaDeploymentAddress: { reason: 'no non-loopback IPv4 interface available', optional: true },
    TestPullRequestLegacyProcessUpgrade: {
      reason: 'set SUPERAGENT_V29_CORE to the Core binary built from b09c80ef',
      optional: true,
    },
  },
}

const packageTrees = {
  'massd/tests/componentintegration': integration,
  'superagent/tests/componentintegration': integration,
  'superagent/triggers/tests/componentintegration': integration,
  'massd/tests/system': system,
  [superagentSystem]: system,
  'massd/tests/systemintegration': external,
  'superagent/tests/systemintegration': external,
  'massd/tests/acceptance': acceptance,
  'superagent/tests/acceptance': acceptance,
}

function packageLevel(pkg) {
  // The scheduled load driver is invoked by test:performance.
  const loadDriver = 'massd/tests/performance'
  if (pkg === loadDriver || pkg.startsWith(loadDriver + '/')) return undefined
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

export {
  levels, root, core, corePerformance, replay, smoke, superagentSystem, browserFixturePackage, browserFixtures,
  packageLevel, jobForLevel, testJobs, integration, system, guardedOfflineTests,
}
