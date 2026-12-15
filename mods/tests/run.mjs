#!/usr/bin/env node
import { existsSync, readdirSync } from 'node:fs'
import { registerHooks } from 'node:module'
import { dirname, join } from 'node:path'
import { fileURLToPath, pathToFileURL } from 'node:url'

// `make test` (after the Go tests): mods/tests/*.test.ts under Node, with kit.ts answering for 'claude-code/testing'.
const here = dirname(fileURLToPath(import.meta.url))
const kit = pathToFileURL(join(here, 'kit.ts')).href
const SOURCE_EXT = /\.[cm]?[jt]sx?$/

// Mod sources import siblings without an extension, as the engine's bundler allows; Node needs the file named.
const resolve = (specifier, context, next) => {
  if (specifier === 'claude-code/testing') return { url: kit, shortCircuit: true }
  const relative = specifier.startsWith('./') || specifier.startsWith('../')
  if (relative && !SOURCE_EXT.test(specifier) && context.parentURL) {
    for (const ext of ['.ts', '.tsx', '/index.ts']) {
      const url = new URL(specifier + ext, context.parentURL)
      if (existsSync(fileURLToPath(url))) return { url: url.href, shortCircuit: true }
    }
  }
  return next(specifier, context)
}
registerHooks({ resolve })

const { cases } = await import(kit)
const only = process.argv.slice(2)
const files = readdirSync(here)
  .filter(f => f.endsWith('.test.ts') && (only.length === 0 || only.some(o => f.includes(o))))
  .sort()
const counts = { pass: 0, fail: 0, skip: 0 }

// An engine-driven case is named as skipped, so the gap the engine runner leaves stays visible.
const runCase = async c => {
  if (c.engine) {
    counts.skip++
    console.log(`  skip  ${c.name} (drives the engine; run with claude plugin test)`)
    return
  }
  try {
    await c.body()
    counts.pass++
    console.log(`  pass  ${c.name}`)
  } catch (err) {
    counts.fail++
    console.log(`  FAIL  ${c.name}\n        ${String(err?.message ?? err).replaceAll('\n', '\n        ')}`)
  }
}

for (const file of files) {
  const start = cases.length
  await import(pathToFileURL(join(here, file)).href)
  console.log(`${file}:`)
  for (const c of cases.slice(start)) await runCase(c)
}
console.log(`\n${counts.pass} pass, ${counts.fail} fail, ${counts.skip} skipped across ${files.length} files`)
process.exit(counts.fail > 0 ? 1 : 0)
