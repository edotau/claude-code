'use strict';
// Jenkins adapter for the Tasks page: shapes lib/jenkins-client.js last builds into rows (`type: 'build'`), filters
// them by result and free text, and loads the stage view only for the page's builds that need a look. Pure except `list`.
const { detectJiraIssueKey } = require('./tasks-model');

// `is:open` on this source means "needs a look": anything that did not pass, plus what is still running.
const ATTENTION = new Set(['failed', 'unstable', 'aborted', 'running']);

/** Jenkins result → row state. */
function resultState(build) {
  if (build.building) return 'running';
  switch (build.result) {
    case 'SUCCESS':
      return 'success';
    case 'FAILURE':
      return 'failed';
    case 'UNSTABLE':
      return 'unstable';
    case 'ABORTED':
      return 'aborted';
    default:
      return 'not_built';
  }
}

/** The Bitbucket repo (`project/repo`) an OpenShift-triggered build names in its cause, or ''. */
function repoFromCause(build) {
  for (const action of build.actions || []) {
    for (const cause of (action && action.causes) || []) {
      const m = /\/scm\/([^/\s]+)\/([^/\s]+?)(?:\.git)?(?:\s|$)/.exec(cause.shortDescription || '');
      if (m) return `${m[1]}/${m[2]}`;
    }
  }
  return '';
}

/** The built branch without the remote prefix, or ''. */
function branchOf(build) {
  for (const action of build.actions || []) {
    const branches = (action && action.lastBuiltRevision && action.lastBuiltRevision.branch) || [];
    if (branches.length) return String(branches[0].name || '').replace(/^(refs\/remotes\/)?origin\//, '');
  }
  return '';
}

/** One flattened job (with its last build) → row; the folder prefix ODS puts on job names is dropped from the title. */
function mapRow(job, opts) {
  const { jiraBaseUrl } = opts || {};
  const b = job.lastBuild;
  const folder = job.path.length > 1 ? job.path[job.path.length - 2] : '';
  const title = folder && job.name.startsWith(`${folder}-`) ? job.name.slice(folder.length + 1) : job.name;
  const repo = repoFromCause(b);
  const branch = branchOf(b);
  const jiraKey = detectJiraIssueKey({ branch, title });
  return {
    source: 'jenkins',
    id: `jenkins:${job.path.join('/')}#${b.number}`,
    type: 'build',
    number: b.number,
    title,
    state: resultState(b),
    url: b.url || job.url,
    jobUrl: job.url,
    repo: { owner: folder, name: repo.split('/').pop() || folder, label: repo || folder },
    author: null,
    updatedAt: Number.isFinite(b.timestamp) ? new Date(b.timestamp + (b.building ? 0 : b.duration || 0)).toISOString() : '',
    durationMs: b.building ? Date.now() - b.timestamp : b.duration || 0,
    branch,
    labels: [],
    assignees: [],
    stages: null,
    jiraKey,
    jiraUrl: jiraKey && jiraBaseUrl ? `${jiraBaseUrl.replace(/\/$/, '')}/browse/${jiraKey}` : null,
  };
}

/** `state` open = needs a look, closed = passed, else every build; free text over job, branch, repo, Jira key, #number. */
function filterRows(rows, query) {
  return rows.filter((row) => {
    if (query.state === 'open' && !ATTENTION.has(row.state)) return false;
    if (query.state === 'closed' && row.state !== 'success') return false;
    if (!query.freeText) return true;
    const hay = `${row.title} ${row.branch} ${row.repo.label} #${row.number} ${row.jiraKey || ''}`.toLowerCase();
    return query.freeText.toLowerCase().replace(/["']/g, '').split(/\s+/).filter(Boolean).every((w) => hay.includes(w));
  });
}

/** One page of build rows, newest first; stages load for the page's builds that need a look. */
async function list({ client, query, page = 1, limit = 36, jiraBaseUrl }) {
  const rows = filterRows((await client.jobs()).map((job) => mapRow(job, { jiraBaseUrl })), query).sort((a, b) => Date.parse(b.updatedAt || 0) - Date.parse(a.updatedAt || 0));
  const items = rows.slice((page - 1) * limit, page * limit);
  const errors = [];
  await Promise.all(
    items.filter((row) => ATTENTION.has(row.state)).map(async (row) => {
      try {
        row.stages = await client.stages(row.url);
      } catch (err) {
        errors.push({ repo: row.title, kind: 'stages', message: err.message });
      }
    })
  );
  return { items, errors, totalPages: Math.max(1, Math.ceil(rows.length / limit)), failedRepos: 0 };
}

module.exports = { ATTENTION, resultState, repoFromCause, branchOf, mapRow, filterRows, list };
