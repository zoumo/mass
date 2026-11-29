// Entries use exact repository-relative Go import paths and top-level test names.
// Delete an entry when a public scenario in the owning test directory replaces it.
const privateGoTests = [
  {
    package: 'superagent/pkg/core',
    test: 'TestCUAHTTPSessionOwnershipAndCleanup',
    level: 'Component Integration Testing',
    configuration: 'go-race',
    module: 'Core CUA',
    privateAccess: 'Seed role bindings in the Core store.',
    moveWhen: 'A public flow issues both roles and cleanup is observable through HTTP and the Relay peer.',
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
    privateAccess: 'Seed a binding, shorten the private idle timeout, and inspect the private MCP session map.',
    moveWhen: 'A public flow provides the idle setup and proves session and PTY release at the protocol boundaries.',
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
