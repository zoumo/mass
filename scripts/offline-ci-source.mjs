import { createHash } from 'node:crypto'
import { execFileSync } from 'node:child_process'
import { lstatSync, readFileSync, readlinkSync } from 'node:fs'

// Accept local edits, and bind a reusable bundle to the exact checkout inputs.
const files = execFileSync('git', ['ls-files', '-z', '--cached', '--others', '--exclude-standard'],
  { encoding: 'utf8' }).split('\0').filter(Boolean)
const source = createHash('sha256')
for (const file of [...new Set(files)].sort()) {
  const stat = lstatSync(file, { throwIfNoEntry: false })
  source.update(file).update('\0')
  if (!stat) {
    source.update('missing\0')
  } else {
    const kind = stat.isSymbolicLink() ? 'link' : stat.mode & 0o111 ? 'executable' : 'file'
    const content = stat.isSymbolicLink() ? readlinkSync(file) : readFileSync(file)
    source.update(kind).update('\0').update(createHash('sha256').update(content).digest())
  }
}
console.log(source.digest('hex'))
