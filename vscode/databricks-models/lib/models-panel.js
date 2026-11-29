'use strict';
// One editor tab of every profile's served models; its top toggle also sets the chat picker's profile.
const crypto = require('node:crypto');
const vscode = require('vscode');

const VIEW_TYPE = 'databricksModels.models';

/** Rows per profile for the webview: plain data, no tokens or URLs. */
function panelData(listing, active) {
  const byProfile = Object.fromEntries(listing.profiles.map((p) => [p, []]));
  for (const m of listing.models.values()) {
    byProfile[m.profile]?.push({ id: m.id, wire: m.wire, contextWindow: m.contextWindow || 0, maxOutputTokens: m.maxOutputTokens || 0, toolCalling: m.toolCalling !== false, vision: m.vision === true });
  }
  for (const rows of Object.values(byProfile)) rows.sort((a, b) => a.id.localeCompare(b.id));
  return { active, profiles: listing.profiles, byProfile };
}

function html(nonce, csp) {
  return `<!doctype html><html><head><meta charset="utf-8">
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src ${csp} 'nonce-${nonce}'; script-src 'nonce-${nonce}';">
<style nonce="${nonce}">
body{font-family:var(--vscode-font-family);color:var(--vscode-foreground);background:var(--vscode-editor-background);padding:0 16px 16px}
header{position:sticky;top:0;background:var(--vscode-editor-background);padding:12px 0;display:flex;gap:12px;align-items:center;flex-wrap:wrap;border-bottom:1px solid var(--vscode-panel-border)}
.toggle{display:inline-flex;border:1px solid var(--vscode-button-border,var(--vscode-panel-border));border-radius:4px;overflow:hidden}
.toggle button{border:0;padding:4px 12px;cursor:pointer;background:var(--vscode-button-secondaryBackground);color:var(--vscode-button-secondaryForeground);font:inherit}
.toggle button[aria-pressed=true]{background:var(--vscode-button-background);color:var(--vscode-button-foreground)}
input{flex:1;min-width:160px;padding:4px 8px;background:var(--vscode-input-background);color:var(--vscode-input-foreground);border:1px solid var(--vscode-input-border,transparent)}
.icon{border:0;background:none;color:var(--vscode-textLink-foreground);cursor:pointer;font:inherit}
table{border-collapse:collapse;width:100%;margin-top:8px}
th,td{text-align:left;padding:4px 8px;border-bottom:1px solid var(--vscode-panel-border)}
th{color:var(--vscode-descriptionForeground);font-weight:normal}
td.n{text-align:right;font-variant-numeric:tabular-nums}
.muted{color:var(--vscode-descriptionForeground)}
</style></head><body>
<header><div class="toggle" id="profiles" role="group" aria-label="Databricks profile"></div>
<input id="q" type="search" placeholder="Filter models" aria-label="Filter models">
<span class="muted" id="count"></span><button class="icon" id="refresh">Refresh</button></header>
<table><thead><tr><th>Model</th><th>Wire</th><th class="n">Context</th><th class="n">Output</th><th>Tools</th><th>Vision</th></tr></thead><tbody id="rows"></tbody></table>
<script nonce="${nonce}">
const api = acquireVsCodeApi();
let data = { profiles: [], byProfile: {} }, shown;
const $ = (id) => document.getElementById(id);
const k = (n) => n ? (n >= 1e6 ? (n / 1e6).toFixed(n % 1e6 ? 2 : 0) + 'M' : Math.round(n / 1e3) + 'k') : '—';
const cell = (t, cls) => { const td = document.createElement('td'); td.textContent = t; if (cls) td.className = cls; return td; };
function render() {
  $('profiles').replaceChildren(...data.profiles.map((p) => {
    const b = document.createElement('button');
    b.textContent = p + ' (' + (data.byProfile[p] || []).length + ')';
    b.setAttribute('aria-pressed', String(p === shown));
    b.onclick = () => { shown = p; render(); api.postMessage({ type: 'profile', profile: p }); };
    return b;
  }));
  const q = $('q').value.trim().toLowerCase();
  const rows = (data.byProfile[shown] || []).filter((m) => !q || m.id.toLowerCase().includes(q) || m.wire.includes(q));
  $('count').textContent = rows.length + ' model' + (rows.length === 1 ? '' : 's');
  $('rows').replaceChildren(...rows.map((m) => {
    const tr = document.createElement('tr');
    tr.append(cell(m.id), cell(m.wire, 'muted'), cell(k(m.contextWindow), 'n'), cell(k(m.maxOutputTokens), 'n'), cell(m.toolCalling ? 'yes' : '—'), cell(m.vision ? 'yes' : '—'));
    return tr;
  }));
}
$('q').oninput = render;
$('refresh').onclick = () => api.postMessage({ type: 'refresh' });
window.addEventListener('message', (e) => { data = e.data; shown = data.active; render(); });
api.postMessage({ type: 'ready' });
</script></body></html>`;
}

/** Opens (or reveals) the models tab; it follows the provider's active profile and list. */
function showModelsPanel(provider, log) {
  if (showModelsPanel.current) return showModelsPanel.current.reveal();
  const panel = vscode.window.createWebviewPanel(VIEW_TYPE, 'Databricks Models', vscode.ViewColumn.Active, { enableScripts: true, retainContextWhenHidden: true });
  showModelsPanel.current = panel;
  const post = async () => {
    try {
      const listing = await provider.ensure();
      await panel.webview.postMessage(panelData(listing, provider.activeOf(listing.profiles)));
    } catch (err) {
      log(`models tab: list failed: ${err.message}`);
    }
  };
  const subs = [
    provider.onDidChangeLanguageModelChatInformation(post),
    panel.webview.onDidReceiveMessage((msg) => {
      if (msg.type === 'ready') return post();
      if (msg.type === 'refresh') return provider.refresh();
      if (msg.type === 'profile') return provider.summary().then((s) => s.profiles.includes(msg.profile) && msg.profile !== s.active && provider.setProfile(msg.profile));
    }),
  ];
  panel.onDidDispose(() => {
    showModelsPanel.current = undefined;
    subs.forEach((s) => s?.dispose?.());
  });
  panel.webview.html = html(crypto.randomBytes(16).toString('base64'), panel.webview.cspSource);
}

module.exports = { showModelsPanel, panelData };
