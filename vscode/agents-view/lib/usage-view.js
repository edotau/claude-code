'use strict';
const vscode = require('vscode');
const crypto = require('crypto');
const { buildUsage, formatUsageStatusBar } = require('./usage-model');

const USAGE_TAB_TYPE = 'agentsView.usageTab';
const MIN_SECONDS = 15;
const USAGE_TIMEOUT_MS = 60000;
const COUNTDOWN_TICK_MS = 30000;

function explicitSetting(section, key) {
  const info = vscode.workspace.getConfiguration(section).inspect(key);
  if (!info) return undefined;
  if (info.workspaceFolderValue !== undefined) return info.workspaceFolderValue;
  if (info.workspaceValue !== undefined) return info.workspaceValue;
  if (info.globalValue !== undefined) return info.globalValue;
  return undefined;
}

// Honors agentsView.* first, then legacy claudeCodeAgents.* values (D5 = b), then defaults.
function readSetting(key, fallback) {
  const primary = explicitSetting('agentsView', key);
  if (primary !== undefined) return primary;
  const legacy = explicitSetting('claudeCodeAgents', key);
  if (legacy !== undefined) return legacy;
  return fallback;
}

function usageConfig() {
  const seconds = Math.max(MIN_SECONDS, Number(readSetting('usageRefreshSeconds', 60)) || 60);
  const show = readSetting('usageShow', 'used') === 'left' ? 'left' : 'used';
  const openIn = readSetting('usageOpenIn', 'sidebar') === 'editor' ? 'editor' : 'sidebar';
  const alignment = readSetting('usageStatusBarAlignment', 'left') === 'right'
    ? vscode.StatusBarAlignment.Right
    : vscode.StatusBarAlignment.Left;
  const rawPriority = readSetting('usageStatusBarPriority', 49);
  const priority = Number.isFinite(Number(rawPriority)) ? Number(rawPriority) : 49;
  return { intervalMs: seconds * 1e3, show, openIn, alignment, priority };
}

// Shared Usage controller for the Agents view's Usage pane, the editor WebviewPanel, and the status bar segment.
class UsageViewProvider {
  constructor(extUri, run) {
    this.extUri = extUri;
    this.run = run;
    this.view = null;
    this.panel = null;
    this.timer = null;
    this.countdownTimer = null;
    this.busy = false;
    this.model = null;
    this.lastAt = 0;
    this.lastError = '';
    this.statusBar = null;
    this.statusAlignment = null;
    this.statusPriority = null;
    this.ensureStatusBar();
    this.syncTimers();
  }

  ensureStatusBar() {
    const cfg = usageConfig();
    if (this.statusBar && this.statusAlignment === cfg.alignment && this.statusPriority === cfg.priority) {
      return;
    }
    if (this.statusBar) this.statusBar.dispose();
    this.statusAlignment = cfg.alignment;
    this.statusPriority = cfg.priority;
    this.statusBar = vscode.window.createStatusBarItem(cfg.alignment, cfg.priority);
    this.statusBar.command = 'agentsView.openUsage';
    this.updateStatusBar();
    this.statusBar.show();
  }

  // The Usage pane lives inside the Agents view; that view owns the html, this only answers its usage messages.
  attachView(view) {
    this.view = view;
    view.webview.onDidReceiveMessage((m) => this.onMessage(view.webview, m));
    view.onDidDispose(() => { if (this.view === view) this.view = null; });
  }

  onMessage(webview, m) {
    if (m.type === 'usage-ready' && this.model) this.postTo(webview, this.usageMessage());
    if (m.type === 'usage-ready' || m.type === 'usage-refresh') this.tick();
  }

  openEditorTab() {
    if (this.panel) {
      this.panel.reveal(vscode.ViewColumn.Active);
      return;
    }
    const roots = ['media', 'lib'].map((d) => vscode.Uri.joinPath(this.extUri, d));
    const panel = vscode.window.createWebviewPanel(
      USAGE_TAB_TYPE,
      'Agents Usage',
      vscode.ViewColumn.Active,
      { enableScripts: true, localResourceRoots: roots, retainContextWhenHidden: false },
    );
    this.panel = panel;
    this.wireWebview(panel.webview);
    panel.onDidDispose(() => { this.panel = null; });
    if (this.model) this.postTo(panel.webview, this.usageMessage());
    this.tick();
  }

