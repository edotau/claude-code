'use strict';
// Tasks page state helpers: presets per source, page numbering, relative time, and a single-flight page cache.

const PRESETS = {
  github: [
    { id: 'assigned', label: 'Assigned to me', query: 'is:issue is:open assignee:@me' },
    { id: 'created', label: 'Created by me', query: 'is:open author:@me' },
    { id: 'review', label: 'Review requested', query: 'is:pr is:open review-requested:@me' },
    { id: 'myprs', label: 'My PRs', query: 'is:pr is:open author:@me' },
  ],
  bitbucket: [
    { id: 'review', label: 'Review requests', query: 'is:pr is:open review-requested:@me' },
    { id: 'myprs', label: 'My pull requests', query: 'is:pr is:open author:@me' },
    { id: 'repo', label: 'This repo', query: 'is:pr is:open' },
  ],
  jenkins: [
    { id: 'attention', label: 'Needs a look', query: 'is:open' },
    { id: 'passed', label: 'Passed', query: 'is:closed' },
    { id: 'all', label: 'All builds', query: 'state:all' },
  ],
  jira: [
    { id: 'assigned', label: 'Assigned to me', query: 'is:issue is:open assignee:@me' },
    { id: 'reported', label: 'Reported by me', query: 'is:issue is:open author:@me' },
    { id: 'done', label: 'Done by me', query: 'is:issue is:closed assignee:@me' },
    { id: 'open', label: 'All open', query: 'is:issue is:open' },
  ],
};

const DEFAULT_QUERY = { github: 'is:open', bitbucket: 'is:pr is:open review-requested:@me', jira: 'is:issue is:open assignee:@me', jenkins: 'state:all' };

// The gear's two views: daily CI/CD work and GitHub; every source belongs to exactly one.
const SOURCE_VIEWS = { cicd: ['jira', 'bitbucket', 'jenkins'], github: ['github'] };

/** The view a source is shown in. */
function viewOf(source) {
  return Object.keys(SOURCE_VIEWS).find((view) => SOURCE_VIEWS[view].includes(source)) || 'cicd';
}

function presetsFor(source) {
  return PRESETS[source] || [];
}

/** The page strip: all pages up to 9, else first/last + a ±2 window around `current` with ellipses (0-based). */
function getPageNumbers(current, total) {
  if (total <= 9) return Array.from({ length: total }, (_, i) => i);
  const pages = new Set([0, total - 1]);
  for (let i = Math.max(0, current - 2); i <= Math.min(total - 1, current + 2); i++) pages.add(i);
  const sorted = [...pages].sort((a, b) => a - b);
  const out = [];
  sorted.forEach((p, i) => {
    if (i > 0 && p - sorted[i - 1] > 1) out.push('ellipsis');
    out.push(p);
  });
  return out;
}

/** "just now" · "5m ago" · "3h ago" · "2d ago" · "Oct 3" (same year) · "Oct 3, 2025"; '' for an unparseable input. */
function formatRelativeTime(input, nowMs) {
  const t = Date.parse(input);
  if (!Number.isFinite(t)) return '';
  const now = nowMs == null ? Date.now() : nowMs;
  const diff = Math.max(0, now - t);
  const min = Math.floor(diff / 60000);
  if (min < 1) return 'just now';
  if (min < 60) return `${min}m ago`;
  const hours = Math.floor(min / 60);
  if (hours < 24) return `${hours}h ago`;
  const days = Math.floor(hours / 24);
  if (days < 7) return `${days}d ago`;
  const d = new Date(t);
  const sameYear = d.getUTCFullYear() === new Date(now).getUTCFullYear();
  return d.toLocaleDateString('en-US', { month: 'short', day: 'numeric', timeZone: 'UTC', ...(sameYear ? {} : { year: 'numeric' }) });
}

function cacheKey(parts) {
  return JSON.stringify([parts.source, parts.repos, parts.query, parts.page]);
}

/** Page cache with TTL + single-flight: concurrent loads of one key share the in-flight promise; `invalidate` drops all. */
class PageCache {
  constructor(opts) {
    this.ttlMs = (opts && opts.ttlMs) || 120000;
    this.entries = new Map();
    this.inflight = new Map();
    this.generation = 0; // bumped by invalidate(); a load started before it must not write the cache
  }

  get(parts, nowMs) {
    const hit = this.entries.get(cacheKey(parts));
    if (!hit) return null;
    if ((nowMs == null ? Date.now() : nowMs) - hit.at > this.ttlMs) return null;
    return hit.value;
  }

  async load(parts, loader, opts) {
    const key = cacheKey(parts);
    const now = opts && opts.nowMs != null ? opts.nowMs : Date.now();
    const force = !!(opts && opts.force);
    if (!force) {
      const cached = this.get(parts, now);
      if (cached) return cached;
      if (this.inflight.has(key)) return this.inflight.get(key);
    }
    const gen = this.generation;
    const p = Promise.resolve()
      .then(loader)
      .then((value) => {
        if (gen === this.generation) this.entries.set(key, { at: now, value });
        return value;
      })
      .finally(() => {
        if (this.inflight.get(key) === p) this.inflight.delete(key);
      });
    this.inflight.set(key, p);
    return p;
  }

  invalidate() {
    this.generation += 1;
    this.entries.clear();
    this.inflight.clear();
  }
}

module.exports = { PRESETS, DEFAULT_QUERY, presetsFor, getPageNumbers, formatRelativeTime, cacheKey, PageCache, SOURCE_VIEWS, viewOf };
