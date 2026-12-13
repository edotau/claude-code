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
    byProfile[m.profile]?.push({ id, name: m.name || id, wire: m.wire, contextWindow: m.contextWindow || 0, maxOutputTokens: m.maxOutputTokens || 0, toolCalling: m.toolCalling !== false, vision: m.vision === true });
  }
  for (const rows of Object.values(byProfile)) rows.sort((a, b) => a.name.localeCompare(b.name));
  return { enabled, profiles: listing.profiles, hosts: listing.hosts || {}, providers: listing.providers || {}, byProfile };
}

const STYLE = `
body{font-family:var(--vscode-font-family);color:var(--vscode-foreground);background:var(--vscode-editor-background);padding:0 16px 16px}
header{position:sticky;top:0;background:var(--vscode-editor-background);padding:12px 0;display:flex;gap:16px;align-items:center;flex-wrap:wrap;border-bottom:1px solid var(--vscode-panel-border)}
label.sw{display:inline-flex;gap:6px;align-items:center;cursor:pointer}
input[type=search]{flex:1;min-width:160px;padding:4px 8px;background:var(--vscode-input-background);color:var(--vscode-input-foreground);border:1px solid var(--vscode-input-border,transparent)}
.icon{border:0;background:none;color:var(--vscode-textLink-foreground);cursor:pointer;font:inherit}
details{margin-top:12px}
summary{cursor:pointer;font-weight:bold}
summary .p-ico,label.sw .p-ico,td .p-ico{display:inline-flex;align-items:center;gap:2px;vertical-align:-2px;margin-right:5px}
.p-ico svg{width:14px;height:14px;flex:none}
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
let data = { enabled: [], profiles: [], hosts: {}, providers: {}, byProfile: {} };
const closed = new Set();
const $ = (id) => document.getElementById(id);
const el = (tag, text, cls) => { const e = document.createElement(tag); if (text !== undefined) e.textContent = text; if (cls) e.className = cls; return e; };
const k = (n) => n ? (n >= 1e6 ? (n / 1e6).toFixed(n % 1e6 ? 2 : 0) + 'M' : Math.round(n / 1e3) + 'k') : '—';
const NS = 'http://www.w3.org/2000/svg';
function svgIcon(paths, stroke, fill) {
  const s = document.createElementNS(NS, 'svg');
  s.setAttribute('viewBox', '0 0 24 24');
  for (const d of paths) {
    const p = document.createElementNS(NS, 'path');
    p.setAttribute('d', d);
    if (fill) p.setAttribute('fill', fill); else p.setAttribute('fill', 'none');
    if (stroke) { p.setAttribute('stroke', stroke); p.setAttribute('stroke-width', '2.1'); p.setAttribute('stroke-linejoin', 'round'); p.setAttribute('stroke-linecap', 'round'); }
    s.append(p);
  }
  return s;
}
function profileMeta(p) {
  const info = (data.providers && data.providers[p]) || {};
  const prov = String(info.provider || '').toLowerCase();
  const isKey = info.authKind === 'key' || info.authKind === 'pat' || p === 'gemini-api' || String(p).endsWith('-api');
  if (prov === 'google' || p === 'gemini-api') return { kind: 'google', suffix: 'Google', apiKey: isKey };
  if (prov === 'ai-gateway' || String(p).startsWith('gw-')) return { kind: 'databricks', suffix: 'AI Gateway', apiKey: false };
  if (prov === 'magnitude' || p === 'magnitude') return { kind: 'local', suffix: 'Local', apiKey: false };
  return { kind: 'databricks', suffix: 'DBX', apiKey: isKey };
}
function brandBadge(p) {
  const meta = profileMeta(p);
  const wrap = el('span', undefined, 'p-ico');
  if (meta.kind === 'google') wrap.append(svgIcon(['M12 2C12.7 7.4 16.6 11.3 22 12C16.6 12.7 12.7 16.6 12 22C11.3 16.6 7.4 12.7 2 12C7.4 11.3 11.3 7.4 12 2Z'], null, '#4285F4'));
  else if (meta.kind === 'local') wrap.append(svgIcon(['M7 7h10v10H7z', 'M9 3v4M15 3v4M9 17v4M15 17v4M3 9h4M3 15h4M17 9h4M17 15h4'], '#22C55E', null));
  else wrap.append(svgIcon(['M12 3l9 4.5-9 4.5-9-4.5z', 'M3 12l9 4.5 9-4.5', 'M3 16.5L12 21l9-4.5'], '#FF3621', null));
  if (meta.apiKey) wrap.append(svgIcon(['M15 7a4 4 0 1 0-3.4 3.9L5 17.5V20h3v-2h2v-2h1.6A4 4 0 0 0 15 7z'], '#EAB308', null));
  return wrap;
}
function toggle(p) {
  const label = el('label', undefined, 'sw'), box = el('input');
  box.type = 'checkbox';
  box.checked = data.enabled.includes(p);
  box.onchange = () => api.postMessage({ type: 'toggle', profile: p, on: box.checked });
  label.append(box, brandBadge(p), document.createTextNode(p + ' (' + (data.byProfile[p] || []).length + ')'));
  return label;
}
function section(p, q) {
  const rows = (data.byProfile[p] || []).filter((m) => !q || m.name.toLowerCase().includes(q) || m.id.toLowerCase().includes(q) || m.wire.includes(q));
  const host = (data.hosts && data.hosts[p]) ? ' (' + data.hosts[p] + ')' : '';
  const suffix = profileMeta(p).suffix;
  const d = el('details'), s = el('summary');
  s.append(brandBadge(p), document.createTextNode('[' + p + '] - ' + suffix + host + ' — ' + rows.length + ' model' + (rows.length === 1 ? '' : 's')));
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
