'use strict';
// One editor tab: a toggle per profile on top, then one collapsible model section per enabled profile.
const crypto = require('node:crypto');
const vscode = require('vscode');

const VIEW_TYPE = 'databricksModels.models';

/** Rows per profile for the webview: plain data, no tokens or URLs. */
function panelData(listing, enabled) {
  const byProfile = Object.fromEntries(listing.profiles.map((p) => [p, []]));
  for (const m of listing.models.values()) {
    const id = m.model_id || m.id;
    byProfile[m.profile]?.push({ id, name: id, wire: m.wire, contextWindow: m.contextWindow || 0, maxOutputTokens: m.maxOutputTokens || 0, toolCalling: m.toolCalling !== false, vision: m.vision === true });
  }
  for (const rows of Object.values(byProfile)) rows.sort((a, b) => a.name.localeCompare(b.name));
  return { enabled, profiles: listing.profiles, hosts: listing.hosts || {}, byProfile };
}

const STYLE = `
body{font-family:var(--vscode-font-family);color:var(--vscode-foreground);background:var(--vscode-editor-background);padding:0 16px 16px}
header{position:sticky;top:0;background:var(--vscode-editor-background);padding:12px 0;display:flex;gap:16px;align-items:center;flex-wrap:wrap;border-bottom:1px solid var(--vscode-panel-border)}
label.sw{display:inline-flex;gap:6px;align-items:center;cursor:pointer}
input[type=search]{flex:1;min-width:160px;padding:4px 8px;background:var(--vscode-input-background);color:var(--vscode-input-foreground);border:1px solid var(--vscode-input-border,transparent)}
.icon{border:0;background:none;color:var(--vscode-textLink-foreground);cursor:pointer;font:inherit}
details{margin-top:12px}
summary{cursor:pointer;font-weight:bold}
table{border-collapse:collapse;width:100%;margin-top:8px}
th,td{text-align:left;padding:4px 8px;border-bottom:1px solid var(--vscode-panel-border)}
th{color:var(--vscode-descriptionForeground);font-weight:normal}
td.n{text-align:right;font-variant-numeric:tabular-nums}
.badge{display:inline-block;padding:0 6px;border-radius:8px;background:var(--vscode-badge-background);color:var(--vscode-badge-foreground);margin-right:4px}
.muted{color:var(--vscode-descriptionForeground)}
#profiles{display:flex;gap:16px;align-items:center;flex-wrap:wrap}
details.menu{position:relative;margin:0}
details.menu .list{position:absolute;z-index:1;display:flex;flex-direction:column;gap:6px;padding:8px;max-height:60vh;overflow:auto;background:var(--vscode-dropdown-background);border:1px solid var(--vscode-dropdown-border,var(--vscode-panel-border))}
`;

