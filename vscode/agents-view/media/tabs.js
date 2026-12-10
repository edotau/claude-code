'use strict';
// Loads first in the combined Agents view: one VS Code API handle and per-pane state slices, then the Tasks/Usage toggle.
(function () {
  const api = acquireVsCodeApi();
  const all = () => api.getState() || {};
  window.AgentsShared = {
    vscode: api,
    getState: (ns) => all()[ns],
    setState: (ns, v) => api.setState({ ...all(), [ns]: v }),
  };
  const panes = { tasks: document.getElementById('root'), usage: document.getElementById('usage-root') };
  const bar = document.getElementById('tabs');
  const buttons = {};
  function select(tab) {
    if (!panes[tab]) tab = 'tasks';
    for (const k of Object.keys(panes)) {
      panes[k].hidden = k !== tab;
      buttons[k].classList.toggle('active', k === tab);
      buttons[k].setAttribute('aria-selected', String(k === tab));
    }
    window.AgentsShared.setState('tab', tab);
    api.postMessage({ type: 'tab', tab });
  }
  for (const [k, label] of [['tasks', 'Tasks'], ['usage', 'Usage']]) {
    const b = document.createElement('button');
    b.type = 'button';
    b.className = 'tab';
    b.textContent = label;
    b.setAttribute('role', 'tab');
    b.addEventListener('click', () => select(k));
    buttons[k] = b;
    bar.append(b);
  }
  window.addEventListener('message', (e) => { if (e.data && e.data.type === 'tab') select(e.data.tab); });
  select(window.AgentsShared.getState('tab') || 'tasks');
})();
