# Claude Code Tasks

Task board for Jira Data Center, GitHub and Bitbucket Data Center, in the bottom panel and the activity bar.
Restored on 2026-12-08 from the extension deleted in `b4a3946db`; the usage dashboard, the SSH dispatch quick-pick
and the chat-model provider did not come back (`vscode/agents-view` and `vscode/databricks-models` cover them).

Runs `gh` and the `claude-code` binary through `child_process.execFile`: no shell, no npm dependencies.
`claudeCodeAgents.binary` names the binary (default `claude-code`, resolved to `~/.claude/bin/claude-code`).

## Tasks

The Tasks page is one webview (rendered by `lib/tasks-view.js`) that reproduces a task page for three sources:
**Jira Data Center** (the default — "Assigned to me"), **GitHub** and **Bitbucket Data Center**. It is contributed in
two places backed by the same provider: a bottom **Panel** tab "Tasks" (`claudeCodeTasks.panel`, next to
Terminal/Problems) and an activity-bar container "Tasks" (`claudeCodeTasks.page`); hide whichever you don't use
(right-click its icon — VS Code remembers). "Claude Code Tasks: Show Tasks" and the status bar segment open the one
`claudeCodeAgents.tasksOpenIn` names (`panel`, default; `editor`; `window`). "Claude Code Tasks: Open Tasks in Editor"
(palette only — or drag the Tasks tab from the Panel into the editor area) opens the page as an editor tab, and "Open
Tasks in New Window" (the one view-title button, `$(link-external)`) pops it out into a floating VS Code window (the
editor tab moved with "Move Editor into New Window"). The activity-bar view is a **launcher** (source rows with status
dots, "New Window", "Panel", the exit-node row): clicking the Tasks icon pops the page out into a window, or reveals
it where it already
lives. VS Code decides the floating window's size and remembers the last size you gave it; the page fills whatever it
gets (board columns stretch to the width). Tasks is live in one place at a time: the Panel/sidebar copy
closes while the tab or window owns it and shows "Bring back here", and closing the tab/window returns it. No Go: the
harness only supplies the Bitbucket and Jira
credentials through `lib/vault.js` (`<binary> vault get --export BITBUCKET_TOKEN` / `JIRA_TOKEN` via `execFile`, then
the `BITBUCKET_TOKEN` / `JIRA_TOKEN` (or `ATLASSIAN_TOKEN`) env vars, then the token files), cached for the session and
re-resolved once on a 401/403. At startup every `claudeCodeAgents.vaultEnv` name (default `JIRA_TOKEN`,
`BITBUCKET_TOKEN`, `CONFLUENCE_TOKEN`, `TAVILY_API_KEY`, `NVIDIA_API_KEY`) that the env lacks is set from the vault in
the extension host env (shared with other extensions) and the integrated terminals; nothing is written to disk. A model
key added to the list (`ANTHROPIC_API_KEY`) also changes how other extensions sign in.

**Views** (`SOURCE_VIEWS` in `lib/tasks-state.js`): the gear switches the source bar between **CI/CD** (Jira,
Bitbucket, Jenkins) and **GitHub**, and opens the Task sources cards. Each source keeps its own query, view mode and
page; a view reopens on the source last shown in it, and the last view is remembered across restarts and workspaces
(`globalState` `tasks.view`). A view with no visible source is not offered. The activity-bar launcher still lists
every visible source, and opening one switches to its view.

**Jenkins** (`lib/jenkins-client.js`, `lib/tasks-jenkins.js`): one row per job's last build, newest first: build
number, job, branch, Bitbucket repo and Jira key, result, the stage that needs a look (from `wfapi/describe`, loaded
only for failed, unstable and running builds on the page), duration and time. Presets: Needs a look (`is:open`),
Passed (`is:closed`), All (`state:all`); free text matches job, branch, repo, Jira key or `#number`. The board groups
by result. A row opens the build; its menu opens the console output or the job, or queues a Rebuild
(`POST <job>/build`). Auth is basic `JENKINS_USER:JENKINS_TOKEN` against `JENKINS_URL` (all three in the vault;
`claudeCodeAgents.jenkinsUrl` overrides the URL). Off the corporate network the host redirects to the Microsoft
sign-in; the client then sends the same requests through `lib/tunnel.js`, one kept-open `ssh -L` forward through the
ssh host in the vault env's `REMOTE_HOST` (TLS still verifies Jenkins' own certificate against the OS store), and the
source card shows `(through <host>)`. With no `REMOTE_HOST`, or when that host is down, the banner says so; a WSL or
Remote-SSH window reaches Jenkins directly.

