package remember

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/store/reachdb"
	"github.com/edotau/claude-code/internal/tools/ctxstore"
	"github.com/edotau/claude-code/internal/tools/instruction"
)

// Bounds on what one handoff reads and keeps, so a long session cannot stall the PreCompact hook.
const (
	handoffTail     = 1 << 20  // transcript bytes read from the end
	handoffHead     = 64 << 10 // transcript bytes read from the start, for the first prompt
	handoffText     = 400      // runes kept of one prompt
	handoffRows     = 20       // rows kept per section
	handoffGitWait  = 300 * time.Millisecond
	handoffSpill    = 120 * time.Millisecond // budget to store the full text of a cut prompt in ctxstore
	handoffsDir     = "handoffs"
	compactionsFile = "compactions.jsonl"
)

// handoffFacts is what a compaction handoff is built from; text fields are already scrubbed.
type handoffFacts struct {
	session, task, latest          string
	files, discoveries, done, next []string
	commits                        []string // made since the session began, oldest first
	recalled, guidance             []string
	spilled                        []string // ctx_search pointers: recent ctxstore sources and cut prompts
	branch, head, trigger, repo    string
	host                           string        // the machine whose ctxstore holds the spilled rows
	agent                          route.AgentID // the CLI whose next session loads this handoff
	provider                       route.ProviderID
	continues                      string
	owner                          ids.TaskRef
	dirty                          int
	at                             time.Time
}

// ownerRef is the plan task this process works on, from the environment; empty when unset or malformed.
func ownerRef() ids.TaskRef {
	if ref := ids.TaskRef(strings.TrimSpace(os.Getenv(subagents.OwnerEnv))); ref.IsValid() {
		return ref
	}
	return ""
}

