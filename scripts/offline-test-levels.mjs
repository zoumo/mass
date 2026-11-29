import { privateGoTests } from './offline-test-private.mjs'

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
const smoke = 'internal/testpeer/cmd/massd-smoke'
const browserFixtures = {
  TestObserverBrowserFixture: /observer browser fixture ready at [^\r\n]*/g,
  TestRoutingObserverBrowserFixture: /routing browser fixture ready endpoint=[^\r\n]*/g,
}
// Keep these selectors until their migration tickets move the tests or register
// the remaining private cases. Each selector applies only to its old packages.
const legacyLevels = {
  [core]: top => {
    if (top === 'TestSystemIssueQuotedReply' || Object.hasOwn(browserFixtures, top)) return system
    return /^Test(PermanentHandshakeRejection|CoreProbesWithoutAdmission|IssueSubmissionReceipt|IssueDeliveredWithoutLiveObservation|ScheduledTaskRules?|ScheduledTaskNewYorkLeapYearEnd|EventCandidates|SessionReuseRequiresMatchingProfileAndLocation|RoleMCPEndpointDefaultsToLoopback|StartupQueryIndexNamesMatchSchema|ReadAllowedHostsConfig|MCPHTTPRouteContract)/.test(top)
      ? component : integration
  },
  [massIntegration]: top =>
    /^Test((File)?EntrypointSuite|WebSocketAuthSuite|InjectNativeDaemon|StructuredInputThroughNativeDaemon|MetadataBackendStartupFailures|DataDirectoryHasOneWriterAcrossPathAliases|DefaultRuntime|Ticket14ExplicitCreateCLI|Ticket06CLILoadRPCHistoryAndFutureEvents)/.test(top)
      ? system : integration,
  [replay]: top => /^TestRecording(Gate|Audit|Rejects)/.test(top) ? component : system,
  [smoke]: top => top === 'TestSmokeRejectsInvalidCandidate' ? component : integration,
  'massd': () => integration,
  'massd/pkg/service': () => integration,
  'superagent/pkg/watchdog': () => integration,
  'superagent/triggers/dws': () => integration,
  'superagent/triggers/github': () => integration,
  'cmd/superagent/subcommand': () => integration,
}

const guardedOfflineTests = {
  'massd/pkg/eventstore/file': {
    TestEventStoreScaleAcceptance: 'scheduled performance suite',
  },
  'internal/recordingtest': {
    TestRecordingDiagnosticCodexMassSmoke: 'real Agent diagnostic on demand',
  },
  [smoke]: {
    TestSmokePeerProcess: 'child of the controlled smoke harness',
  },
  [core]: {
    TestTriggerDispatchPerformance: 'scheduled performance suite',
    ...Object.fromEntries(Object.keys(browserFixtures).map(test => [test, 'Playwright fixture configuration'])),
  },
  'superagent/pkg/watchdog': {
    TestWatchdogRealCodex: 'real Agent on demand',
  },
}

const realAgentJobs = {
  'internal/recordingtest TestRecordingDiagnosticCodexMassSmoke': 'component',
  'superagent/pkg/watchdog TestWatchdogRealCodex': 'component-integration',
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
  if (pkg === 'massd/examples/sdkprobe') return integration
  for (const [path, level] of Object.entries(packageTrees)) {
    if (pkg === path || pkg.startsWith(path + '/')) return level
  }
  return component
}

function goLevel(pkg, test) {
  const top = test.split('/')[0]
  if (Object.hasOwn(realAgentJobs, `${pkg} ${top}`)) return external
  const registered = privateGoTests.find(entry => entry.package === pkg && entry.test === top)
  if (registered) return registered.level
  const legacy = legacyLevels[pkg]
  if (legacy) return legacy(top)
  // Baseline policy covers the complete legacy Trigger adapter trees.
  if (/^superagent\/triggers\/(dws|github)\//.test(pkg)) return integration
  return packageLevel(pkg)
}

const testJobs = {
  'component': component,
  'component-integration': integration,
  'system': system,
}

function goJob(pkg, test) {
  const level = goLevel(pkg, test)
  if (level === external) return realAgentJobs[`${pkg} ${test.split('/')[0]}`]
  return Object.keys(testJobs).find(job => testJobs[job] === level)
}

export {
  levels, root, core, replay, massIntegration, smoke, browserFixtures, goLevel, goJob, packageLevel,
  testJobs, integration, system, guardedOfflineTests, privateGoTests, realAgentJobs,
}