Chrome, top to bottom: a source bar (one square button per visible source of the current view, and a gear at the
right), an availability banner
(not signed in / no token, with a Sign in / Set token action that runs `gh auth login` or
`claude-code vault set BITBUCKET_TOKEN|JIRA_TOKEN` in the shared terminal), a repo multi-select (GitHub), preset
chips (click applies; **right-click makes it the default** for that source), type/state dropdowns, the
query input (Enter applies, X clears), "New issue" (GitHub) and Refresh. The list is a sticky-header grid
with sticky ID and Title columns under horizontal scroll — issues: ID · Title · Assignees · Status ·
Updated · Actions; pull requests (query scope `is:pr`, Bitbucket, or every row a PR): ID · Title ·
Reviewers · Checks · Merge · Updated · Actions; Jira: Key · Title · Assignee · Status · Priority · Updated ·
Actions. Loading shows 12 shimmer rows; errors show a banner
("N of M repos failed", a hard-error banner with Retry) plus per-repo error rows. A pagination bar
appears below the list only when there is more than one page; jumping to page *k* loads only page *k*
(36 rows per repo per page, 100 across repos — `claudeCodeAgents.tasksPageSize`). Clicking a row, the
Checks cell, the Merge pill or a Jira chip opens the URL in the browser; "Start" copies
`Work on PR #N "title" (url)` to the clipboard and opens the shared terminal running `<binary> claude`.
Mutations (merge, assign, review) stay in the GitHub Pull Requests extension / the browser.

The query language (`lib/task-query.js`): `is:issue` / `is:pr`, `is:open|closed|merged`,
`state:…`, `is:draft`, `assignee:`, `author:`, `review-requested:`, `reviewed-by:`, `label:` (repeatable),
quoted phrases and unknown tokens pass through as free text.

- **GitHub** (`lib/tasks-github.js`) reads through the `gh` CLI (`gh pr list --search --json …` for PRs,
  `gh api search/issues` for issues, one count call per kind for the page total) with your `gh auth`
  login — no token is stored. Repos: every workspace folder's github.com remote plus
  `claudeCodeAgents.tasksGitHubRepos` (`owner/name`); the selection persists per workspace. Presets:
  Assigned to me, Created by me, Review requested, My PRs. Checks come from `statusCheckRollup`; Merge
  readiness from `mergeable` + `mergeStateStatus`.
- **Bitbucket Data Center** (`lib/tasks-bitbucket.js` over `lib/bitbucket-client.js`): `review-requested:@me`
  → the dashboard as REVIEWER, `author:@me` → as AUTHOR, anything else → the open PRs of the workspace
  folders' Data Center remotes plus `claudeCodeAgents.tasksBitbucketRepos` (`PROJECT/repo`). Only `is:pr`,
  `state:`, `author:`, `review-requested:@me` and free text apply (free text filters client-side). The
  Checks cell shows the folded Jenkins build status and links its URL; Merge is "Open in Bitbucket" (DC
  exposes no mergeability). A Jira key detected from the branch (then the title) renders as a chip linking
  to `claudeCodeAgents.tasksJiraBaseUrl/browse/<KEY>`.
