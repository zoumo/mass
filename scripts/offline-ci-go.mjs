import { spawn, spawnSync } from 'node:child_process'
import { closeSync, mkdirSync, openSync, readFileSync, writeFileSync } from 'node:fs'
import { dirname, join, resolve } from 'node:path'
import { goJob, root, testJobs } from './offline-test-levels.mjs'

const [operation, fixtureDirectory, job, reportDirectory] = process.argv.slice(2)
const fixtures = resolve(fixtureDirectory)
const manifest = join(fixtures, 'test-plan.json')
const packages = [
  './massd', './massd/pkg/...', './massd/tests/integration', './massd/tests/simulation',
  './massd/examples/sdkprobe', './internal/...', './cmd/massd/...', './cmd/massctl/...',
  './cmd/mass-record-diagnose/...', './extensions/cua/...', './superagent/...', './cmd/superagent/...',
]
const packageConcurrency = 2
const testConcurrency = 4
const timeout = '900s'
const flags = ['-p', String(packageConcurrency), '-parallel', String(testConcurrency), '-timeout=' + timeout]

function command(program, args, options) {
  const result = spawnSync(program, args, { encoding: 'utf8', maxBuffer: 16 * 1024 * 1024, stdio: ['pipe', 'pipe', 'inherit'], ...options })
  if (result.error) throw result.error
  if (result.status !== 0) throw new Error(`${program} ${args.join(' ')} exited with ${result.status ?? result.signal}`)
  return result.stdout
}

function buildPlan() {
  const listed = command('go', ['list', '-race', '-json=ImportPath,Dir,TestGoFiles,XTestGoFiles', ...packages])
  const inventory = command('go', ['run', 'scripts/test-inventory.go'], { input: listed })
  const plan = Object.fromEntries(Object.keys(testJobs).map(name => [name, []]))
  const seen = new Set()
  for (const line of inventory.trim().split('\n')) {
    const { importPath, tests } = JSON.parse(line)
    if (!importPath.startsWith(root) || seen.has(importPath)) throw new Error(`Unexpected package ${importPath}`)
    seen.add(importPath)
    const pkg = importPath.slice(root.length)
    const selections = new Map()
    for (const test of tests) {
      const owner = goJob(pkg, test)
      if (!owner) throw new Error(`Missing job for ${pkg} ${test}`)
      if (!selections.has(owner)) selections.set(owner, [])
      selections.get(owner).push(test)
    }
    if (!selections.size) selections.set(goJob(pkg, ''), [])
    const binary = selections.size > 1 ? join('go-test', pkg + '.test') : undefined
    if (binary) {
      const path = join(fixtures, binary)
      mkdirSync(dirname(path), { recursive: true })
      console.log(`Building shared Go race test binary for ${pkg}`)
      command('go', ['test', '-race', '-c', '-o', path, './' + pkg], { stdio: 'inherit' })
    }
    for (const [owner, selected] of selections) {
      plan[owner].push({ package: pkg, tests: selected.sort(), binary })
    }
  }
  for (const [name, selection] of Object.entries(plan)) {
    if (!selection.some(entry => entry.tests.length)) throw new Error(`Empty Go test selection for ${name}`)
    console.log(`${name}: ${selection.reduce((n, entry) => n + entry.tests.length, 0)} top-level Go tests`)
  }
  writeFileSync(manifest, JSON.stringify(plan, null, 2) + '\n')
}

function runToLog(args, cwd, file) {
  return new Promise((resolve, reject) => {
    const output = openSync(file, 'w')
    const child = spawn('go', args, { cwd, stdio: ['ignore', output, 'inherit'] })
    closeSync(output)
    child.once('error', reject)
    child.once('close', code => resolve(code === 0))
  })
}

async function runLayer() {
  if (!Object.hasOwn(testJobs, job)) throw new Error(`Unknown test job ${job}`)
  const report = resolve(reportDirectory)
  const selection = JSON.parse(readFileSync(manifest, 'utf8'))[job]
  writeFileSync(join(report, 'selection.json'), JSON.stringify(selection, null, 2) + '\n')
  const ordinary = selection.filter(entry => !entry.binary)
  const shared = selection.filter(entry => entry.binary)
  const logs = []
  let passed = true
  if (ordinary.length) {
    const file = join(report, 'go-packages.jsonl')
    logs.push(file)
    passed = await runToLog(['test', '-json', '-race', '-count=1', ...flags, ...ordinary.map(entry => './' + entry.package)], process.cwd(), file)
  }
  // Match the existing package concurrency while reusing one test executable per shared package.
  for (let start = 0; start < shared.length; start += packageConcurrency) {
    const outcomes = await Promise.all(shared.slice(start, start + packageConcurrency).map(entry => {
      const file = join(report, entry.package.replaceAll('/', '-') + '.jsonl')
      logs.push(file)
      const pattern = `^(${entry.tests.join('|')})$`
      const args = ['tool', 'test2json', '-t', '-p', root + entry.package, join(fixtures, entry.binary),
        '-test.v=test2json', '-test.count=1', '-test.parallel=' + testConcurrency, '-test.timeout=' + timeout, '-test.paniconexit0', '-test.run', pattern]
      return runToLog(args, resolve(entry.package), file)
    }))
    passed = passed && outcomes.every(Boolean)
  }
  writeFileSync(join(report, 'go.jsonl'), logs.map(file => readFileSync(file, 'utf8')).join(''))
  if (!passed) process.exitCode = 1
}

if (operation === 'local') {
  command('bash', ['scripts/test-superagent-go.sh', fixtureDirectory, '-json', ...flags, ...packages], { stdio: 'inherit' })
} else if (operation === 'prepare') buildPlan()
else if (operation === 'run') await runLayer()
else throw new Error(`Unknown operation ${operation}`)
