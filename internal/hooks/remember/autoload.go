package remember

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/fsx"
)

// Bounds on an auto-loaded handoff: the header sits in the first bytes, and the body is cut so a long one cannot
// flood a new session's context.
const (
	autoloadHeadBytes = 4 << 10
	autoloadMaxBytes  = 6 << 10
	autoloadLog       = "handoff-autoload.jsonl"
)

// sessionAgent is the agent CLI this session runs under, from the hook dialect; "unknown" for a runner such as pi,
// which no handoff names, so that session writes an unaddressed handoff and loads none.
func (h *handler) sessionAgent() route.AgentID {
	if id := memo.HookAgent(h.opts.Agent).ID(); id != "" {
		return id
	}
	return "unknown"
}

// autoloadHandoff returns the newest unclaimed handoff addressed to this session's agent and repo, as context that
// tells the session to begin its Next items, and records the claim first so no later session loads it again.
// Anything unreadable or unwritable is logged and skipped: the hook never blocks a session start.
func (h *handler) autoloadHandoff(in event.HookInput, repo string) string {
	if in.AgentID != "" { // a subagent payload names its agent id; only the owner's own session loads a handoff
		return ""
	}
	agent := h.sessionAgent()
	files, _ := filepath.Glob(filepath.Join(h.opts.MemoryDir, handoffsDir, "*.md"))
	slices.Sort(files)
	slices.Reverse(files) // names start with the date, so the newest is first
	for _, path := range files {
		raw, err := os.ReadFile(path)
		if err != nil {
			h.autoloadNote("skip", path, in.SessionID, err.Error())
			continue
		}
		var hdr memo.HandoffHeader
		hdr.Parse(headOf(string(raw), autoloadHeadBytes))
		if !hdr.LoadableBy(agent, repo, in.SessionID) {
			continue
		}
		claim := memo.HandoffClaim{Session: in.SessionID, At: h.opts.Now()}
		updated, ok := withClaim(string(raw), claim)
		if !ok {
			h.autoloadNote("skip", path, in.SessionID, "no agent header line to claim under")
			continue
		}
		if err := fsx.WriteAtomic(path, []byte(updated), 0o600); err != nil {
			h.autoloadNote("skip", path, in.SessionID, err.Error())
			continue
		}
		h.autoloadNote("claimed", path, in.SessionID, string(agent))
		return h.handoffContext(path, agent, string(raw))
	}
	return ""
}

func (h *handler) handoffContext(path string, agent route.AgentID, body string) string {
	body = cutLines(h.opts.Scrubber.String(strings.TrimSpace(body)), autoloadMaxBytes)
	return fmt.Sprintf("<handoff path=%q agent=%q>\n%s\n</handoff>\n"+
		"A previous session left this handoff for the %s CLI. Begin with its Next items, after checking the "+
		"Status section against the repository.", path, agent, body, agent)
}

// withClaim inserts the claim comment after the agent comment; false when the text has no agent comment line.
func withClaim(text string, claim memo.HandoffClaim) (string, bool) {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		var hdr memo.HandoffHeader
		hdr.Parse(line)
		if hdr.Agent != "" {
			return strings.Join(slices.Insert(lines, i+1, claim.Line()), "\n"), true
		}
	}
	return text, false
}

// headOf is at most n leading bytes of text, for header parsing.
func headOf(text string, n int) string {
	if len(text) > n {
		return text[:n]
	}
	return text
}

// cutLines keeps at most n bytes, cut on a line boundary, with a note when it cut.
func cutLines(text string, n int) string {
	if len(text) <= n {
		return text
	}
	cut := text[:n]
	if i := strings.LastIndexByte(cut, '\n'); i > 0 {
		cut = cut[:i]
	}
	return cut + "\n... (handoff cut; read the file for the rest)"
}

// autoloadNote appends one row to state/memory/handoff-autoload.jsonl; a failed write is dropped, the log is advisory.
func (h *handler) autoloadNote(what, path, session, detail string) {
	row, err := json.Marshal(map[string]string{
		"at": h.opts.Now().UTC().Format(time.RFC3339), "what": what, "handoff": filepath.Base(path),
		"session": session, "detail": detail,
	})
	if err == nil {
		_ = appendPrivate(h.memState(autoloadLog), row)
	}
}
