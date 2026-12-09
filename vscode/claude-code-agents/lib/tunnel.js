'use strict';
// Reaches an internal HTTPS host through an ssh host on the corporate network: one `ssh -L` forward per target host,
// kept open, and a fetch-shaped request over it. TLS still verifies the target's own certificate and name.
const { spawn } = require('node:child_process');
const https = require('node:https');
const net = require('node:net');
const tls = require('node:tls');

const READY_TIMEOUT_MS = 15000;
const HOST_RE = /^[A-Za-z0-9][A-Za-z0-9._@-]*$/; // an ssh alias or user@host; never an option

let systemCa;
/** Bundled plus OS root certificates (the corporate CA lives in the OS store); undefined where Node cannot read it. */
function rootCertificates() {
  if (systemCa === undefined) systemCa = tls.getCACertificates ? [...tls.rootCertificates, ...tls.getCACertificates('system')] : null;
  return systemCa || undefined;
}

function freePort() {
  return new Promise((resolve, reject) => {
    const server = net.createServer();
    server.once('error', reject);
    server.listen(0, '127.0.0.1', () => {
      const { port } = server.address();
      server.close(() => resolve(port));
    });
  });
}

/** Resolves once `port` accepts a connection; rejects when ssh exits first or the deadline passes. */
function waitForPort(port, child, via) {
  return new Promise((resolve, reject) => {
    let stderr = '';
    const deadline = Date.now() + READY_TIMEOUT_MS;
    child.stderr.on('data', (chunk) => (stderr = `${stderr}${chunk}`.slice(-300)));
    child.once('exit', () => reject(new Error(`ssh tunnel through ${via} closed: ${stderr.trim() || 'no output'}`)));
    const probe = () => {
      const socket = net.connect(port, '127.0.0.1');
      socket.once('connect', () => {
        socket.destroy();
        resolve(port);
      });
      socket.once('error', () => {
        if (Date.now() > deadline) return reject(new Error(`ssh tunnel through ${via} was not ready in ${READY_TIMEOUT_MS / 1000}s`));
        setTimeout(probe, 150);
      });
    };
    probe();
  });
}

class Tunnel {
  /** `via` is the ssh host requests go through; `spawnImpl` is the seam for tests. */
  constructor({ via, spawnImpl }) {
    if (!HOST_RE.test(String(via || ''))) throw new Error(`not an ssh host: ${via}`);
    this.via = via;
    this.spawn = spawnImpl || spawn;
    this.forwards = new Map(); // "host:port" -> { child, ready: Promise<localPort> }
    this.fetch = (url, init) => this.request(url, init || {});
  }

  /** The local port forwarded to `target` ("host:port"), opening the forward on first use or after ssh exited. */
  open(target) {
    const live = this.forwards.get(target);
    if (live) return live.ready;
    const entry = {};
    entry.ready = freePort().then((port) => {
      // Why `cat`, not -N: when the extension host dies its stdin pipe closes, `cat` ends and ssh exits with it.
      entry.child = this.spawn('ssh', ['-T', '-o', 'BatchMode=yes', '-o', 'ExitOnForwardFailure=yes', '-o', 'ConnectTimeout=10', '-L', `127.0.0.1:${port}:${target}`, this.via, 'cat'], { stdio: ['pipe', 'ignore', 'pipe'] });
      entry.child.once('exit', () => this.forwards.delete(target));
      entry.child.once('error', () => this.forwards.delete(target));
      return waitForPort(port, entry.child, this.via);
    });
    entry.ready.catch(() => this.forwards.delete(target));
    this.forwards.set(target, entry);
    return entry.ready;
  }

  /** `fetch(url, {method, headers, signal})` over the forward; redirects are returned, never followed. */
  async request(url, init) {
    const u = new URL(url);
    if (u.protocol !== 'https:') throw new Error(`tunnel carries https only: ${u.protocol}`);
    const port = await this.open(`${u.hostname}:${u.port || 443}`);
    return new Promise((resolve, reject) => {
      const options = { host: '127.0.0.1', port, servername: u.hostname, path: `${u.pathname}${u.search}`, method: init.method || 'GET', headers: { ...init.headers, Host: u.host }, ca: rootCertificates(), signal: init.signal };
      const req = https.request(options, (res) => {
        const chunks = [];
        res.on('data', (chunk) => chunks.push(chunk));
        res.on('error', reject);
        res.on('end', () => {
          const body = Buffer.concat(chunks).toString('utf8');
          const header = (name) => [].concat(res.headers[name.toLowerCase()] ?? []).join(', ') || null;
          resolve({ status: res.statusCode, ok: res.statusCode >= 200 && res.statusCode < 300, headers: { get: header }, text: async () => body, json: async () => JSON.parse(body) });
        });
      });
      req.on('error', reject);
      req.end();
    });
  }

  dispose() {
    for (const { child } of this.forwards.values()) if (child) child.kill();
    this.forwards.clear();
  }
}

module.exports = { Tunnel };
