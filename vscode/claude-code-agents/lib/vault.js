'use strict';
// Credentials from the claude-code vault into the extension host env and integrated terminals; values stay in memory.

const VAULT_TIMEOUT_MS = 15000; // a hung vault must not block the env/file fallback

/** The harness vault as `paths.VaultPath` resolves it: $CLAUDE_CONFIG_DIR or $HOME/.claude, symlinks resolved. */
function vaultPath(env) {
  const path = require('node:path');
  const target = env || process.env;
  const dir = path.resolve(target.CLAUDE_CONFIG_DIR || path.join(target.HOME || require('node:os').homedir(), '.claude'));
  let root = dir;
  try {
    root = require('node:fs').realpathSync(dir);
  } catch {
    // not created yet: the harness uses the absolute path as is
  }
  return path.join(root, 'state', 'vault-v1.db');
}

/**
 * One name's value via `<binary> vault get --path <vault-v1.db> --export NAME` (prints NAME=value), or null when
 * absent or failing; `plain` reads the vault's non-secret env bucket instead of the sealed one.
 */
function read(binary, name, execFileImpl, plain, env = process.env) {
  const runExecFile = execFileImpl || require('node:child_process').execFile;
  const argv = ['vault', 'get', '--path', vaultPath(env), ...(plain ? ['--env'] : []), '--export', name];
  return new Promise((resolve) => {
    runExecFile(binary, argv, { timeout: VAULT_TIMEOUT_MS }, (err, stdout) => {
      let value = err ? '' : String(stdout).trim();
      // Why: a token pasted as `NAME=value` is stored with the name; strip it so the vault entry works as stored.
      while (value.startsWith(`${name}=`)) value = value.slice(name.length + 1).trim();
      resolve(value || null);
    });
  });
}

/** Sets `name` in the host env and, when given, the terminal env collection (`replace`, non-persistent). */
function put(name, value, env, terminals) {
  (env || process.env)[name] = value;
  if (terminals) terminals.replace(name, value);
}

/** Fills each name the env lacks from the vault; returns the names set, never their values. */
async function fill(opts) {
  const { binary, names, env, terminals, execFileImpl } = opts;
  const target = env || process.env;
  const wanted = [...new Set(names || [])].filter((n) => n && !target[n]);
  const values = await Promise.all(wanted.map((n) => read(binary, n, execFileImpl, false, target)));
  const set = [];
  wanted.forEach((n, i) => {
    if (!values[i]) return;
    put(n, values[i], target, terminals);
    set.push(n);
  });
  return set;
}

/** First non-empty file among `paths`. */
function fromFiles(paths, readFileImpl) {
  const readFile = readFileImpl || ((p) => require('node:fs').readFileSync(p, 'utf8'));
  for (const p of paths.filter(Boolean)) {
    try {
      const v = String(readFile(p)).trim();
      if (v) return v;
    } catch {
      // absent file: try the next location
    }
  }
  return null;
}

/**
 * Resolves one credential: the vault first (re-read each call so a newly set token applies, then put into the env),
 * then the env (`name`, then `aliases`), then `files(env, home)`. The caller caches and invalidates it.
 */
async function resolve(opts) {
  const { binary, name, aliases, files, env, terminals, execFileImpl, readFileImpl } = opts;
  const target = env || process.env;
  const fromVault = await read(binary, name, execFileImpl, false, target);
  if (fromVault) {
    put(name, fromVault, target, terminals);
    return fromVault;
  }
  const fromEnv = [name, ...(aliases || [])].map((n) => target[n]).find(Boolean);
  if (fromEnv) return fromEnv;
  const home = target.HOME || require('node:os').homedir();
  const fromFile = files ? fromFiles(files(target, home), readFileImpl) : null;
  if (fromFile) return fromFile;
  throw new Error(`no token: ${name} is not set`);
}

module.exports = { vaultPath, read, put, fill, resolve };
