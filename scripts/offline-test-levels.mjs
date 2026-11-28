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

const testJobs = {
  'component': component,
  'component-integration': integration,
  'system': system,
}

function goJob(pkg, test) {
  const level = goLevel(pkg, test)
  if (level === external) {
    // Preserve the existing guarded skip in the PR inventory.
    return test === 'TestWatchdogRealCodex' ? 'component-integration' : 'component'
  }
  return Object.keys(testJobs).find(job => testJobs[job] === level)
}

export { levels, root, core, replay, massIntegration, smoke, browserFixtures, goLevel, goJob, testJobs, integration, system }
