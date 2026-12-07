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
    moveWhen: 'A public Driver fixture exposes the same EOF and state-write ordering and proves sibling isolation.',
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
    privateAccess: 'Seed or inspect the private pending reservation while the Driver and Store settle release.',
    moveWhen: 'A public Driver fixture reproduces the pending reservation and exposes the same release and Store readback.',
  })),
  ...[
    'TestObservationReconcilesTerminalTurnBeforeRelease',
    'TestObservationReconciliationFencesAmbiguousWork',
    'TestObservationReconciliationRetriesContestedRelease',
    'TestObservationReconciliationDiscardsLateTurnAfterOwnerChange',
  ].map(test => ({
    package: 'massd/pkg/service',
    test,
    level: 'Component Integration Testing',
    configuration: 'go-race',
    module: 'massd Service',
    privateAccess: 'Seed the private run and lane and control the observation and owner transitions.',
    moveWhen: 'A public Driver fixture controls the same observation and ownership transitions with durable state readback.',
  })),
  ...[
    {
      test: 'TestExporterShutdownDistinguishesUnsentAndUnknownWrites',
      privateAccess: 'Seed the Core store. Arm the CLI fault on a claimed SQLite intent and check its phase and retry time after SIGTERM.',
      moveWhen: 'A public fixture can cancel the CLI during preflight or after a write and verify retry or marker recovery after restart.',
    },
    {
      test: 'TestExporterProcessRedactsMulticaWritePayloads',
      privateAccess: 'Seed the Core store with exact synthetic credentials and runtime text. Read the recorded arguments and stdin from the CLI peer.',
      moveWhen: 'Public Core writes can seed the same Issue, Ticket, and Report inputs for verification at the CLI boundary.',
    },
    {
      test: 'TestExporterProcessReportRejectionKeepsProgress',
      privateAccess: 'Add a Report through the Core store and make the private candidate retry due after the CLI rejects the note.',
      moveWhen: 'Public Core setup and a controlled retry clock allow the CLI peer and Core metadata to prove that rejection preserves Report progress.',
    },
    {
      test: 'TestExporterProcessWorkspacePlacement',
      privateAccess: 'Seed Core records in SQLite and make retries due while the CLI peer changes card visibility and project placement.',
      moveWhen: 'Public Core setup and retry controls let the CLI peer verify workspace resolution, card placement, and recovery.',
    },
    {
      test: 'TestExporterProcessAmbiguous404KeepsBinding',
      privateAccess: 'Add Reports in the Core store and make retries due while the CLI peer hides and restores a bound card.',
      moveWhen: 'Public Core writes and retry controls reproduce the same 404 and verify card identity and Report progress.',
    },
    {
      test: 'TestExporterProcessRecovery',
      privateAccess: 'Seed and patch Core records in SQLite, build legacy state, and make candidate retries due for receipt-loss recovery.',
      moveWhen: 'A public fixture can supply the same Core changes, legacy state, and retry timing while the CLI peer injects receipt loss.',
    },
    {
      test: 'TestExporterUpgradesIssueTicketState',
      privateAccess: 'Reconstruct the v1 queue with its private schema and unresolved intents, then make the remaining retry due.',
      moveWhen: 'A versioned queue fixture and public retry controls can reproduce the same upgrade and unresolved-write cases.',
    },
  ].map(entry => ({
    package: 'superagent/exporter',
    level: 'Component Integration Testing',
    configuration: 'go-race',
    module: 'Superagent Exporter',
    ...entry,
  })),
  {
    package: 'superagent/pkg/core',
    test: 'TestCUAHTTPPTYShutdownCancelsAdmittedStart',
    level: 'Component Integration Testing',
    configuration: 'go-race',
    module: 'Core CUA',
    privateAccess: 'Seed a role binding in the Core store and call Core shutdown while target resolution is blocked.',
    moveWhen: 'A public fixture can issue the binding and shut down Core while the Relay peer verifies cancellation and process exit.',
  },
  {
    package: 'superagent/pkg/core',
    test: 'TestCUAHTTPNativeProcesses',
    level: 'Component Integration Testing',
    configuration: 'go-race',
    module: 'Core CUA',
    privateAccess: 'Seed bindings and revoke one binding in a private store transaction.',
    moveWhen: 'A public flow issues and revokes the role while the Relay peer observes process exit.',
  },
  {
    package: 'superagent/pkg/core',
    test: 'TestCUAHTTPNativePTYIdleCleanup',
    level: 'Component Integration Testing',
    configuration: 'go-race',
    module: 'Core CUA',
    privateAccess: 'Seed a binding, shorten the private idle timeout, and inspect binding-owned PTY state.',
    moveWhen: 'A public fixture can control idle expiry and verify that a new PTY starts only after the prior one exits.',
  },
  {
    package: 'superagent/pkg/core',
    test: 'TestCUAHTTPStaticDesktopTools',
    level: 'Component Integration Testing',
    configuration: 'go-race',
    module: 'Core CUA',
    privateAccess: 'Seed the role bindings used by the desktop MCP requests.',
    moveWhen: 'A public flow issues the role and the Relay peer can verify the desktop requests.',
  },
]

export { privateGoTests }
