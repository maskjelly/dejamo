#!/usr/bin/env node
// Generates a synthetic TypeScript pnpm monorepo for dejamo scale tests. Plain Node, no dependencies.
//
//   node gen.mjs <outdir> [--packages 20] [--modules 40] [--seed 1]
//
// Layout:
//   package.json, pnpm-workspace.yaml, tsconfig.base.json, vitest.config.ts, .gitignore, README.md
//   packages/pNN/package.json          name @synth/pNN, exports "./*" -> "./src/*.ts"
//   packages/pNN/tsconfig.json         extends ../../tsconfig.base.json
//   packages/pNN/src/<feature>[/<sub>]/<name>.ts       one small exported function
//   packages/pNN/src/<feature>[/<sub>]/<name>.test.ts  one Vitest test for it
//
// Module i of a package imports 0-3 earlier modules of the same package (relative import) and,
// with probability 0.25 (packages after the first), one module of an earlier package through its
// package name (@synth/pMM/<path>). The test calls the function and checks the value the generator
// computed by evaluating the same arithmetic, so every test passes.
// The output depends only on the arguments: same arguments, byte-identical files.

import fs from 'node:fs'
import path from 'node:path'

const TYPESCRIPT_VERSION = '^7.1.2'
const VITEST_VERSION = '^5.1.2'
const MOD = 1000003

function parseArgs(argv) {
  const opts = { packages: 20, modules: 40, seed: 1 }
  let outdir
  for (let i = 0; i < argv.length; i++) {
    const a = argv[i]
    if (a === '--packages' || a === '--modules' || a === '--seed') {
      const v = Number(argv[++i])
      if (!Number.isInteger(v) || v < (a === '--seed' ? 0 : 1)) throw new Error(`bad value for ${a}`)
      opts[a.slice(2)] = v
    } else if (a === '-h' || a === '--help') {
      console.log('usage: node gen.mjs <outdir> [--packages N] [--modules N] [--seed N]')
      process.exit(0)
    } else if (!a.startsWith('-') && outdir === undefined) {
      outdir = a
    } else {
      throw new Error(`unknown argument: ${a}`)
    }
  }
  if (!outdir) throw new Error('usage: node gen.mjs <outdir> [--packages N] [--modules N] [--seed N]')
  return { outdir: path.resolve(outdir), ...opts }
}

// mulberry32: small deterministic PRNG.
function rng(seed) {
  let a = seed >>> 0
  return () => {
    a = (a + 0x6d2b79f5) >>> 0
    let t = a
    t = Math.imul(t ^ (t >>> 15), t | 1)
    t ^= t + Math.imul(t ^ (t >>> 7), t | 61)
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296
  }
}

const FEATURES = ['auth', 'billing', 'catalog', 'checkout', 'search', 'profile', 'reports', 'inventory', 'shipping', 'notifications', 'settings', 'analytics']
const SUBFEATURES = ['core', 'utils', 'model', 'format', 'rules', 'adapters']
const VERBS = ['compute', 'format', 'parse', 'merge', 'score', 'rank', 'select', 'build', 'resolve', 'apply', 'derive', 'check']
const NOUNS = ['Total', 'Label', 'Price', 'Token', 'Weight', 'Index', 'Range', 'Budget', 'Quota', 'Offset', 'Margin', 'Window']

const pad = (n, w) => String(n).padStart(w, '0')