- **Jira Data Center** (`lib/tasks-jira.js` over `lib/jira-client.js`, `/rest/api/2`, Bearer PAT): the query
  becomes JQL — `assignee:@me` → `assignee = currentUser()`, `author:@me` → `reporter = currentUser()`,
  `is:open` → `statusCategory != Done`, `is:closed` → `statusCategory = Done`, `label:` → `labels in (…)`,
  `project:KEY`, `status:Blocked`, a bare `KEY-123`, and other words → `text ~ "…"`; always
  `ORDER BY updated DESC`, paged with `startAt`. `claudeCodeAgents.tasksJiraProjects` scopes it to project
  keys (empty = every project the token can see). Presets: Assigned to me (default), Reported by me, Done by
  me, All open. The Status pill is toned by status category (To Do muted, In Progress primary, Done green);
  the issue-type and priority icons are Jira's own. List extras: column headers sort (JQL `ORDER BY`), rows group
  under collapsible status sections (in the project's board column order when exactly one board exists), status
  quick-filter chips come from the loaded issues (with "Edit as JQL" to promote the filter into the search box),
  a Favourites menu lists your saved Jira filters, "Current sprint" adds `sprint in openSprints()`, and the search
  box accepts raw JQL (`jql:` prefix or operator shapes like `project = X`). Clicking a Jira row swaps the list for an
  **inline detail view**
  (Back returns, scroll position kept): key · project · updated, title, a status pill that opens the transition menu
  (transitions needing a resolution or comment show a small form; ones needing other fields say so and defer to
  Jira), a priority menu, an assignee button (QuickPick: Unassigned · Assign to me · live search), labels, the
  description (Jira's rendered HTML, sanitised), the comments with a composer (Cmd/Ctrl+Enter sends; the draft
  survives re-renders), and a rail: Open in Jira, Copy URL / key / branch name / prompt. Every write is optimistic
  through `lib/tasks-mutations.js` (patch now, writes serialised per issue, refetch after, rollback + an inline
  Retry banner on failure). Bitbucket rows open a header-only detail with "Open in Bitbucket" for now.
- **GitHub detail** (GitHub detail): the row click swaps in the conversation — header, the same Status /
  Assignees (issues) or Reviewers / Checks / Merge (PRs) controls as the list, labels, base ← head and `+N −M`; PRs add
  a Conversation · Checks · Files tab strip (Files opens `<pr>/files` in the browser). The body and every comment come
  from GitHub already rendered (`Accept: application/vnd.github.html+json`, then sanitised — no markdown library);
  the activity is the issue timeline (comments, reviews with an approved / changes-requested pill, assigned, labeled,
  closed, merged, renamed, cross-referenced, review requested…; noise events dropped). The composer posts with
  ⌘/Ctrl+Enter through `gh api -X POST …/comments --input -` (the body on stdin, never argv) and appends GitHub's
  returned comment. The Checks tab lists `…/commits/<sha>/check-runs` (failed first) with run links.
- **GitHub cells are live.** The PR list asks `gh` only for cheap fields; Checks, Merge and Reviewers hydrate per row
  through `gh pr view` when the row scrolls near (160 px) or is hovered, four at a time, and the cells are patched in
  place (no page re-render). Status (issues) is a menu: Open · Close as completed · not planned · duplicate… (asks for
  the number); Assignees and Reviewers open a multi-select QuickPick over the repo's assignable users (reviewers capped
  at 15); Merge is a menu with Enable/Disable auto-merge, one item per method the repo allows, and "Open GitHub merge
  box" — merging asks "<Method> PR #N?" first. Writes run `gh issue close|reopen|edit`, `gh pr edit|merge|ready|close`
  through the same optimistic queue; a failure shows under the row's title with Retry. `gh` runs with
  `GH_PROMPT_DISABLED=1`, a 30 s timeout, two retries on 5xx / reset / 429-without-Retry-After, and a per-bucket
  breaker after "API rate limit exceeded" (search 70 s, core 5 min).
- **Read-only for teammates' work.** Only items that are yours — assigned to you (Jira) or authored by / assigned to
  you (GitHub, Bitbucket) — take writes from this page: comments, transitions, priority, assignment, close/merge,
  review replies, board moves and Start. Everything else renders with a lock marker, plain pills instead of menus, no
  composer, and the extension refuses the write even if the webview posts it (`claudeCodeAgents.tasksWriteScope`,
  `mine` by default; `all` lifts the gate). Writes also log to the "Claude Code Tasks" Output channel when they fail.
