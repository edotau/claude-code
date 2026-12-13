'use strict';
const vscode = require('vscode');
const os = require('os');
const path = require('path');
const crypto = require('crypto');
const { execFile } = require('child_process');
const { buildModel, diffModel, planTick, shouldPost, detailPlan, detailMessage } = require('./lib/model');
const { UsageViewProvider } = require('./lib/usage-view');

const VIEW_ID = 'agentsView.tasks';
let OUTPUT = null;

function cfg() {
  const c = vscode.workspace.getConfiguration('agentsView');
  const own = c.inspect('claudeCodePath');
  const legacy = vscode.workspace.getConfiguration('claudeCodeAgents').inspect('binary');
  let bin = (own && (own.workspaceFolderValue ?? own.workspaceValue ?? own.globalValue))
    || (legacy && (legacy.workspaceFolderValue ?? legacy.workspaceValue ?? legacy.globalValue))
    || c.get('claudeCodePath')
    || '~/.claude/bin/claude-code';
  if (bin === '~' || bin.startsWith('~/')) bin = path.join(os.homedir(), bin.slice(1));
  return { bin, seconds: Math.max(1, Number(c.get('refreshSeconds')) || 2) };
}

function run(args, timeout) {
  return new Promise((resolve, reject) => {
    execFile(cfg().bin, args, { timeout: timeout || 15000, maxBuffer: 32 * 1024 * 1024 }, (err, out, errOut) => {
      if (err) reject(Object.assign(new Error((errOut || err.message).trim()), { stdout: out }));
      else resolve(out);
    });
  });
}

class AgentsViewProvider {
  constructor(status, usage) {
    this.status = status;
    this.usage = usage;
    this.tab = 'tasks';
    this.view = null;
    this.timer = null;
    this.busy = false;
    this.model = null;
    this.tasks = new Map();
    this.expanded = new Map();
    this.pending = false;
    this.loading = new Set();
    this.lastDetail = new Map();
    this.lastError = '';
  }

  resolveWebviewView(view) {
    this.view = view;
    const media = vscode.Uri.joinPath(this.extUri, 'media');
    view.webview.options = { enableScripts: true, localResourceRoots: [media, vscode.Uri.joinPath(this.extUri, 'lib')] };
    view.webview.html = this.html(view.webview, media);
    view.webview.onDidReceiveMessage((m) => this.onMessage(m));
    this.usage.attachView(view);
    view.onDidChangeVisibility(() => this.syncTimer());
    view.onDidDispose(() => { this.view = null; this.syncTimer(); });
    this.syncTimer();
  }

  html(webview, media) {
    const nonce = crypto.randomBytes(16).toString('base64');
    const u = (f) => webview.asWebviewUri(vscode.Uri.joinPath(media, f));
    const csp = `default-src 'none'; style-src ${webview.cspSource}; script-src 'nonce-${nonce}';`;
    return `<!DOCTYPE html><html><head><meta charset="UTF-8"><meta http-equiv="Content-Security-Policy" content="${csp}">` +
      `<link rel="stylesheet" href="${u('panel.css')}"></head><body><div id="tabs" class="tabs" role="tablist"></div>` +
      `<div id="root" role="tree"></div><div id="usage-root" hidden></div>` +
      `<script nonce="${nonce}" src="${u('tabs.js')}"></script>` +
      `<script nonce="${nonce}" src="${u('panel.js')}"></script>` +
      `<script nonce="${nonce}" src="${webview.asWebviewUri(vscode.Uri.joinPath(this.extUri, 'lib', 'usage-model.js'))}"></script>` +
      `<script nonce="${nonce}" src="${u('usage.js')}"></script></body></html>`;
  }

  syncTimer() {
    // The dispatch poll only runs while the Tasks pane is the one showing.
    const on = this.view && this.view.visible && this.tab === 'tasks';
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
    const plan = planTick(this.busy, this.pending, force);
    this.pending = plan.pending;
    if (!plan.run) return;
    this.busy = true;
    try {
      const tree = JSON.parse(await run(['agents', 'dashboard', '--tree', '--format', 'json']));
      const next = buildModel(tree, Date.now());
      const d = diffModel(this.model, next);
      this.model = next;
      this.tasks = new Map();
      for (const s of next.sessions) for (const t of s.tasks) this.tasks.set(t.id, { task: t, sid: s.id });
      this.updateStatus(next.running);
      if (shouldPost(d.changed, force, this.lastError)) this.post({ type: 'model', model: next, error: '' });
      this.lastError = '';
      this.refreshDetails(d.ids);
    } catch (e) {
      this.lastError = e.message;
      this.post({ type: 'model', model: this.model, error: e.message });
    } finally {
      this.busy = false;
      if (this.pending) { this.pending = false; this.tick(true); }
    }
  }

