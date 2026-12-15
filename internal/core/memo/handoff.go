package memo

import (
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
)

// HandoffSchema is the version of the handoff header; a header with a higher version is skipped, not guessed at.
const HandoffSchema = 2

// HandoffStatus is where a handoff stands: open until it is done or superseded by a later one.
type HandoffStatus string

// The handoff statuses.
const (
	HandoffOpen       HandoffStatus = "open"
	HandoffDone       HandoffStatus = "done"
	HandoffSuperseded HandoffStatus = "superseded"
)

// Valid reports one of the three statuses.
func (s HandoffStatus) Valid() bool {
	return s == HandoffOpen || s == HandoffDone || s == HandoffSuperseded
}

// HandoffTarget names the session a handoff is for: its agent, and optionally the provider it runs on.
type HandoffTarget struct {
	Agent    route.AgentID    `json:"agent"`
	Provider route.ProviderID `json:"provider,omitempty"`
}

// Valid reports a catalog agent with a provider that is empty or from the catalog.
func (t HandoffTarget) Valid() bool {
	return t.Agent.Valid() && (t.Provider == "" || t.Provider.Valid())
}

// HandoffLoad records one session that loaded a handoff: who, on which agent and provider, the host process whose
// life holds the lease (pid and start token), and when.
type HandoffLoad struct {
	Session  string           `json:"session"`
	Agent    route.AgentID    `json:"agent"`
	Provider route.ProviderID `json:"provider,omitempty"`
	PID      int              `json:"pid"`
	Start    string           `json:"start,omitempty"`
	At       time.Time        `json:"at"`
}

// Line is the load as a header comment; the start token is path-escaped, since macOS tokens are dates with spaces.
func (l HandoffLoad) Line() string {
	provider := string(l.Provider)
	if provider == "" {
		provider = "-"
	}
	return "<!-- load: " + l.Session + " " + string(l.Agent) + " " + provider + " " + strconv.Itoa(l.PID) + ":" +
		url.PathEscape(l.Start) + " " + l.At.UTC().Format(time.RFC3339) + " -->"
}

// HandoffClaim records, as an offer, which session's start loaded a handoff and has yet to send its first prompt; as
// a schema-1 claim it is only read, to tell a handoff already taken.
type HandoffClaim struct {
	Session string    `json:"session"`
	At      time.Time `json:"at"`
}

// HandoffHeader is the addressing part of a handoff, kept as HTML comments so it reads the same in a
// frontmatter note and in a PreCompact handoff: schema, session, repo, agent (the writer), for (the target), status,
// continues, one load per loading session, offered. Claim is the schema-1 "claimed" line, read and never written.
type HandoffHeader struct {
	Schema    int           `json:"schema"`
	Agent     route.AgentID `json:"agent"`
	Target    HandoffTarget `json:"target"`
	Status    HandoffStatus `json:"status"`
	Continues string        `json:"continues,omitempty"`
	Owner     ids.TaskRef   `json:"owner,omitempty"`
	Session   string        `json:"session,omitempty"`
	Repo      string        `json:"repo,omitempty"`
	Loads     []HandoffLoad `json:"loads,omitempty"`
	Claim     *HandoffClaim `json:"claim,omitempty"`
	Offer     *HandoffClaim `json:"offer,omitempty"`
}

// Verdict is whether a session should load a handoff: Load, or Paused when the last two loads lapsed; Lapsed holds
// the loads whose loader is gone; Reason is one word for the outcome.
type Verdict struct {
	Load   bool
	Paused bool
	Lapsed []HandoffLoad
	Reason string
}

// HookAgent is the value of CLAUDE_CODE_HOOK_AGENT: empty for Claude Code, else the CLI's dialect name.
type HookAgent string

// ID maps the hook dialect to the agent; agy (Antigravity) is the Gemini CLI, and an unknown dialect (pi, a runner)
// maps to "".
func (a HookAgent) ID() route.AgentID {
	switch name := strings.ToLower(strings.TrimSpace(string(a))); name {
	case "":
		return route.AgentClaude
	case "agy", "antigravity":
		return route.AgentGemini
	default:
		if id := route.AgentID(name); id.Valid() {
			return id
		}
	}
	return ""
}

