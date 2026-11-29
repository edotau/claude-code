'use strict';
const vscode = require('vscode');
const crypto = require('crypto');
const { buildUsage } = require('./usage-model');

const USAGE_VIEW_ID = 'agentsView.usage';
const MIN_SECONDS = 15;
const USAGE_TIMEOUT_MS = 60000;

function usageIntervalMs() {
  const v = Number(vscode.workspace.getConfiguration('agentsView').get('usageRefreshSeconds')) || 60;
  return Math.max(MIN_SECONDS, v) * 1e3;
}

// Webview view for `claude-code usage --format json`; polls only while visible, one run at a time.
class UsageViewProvider {
  constructor(extUri, run) {
    this.extUri = extUri;
    this.run = run;
    this.view = null;
    this.timer = null;
    this.busy = false;
    this.model = null;
  }

  resolveWebviewView(view) {
    this.view = view;
    const roots = ['media', 'lib'].map((d) => vscode.Uri.joinPath(this.extUri, d));
    view.webview.options = { enableScripts: true, localResourceRoots: roots };
    view.webview.html = this.html(view.webview);
    view.webview.onDidReceiveMessage((m) => {
      if (m.type === 'ready' && this.model) this.post({ type: 'usage', model: this.model, error: '', at: Date.now() });
      if (m.type === 'ready' || m.type === 'refresh') this.tick();
    });
    view.onDidChangeVisibility(() => this.syncTimer());
    view.onDidDispose(() => { this.view = null; this.syncTimer(); });
    this.syncTimer();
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

  syncTimer() {
    const on = this.view && this.view.visible;
    if (on && !this.timer) {
      this.tick();
      this.timer = setInterval(() => this.tick(), usageIntervalMs());
    } else if (!on && this.timer) {
      this.dispose();
    }
  }

  restartTimer() {
    this.dispose();
    this.syncTimer();
  }

  dispose() {
    if (this.timer) clearInterval(this.timer);
    this.timer = null;
  }

  post(msg) {
    if (this.view) this.view.webview.postMessage(msg);
  }

  async tick() {
    if (this.busy) return;
    this.busy = true;
    this.post({ type: 'busy', busy: true });
    try {
      this.model = buildUsage(JSON.parse(await this.run(['usage', '--format', 'json'], USAGE_TIMEOUT_MS)));
      this.post({ type: 'usage', model: this.model, error: '', at: Date.now() });
    } catch (e) {
      this.post({ type: 'usage', model: this.model, error: e.message });
    } finally {
      this.busy = false;
      this.post({ type: 'busy', busy: false });
    }
  }
}

module.exports = { UsageViewProvider, USAGE_VIEW_ID };
