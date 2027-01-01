// Writes the dejamo.json used for the TanStack/query demo.
//
//   node query-config.mjs <repository> > <repository>/dejamo.json
//
// The demo covers the eight packages whose checks pass straight after an
// install, with no build step (see README.md). For each package it defines
// a type check, a lint run, the type tests and the tests. Tests are divided
// into groups of about eight files, so that an edit re-runs only the groups
// that read the edited file.
//
// Two choices keep a group's result tied to the files it really needs:
// coverage is off (with coverage, every group reads every source file of its
// package), and type tests run as their own task (the type checker reads the
// whole package whatever file it is asked about). Each group runs its files
// in one worker; dejamo runs the groups side by side.
import { execFileSync } from 'node:child_process'

const repo = process.argv[2]
if (!repo) {
  console.error('usage: node query-config.mjs <repository>')
  process.exit(2)
}

const packages = [
  'query-core',
  'query-test-utils',
  'query-devtools',
  'react-query',
  'preact-query',
  'solid-query',
  'lit-query',
  'eslint-plugin-query',
]
const filesPerGroup = 8

const tracked = execFileSync('git', ['-C', repo, 'ls-files', '-z'], { maxBuffer: 1 << 28 })
  .toString()
  .split('\0')
  .filter(Boolean)

const tasks = {}
for (const pkg of packages) {
  const dir = `packages/${pkg}`
  const tests = tracked.filter(
    (p) => p.startsWith(`${dir}/src/`) && /\.test(-d)?\.(ts|tsx)$/.test(p),
  )
  tasks[`types-${pkg}`] = {
    cwd: dir,
    // The project's own type check, without the files it writes.
    run: 'node ../../node_modules/typescript71/lib/tsc.js -p tsconfig.json --noEmit --composite false --incremental false',
  }
  tasks[`lint-${pkg}`] = { cwd: dir, run: 'oxlint ./src' }
  const runtime = tests.filter((p) => !/\.test-d\./.test(p))
  const typeTests = tests.filter((p) => /\.test-d\./.test(p))
  if (runtime.length > 0) {
    tasks[`test-${pkg}`] = {
      cwd: dir,
      run: 'vitest run --coverage.enabled=false --typecheck.enabled=false --maxWorkers=1 {files}',
      split: {
        files: [`${dir}/src/**/*.test.ts`, `${dir}/src/**/*.test.tsx`],
        buckets: Math.max(1, Math.round(runtime.length / filesPerGroup)),
      },
    }
  }
  if (typeTests.length > 0) {
    tasks[`typetest-${pkg}`] = {
      cwd: dir,
      run: 'vitest run --coverage.enabled=false {files}',
      split: { files: [`${dir}/src/**/*.test-d.ts`, `${dir}/src/**/*.test-d.tsx`], buckets: 1 },
    }
  }
}

const config = {
  // No check here reads prose. Leaving it out of what a check can see means a
  // new README or changelog entry cannot touch any result; a check that did
  // need one would fail in the open, because the file is absent from its copy.
  scope: ['**', '!**/*.md', '!docs/**'],
  // dejamo installs its own copy of the dependencies from the lockfile.
  setup: 'pnpm install --frozen-lockfile',
  tasks,
}
process.stdout.write(JSON.stringify(config, null, 2) + '\n')
