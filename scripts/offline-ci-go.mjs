import { spawn, spawnSync } from 'node:child_process'
import { appendFileSync, closeSync, mkdirSync, mkdtempSync, openSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { isDeepStrictEqual } from 'node:util'
import { dirname, join, resolve } from 'node:path'
import { guardedOfflineTests, jobForLevel, packageLevel, root, testJobs, groups, selectGo } from './offline-test-levels.mjs'
import { privateGoTests } from './offline-test-private.mjs'

const [operation, fixtureDirectory, job, reportDirectory] = process.argv.slice(2)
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

function discoverTests() {
  const listed = command('go', ['list', '-race', '-json=ImportPath,Dir,TestGoFiles,XTestGoFiles', './...'])
  const inventory = command('go', ['run', 'scripts/test-inventory.go'], { input: listed })
  return { listed, inventory }
}

export function planTests(inventory) {
  const plan = Object.fromEntries(Object.keys(testJobs).map(name => [name, []]))
  const privateByPackage = new Map()
  for (const entry of privateGoTests) {
    const owner = jobForLevel(entry.level)
    const defaultJob = jobForLevel(packageLevel(entry.package))
    const registered = privateByPackage.get(entry.package) ?? new Map()
    if (registered.has(entry.test) || Object.hasOwn(guardedOfflineTests[entry.package] ?? {}, entry.test) ||
        !defaultJob || !owner || owner === defaultJob || entry.configuration !== 'go-race' ||
        !entry.module || !entry.privateAccess || !entry.moveWhen) {
      throw new Error(`Invalid or overlapping private test registration: ${entry.package} ${entry.test}`)
    }
    registered.set(entry.test, owner)
    privateByPackage.set(entry.package, registered)
  }

  const seen = new Set()
  const sharedBinaries = new Map()
  for (const line of inventory.trim().split('\n')) {
    const { importPath, tests } = JSON.parse(line)
    if (!importPath.startsWith(root) || seen.has(importPath)) throw new Error(`Unexpected package ${importPath}`)
    seen.add(importPath)
    const pkg = importPath.slice(root.length)
    const defaultJob = jobForLevel(packageLevel(pkg))
    const privateTests = privateByPackage.get(pkg) ?? new Map()
    const guards = Object.entries(guardedOfflineTests[pkg] ?? {})
    for (const test of [...privateTests.keys(), ...guards.map(([name]) => name)]) {
      if (!tests.includes(test)) throw new Error(`Missing registered Go test: ${pkg} ${test}`)
    }

    const selections = new Map()
    if (defaultJob) {
      const ordinary = tests.filter(test => !privateTests.has(test))
      if (ordinary.length || !tests.length) selections.set(defaultJob, ordinary)
    }
    for (const [test, owner] of privateTests) {
      if (!selections.has(owner)) selections.set(owner, [])
      selections.get(owner).push(test)
    }
    for (const [test, { job: guardJob, reason, optional }] of guards) {
      if (!reason || (defaultJob ? guardJob !== undefined : !Object.hasOwn(testJobs, guardJob) || optional)) {
        throw new Error(`Invalid offline guard registration: ${pkg} ${test}`)
      }
      if (guardJob) {
        if (!selections.has(guardJob)) selections.set(guardJob, [])
        selections.get(guardJob).push(test)
      }
    }

    // Prebuild only packages reused across jobs.
    const binary = selections.size > 1 ? join('go-test', pkg + '.test') : undefined
    if (binary) sharedBinaries.set(pkg, binary)
    for (const [owner, selected] of selections) {
      const filtered = !defaultJob || selected.length !== tests.length
      plan[owner].push({ package: pkg, tests: selected.sort(), ...(binary && { binary }), ...(filtered && !binary && { filtered }) })
    }
  }

  for (const pkg of new Set([...privateByPackage.keys(), ...Object.keys(guardedOfflineTests)])) {
    if (!seen.has(root + pkg)) throw new Error(`Missing registered Go package: ${pkg}`)
  }
  for (const [name, selection] of Object.entries(plan)) {
    if (!selection.some(entry => entry.tests.length)) throw new Error(`Empty Go test selection for ${name}`)
  }
  for (const group of Object.keys(groups)) {
    if (group !== 'web' && !selectGo(plan, group).some(entry => entry.tests.length)) {
      throw new Error(`Empty Go test group: ${group}`)
    }
  }
  return { plan, sharedBinaries }
}

function discoverWeb() {
  const directory = mkdtempSync(join(tmpdir(), 'mass-playwright-list-'))
  const output = join(directory, 'inventory.json')
  let listing
  try {
    // Playwright imports the same files as a run. Defer node:test bodies to execution.
    command(process.execPath, ['--test-skip-pattern=.*', 'node_modules/.bin/playwright', 'test', '--list'], {
      cwd: 'superagent/web',
      env: { ...process.env, PLAYWRIGHT_JSON_OUTPUT_FILE: output },
      stdio: ['ignore', 'ignore', 'inherit'],
    })
    listing = JSON.parse(readFileSync(output, 'utf8'))
  } finally {
    rmSync(directory, { recursive: true, force: true })
  }
  const { suites, errors } = listing
  function ids(suite) {
    return [
      ...(suite.specs ?? []).flatMap(spec => spec.tests.map(test => [spec.id, test.projectId])),
      ...(suite.suites ?? []).flatMap(ids),
    ]
  }
  const web = suites.flatMap(ids)
  if (errors.length || !web.length || new Set(web.map(id => JSON.stringify(id))).size !== web.length) {
    throw new Error('Invalid Playwright inventory')
  }
  return web
}

function buildPlan(fixtures) {
  const { listed, inventory } = discoverTests()
  writeFileSync(join(fixtures, 'go-list.json'), listed)
  writeFileSync(join(fixtures, 'top-level.jsonl'), inventory)
  const { plan, sharedBinaries } = planTests(inventory)
  for (const [pkg, binary] of sharedBinaries) {
    const path = join(fixtures, binary)
    mkdirSync(dirname(path), { recursive: true })
    console.log(`Building shared Go race test binary for ${pkg}`)
    command('go', ['test', '-race', '-c', '-o', path, './' + pkg], { stdio: 'inherit' })
    appendFileSync(join(fixtures, 'fixture-builds.tsv'), `${binary}\tgo test -race -c ./${pkg}\n`)
  }
  for (const [name, selection] of Object.entries(plan)) {
    console.log(`${name}: ${selection.reduce((n, entry) => n + entry.tests.length, 0)} top-level Go tests`)
  }
  plan.web = discoverWeb()
  console.log(`web: ${plan.web.length} Playwright cases`)
  writeFileSync(join(fixtures, 'test-plan.json'), JSON.stringify(plan, null, 2) + '\n')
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

async function runGo(fixtures) {
  const report = resolve(reportDirectory)
  const { web, ...layers } = JSON.parse(readFileSync(join(fixtures, 'test-plan.json'), 'utf8'))
  if (!web?.length) throw new Error('Missing Playwright inventory')
  const inventory = readFileSync(join(fixtures, 'top-level.jsonl'), 'utf8')
  if (!isDeepStrictEqual(layers, planTests(inventory).plan)) {
    throw new Error('Shared test plan differs from discovered Go tests')
  }
  const selection = selectGo(layers, job)
  if (!selection.length) throw new Error(`No Go packages for ${job}`)
  writeFileSync(join(report, 'selection.json'), JSON.stringify(selection, null, 2) + '\n')
  const ordinary = selection.filter(entry => !entry.binary && !entry.filtered)
  const filtered = selection.filter(entry => entry.binary || entry.filtered)
  const goTest = ['test', '-json', '-race', '-count=1', ...flags]
  const logs = []
  let passed = true
  if (ordinary.length) {
    const file = join(report, 'go-packages.jsonl')
    logs.push(file)
    passed = await runToLog([...goTest, ...ordinary.map(entry => './' + entry.package)], process.cwd(), file)
  }
  // Match the package concurrency for shared executables and guard-only runs.
  for (let start = 0; start < filtered.length; start += packageConcurrency) {
    const outcomes = await Promise.all(filtered.slice(start, start + packageConcurrency).map(entry => {
      if (!entry.tests.length) throw new Error(`Empty filtered Go test selection for ${entry.package}`)
      const file = join(report, entry.package.replaceAll('/', '-') + '.jsonl')
      logs.push(file)
      const pattern = `^(${entry.tests.join('|')})$`
      if (!entry.binary) {
        return runToLog([...goTest, '-run', pattern, './' + entry.package], process.cwd(), file)
      }
      const args = ['tool', 'test2json', '-t', '-p', root + entry.package, join(fixtures, entry.binary),
        '-test.v=test2json', '-test.count=1', '-test.parallel=' + testConcurrency, '-test.timeout=' + timeout, '-test.paniconexit0', '-test.run', pattern]
      return runToLog(args, resolve(entry.package), file)
    }))
    passed = passed && outcomes.every(Boolean)
  }
  writeFileSync(join(report, 'go.jsonl'), logs.map(file => readFileSync(file, 'utf8')).join(''))
  if (!passed) process.exitCode = 1
}

if (import.meta.main) {
  if (operation === 'verify') {
    const { plan } = planTests(discoverTests().inventory)
    for (const group of Object.keys(groups)) {
      if (group === 'web') continue
      const count = selectGo(plan, group).reduce((total, entry) => total + entry.tests.length, 0)
      console.log(`${group}: ${count} top-level Go tests`)
    }
  } else if (operation === 'prepare') buildPlan(resolve(fixtureDirectory))
  else if (operation === 'run') await runGo(resolve(fixtureDirectory))
  else throw new Error(`Unknown operation ${operation}`)
}
