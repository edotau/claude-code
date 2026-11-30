// Bundles the TUI and its dependencies into one ESM file: node dist/index.mjs starts with no node_modules.
import { chmod } from 'node:fs/promises'
import { build } from 'esbuild'

const outfile = new URL('./dist/index.mjs', import.meta.url).pathname
// Bundled CommonJS dependencies call require(); the compile cache makes the second start faster.
const banner = [
  '#!/usr/bin/env node',
  "import { createRequire as __createRequire, enableCompileCache as __cache } from 'node:module';",
  'const require = __createRequire(import.meta.url);',
  'try { __cache?.() } catch {}',
].join('\n')

// Ink imports its devtools bridge only when DEV=true; an empty module stands in so the bundle needs no node_modules.
const noDevtools = {
  name: 'no-devtools',
  setup(b) {
    b.onResolve({ filter: /^react-devtools-core$/ }, () => ({ path: 'react-devtools-core', namespace: 'empty' }))
    b.onLoad({ filter: /.*/, namespace: 'empty' }, () => ({ contents: 'export default { initialize() {}, connectToDevTools() {} }' }))
  },
}

await build({
  entryPoints: [new URL('./index.tsx', import.meta.url).pathname],
  outfile,
  bundle: true,
  platform: 'node',
  format: 'esm',
  target: 'node22',
  jsx: 'automatic',
  minify: true,
  legalComments: 'none',
  define: { 'process.env.NODE_ENV': '"production"' },
  plugins: [noDevtools],
  tsconfig: new URL('./tsconfig.json', import.meta.url).pathname,
  banner: { js: banner },
})
await chmod(outfile, 0o755)