// handoffRow is the part of one transcript JSONL row a handoff reads.
type handoffRow struct {
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
	Message   struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

// writeHandoff writes <plans>/handoffs/<date>-session-<id8>.md before a compaction and supersedes the one it continues.
func (h *handler) writeHandoff(ctx context.Context, in event.HookInput) (string, error) {
	facts := h.collectHandoff(ctx, in)
	dir := h.handoffFolder(in.CWD)
	name := facts.at.Format("2006-01-02") + "-session-" + sessionSlug(in.SessionID) + ".md"
	path := filepath.Join(dir, name)
	facts.provider = h.sessionProvider(in.SessionID)
	if facts.continues = h.loadedHandoff(dir, in.SessionID); facts.continues == name {
		facts.continues = ""
	}
	if err := fsx.WriteAtomic(path, []byte(renderHandoff(facts)), 0o600); err != nil {
		return "", fmt.Errorf("write handoff: %w", err)
	}
	if facts.continues != "" {
		h.supersedeHandoff(filepath.Join(dir, facts.continues), in.SessionID, name)
	}
	fields := map[string]string{
		"at": facts.at.UTC().Format(time.RFC3339), "session": in.SessionID, "trigger": facts.trigger, "handoff": name,
	}
	if facts.repo != "" {
		fields["repo"] = facts.repo
	}
	row, err := json.Marshal(fields)
	if err != nil {
		return path, err
	}
	return path, appendPrivate(h.memState(compactionsFile), row)
}

// handoffFolder is the plans handoffs folder of the repository holding cwd (the process's own when cwd is empty).
func (h *handler) handoffFolder(cwd string) string {
	root, _ := paths.RepoRoot(cwd)
	return h.handoffFolderAt(root)
}

// handoffFolderAt is the plans handoffs folder of the repository rooted at root.
func (h *handler) handoffFolderAt(root string) string {
	return paths.ResolvePlans(root, h.opts.PlansDir, h.opts.DraftsDir, h.opts.VaultEnv).Handoffs
}

// sessionProvider is the provider the launcher recorded for the session, or "" when there is no record.
func (h *handler) sessionProvider(session string) route.ProviderID {
	rec, found, err := reachdb.LoadSessionRoute(h.opts.StateDir, session)
	if err != nil || !found {
		return ""
	}
	return rec.Route.Provider
}

// loadedHandoff is the file name in dir of the handoff whose last load line names session, or "" when none does.
func (h *handler) loadedHandoff(dir, session string) string {
	if session == "" {
		return ""
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.md"))
	slices.Sort(files)
	var name string
	var latest time.Time
	for _, path := range files {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var hdr memo.HandoffHeader
		hdr.Parse(headOf(string(raw), autoloadHeadBytes))
		if n := len(hdr.Loads); n > 0 && hdr.Loads[n-1].Session == session && !hdr.Loads[n-1].At.Before(latest) {
			name, latest = filepath.Base(path), hdr.Loads[n-1].At
		}
	}
	return name
}

// supersedeHandoff marks the handoff at path superseded by the file named next; a locked or unreadable file is skipped.
func (h *handler) supersedeHandoff(path, session, next string) {
	unlock, free := fsx.TryLock(path)
	if !free {
		return
	}
	defer unlock()
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	h.rewriteHeader(path, string(raw), session, func(text string) (string, bool) {
		return memo.HandoffHeader{}.WithStatus(text, memo.HandoffSuperseded, next)
	})
}

func (h *handler) collectHandoff(ctx context.Context, in event.HookInput) handoffFacts {
	_, repo := repoOf(in.CWD)
	f := handoffFacts{session: in.SessionID, at: h.opts.Now(), trigger: in.Trigger, repo: repo, agent: h.sessionAgent(), owner: ownerRef()}
	scrub := func(s string) string { return textx.Truncate(h.opts.Scrubber.String(oneLine(s)), handoffText) }
	head := transcriptRows(headText(in.TranscriptPath, handoffHead))
	var firstPrompt, latestPrompt string
	if first := typedPrompts(head); len(first) > 0 {
		firstPrompt = first[0]
		f.task = scrub(firstPrompt)
	}
	rows := transcriptRows(fsx.Tail(in.TranscriptPath, handoffTail)) // parsed once: the tail is the costly read
	if prompts := typedPrompts(rows); len(prompts) > 0 {
		latestPrompt = prompts[len(prompts)-1]
		f.latest = scrub(latestPrompt)
	}
	for _, row := range rows {
		f.files = appendUnique(f.files, editedFiles(row.Message.Content)...)
		if row.Message.Role != "assistant" && row.Type != "assistant" {
			continue
		}
		for _, m := range tagLine.FindAllStringSubmatch(contentText(row.Message.Content), -1) {
			f.addTagged(m[1], scrub(m[2]))
		}
	}
	var commits []string
	f.branch, f.head, f.dirty, commits = gitState(ctx, in.CWD, sessionStart(head))
	slices.Reverse(commits) // git lists newest first; every section reads oldest to newest
	f.commits = commits
	f.recalled, f.guidance = h.recalledPointers(in.SessionID)
	f.spilled = h.ctxStorePointers(in.SessionID)
	f.host = shortHost()
	h.spillCutPrompts(ctx, in, &f, firstPrompt, latestPrompt)
	return f
}

// spillCutPrompts stores the scrubbed full text of a prompt the handoff cut, so the next session can read it with
// ctx_search; a store that does not answer leaves the cut text as it was (R40: the handoff never waits or fails).
func (h *handler) spillCutPrompts(ctx context.Context, in event.HookInput, f *handoffFacts, first, latest string) {
	full := func(s string) string { return strings.TrimSpace(h.opts.Scrubber.String(s)) }
	cut := func(s string) bool {
		line := h.opts.Scrubber.String(oneLine(s)) // the same text collectHandoff truncated
		return line != "" && textx.Truncate(line, handoffText) != line
	}
	firstCut, latestCut := cut(first), cut(latest) && latest != first
	if strings.TrimSpace(h.opts.StateDir) == "" || (!firstCut && !latestCut) {
		return
	}
	sctx, cancel := context.WithTimeout(ctx, handoffSpill)
	defer cancel()
	st, err := ctxstore.Open(sctx, ctxstore.Options{StateDir: h.opts.StateDir, Workdir: in.CWD})
	if err != nil {
		return
	}
	defer func() { _ = st.Close() }()
	store := func(which, text string) string {
		idx, err := st.Index(sctx, memo.CtxIndexRequest{
			Schema: memo.CtxSchema, SessionID: in.SessionID, Worktree: in.CWD, Agent: in.AgentName,
			Kind: "spill", Label: "handoff " + which + " prompt", Content: text,
			Path: fmt.Sprintf("spill:handoff-%s-%s-%d", sessionSlug(in.SessionID), which, h.opts.Now().UnixMilli()),
		})
		if err != nil {
			return ""
		}
		ptr := fmt.Sprintf("ctx_search:%s (spill, %s)", idx.Path, ctxstore.FormatBytes(int64(len(text))))
		f.spilled = appendUnique(f.spilled, ptr)
		return " (full: ctx_search:" + idx.Path + ")"
	}
	if firstCut {
		f.task += store("first", full(first))
	}
	if latestCut {
		f.latest += store("latest", full(latest))
	}
}

// shortHost names this machine without its domain, so a handoff read elsewhere says where its spills live.
func shortHost() string {
	name, err := os.Hostname()
	if err != nil {
		return ""
	}
	name, _, _ = strings.Cut(name, ".")
	return name
}

// recalledPointers carries identities only because compaction must not copy note or guidance bodies.
func (h *handler) recalledPointers(session string) (notes, guidance []string) {
	if session == "" {
		return nil, nil
	}
	raw, _ := os.ReadFile(h.seenFile(session))
	for path := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		if path != "" {
			notes = appendUnique(notes, filepath.Join(h.opts.MemoryDir, filepath.FromSlash(path)))
		}
	}
	for _, id := range instruction.LoadSeen(h.opts.StateDir, session) {
		guidance = appendUnique(guidance, string(id))
	}
	return lastRows(notes, handoffRows), lastRows(guidance, handoffRows)
}

func (h *handler) ctxStorePointers(session string) []string {
	if strings.TrimSpace(h.opts.StateDir) == "" || session == "" {
		return nil
	}
	rctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	st, err := ctxstore.OpenReadOnly(rctx, ctxstore.Options{StateDir: h.opts.StateDir})
	if err != nil {
		return nil
	}
	defer func() { _ = st.Close() }()
	res, err := st.Resume(rctx, session, "", 0, 5)
	if err != nil || len(res.RecentSources) == 0 {
		return nil
	}
	out := make([]string, 0, len(res.RecentSources))
	for _, src := range res.RecentSources {
		out = append(out, fmt.Sprintf("ctx_search:%s (%s, %s)", src.Path, src.Kind, ctxstore.FormatBytes(int64(src.BytesTotal))))
	}
	return out
}

// addTagged files one tagged line under the section the old handoff used for it.
func (f *handoffFacts) addTagged(tag, text string) {
	switch tag {
	case "DECISION":
		f.done = appendUnique(f.done, text)
	case "NEXT":
		f.next = appendUnique(f.next, text)
	default: // NOTE and BUG
		f.discoveries = appendUnique(f.discoveries, text)
	}
}

// HandoffExample renders placeholder facts with renderHandoff, so the template is the shape PreCompact writes.
func HandoffExample() string {
	return renderHandoff(handoffFacts{
		session: "<session id>", repo: "<repo>", task: "<first prompt>", latest: "<latest prompt>",
		files: []string{"<edited file>"}, discoveries: []string{"<NOTE or BUG line>"},
		done: []string{"<DECISION line>"}, next: []string{"<NEXT line>"}, commits: []string{"<sha> <subject>"},
		agent: "<claude|codex|copilot|gemini|opencode>", branch: "<branch>", head: "<sha>", trigger: "<auto|manual>",
		recalled: []string{"<recalled note path>"}, guidance: []string{"<guidance section id>"},
		spilled: []string{"ctx_search:<spill path> (<kind>, <size>)"}, host: "<host>",
		at: time.Date(2006, 1, 2, 15, 4, 5, 0, time.UTC), // fixed, so the generated template never drifts by date
	})
}

func renderHandoff(f handoffFacts) string {
	var b strings.Builder
	// Comments, not frontmatter, so the handoff stays a record and out of recall.
	b.WriteString(memo.HandoffHeader{
		Agent: f.agent, Target: memo.HandoffTarget{Agent: f.agent, Provider: f.provider}, Status: memo.HandoffOpen,
		Continues: f.continues, Owner: f.owner, Session: f.session, Repo: f.repo,
	}.Render())
	fmt.Fprintf(&b, "# Session %s handoff\n", f.session)
	section := func(title string, rows []string) {
		fmt.Fprintf(&b, "\n## %s\n", title)
		if len(rows) == 0 {
			b.WriteString("- none recorded\n")
		}
		for _, r := range lastRows(rows, 2*handoffRows) {
			fmt.Fprintf(&b, "- %s\n", r)
		}
	}
	fmt.Fprintf(&b, "\n## Task\n%s\n", firstNonBlank(f.task, "(no prompt found in the transcript)"))
	section("Files", f.files)
	section("Discoveries", f.discoveries)
	section("Recalled", append(slices.Clone(lastRows(f.recalled, handoffRows)), lastRows(f.guidance, handoffRows)...))
	// Spills get their own section so ctxstore pointers never push recalled notes out of the Recalled cap.
	spilledTitle := "Spilled"
	if f.host != "" {
		spilledTitle += " (ctxstore on " + f.host + ")"
	}
	section(spilledTitle, f.spilled)
	// Commits and decisions are capped apart, so many of one never push the other out of the handoff.
	section("Work done", append(lastRows(f.commits, handoffRows), lastRows(f.done, handoffRows)...))
	status := []string{"at " + firstNonBlank(f.head, "(no commit)") + " " + f.at.Format(time.RFC3339)}
	switch {
	case f.branch != "" && f.dirty < 0:
		status = append(status, fmt.Sprintf("branch %s, uncommitted files unknown (git status did not answer)", f.branch))
	case f.branch != "":
		status = append(status, fmt.Sprintf("branch %s, %d uncommitted files", f.branch, f.dirty))
	}
	section("Status", append(status, "compaction: "+firstNonBlank(f.trigger, "unknown")))
	next := slices.Clone(f.next)
	if f.latest != "" && f.latest != f.task {
		next = append(next, "latest request: "+f.latest)
	}
	section("Next", next)
	return b.String()
}

// stampHandoff fills the header fields a hand-written handoff left out from this session, so by default it loads in
// the next session of the same agent CLI and repo and never in this one; a field the writer set (agent: gemini) stays.
func (h *handler) stampHandoff(path, session, repo string) string {
	unlock, free := fsx.TryLock(path)
	if !free {
		return ""
	}
	defer unlock()
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var hdr memo.HandoffHeader
	hdr.Parse(headOf(string(raw), autoloadHeadBytes))
	want, changed := hdr, false
	if unsetField(string(hdr.Agent)) {
		want.Agent, changed = h.sessionAgent(), true
		if hdr.Target.Agent == hdr.Agent {
			want.Target.Agent = want.Agent
		}
	}
	if unsetField(hdr.Session) {
		want.Session, changed = session, true
	}
	if unsetField(hdr.Repo) {
		want.Repo, changed = repo, true
	}
	if !changed && hdr.Schema != 0 {
		return ""
	}
	if writeKeepMode(path, withHeader(string(raw), want.Render())) != nil {
		return ""
	}
	msg := fmt.Sprintf("memory: handoff %s addressed to the next %s session in %s", filepath.Base(path), want.Agent,
		firstNonBlank(want.Repo, "(no repo)"))
	if !want.Agent.Valid() {
		msg += fmt.Sprintf("; %q is not an agent CLI, so no session loads it", want.Agent)
	}
	return msg + " (header rewritten; read the file again before editing it)"
}

// unsetField reports a header value the writer left out or copied from the template as a placeholder.
func unsetField(v string) bool { return v == "" || strings.HasPrefix(v, "<") }

// withHeader puts header in place of the header comments after any frontmatter, keeping the writer's other comments.
func withHeader(text, header string) string {
	lines := strings.Split(text, "\n")
	start := 0
	if len(lines) > 0 && strings.TrimSpace(lines[0]) == "---" {
		for i := 1; i < len(lines); i++ {
			if strings.TrimSpace(lines[i]) == "---" {
				start = i + 1
				break
			}
		}
	}
	for start < len(lines) && strings.TrimSpace(lines[start]) == "" {
		start++
	}
	end, kept := start, []string{}
	for ; end < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[end]), "<!--"); end++ {
		if !(memo.HandoffHeader{}).Owns(lines[end]) {
			kept = append(kept, lines[end])
		}
	}
	head := strings.Split(strings.TrimSuffix(header, "\n"), "\n")
	return strings.Join(slices.Concat(lines[:start], head, kept, lines[end:]), "\n")
}

