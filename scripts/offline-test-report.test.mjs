import assert from 'node:assert/strict'
import { spawnSync } from 'node:child_process'
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { test } from 'node:test'
import { fileURLToPath } from 'node:url'
import { root, smoke } from './offline-test-levels.mjs'

const reportScript = fileURLToPath(new URL('./offline-test-report.mjs', import.meta.url))
const coreIntegration = 'superagent/tests/componentintegration/core'
const legacyTest = 'TestPullRequestLegacyProcessUpgrade'
const legacyReason = 'set SUPERAGENT_V29_CORE to the Core binary built from b09c80ef'
const required = {
  [coreIntegration]: ['TestCutoverTriggerIssueAcrossRestart', 'TestTriggerDispatchPressure'],
  'massd/tests/componentintegration': ['TestTicket08ContinuousInputWithApproval'],
  [smoke]: ['TestControlledCandidateSmoke'],
  'massd/examples/sdkprobe': ['TestProbeSuite'],
}

const scenarios = [
  { name: 'accepts the registered SUPERAGENT_V29_CORE skip', testName: legacyTest, status: 'skip',
    reason: legacyReason, expectedReason: legacyReason, exitCode: 0 },
  { name: 'rejects an unregistered optional skip', testName: 'TestUnregisteredOptionalSkip', status: 'skip',
    reason: legacyReason, exitCode: 1 },
  { name: 'rejects a registered skip with a different reason', testName: legacyTest, status: 'skip',
    reason: 'set SUPERAGENT_V29_CORE to a different build', exitCode: 1 },
  { name: 'accepts a passing run when SUPERAGENT_V29_CORE is available', testName: legacyTest, status: 'pass',
    exitCode: 0 },
]

for (const { name, testName, status, reason, expectedReason, exitCode } of scenarios) {
  test(name, context => {
    const directory = mkdtempSync(join(tmpdir(), 'mass-offline-report-'))
    context.after(() => rmSync(directory, { recursive: true, force: true }))
    const selection = Object.entries(required).map(([pkg, tests]) => ({
      package: pkg,
      tests: pkg === coreIntegration ? [...tests, testName] : tests,
    }))
    const events = selection.flatMap(({ package: pkg, tests }) => {
      const Package = root + pkg
      return [
        { Package, Action: 'start' },
        ...tests.flatMap(Test => {
          const isScenario = pkg === coreIntegration && Test === testName
          return [
            { Package, Test, Action: 'run' },
            ...(isScenario && reason ? [
              { Package, Test, Action: 'output', Output: `    pull_request_migration_process_test.go:21: ${reason}\n` },
            ] : []),
            { Package, Test, Action: isScenario ? status : 'pass', Elapsed: 0 },
          ]
        }),
        { Package, Action: 'pass', Elapsed: 0.01 },
      ]
    })
    writeFileSync(join(directory, 'source-sha'), 'synthetic\n')
    writeFileSync(join(directory, 'selection.json'), JSON.stringify(selection))
    writeFileSync(join(directory, 'go.jsonl'), events.map(event => JSON.stringify(event)).join('\n') + '\n')

    const report = spawnSync(process.execPath, [reportScript, directory, 'component-integration'], { encoding: 'utf8' })
    assert.ifError(report.error)
    assert.equal(report.status, exitCode, report.stderr || report.stdout)
    const cases = JSON.parse(readFileSync(join(directory, 'cases.json'), 'utf8'))
    const row = cases.find(row => row.package === coreIntegration && row.test === testName)
    assert.equal(row?.status, status)
    assert.equal(row.skipReason, expectedReason)
    if (exitCode !== 0) {
      assert.ok(report.stdout.includes(`${coreIntegration} ${testName}: unexpected skip or skip reason`), report.stdout)
    }
  })
}
