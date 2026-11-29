'use strict';
const vscode = require('vscode');
const fs = require('fs');
const os = require('os');
const path = require('path');
const crypto = require('crypto');
const { execFile } = require('child_process');
const { buildModel, diffModel } = require('./lib/model');
const { UsageViewProvider, USAGE_VIEW_ID } = require('./lib/usage-view');

const VIEW_ID = 'agentsView.tasks';
const TAIL_LINES = 40;
const TAIL_BYTES = 64 * 1024;
let OUTPUT = null;

function cfg() {
  const c = vscode.workspace.getConfiguration('agentsView');
  let bin = c.get('claudeCodePath') || '~/.claude/bin/claude-code';
  if (bin === '~' || bin.startsWith('~/')) bin = path.join(os.homedir(), bin.slice(1));
  return { bin, seconds: Math.max(1, Number(c.get('refreshSeconds')) || 2) };
}

function run(args, timeout) {
  return new Promise((resolve, reject) => {
    execFile(cfg().bin, args, { timeout: timeout || 15000, maxBuffer: 32 * 1024 * 1024 }, (err, out, errOut) => {
      if (err) reject(new Error((errOut || err.message).trim()));
      else resolve(out);
    });
  });
}

function tailFile(file, lines) {
  let fd;
  try {
    fd = fs.openSync(file, 'r');
    const size = fs.fstatSync(fd).size;
    const len = Math.min(size, TAIL_BYTES);
    const buf = Buffer.alloc(len);
    fs.readSync(fd, buf, 0, len, size - len);
    return buf.toString('utf8').split('\n').filter((l, i, a) => l || i < a.length - 1).slice(-lines).join('\n');
  } catch (e) {
    return '(unreadable: ' + e.message + ')';
  } finally {
    if (fd !== undefined) fs.closeSync(fd);
  }
}

class AgentsViewProvider {
  constructor(status) {
    this.status = status;
    this.view = null;
    this.timer = null;
    this.busy = false;
    this.model = null;
    this.tasks = new Map();
    this.expanded = new Map();
  }

  resolveWebviewView(view) {
    this.view = view;
    const media = vscode.Uri.joinPath(this.extUri, 'media');
    view.webview.options = { enableScripts: true, localResourceRoots: [media] };
    view.webview.html = this.html(view.webview, media);
    view.webview.onDidReceiveMessage((m) => this.onMessage(m));
    view.onDidChangeVisibility(() => this.syncTimer());
    view.onDidDispose(() => { this.view = null; this.syncTimer(); });
    this.syncTimer();
  }

  html(webview, media) {
    const nonce = crypto.randomBytes(16).toString('base64');
    const u = (f) => webview.asWebviewUri(vscode.Uri.joinPath(media, f));
    const csp = `default-src 'none'; style-src ${webview.cspSource}; script-src 'nonce-${nonce}';`;
    return `<!DOCTYPE html><html><head><meta charset="UTF-8"><meta http-equiv="Content-Security-Policy" content="${csp}">` +
      `<link rel="stylesheet" href="${u('panel.css')}"></head><body><div id="root" role="tree"></div>` +
      `<script nonce="${nonce}" src="${u('panel.js')}"></script></body></html>`;
  }

  syncTimer() {
    const on = this.view && this.view.visible;
    if (on && !this.timer) {
      this.tick();
      this.timer = setInterval(() => this.tick(), cfg().seconds * 1000);
    } else if (!on && this.timer) {
      clearInterval(this.timer);
      this.timer = null;
    }
  }

  restartTimer() {
    if (this.timer) { clearInterval(this.timer); this.timer = null; }
    this.syncTimer();
  }

  post(msg) {
    if (this.view) this.view.webview.postMessage(msg);
  }

  async tick(force) {
    if (this.busy) return;
    this.busy = true;
    try {
      const tree = JSON.parse(await run(['agents', 'tree', '--format', 'json']));
      const next = buildModel(tree, Date.now());
      const d = diffModel(this.model, next);
      this.model = next;
      this.tasks = new Map();
      for (const s of next.sessions) for (const t of s.tasks) this.tasks.set(t.id, { task: t, sid: s.id });
      this.updateStatus(next.running);
      if (d.changed || force) {
        this.post({ type: 'model', model: next, error: '' });
        for (const id of d.ids) if (this.expanded.get(id)) this.loadDetail(id);
      }
    } catch (e) {
      this.post({ type: 'model', model: this.model, error: e.message });
    } finally {
      this.busy = false;
    }
  }