// Parse reads the header comments of text; unknown comments are ignored, and a malformed value is left unset.
// The header is the comments before the handoff's own text, after any frontmatter: a comment quoted further down,
// in a fenced block for one, addresses nothing. A schema-1 header reads as a target of its agent, done when it was
// claimed, else open.
func (h *HandoffHeader) Parse(text string) {
	h.walkHeader(strings.Split(text, "\n"), func(_ int, line string) { h.comment(line) })
	if h.Target.Agent == "" {
		h.Target.Agent = h.Agent
	}
	if h.Status == "" {
		h.Status = HandoffOpen
		if h.Claim != nil {
			h.Status = HandoffDone
		}
	}
}

// walkHeader calls fn with the index and trimmed text of each comment line in the header block of lines.
func (h HandoffHeader) walkHeader(lines []string, fn func(i int, line string)) {
	inFront, started := false, false
	for i, raw := range lines {
		line := strings.TrimSpace(raw)
		switch {
		case line == "---" && (inFront || !started):
			inFront, started = !inFront, true
		case inFront || line == "":
		case strings.HasPrefix(line, "<!--"):
			started = true
			fn(i, line)
		default:
			return
		}
	}
}

// Owns reports whether line is one of the header's own comments, whatever its value; any other comment in the
// header block is the writer's own.
func (h HandoffHeader) Owns(line string) bool {
	line = strings.TrimSpace(line)
	key, _, ok := h.commentKV(line)
	keys := []string{"schema", "session", "repo", "agent", "for", "status", "continues", "owner", "load", "claimed", "offered"}
	return ok && slices.Contains(keys, key)
}

// commentKV splits one "<!-- key: value -->" line.
func (HandoffHeader) commentKV(line string) (key, val string, ok bool) {
	body, closed := strings.CutSuffix(strings.TrimPrefix(line, "<!--"), "-->")
	key, val, found := strings.Cut(strings.TrimSpace(body), ":")
	return strings.TrimSpace(key), strings.TrimSpace(val), closed && found && strings.HasPrefix(line, "<!--")
}

// comment reads one "<!-- key: value -->" line.
func (h *HandoffHeader) comment(line string) {
	if key, val, ok := h.commentKV(line); ok {
		h.set(key, val)
	}
}

func (h *HandoffHeader) set(key, val string) {
	switch key {
	case "schema":
		h.Schema, _ = strconv.Atoi(val)
	case "agent":
		h.Agent = route.AgentID(strings.ToLower(val))
		if id := HookAgent(val).ID(); val != "" && id != "" {
			h.Agent = id // a header may name the dialect (agy) as a session does
		}
	case "for":
		h.Target = h.parseTarget(val)
	case "status":
		h.Status = HandoffStatus(strings.ToLower(h.firstField(val)))
	case "continues":
		h.Continues = val
	case "owner":
		if ref := ids.TaskRef(val); ref.IsValid() {
			h.Owner = ref
		}
	case "load":
		if l, ok := h.parseLoad(val); ok {
			h.Loads = append(h.Loads, l)
		}
	case "session":
		h.Session = val
	case "repo":
		h.Repo = val
	case "claimed":
		h.Claim = h.stamped(val)
	case "offered":
		h.Offer = h.stamped(val)
	}
}

func (h HandoffHeader) firstField(val string) string {
	f, _, _ := strings.Cut(strings.TrimSpace(val), " ")
	return f
}

// parseTarget reads a "for" value, "<agent> [<provider>]".
func (h HandoffHeader) parseTarget(val string) HandoffTarget {
	fields := strings.Fields(strings.ToLower(val))
	var t HandoffTarget
	if len(fields) > 0 {
		t.Agent = HookAgent(fields[0]).ID()
		if t.Agent == "" {
			t.Agent = route.AgentID(fields[0])
		}
	}
	if len(fields) > 1 {
		t.Provider = route.ProviderID(fields[1])
	}
	return t
}