  // Expanded tasks that changed or are still running get their detail re-read each tick.
  refreshDetails(changedIds) {
    for (const id of detailPlan(this.tasks, this.expanded, new Set(changedIds))) this.loadDetail(id);
  }

  updateStatus(n) {
    this.status.text = '$(sync~spin) ' + n + ' running';
    this.status.tooltip = 'Claude Code agents running';
    if (n > 0) this.status.show(); else this.status.hide();
  }

  // `agents result` exits non-zero for a dispatch that did not end ok but still prints its record on stdout.
  async readDetail(id) {
    const json = async (args) => {
      try { return JSON.parse(await run(args)); } catch (err) { if (err.stdout) return JSON.parse(err.stdout); throw err; }
    };
    const [res, events] = await Promise.all([
      json(['agents', 'result', id, '--format', 'json']),
      run(['agents', 'tail', id, '--format', 'json']).then(
        (out) => out.split('\n').filter(Boolean).map((l) => JSON.parse(l)),
        () => [],
      ),
    ]);
    return detailMessage(id, res, events);
  }

  postDetail(msg, force) {
    const key = JSON.stringify(msg);
    if (force || this.lastDetail.get(msg.id) !== key) { this.lastDetail.set(msg.id, key); this.post(msg); }
  }

  // Posts only when the content differs from the last post; one load per task at a time.
  async loadDetail(id, force) {
    const e = this.tasks.get(id);
    if (!e) return;
    if (this.loading.has(id)) return;
    this.loading.add(id);
    try {
      let msg;
      try { msg = await this.readDetail(id); } catch (err) { msg = { type: 'detail', id, error: err.message }; }
      this.postDetail(msg, force);
    } finally {
      this.loading.delete(id);
    }
  }

  async onMessage(m) {
    if (m.type === 'ready') {
      this.lastDetail.clear();
      if (this.model) this.post({ type: 'model', model: this.model, error: '' });
      return this.tick(true);
    }
    if (m.type === 'tab') {
      this.tab = m.tab === 'usage' ? 'usage' : 'tasks';
      return this.syncTimer();
    }
    if (m.type === 'toggle') {
      this.expanded.set(m.id, !!m.open);
      if (m.open) this.loadDetail(m.id, true);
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
    OUTPUT.appendLine(e.stdout && e.stdout.trim() ? e.stdout.trim() : 'error: ' + e.message);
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
  const usage = new UsageViewProvider(context.extensionUri, run);
  const provider = new AgentsViewProvider(status, usage);
  provider.extUri = context.extensionUri;
  context.subscriptions.push(
    status, output, usage,
    vscode.window.registerWebviewViewProvider(VIEW_ID, provider, { webviewOptions: { retainContextWhenHidden: false } }),
    vscode.commands.registerCommand('agentsView.refresh', () => provider.tick(true)),
    vscode.commands.registerCommand('agentsView.focus', () => vscode.commands.executeCommand(VIEW_ID + '.focus').then(() => provider.post({ type: 'tab', tab: 'tasks' }))),
    vscode.commands.registerCommand('agentsView.openUsage', () => usage.openPreferred()),
    vscode.commands.registerCommand('agentsView.openUsageTab', () => usage.openEditorTab()),
    vscode.commands.registerCommand('agentsView.refreshUsage', () => usage.tick()),
    vscode.workspace.onDidChangeConfiguration((e) => {
      if (e.affectsConfiguration('agentsView') || e.affectsConfiguration('claudeCodeAgents')) {
        provider.restartTimer();
        usage.restartTimer();
      }
    }),
    { dispose: () => provider.timer && clearInterval(provider.timer) },
  );
}

function deactivate() {}

module.exports = { activate, deactivate };