  openPreferred() {
    if (usageConfig().openIn === 'editor') {
      this.openEditorTab();
      return;
    }
    vscode.commands.executeCommand('agentsView.tasks.focus').then(() => this.post({ type: 'tab', tab: 'usage' }));
  }

  wireWebview(webview) {
    const roots = ['media', 'lib'].map((d) => vscode.Uri.joinPath(this.extUri, d));
    webview.options = { enableScripts: true, localResourceRoots: roots };
    webview.html = this.html(webview);
    webview.onDidReceiveMessage((m) => this.onMessage(webview, m));
  }

  html(webview) {
    const nonce = crypto.randomBytes(16).toString('base64');
    const u = (...p) => webview.asWebviewUri(vscode.Uri.joinPath(this.extUri, ...p));
    const csp = `default-src 'none'; style-src ${webview.cspSource}; script-src 'nonce-${nonce}';`;
    return `<!DOCTYPE html><html><head><meta charset="UTF-8"><meta http-equiv="Content-Security-Policy" content="${csp}">` +
      `<link rel="stylesheet" href="${u('media', 'panel.css')}"></head><body><div id="root"></div>` +
      `<script nonce="${nonce}" src="${u('lib', 'usage-model.js')}"></script>` +
      `<script nonce="${nonce}" src="${u('media', 'usage.js')}"></script></body></html>`;
  }

  syncTimers() {
    if (!this.timer) {
      this.tick();
      this.timer = setInterval(() => this.tick(), usageConfig().intervalMs);
    }
    if (!this.countdownTimer) {
      this.countdownTimer = setInterval(() => this.updateStatusBar(), COUNTDOWN_TICK_MS);
    }
  }

  restartTimer() {
    this.stopTimers();
    this.ensureStatusBar();
    this.updateStatusBar();
    if (this.model) this.post(this.usageMessage());
    this.syncTimers();
  }

  stopTimers() {
    if (this.timer) clearInterval(this.timer);
    if (this.countdownTimer) clearInterval(this.countdownTimer);
    this.timer = null;
    this.countdownTimer = null;
  }

  dispose() {
    this.stopTimers();
    if (this.statusBar) this.statusBar.dispose();
    this.statusBar = null;
    if (this.panel) this.panel.dispose();
    this.panel = null;
  }

  usageMessage() {
    return { type: 'usage', model: this.model, show: usageConfig().show, error: this.lastError, at: this.lastAt };
  }

  postTo(webview, msg) {
    if (webview) webview.postMessage(msg);
  }

  post(msg) {
    if (this.view) this.view.webview.postMessage(msg);
    if (this.panel) this.panel.webview.postMessage(msg);
  }

  updateStatusBar() {
    if (!this.statusBar) return;
    if (!this.model && this.lastError) {
      this.statusBar.text = '$(pulse) Usage: error';
      this.statusBar.tooltip = this.lastError;
      return;
    }
    const seg = formatUsageStatusBar(this.model, Date.now(), usageConfig().show);
    this.statusBar.text = seg.text;
    this.statusBar.tooltip = this.lastError ? seg.tooltip + '\n\nLast error: ' + this.lastError : seg.tooltip;
  }

  async tick() {
    if (this.busy) return;
    this.busy = true;
    this.post({ type: 'busy', busy: true });
    try {
      this.model = buildUsage(JSON.parse(await this.run(['usage', '--format', 'json'], USAGE_TIMEOUT_MS)));
      this.lastAt = Date.now();
      this.lastError = '';
      this.updateStatusBar();
      this.post(this.usageMessage());
    } catch (e) {
      this.lastError = e.message;
      this.updateStatusBar();
      this.post(this.usageMessage());
    } finally {
      this.busy = false;
      this.post({ type: 'busy', busy: false });
    }
  }
}

module.exports = { UsageViewProvider };
