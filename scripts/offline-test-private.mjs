// Entries use exact repository-relative Go import paths and top-level test names.
// Delete an entry when a public scenario in the owning test directory replaces it.
const privateGoTests = [
  {
    package: 'massd/pkg/service',
    test: 'TestUnexpectedRelayEOFIsolatesOriginalSession',
    level: 'Component Integration Testing',
    configuration: 'go-race',
    module: 'massd Service',
    privateAccess: 'Attach a real relay to a seeded run and lane, then invoke the private state handler.',
    moveWhen: 'A public RuntimeSession fixture exposes the same EOF and state-write ordering and proves sibling isolation.',
  },
  ...[
    'TestCloseSettlesPendingWithoutHandleUsingReleaseProof',
    'TestCloseSettlesPendingBufferedEventsBeforeOffline',
    'TestCloseRetriesPendingReleaseAfterStatusFailure',
  ].map(test => ({
    package: 'massd/pkg/service',
    test,
    level: 'Component Integration Testing',
    configuration: 'go-race',
    module: 'massd Service',
    privateAccess: 'Seed or inspect the private pending reservation while the RuntimeSession and Store settle release.',
    moveWhen: 'A public RuntimeSession fixture reproduces the pending reservation and exposes the same release and Store readback.',
  })),
  ...[
    'TestSessionWaitRetainsUnreleasedOwnerAndDrainsTail',
    'TestSessionCloseRetriesTailFlushWithoutNativeClose',
    'TestSessionLateWaitCannotReleaseReplacement',
  ].map(test => ({
    package: 'massd/pkg/service',
    test,
    level: 'Component Integration Testing',
    configuration: 'go-race',
    module: 'massd Service',
    privateAccess: 'Seed the private run and lane and control the observation and owner transitions.',
    moveWhen: 'A public RuntimeSession fixture controls the same observation and ownership transitions with durable state readback.',
  })),
  {
    package: 'superagent/core/pkg/server',
    test: 'TestCUAHTTPPTYShutdownCancelsAdmittedStart',
    level: 'Component Integration Testing',
    configuration: 'go-race',
    module: 'Core CUA',
    privateAccess: 'Seed a role binding in the Core store and call Core shutdown while target resolution is blocked.',
    moveWhen: 'A public fixture can issue the binding and shut down Core while the Relay peer verifies cancellation and process exit.',
  },
  {
    package: 'superagent/core/pkg/server',
    test: 'TestCUAHTTPNativeProcesses',
    level: 'Component Integration Testing',
    configuration: 'go-race',
    module: 'Core CUA',
    privateAccess: 'Seed bindings and revoke one binding in a private store transaction.',
    moveWhen: 'A public flow issues and revokes the role while the Relay peer observes process exit.',
  },
  {
    package: 'superagent/core/pkg/server',
    test: 'TestCUAHTTPNativePTYIdleCleanup',
    level: 'Component Integration Testing',
    configuration: 'go-race',
    module: 'Core CUA',
    privateAccess: 'Seed a binding, shorten the private idle timeout, and inspect binding-owned PTY state.',
    moveWhen: 'A public fixture can control idle expiry and verify that a new PTY starts only after the prior one exits.',
  },
  {
    package: 'superagent/core/pkg/server',
    test: 'TestCUAHTTPStaticDesktopTools',
    level: 'Component Integration Testing',
    configuration: 'go-race',
    module: 'Core CUA',
    privateAccess: 'Seed the role bindings used by the desktop MCP requests.',
    moveWhen: 'A public flow issues the role and the Relay peer can verify the desktop requests.',
  },
]

export { privateGoTests }
