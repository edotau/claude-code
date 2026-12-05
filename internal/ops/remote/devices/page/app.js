'use strict';

// No browser storage or cookies: the paired bearer lives only as long as this page.
const elements = Object.fromEntries(
  ['notice', 'pairing', 'connect', 'name', 'status', 'device', 'refresh', 'empty', 'sessions']
    .map(id => [id, document.getElementById(id)])
);
const fragment = new URLSearchParams(location.hash.slice(1));
let challenge = fragment.get('schema') === '1' ? fragment.get('c') : null;
fragment.delete('c');
history.replaceState(null, '', location.pathname);
let token = '';
let active = false; // streaming; a tailnet-level host admits its own user with no token
let lastId = '';
let sessions = new Map();
const lifetime = new AbortController();
elements.pairing.hidden = !challenge;
if (challenge) elements.notice.textContent = 'Ready to pair with this Tailscale host.';

function notice(message) { elements.notice.textContent = message; }

async function request(path, options = {}) {
  const headers = { ...options.headers };
  if (token) headers.Authorization = 'Bearer ' + token;
  const response = await fetch(path, {
    ...options, headers, cache: 'no-store', credentials: 'omit',
    redirect: 'error', signal: lifetime.signal
  });
  if (response.status === 401 && (token || active)) {
    token = '';
    active = false;
    throw new Error('Pairing is no longer authorized. Open a new link from the host.');
  }
  if (!response.ok) throw new Error('Host returned HTTP ' + response.status + '. Try a fresh pairing link.');
  return response;
}

async function pair(event) {
  event.preventDefault();
  elements.connect.disabled = true;
  try {
    const response = await request('/pair', {
      method: 'POST', headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ schema: 1, token: challenge, name: elements.name.value.trim() })
    });
    const result = await response.json();
    if (result.schema !== 1 || !/^ccd_[0-9a-f]{64}$/.test(result.token)) {
      throw new Error('Unsupported pairing response.');
    }
    token = result.token;
    active = true;
    challenge = null;
    elements.pairing.hidden = true;
    elements.status.hidden = false;
    elements.device.textContent = result.device.name + ' · ' + result.device.device_id;
    notice('Paired. Loading status…');
    void connect();
  } catch (error) {
    notice(error.message);
  } finally {
    elements.connect.disabled = false;
  }
}

function render() {
  elements.sessions.replaceChildren();
  elements.empty.hidden = sessions.size > 0;
  for (const row of sessions.values()) {
    const item = document.createElement('li');
    const title = document.createElement('strong');
    const state = document.createElement('span');
    const updated = document.createElement('small');
    title.textContent = row.name;
    state.textContent = row.status;
    updated.textContent = row.id + ' · ' + new Date(row.updated_at).toLocaleString();
    item.append(title, state, updated);
    elements.sessions.append(item);
  }
}

async function refresh() {
  const response = await request('/v1/status');
  const status = await response.json();
  if (status.schema !== 1) throw new Error('Unsupported status schema.');
  sessions = new Map(status.sessions.map(row => [row.id, row]));
  render();
  notice('Status updated.');
}

function receive(frame) {
  const data = frame.split('\n').filter(line => line.startsWith('data:'))
    .map(line => line.slice(5).trimStart()).join('\n');
  if (!data) return;
  const event = JSON.parse(data);
  if (event.schema !== 1) throw new Error('Unsupported event schema.');
  const id = frame.split('\n').find(line => line.startsWith('id:'));
  if (id) lastId = id.slice(3).trim();
  if (event.type === 'reset') {
    sessions = new Map();
  } else if (event.type === 'snapshot') {
    sessions = new Map((event.sessions || []).map(row => [row.id, row]));
  } else if (event.session) {
    const previous = sessions.get(event.session.id);
    if (!previous || Date.parse(previous.updated_at) <= Date.parse(event.session.updated_at)) {
      sessions.set(event.session.id, event.session);
      if (sessions.size > 1024) sessions.delete(sessions.keys().next().value);
    }
  }
  render();
  notice('Connected. Read-only updates are live.');
}

async function stream() {
  const response = await request('/v1/events', { headers: lastId ? { 'Last-Event-ID': lastId } : {} });
  const reader = response.body.getReader();
  const decoder = new TextDecoder();
  let pending = '';
  try {
    while (active && !lifetime.signal.aborted) {
      const { value, done } = await reader.read();
      if (done) return;
      pending += decoder.decode(value, { stream: true });
      if (pending.length > 1024 * 1024) throw new Error('Status stream is too large.');
      let boundary;
      while ((boundary = pending.indexOf('\n\n')) !== -1) {
        receive(pending.slice(0, boundary));
        pending = pending.slice(boundary + 2);
      }
    }
  } finally {
    await reader.cancel();
    reader.releaseLock();
  }
}

async function connect() {
  while (active && !lifetime.signal.aborted) {
    try {
      await stream();
      if (active) notice('Connection interrupted. Reconnecting…');
    } catch (error) {
      notice(error.message);
    }
    if (active && !lifetime.signal.aborted) await new Promise(resolve => setTimeout(resolve, 3000));
  }
}

elements.pairing.addEventListener('submit', pair);
elements.refresh.addEventListener('click', () => { void refresh().catch(error => notice(error.message)); });
window.addEventListener('pagehide', () => { token = ''; active = false; challenge = null; lifetime.abort(); });

// Without a link, try the tailnet level: the host admits its own Tailscale user with no token.
async function tryTailnet() {
  try {
    active = true;
    await refresh();
    elements.status.hidden = false;
    elements.device.textContent = 'this Tailscale user';
    void connect();
  } catch (error) {
    active = false;
    notice('Open a pairing link from the host to connect.');
  }
}
if (!challenge) void tryTailnet();
