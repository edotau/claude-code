'use strict';
// Jenkins REST client for the Tasks page: basic auth (user + API token), the job tree with each last build, the
// pipeline stage view (wfapi) and rebuild. Off the corporate network the host answers with a Microsoft sign-in
// redirect instead of Jenkins (`reason: 'gateway'`); the client then retries through `tunnel` when one is given.

const REQUEST_TIMEOUT_MS = 15000;
const BUILD_TREE = 'number,result,building,timestamp,duration,url,actions[lastBuiltRevision[branch[name]],causes[shortDescription]]';
const JOB_FIELDS = `_class,name,url,lastBuild[${BUILD_TREE}]`;
const JOB_TREE = `jobs[${JOB_FIELDS},jobs[${JOB_FIELDS},jobs[${JOB_FIELDS}]]]`;

/** Vault names for `vault.resolve`; the URL and user are plain values kept beside the token. */
const URL_TOKEN = { name: 'JENKINS_URL' };
const USER_TOKEN = { name: 'JENKINS_USER' };
const TOKEN = { name: 'JENKINS_TOKEN' };

const GATEWAY_MESSAGE = 'Jenkins redirects to the Microsoft sign-in from this machine; set REMOTE_HOST in the vault env to an ssh host on the corporate network, or open the window there (WSL, Remote-SSH)';

/** True for a redirect to an interactive sign-in page rather than a Jenkins answer. */
function isGateway(response) {
  if (response.status < 300 || response.status >= 400) return false;
  return /login\.microsoftonline\.com|\.msappproxy\.net/i.test(response.headers.get('location') || '');
}

/** Every job with a last build, flattened through folders and multibranch projects; `path` is the folder chain. */
function flattenJobs(node, parents) {
  const out = [];
  for (const job of (node && node.jobs) || []) {
    const path = [...(parents || []), job.name];
    if (job.lastBuild) out.push({ name: job.name, url: job.url, path, lastBuild: job.lastBuild });
    if (job.jobs) out.push(...flattenJobs(job, path));
  }
  return out;
}

/** Creates a client bound to `baseUrl` with basic auth; `fetchImpl` defaults to global fetch, `tunnel` is a second fetch. */
function createClient(opts) {
  const { baseUrl, user, token, fetchImpl, tunnel } = opts || {};
  let doFetch = fetchImpl || fetch;
  let via = 'direct';
  const root = String(baseUrl || '').replace(/\/+$/, '');
  const auth = `Basic ${Buffer.from(`${user}:${token}`).toString('base64')}`;

  /** One attempt; when the host is not reachable from here, the same request once more through the tunnel. */
  async function send(url, init) {
    try {
      return await attempt(url, init);
    } catch (err) {
      if (!tunnel || via === 'tunnel' || (err.reason !== 'gateway' && err.reason !== 'unreachable')) throw err;
      doFetch = tunnel;
      via = 'tunnel';
      return attempt(url, init);
    }
  }

  async function attempt(url, init) {
    const ctl = new AbortController();
    const timer = setTimeout(() => ctl.abort(), REQUEST_TIMEOUT_MS);
    try {
      const response = await doFetch(url, { ...init, redirect: 'manual', signal: ctl.signal, headers: { Accept: 'application/json', Authorization: auth } }).catch((err) => {
        // Why: undici says only "fetch failed"; the cause (UNABLE_TO_GET_ISSUER_CERT_LOCALLY, ENOTFOUND) is the useful part.
        const why = err.cause && (err.cause.code || err.cause.message) ? `Jenkins unreachable: ${err.cause.code || err.cause.message}` : err.message;
        throw Object.assign(new Error(why), { reason: 'unreachable' });
      });
      if (isGateway(response)) throw Object.assign(new Error(GATEWAY_MESSAGE), { reason: 'gateway' });
      if (!response.ok) throw Object.assign(new Error(`Jenkins request failed: HTTP ${response.status}`), { status: response.status });
      return response;
    } finally {
      clearTimeout(timer);
    }
  }

  const getJson = async (url) => (await send(url)).json();

  /** Every job's last build under the server root. */
  async function jobs() {
    return flattenJobs(await getJson(`${root}/api/json?tree=${encodeURIComponent(JOB_TREE)}`), []);
  }

  /** Pipeline stages of one build: `[{name, status, durationMs}]`, or [] for a job without the stage view. */
  async function stages(buildUrl) {
    try {
      const d = await getJson(`${buildUrl}wfapi/describe`);
      return (d.stages || []).map((s) => ({ name: s.name, status: s.status, durationMs: s.durationMillis || 0 }));
    } catch (err) {
      if (err.status === 404) return [];
      throw err;
    }
  }

  /** Queues a new build of `jobUrl`; a parameterized job is re-run with its default parameters. */
  async function rebuild(jobUrl) {
    try {
      await send(`${jobUrl}build`, { method: 'POST' });
    } catch (err) {
      if (err.status !== 400) throw err;
      await send(`${jobUrl}buildWithParameters`, { method: 'POST' });
    }
  }

  async function doctor() {
    try {
      const me = await getJson(`${root}/me/api/json?tree=id,fullName`);
      return { ok: true, via, user: { id: me.id, name: me.fullName || me.id } };
    } catch (err) {
      if (err.reason === 'gateway') return { ok: false, reason: 'gateway', message: GATEWAY_MESSAGE };
      if (err.status === 401 || err.status === 403) return { ok: false, reason: 'rejected' };
      return { ok: false, reason: 'unreachable', message: err.message };
    }
  }

  return { jobs, stages, rebuild, doctor };
}

module.exports = { createClient, flattenJobs, URL_TOKEN, USER_TOKEN, TOKEN };