// sessionHandoff is the newest handoff written for this session, or "" when there is none.
func (h *handler) sessionHandoff(session, dir string) string {
	if session == "" {
		return ""
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "*-session-"+sessionSlug(session)+".md"))
	if len(matches) == 0 {
		return ""
	}
	slices.Sort(matches) // names start with the date, so the last one is the newest
	return matches[len(matches)-1]
}

// sessionSlug is the first eight file-safe characters of a session id, as the old handoff files were named.
func sessionSlug(session string) string {
	var b strings.Builder
	for _, r := range session {
		if b.Len() == 8 {
			break
		}
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return firstNonBlank(b.String(), "unknown")
}

func transcriptRows(text string) []handoffRow {
	var rows []handoffRow
	for raw := range strings.SplitSeq(text, "\n") {
		var row handoffRow
		if json.Unmarshal([]byte(raw), &row) == nil {
			rows = append(rows, row)
		}
	}
	return rows
}

// typedPrompts returns what the user typed: a plain string, or the text blocks of a message sent with an image.
// A row that carries a tool result is the harness answering a tool call, never a prompt.
func typedPrompts(rows []handoffRow) []string {
	var out []string
	for _, row := range rows {
		if row.Message.Role != "user" && row.Type != "user" {
			continue
		}
		if text := promptText(row.Message.Content); strings.TrimSpace(text) != "" {
			out = append(out, text)
		}
	}
	return out
}

func promptText(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var blocks []struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	for _, b := range blocks {
		if b.Type == "tool_result" {
			return ""
		}
	}
	return contentText(raw)
}

// sessionStart is the first row's timestamp, the lower bound for "commits made in this session".
func sessionStart(head []handoffRow) string {
	for _, row := range head {
		if row.Timestamp != "" {
			return row.Timestamp
		}
	}
	return ""
}

// editedFiles lists the file paths of Edit and Write tool calls in one message.
func editedFiles(raw json.RawMessage) []string {
	var blocks []struct {
		Type  string `json:"type"`
		Name  string `json:"name"`
		Input struct {
			FilePath string `json:"file_path"`
		} `json:"input"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return nil
	}
	var out []string
	for _, b := range blocks {
		if b.Type == "tool_use" && (b.Name == "Edit" || b.Name == "Write") && b.Input.FilePath != "" {
			out = append(out, b.Input.FilePath)
		}
	}
	return out
}

// gitState reads the branch, short HEAD, dirty file count and the commits made since the session began; a slow or
// missing git yields empty values.
func gitState(ctx context.Context, cwd, since string) (branch, head string, dirty int, commits []string) {
	root, _ := repoOf(cwd)
	if root == "" {
		return "", "", 0, nil
	}
	ctx, cancel := context.WithTimeout(ctx, handoffGitWait)
	defer cancel()
	git := func(args ...string) (string, bool) {
		res, err := proc.Run(ctx, proc.Spec{Dir: root, Name: "git", Args: args})
		if err != nil {
			return "", false
		}
		return strings.TrimSpace(string(res.Stdout)), true
	}
	var status, log string
	var statusOK bool
	var wg sync.WaitGroup
	wg.Go(func() { branch, _ = git("rev-parse", "--abbrev-ref", "HEAD") })
	wg.Go(func() { head, _ = git("rev-parse", "--short", "HEAD") })
	wg.Go(func() { status, statusOK = git("status", "--porcelain") })
	if since != "" {
		wg.Go(func() { log, _ = git("log", "--since="+since, "--format=%h %s", "-n", fmt.Sprint(handoffRows)) })
	}
	wg.Wait()
	if dirty = -1; statusOK {
		dirty = 0
		if status != "" {
			dirty = strings.Count(status, "\n") + 1
		}
	}
	if log != "" {
		commits = strings.Split(log, "\n")
	}
	return branch, head, dirty, commits
}

// headText reads at most limit leading bytes of a file, dropping a cut last line; a missing file reads as "".
func headText(path string, limit int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	buf, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return ""
	}
	text := string(buf)
	if int64(len(buf)) == limit {
		if i := strings.LastIndexByte(text, '\n'); i >= 0 {
			text = text[:i]
		}
	}
	return text
}

func appendUnique(list []string, items ...string) []string {
	for _, it := range items {
		if it != "" && !slices.Contains(list, it) {
			list = append(list, it)
		}
	}
	return list
}

func lastRows(rows []string, n int) []string {
	if len(rows) <= n {
		return rows
	}
	return rows[len(rows)-n:]
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func firstNonBlank(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
