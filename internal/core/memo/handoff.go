package memo

import (
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
)

// HandoffSchema is the version of the handoff header; a header with a higher version is skipped, not guessed at.
const HandoffSchema = 1

// HandoffClaim records which session loaded a handoff and when.
type HandoffClaim struct {
	Session string    `json:"session"`
	At      time.Time `json:"at"`
}

// HandoffHeader is the addressing part of a handoff, kept as HTML comments so it reads the same in a
// frontmatter note and in a PreCompact handoff: schema, session, repo, agent (the CLI that loads it), claimed.
type HandoffHeader struct {
	Schema  int           `json:"schema"`
	Agent   route.AgentID `json:"agent"`
	Session string        `json:"session,omitempty"`
	Repo    string        `json:"repo,omitempty"`
	Claim   *HandoffClaim `json:"claim,omitempty"`
}

// HookAgent is the value of HARNESS_HOOK_AGENT: empty for Claude Code, else the CLI's dialect name.
type HookAgent string

// ID maps the hook dialect to the agent; agy is the Gemini CLI, and an unknown dialect (pi, a runner) maps to "".
func (a HookAgent) ID() route.AgentID {
	switch name := strings.ToLower(strings.TrimSpace(string(a))); name {
	case "":
		return route.AgentClaude
	case "agy":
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
// in a fenced block for one, addresses nothing.
func (h *HandoffHeader) Parse(text string) {
	inFront, started := false, false
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "---" && (inFront || !started):
			inFront, started = !inFront, true
		case inFront || line == "":
		case strings.HasPrefix(line, "<!--"):
			started = true
			h.comment(line)
		default:
			return
		}
	}
}

// comment reads one "<!-- key: value -->" line.
func (h *HandoffHeader) comment(line string) {
	body, ok := strings.CutSuffix(strings.TrimPrefix(line, "<!--"), "-->")
	key, val, found := strings.Cut(strings.TrimSpace(body), ":")
	if ok && found {
		h.set(strings.TrimSpace(key), strings.TrimSpace(val))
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
	case "session":
		h.Session = val
	case "repo":
		h.Repo = val
	case "claimed":
		session, stamp, _ := strings.Cut(val, " ")
		if at, err := time.Parse(time.RFC3339, stamp); err == nil && session != "" {
			h.Claim = &HandoffClaim{Session: session, At: at}
		}
	}
}

// Render writes the header comments, one per line; the claim line only when the handoff was claimed.
func (h HandoffHeader) Render() string {
	var b strings.Builder
	b.WriteString("<!-- schema: " + strconv.Itoa(HandoffSchema) + " -->\n")
	b.WriteString("<!-- session: " + h.Session + " -->\n")
	if h.Repo != "" {
		b.WriteString("<!-- repo: " + h.Repo + " -->\n")
	}
	b.WriteString("<!-- agent: " + string(h.Agent) + " -->\n")
	if h.Claim != nil {
		b.WriteString(h.Claim.Line() + "\n")
	}
	return b.String()
}

// Line is the claim as a header comment.
func (c HandoffClaim) Line() string {
	return "<!-- claimed: " + c.Session + " " + c.At.UTC().Format(time.RFC3339) + " -->"
}

// LoadableBy reports whether a new session of agent in repo, with its own id, should load the handoff: it names that
// agent and repo, is unclaimed, was not written by this session, and its schema is one this build reads.
func (h HandoffHeader) LoadableBy(agent route.AgentID, repo, session string) bool {
	return agent.Valid() && h.Agent == agent && repo != "" && h.Repo == repo && h.Claim == nil &&
		h.Schema <= HandoffSchema && (session == "" || h.Session != session)
}