- **Start / Resume** (workspace composer as QuickPicks): Start asks "Open Claude here" or "Create worktree
  `<key-slug>`" (`claude-code worktree create`, `claudeCodeAgents.tasksStartDefault` skips the question), then a
  prompt template (Start implementation · Investigate bug · Write test plan · Draft PR summary · Plain; the last
  choice is remembered). The prompt is written to a file under the extension's storage and Claude opens in a
  terminal with `cd '<cwd>' && claude-code claude "$(cat '<file>')"`: the typed command stays short and the shell
  expands the prompt from the file into the argument.
  Rows whose branch matches a worktree (`claude-code worktree status`) show a solid **Resume** button and a branch
  marker; "Start new workspace" in the ⋮ menu ignores the attachment.
- **GitHub header actions** in the PR detail: Mark ready / Convert to draft, Rerun failed checks (one rerun per
  failed workflow run, re-request for other check apps), and a ⋯ menu with Rename, Close/Reopen, Request reviewers
  and Open merge box; issues get Rename. Unresolved review threads render above the activity with Resolve/Unresolve
  (GraphQL `resolveReviewThread`) and a reply box (`…/pulls/N/comments/{id}/replies`, body on stdin).
- **Board view.** The `List | Board` toggle (per source, remembered in the workspace; `claudeCodeAgents.tasksViewMode`
  sets the start) groups the same page of rows into 272 px columns: Jira by status (To Do · In Progress · Done order,
  "Done" always present), GitHub PRs Draft · Open · Changes requested · Approved · Merged · Closed, issues Open ·
  Closed, Bitbucket Open · Needs work · Approved · Merged · Declined. Dropping a card (native drag and drop, or "Move
  to…" in the card's ⋮ menu) performs the matching action: Jira runs the transition that lands in that column (one →
  apply, several → pick, required resolution/comment → asked first, none → an inline note and the card stays), GitHub
  issues reopen/close, PRs ready/draft/close/reopen/merge (with the confirm); review columns and Bitbucket refuse with a
  note.

The **Task sources** section at the bottom of the page shows one card per source, plus a **Tailscale** card (exit-node
pill; "Exit node…" lists the tailnet's exit nodes from `<binary> tailscale --format json` in a QuickPick and
switches with `tailscale set --exit-node=<ip> --exit-node-allow-lan-access=true`; "Direct" clears it — VPN-style routing
without any API key; `claudeCodeAgents.tailscaleBinary` names the CLI). It shows one card per source — a Connected /
Disconnected pill (`gh api user` / the DC doctor / Jira `/myself`; the login is in its tooltip), "Show in Tasks" (the
last visible source cannot be hidden), the default source, the repo list — with "Edit repos and defaults in Settings"
and "Re-check connections". Settings: `claudeCodeAgents.tasksDefaultSource` (default `jira`), `tasksVisibleSources`,
`tasksDefaultQuery.jira` / `.github` / `.bitbucket`, `tasksGitHubRepos`, `tasksBitbucketRepos`, `tasksJiraProjects`,
`tasksPageSize`, `bitbucketUrl` and `tasksJiraBaseUrl` (no default: set your
Data Center servers), `tasksRefreshSeconds` (default `120`, polls while the page is visible).

On activation, the extension installs the "GitHub Pull Requests and Issues" extension
(`github.vscode-pull-request-github`, also listed as an `extensionPack` dependency for a
marketplace install) if it isn't already present — it stays the write path for GitHub;
`claudeCodeAgents.tasksInstallGitHubExtension` (default `true`) turns that off. A failed install
(offline, marketplace unreachable) is silent — the Tasks page works without it.

A status bar segment (same side/priority pattern as the usage segment, one slot to its right) shows
the current branch's PR — from Bitbucket when the first workspace folder's remote is on the Data Center
host, from GitHub when it is on github.com — as `#123 ✓ · 1/2` (checks · reviewers approved/total), or
hides itself when the branch has no PR; `claudeCodeAgents.tasksStatusBar` (default `true`) turns it off.
Clicking it runs "Show Tasks".

## Tests

`node --test <dir>` fails to discover files on this box (mise node 24); use a glob instead:

```bash
node --test 'vscode/claude-code-agents/test/**/*.test.js'
```