// parseLoad reads a load value, "<session> <agent> <provider|-> <pid>:<start> <RFC3339 time>".
func (h HandoffHeader) parseLoad(val string) (HandoffLoad, bool) {
	f := strings.Fields(val)
	if len(f) != 5 {
		return HandoffLoad{}, false
	}
	pid, escaped, _ := strings.Cut(f[3], ":")
	start, serr := url.PathUnescape(escaped)
	n, err := strconv.Atoi(pid)
	at, terr := time.Parse(time.RFC3339, f[4])
	if err != nil || terr != nil || serr != nil {
		return HandoffLoad{}, false
	}
	l := HandoffLoad{Session: f[0], Agent: route.AgentID(strings.ToLower(f[1])), PID: n, Start: start, At: at}
	if f[2] != "-" {
		l.Provider = route.ProviderID(strings.ToLower(f[2]))
	}
	return l, true
}

// stamped reads a claim or offer value, "<session> <RFC3339 time>"; nil when either part is missing or malformed.
func (*HandoffHeader) stamped(val string) *HandoffClaim {
	session, stamp, _ := strings.Cut(val, " ")
	if at, err := time.Parse(time.RFC3339, stamp); err == nil && session != "" {
		return &HandoffClaim{Session: session, At: at}
	}
	return nil
}

// Render writes the header comments, one per line; the target defaults to the writer, the status to open, and the
// continues, load and offer lines appear only when they are set.
func (h HandoffHeader) Render() string {
	var b strings.Builder
	b.WriteString("<!-- schema: " + strconv.Itoa(HandoffSchema) + " -->\n")
	b.WriteString("<!-- session: " + h.Session + " -->\n")
	if h.Repo != "" {
		b.WriteString("<!-- repo: " + h.Repo + " -->\n")
	}
	b.WriteString("<!-- agent: " + string(h.Agent) + " -->\n")
	b.WriteString(h.forLine() + "\n")
	if h.Owner != "" {
		b.WriteString("<!-- owner: " + string(h.Owner) + " -->\n")
	}
	status := h.Status
	if status == "" {
		status = HandoffOpen
	}
	b.WriteString("<!-- status: " + string(status) + " -->\n")
	if h.Continues != "" {
		b.WriteString("<!-- continues: " + h.Continues + " -->\n")
	}
	for _, l := range h.Loads {
		b.WriteString(l.Line() + "\n")
	}
	if h.Offer != nil {
		b.WriteString(h.Offer.OfferLine() + "\n")
	}
	return b.String()
}

func (h HandoffHeader) forLine() string {
	t := h.Target
	if t.Agent == "" {
		t.Agent = h.Agent
	}
	line := "<!-- for: " + string(t.Agent)
	if t.Provider != "" {
		line += " " + string(t.Provider)
	}
	return line + " -->"
}

// OfferLine is the offer as a header comment.
func (c HandoffClaim) OfferLine() string {
	return "<!-- offered: " + c.Session + " " + c.At.UTC().Format(time.RFC3339) + " -->"
}

// Verdict decides whether session, running as target t in repo, should load the handoff. It loads when the schema is
// one this build reads, the repo matches, the handoff is open and for this target (an empty provider on either side
// matches), this session did not write it, it is not already offered to this session, and no load's loader is alive.
// alive reports a load's loader still running; nil counts every loader as gone. When none is alive the loads are
// returned as lapsed, and the last two lapsed pause the handoff.
func (h HandoffHeader) Verdict(t HandoffTarget, owner ids.TaskRef, repo, session string, alive func(HandoffLoad) bool) Verdict {
	if reason := h.mismatch(t, owner, repo, session); reason != "" {
		return Verdict{Reason: reason}
	}
	for _, l := range h.Loads {
		if alive != nil && alive(l) {
			return Verdict{Reason: "loaded"}
		}
	}
	v := Verdict{Lapsed: slices.Clone(h.Loads), Reason: "open"}
	switch {
	case len(h.Loads) >= 2:
		v.Paused, v.Reason = true, "paused"
	case len(h.Loads) == 1:
		v.Load, v.Reason = true, "lapsed"
	default:
		v.Load = true
	}
	return v
}