  updateStatus(n) {
    this.status.text = '$(sync~spin) ' + n + ' running';
    this.status.tooltip = 'Claude Code agents running';
    if (n > 0) this.status.show(); else this.status.hide();
  }

  async loadDetail(id) {
    const e = this.tasks.get(id);
    if (!e) return;
    const t = e.task;
    try {
      if (t.kind === 'subagent') {
        const tree = JSON.parse(await run(['agents', 'tree', '--detail', '--session', e.sid, '--format', 'json']));
        const s = ((tree.sessions || []).find((x) => x.id === e.sid) || {}).subagents || [];
        const sub = s.find((x) => x.id === id) || {};
        this.post({ type: 'detail', id, steps: sub.steps || [], result: sub.result || '' });
      } else if (t.kind === 'shell') {
        this.post({ type: 'detail', id, text: t.output ? tailFile(t.output, TAIL_LINES) : '' });
      } else {
        this.post({ type: 'detail', id, text: t.log ? tailFile(t.log, TAIL_LINES) : '' });
      }
    } catch (err) {
      this.post({ type: 'detail', id, error: err.message });
    }
  }

  async onMessage(m) {
    if (m.type === 'ready') return this.tick(true);
    if (m.type === 'toggle') {
      this.expanded.set(m.id, !!m.open);
      if (m.open) this.loadDetail(m.id);
      return;
    }
    const e = this.tasks.get(m.id);
    if (!e) return;
    if (m.type === 'open') return openTask(e.task);
    if (m.type === 'result') return showResultTask(e.task);
    if (m.type === 'cancel') return cancelTask(e.task, () => this.tick(true));
  }
}

async function openTask(t) {
  const file = t.transcript || t.log || t.output;
  if (!file) return vscode.window.showInformationMessage('No file recorded for this task.');
  try {
    await vscode.window.showTextDocument(await vscode.workspace.openTextDocument(vscode.Uri.file(file)), { preview: true });
  } catch (e) {
    vscode.window.showErrorMessage('Cannot open ' + file + ': ' + e.message);
  }
}

async function showResultTask(t) {
  OUTPUT.clear();
  OUTPUT.show(true);
  try {
    OUTPUT.appendLine(await run(['agents', 'result', t.id]));
  } catch (e) {
    OUTPUT.appendLine('error: ' + e.message);
  }
}

async function cancelTask(t, refresh) {
  const ok = await vscode.window.showWarningMessage('Cancel dispatch ' + t.id + '?', { modal: true }, 'Cancel dispatch');
  if (!ok) return;
  try {
    await run(['agents', 'cancel', t.id]);
    refresh();
  } catch (e) {
    vscode.window.showErrorMessage('Cancel failed: ' + e.message);
  }
}

function activate(context) {
  const status = vscode.window.createStatusBarItem(vscode.StatusBarAlignment.Left, 50);
  status.command = 'agentsView.focus';
  const output = vscode.window.createOutputChannel('Agents View');
  OUTPUT = output;
  const provider = new AgentsViewProvider(status);
  provider.extUri = context.extensionUri;
  const usage = new UsageViewProvider(context.extensionUri, run);
  context.subscriptions.push(
    status, output, usage,
    vscode.window.registerWebviewViewProvider(VIEW_ID, provider, { webviewOptions: { retainContextWhenHidden: false } }),
    vscode.window.registerWebviewViewProvider(USAGE_VIEW_ID, usage),
    vscode.commands.registerCommand('agentsView.refresh', () => provider.tick(true)),
    vscode.commands.registerCommand('agentsView.focus', () => vscode.commands.executeCommand(VIEW_ID + '.focus')),
    vscode.workspace.onDidChangeConfiguration((e) => {
      if (e.affectsConfiguration('agentsView')) { provider.restartTimer(); usage.restartTimer(); }
    }),
    { dispose: () => provider.timer && clearInterval(provider.timer) },
  );
}

function deactivate() {}

module.exports = { activate, deactivate };
