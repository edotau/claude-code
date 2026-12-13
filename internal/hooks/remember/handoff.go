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
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textx"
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
	handoffsDir     = "handoffs"
	compactionsFile = "compactions.jsonl"
)

// handoffFacts is what a compaction handoff is built from; text fields are already scrubbed.
type handoffFacts struct {
	session, task, latest          string
	files, discoveries, done, next []string
	commits                        []string // made since the session began, oldest first
	recalled, guidance             []string
	branch, head, trigger, repo    string
	agent                          route.AgentID // the CLI whose next session loads this handoff
	dirty                          int
	at                             time.Time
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

// writeHandoff writes memory/handoffs/<date>-session-<id8>.md before a compaction and logs the compaction.
func (h *handler) writeHandoff(ctx context.Context, in event.HookInput) (string, error) {
	facts := h.collectHandoff(ctx, in)
	name := facts.at.Format("2006-01-02") + "-session-" + sessionSlug(in.SessionID) + ".md"
	path := filepath.Join(h.opts.MemoryDir, handoffsDir, name)
	if err := fsx.WriteAtomic(path, []byte(renderHandoff(facts)), 0o600); err != nil {
		return "", fmt.Errorf("write handoff: %w", err)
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

func (h *handler) collectHandoff(ctx context.Context, in event.HookInput) handoffFacts {
	_, repo := repoOf(in.CWD)
	f := handoffFacts{session: in.SessionID, at: h.opts.Now(), trigger: in.Trigger, repo: repo, agent: h.sessionAgent()}
	scrub := func(s string) string { return textx.Truncate(h.opts.Scrubber.String(oneLine(s)), handoffText) }
	head := transcriptRows(headText(in.TranscriptPath, handoffHead))
	if first := typedPrompts(head); len(first) > 0 {
		f.task = scrub(first[0])
	}
	rows := transcriptRows(fsx.Tail(in.TranscriptPath, handoffTail)) // parsed once: the tail is the costly read
	if prompts := typedPrompts(rows); len(prompts) > 0 {
		f.latest = scrub(prompts[len(prompts)-1])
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
	return f
}

// recalledPointers carries identities only because compaction must not copy note or guidance bodies.
func (h *handler) recalledPointers(session string) (notes, guidance []string) {
	if session == "" {
		return nil, nil
	}
	raw, _ := os.ReadFile(h.seenFile(session))
	for _, path := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if path != "" {
			notes = appendUnique(notes, filepath.Join(h.opts.MemoryDir, filepath.FromSlash(path)))
		}
	}
	for _, id := range instruction.LoadSeen(h.opts.StateDir, session) {
		guidance = appendUnique(guidance, string(id))
	}
	notes = appendUnique(notes, h.ctxStorePointers(session)...)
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
		at: time.Date(2006, 1, 2, 15, 4, 5, 0, time.UTC), // fixed, so the generated template never drifts by date
	})
}

func renderHandoff(f handoffFacts) string {
	var b strings.Builder
	// Comments, not frontmatter, so the handoff stays a record and out of recall.
	b.WriteString(memo.HandoffHeader{Agent: f.agent, Session: f.session, Repo: f.repo}.Render())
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

// sessionHandoff is the newest handoff written for this session, or "" when there is none.
func (h *handler) sessionHandoff(session string) string {
	if session == "" {
		return ""
	}
	matches, _ := filepath.Glob(filepath.Join(h.opts.MemoryDir, handoffsDir, "*-session-"+sessionSlug(session)+".md"))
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
	git := func(args ...string) string {
		res, err := proc.Run(ctx, proc.Spec{Dir: root, Name: "git", Args: args})
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(res.Stdout))
	}
	branch, head = git("rev-parse", "--abbrev-ref", "HEAD"), git("rev-parse", "--short", "HEAD")
	dirty = -1 // unknown until git status answers: a failed call must not read as a clean tree
	if res, err := proc.Run(ctx, proc.Spec{Dir: root, Name: "git", Args: []string{"status", "--porcelain"}}); err == nil {
		dirty = 0
		if out := strings.TrimSpace(string(res.Stdout)); out != "" {
			dirty = strings.Count(out, "\n") + 1
		}
	}
	if since != "" {
		if log := git("log", "--since="+since, "--format=%h %s", "-n", fmt.Sprint(handoffRows)); log != "" {
			commits = strings.Split(log, "\n")
		}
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