// mismatch is the one-word reason the handoff is not for this session, or "" when it addresses it.
func (h HandoffHeader) mismatch(t HandoffTarget, owner ids.TaskRef, repo, session string) string {
	sameOwner := h.Owner != "" && owner == h.Owner
	switch {
	case !t.Valid():
		return "target"
	case h.Schema > HandoffSchema:
		return "schema"
	case repo == "" || h.Repo != repo:
		return "repo"
	case h.Status != HandoffOpen:
		return "status"
	case h.Owner != "" && owner != "" && owner != h.Owner:
		return "owner"
	case !sameOwner && h.Target.Agent != t.Agent:
		return "agent"
	case !sameOwner && h.Target.Provider != "" && t.Provider != "" && h.Target.Provider != t.Provider:
		return "provider"
	case session != "" && h.Session == session:
		return "writer"
	case h.Offer != nil && h.Offer.Session == session:
		return "offered"
	}
	return ""
}

// headerLines is where a header block's own comments sit in its lines, by key.
func (h HandoffHeader) headerLines(lines []string) map[string][]int {
	at := map[string][]int{}
	h.walkHeader(lines, func(i int, line string) {
		if key, _, ok := h.commentKV(line); ok && h.Owns(line) {
			at[key] = append(at[key], i)
		}
	})
	return at
}

// WithStatus returns text with the header's status line set to s, replacing an existing one or inserting it after the
// agent line; a superseded status also names continuedBy, the handoff that took over. It reports false, with text
// unchanged, when there is no agent line to anchor on or the line already reads so.
func (h HandoffHeader) WithStatus(text string, s HandoffStatus, continuedBy string) (string, bool) {
	lines := strings.Split(text, "\n")
	at := h.headerLines(lines)
	value := string(s)
	if s == HandoffSuperseded && continuedBy != "" {
		value += " " + continuedBy
	}
	line := "<!-- status: " + value + " -->"
	if idx := at["status"]; len(idx) > 0 {
		if strings.TrimSpace(lines[idx[0]]) == line {
			return text, false
		}
		lines[idx[0]] = line
		return strings.Join(h.upgradeSchema(lines), "\n"), true
	}
	if len(at["agent"]) == 0 {
		return text, false
	}
	return strings.Join(h.upgradeSchema(slices.Insert(lines, at["agent"][0]+1, line)), "\n"), true
}

// WithLoad returns text with l's load line added after the last load line, or after the agent line when there is
// none, and the offer line dropped. It reports false, with text unchanged, when there is no agent line to anchor on.
func (h HandoffHeader) WithLoad(text string, l HandoffLoad) (string, bool) {
	lines := strings.Split(text, "\n")
	at := h.headerLines(lines)
	if len(at["agent"]) == 0 {
		return text, false
	}
	after := at["agent"][0]
	if loads := at["load"]; len(loads) > 0 {
		after = loads[len(loads)-1]
	}
	out := make([]string, 0, len(lines)+1)
	for i, line := range lines {
		if !slices.Contains(at["offered"], i) {
			out = append(out, line)
		}
		if i == after {
			out = append(out, l.Line())
		}
	}
	return strings.Join(h.upgradeSchema(out), "\n"), true
}

// upgradeSchema sets the header's schema line to HandoffSchema, inserting one before the first header comment when
// there is none, so an older client skips a header it would misread.
func (h HandoffHeader) upgradeSchema(lines []string) []string {
	at := h.headerLines(lines)
	line := "<!-- schema: " + strconv.Itoa(HandoffSchema) + " -->"
	if idx := at["schema"]; len(idx) > 0 {
		lines[idx[0]] = line
		return lines
	}
	first := -1
	for _, idx := range at {
		if len(idx) > 0 && (first < 0 || idx[0] < first) {
			first = idx[0]
		}
	}
	if first < 0 {
		return lines
	}
	return slices.Insert(lines, first, line)
}