function generate({ packages: P, modules: M, seed }) {
  const rand = rng(seed)
  const int = (lo, hi) => lo + Math.floor(rand() * (hi - lo + 1))
  const pick = (arr) => arr[Math.floor(rand() * arr.length)]
  const pw = Math.max(2, String(P - 1).length)
  const mw = Math.max(3, String(M - 1).length)

  const pkgs = []
  for (let p = 0; p < P; p++) {
    const pkgName = `p${pad(p, pw)}`
    const features = []
    const nf = int(2, 4)
    while (features.length < nf) {
      const f = pick(FEATURES)
      if (!features.includes(f)) features.push(f)
    }
    const mods = []
    for (let m = 0; m < M; m++) {
      const feature = pick(features)
      const dir = rand() < 0.5 ? `${feature}/${pick(SUBFEATURES)}` : feature
      const fn = `${pick(VERBS)}${pick(NOUNS)}${pad(m, mw)}`
      const file = `${dir}/${fn}` // relative to src, no extension
      const mod = { p, m, fn, file, k: int(2, 97), c: int(0, 999), local: [], external: null }
      const nLocal = m === 0 ? 0 : int(0, Math.min(3, m))
      while (mod.local.length < nLocal) {
        const d = int(0, m - 1)
        if (!mod.local.includes(d)) mod.local.push(d)
      }
      mod.local.sort((a, b) => a - b)
      if (p > 0 && rand() < 0.25) mod.external = { p: int(0, p - 1), m: int(0, M - 1) }
      mods.push(mod)
    }
    pkgs.push({ name: pkgName, scope: `@synth/${pkgName}`, mods, deps: new Set() })
  }
  for (const pkg of pkgs) for (const mod of pkg.mods) if (mod.external) pkg.deps.add(mod.external.p)

  // Evaluate f(x) = (x*k + c + sum(deps(x))) mod MOD, memoised, exactly as the generated code does.
  const memo = new Map()
  const value = (p, m, x) => {
    const key = `${p}:${m}:${x}`
    if (memo.has(key)) return memo.get(key)
    const mod = pkgs[p].mods[m]
    let v = x * mod.k + mod.c
    for (const d of mod.local) v += value(p, d, x)
    if (mod.external) v += value(mod.external.p, mod.external.m, x)
    v %= MOD
    memo.set(key, v)
    return v
  }

  const files = new Map()
  const put = (rel, text) => files.set(rel, text)
  const json = (o) => JSON.stringify(o, null, 2) + '\n'

  put('package.json', json({
    name: 'synth-monorepo',
    private: true,
    type: 'module',
    scripts: { test: 'vitest run', typecheck: 'pnpm -r exec tsc --noEmit -p tsconfig.json' },
    devDependencies: { typescript: TYPESCRIPT_VERSION, vitest: VITEST_VERSION },
  }))
  put('pnpm-workspace.yaml', 'packages:\n  - packages/*\n')
  put('.gitignore', 'node_modules/\ndist/\ncoverage/\n*.tsbuildinfo\n')
  put('tsconfig.base.json', json({
    compilerOptions: {
      target: 'ES2022',
      module: 'ESNext',
      moduleResolution: 'bundler',
      lib: ['ES2022'],
      types: [],
      strict: true,
      noEmit: true,
      isolatedModules: true,
      skipLibCheck: true,
      noUnusedLocals: true,
    },
  }))
  put('vitest.config.ts', `import { defineConfig } from 'vitest/config'

export default defineConfig({
  test: {
    include: ['packages/*/src/**/*.test.ts'],
    watch: false,
  },
})
`)
  put('README.md', `# synthetic monorepo

Generated by \`node gen.mjs <outdir> --packages ${P} --modules ${M} --seed ${seed}\`.
${P} packages x ${M} modules, one Vitest test file per module.
`)

  for (const pkg of pkgs) {
    const deps = {}
    for (const d of [...pkg.deps].sort((a, b) => a - b)) deps[pkgs[d].scope] = 'workspace:*'
    put(`packages/${pkg.name}/package.json`, json({
      name: pkg.scope,
      version: '0.0.0',
      private: true,
      type: 'module',
      exports: { './*': './src/*.ts' },
      ...(Object.keys(deps).length ? { dependencies: deps } : {}),
    }))
    put(`packages/${pkg.name}/tsconfig.json`, json({ extends: '../../tsconfig.base.json', include: ['src'] }))

    for (const mod of pkg.mods) {
      const dir = path.posix.dirname(mod.file)
      const imports = []
      const terms = [`x * ${mod.k}`, `${mod.c}`]
      for (const d of mod.local) {
        const dm = pkg.mods[d]
        let rel = path.posix.relative(dir, dm.file)
        if (!rel.startsWith('.')) rel = `./${rel}`
        imports.push(`import { ${dm.fn} } from '${rel}'`)
        terms.push(`${dm.fn}(x)`)
      }
      if (mod.external) {
        const em = pkgs[mod.external.p].mods[mod.external.m]
        const alias = `${em.fn}_${pkgs[mod.external.p].name}`
        imports.push(`import { ${em.fn} as ${alias} } from '${pkgs[mod.external.p].scope}/${em.file}'`)
        terms.push(`${alias}(x)`)
      }
      put(`packages/${pkg.name}/src/${mod.file}.ts`, `${imports.join('\n')}${imports.length ? '\n\n' : ''}/** ${pkg.scope} module ${mod.m}: depends on ${mod.local.length} local module(s)${mod.external ? ' and 1 external module' : ''}. */
export function ${mod.fn}(x: number): number {
  return (${terms.join(' + ')}) % ${MOD}
}
`)
      const xs = [1, 7 + mod.m]
      put(`packages/${pkg.name}/src/${mod.file}.test.ts`, `import { describe, expect, it } from 'vitest'
import { ${mod.fn} } from './${path.posix.basename(mod.file)}'

describe('${mod.fn}', () => {
${xs.map((x) => `  it('maps ${x} to ${value(mod.p, mod.m, x)}', () => {
    expect(${mod.fn}(${x})).toBe(${value(mod.p, mod.m, x)})
  })`).join('\n')}
})
`)
    }
  }
  return files
}

function main() {
  const args = parseArgs(process.argv.slice(2))
  if (fs.existsSync(args.outdir) && fs.readdirSync(args.outdir).length > 0) {
    throw new Error(`${args.outdir} exists and is not empty`)
  }
  const files = generate(args)
  for (const rel of [...files.keys()].sort()) {
    const abs = path.join(args.outdir, rel)
    fs.mkdirSync(path.dirname(abs), { recursive: true })
    fs.writeFileSync(abs, files.get(rel))
  }
  const tests = [...files.keys()].filter((f) => f.endsWith('.test.ts')).length
  console.log(`wrote ${files.size} files (${args.packages} packages, ${args.packages * args.modules} modules, ${tests} test files) to ${args.outdir}`)
}

try {
  main()
} catch (e) {
  console.error(`gen.mjs: ${e.message}`)
  process.exit(1)
}