const SCRIPT = `
const api = acquireVsCodeApi();
let data = { enabled: [], profiles: [], hosts: {}, byProfile: {} };
const closed = new Set();
const $ = (id) => document.getElementById(id);
const el = (tag, text, cls) => { const e = document.createElement(tag); if (text !== undefined) e.textContent = text; if (cls) e.className = cls; return e; };
const k = (n) => n ? (n >= 1e6 ? (n / 1e6).toFixed(n % 1e6 ? 2 : 0) + 'M' : Math.round(n / 1e3) + 'k') : '—';
function toggle(p) {
  const label = el('label', undefined, 'sw'), box = el('input');
  box.type = 'checkbox';
  box.checked = data.enabled.includes(p);
  box.onchange = () => api.postMessage({ type: 'toggle', profile: p, on: box.checked });
  label.append(box, document.createTextNode(p + ' (' + (data.byProfile[p] || []).length + ')'));
  return label;
}
function section(p, q) {
  const rows = (data.byProfile[p] || []).filter((m) => !q || m.name.toLowerCase().includes(q) || m.id.toLowerCase().includes(q) || m.wire.includes(q));
  const host = (data.hosts && data.hosts[p]) ? ' (' + data.hosts[p] + ')' : '';
  const suffix = String(p).startsWith('gw-') ? 'AI Gateway' : 'DBX';
  const d = el('details'), s = el('summary', '[' + p + '] - ' + suffix + host + ' — ' + rows.length + ' model' + (rows.length === 1 ? '' : 's'));
  d.open = !closed.has(p);
  d.ontoggle = () => { if (d.open) closed.delete(p); else closed.add(p); };
  const table = el('table'), head = el('tr');
  for (const [t, c] of [['Model'], ['Wire'], ['Context', 'n'], ['Output', 'n'], ['Capabilities']]) head.append(el('th', t, c));
  table.append(head);
  for (const m of rows) {
    const tr = el('tr'), caps = el('td');
    if (m.toolCalling) caps.append(el('span', 'tools', 'badge'));
    if (m.vision) caps.append(el('span', 'vision', 'badge'));
    tr.append(el('td', m.name), el('td', m.wire, 'muted'), el('td', k(m.contextWindow), 'n'), el('td', k(m.maxOutputTokens), 'n'), caps);
    table.append(tr);
  }
  d.append(s, table);
  return [d, rows.length];
}
function allToggle() {
  const label = el('label', undefined, 'sw'), box = el('input'), n = data.enabled.length;
  box.type = 'checkbox';
  box.checked = n > 0 && n === data.profiles.length;
  box.indeterminate = n > 0 && n < data.profiles.length;
  box.onchange = () => api.postMessage({ type: 'toggle', all: true, on: box.checked });
  label.append(box, document.createTextNode('All profiles (' + n + '/' + data.profiles.length + ')'));
  return label;
}
// More than MENU_AT profiles fold into a dropdown under the All switch; fewer stay inline.
const MENU_AT = 3;
let menuOpen = false;
function profileControls() {
  if (data.profiles.length <= MENU_AT) return [allToggle(), ...data.profiles.map(toggle)];
  const menu = el('details', undefined, 'menu'), sum = el('summary', 'Profiles ▾');
  menu.open = menuOpen;
  menu.ontoggle = () => { menuOpen = menu.open; };
  const list = el('div', undefined, 'list');
  list.append(...data.profiles.map(toggle));
  menu.append(sum, list);
  return [allToggle(), menu];
}
function render() {
  $('profiles').replaceChildren(...profileControls());
  const q = $('q').value.trim().toLowerCase();
  const built = data.profiles.filter((p) => data.enabled.includes(p)).map((p) => section(p, q));
  $('sections').replaceChildren(...built.map(([d]) => d));
  $('count').textContent = built.reduce((n, [, c]) => n + c, 0) + ' models';
}
$('q').oninput = render;
$('refresh').onclick = () => api.postMessage({ type: 'refresh' });
window.addEventListener('message', (e) => { data = e.data; render(); });
api.postMessage({ type: 'ready' });
`;

function html(nonce, csp) {
  return `<!doctype html><html><head><meta charset="utf-8">
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; style-src ${csp} 'nonce-${nonce}'; script-src 'nonce-${nonce}';">
<style nonce="${nonce}">${STYLE}</style></head><body>
<header><div id="profiles" role="group" aria-label="Databricks profiles"></div>
<input id="q" type="search" placeholder="Filter models" aria-label="Filter models">
<span class="muted" id="count"></span><button class="icon" id="refresh">Refresh</button></header>
<main id="sections"></main>
<script nonce="${nonce}">${SCRIPT}</script></body></html>`;
}

/** Opens (or reveals) the models tab; it follows the provider's enabled profiles and list. */
function showModelsPanel(provider, log) {
  if (showModelsPanel.current) return showModelsPanel.current.reveal();
  const panel = vscode.window.createWebviewPanel(VIEW_TYPE, 'Databricks Models', vscode.ViewColumn.Active, { enableScripts: true, retainContextWhenHidden: true });
  showModelsPanel.current = panel;
  const post = async () => {
    try {
      const listing = await provider.ensure();
      await panel.webview.postMessage(panelData(listing, provider.enabledOf(listing.profiles)));
    } catch (err) {
      log(`models tab: list failed: ${err.message}`);
    }
  };
  const subs = [
    provider.onDidChangeLanguageModelChatInformation(post),
    panel.webview.onDidReceiveMessage((msg) => {
      if (msg.type === 'ready') return post();
      if (msg.type === 'refresh') return provider.refresh();
      if (msg.type === 'toggle') return provider.setEnabled(msg.all === true ? null : msg.profile, msg.on === true);
    }),
  ];
  panel.onDidDispose(() => {
    showModelsPanel.current = undefined;
    subs.forEach((s) => s?.dispose?.());
  });
  panel.webview.html = html(crypto.randomBytes(16).toString('base64'), panel.webview.cspSource);
}

module.exports = { showModelsPanel, panelData };
