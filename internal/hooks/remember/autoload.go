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
	if in.Source.Continues() { // a resumed or compacted session carries its own work; it is not the next session
		return ""
	}
	if in.SessionID == "" { // a claim with no session does not parse as one, so the handoff would load at every start
		return ""
	}
	agent := h.sessionAgent()
	files, _ := filepath.Glob(filepath.Join(h.opts.MemoryDir, handoffsDir, "*.md"))
	for _, path := range newestFirst(files) {
		if _, ok := h.loadableHandoff(path, agent, repo, in.SessionID); !ok {
			continue
		}
		if body, ok := h.claimHandoff(path, agent, repo, in.SessionID); ok {
			return h.handoffContext(path, agent, body)
		}
	}
	return ""
}

// newestFirst orders handoffs by modification time, newest first; names only order by day, so they break ties.
func newestFirst(files []string) []string {
	mod := make(map[string]time.Time, len(files))
	for _, path := range files {
		if info, err := os.Stat(path); err == nil {
			mod[path] = info.ModTime()
		}
	}
	out := slices.Clone(files)
	slices.SortFunc(out, func(a, b string) int {
		if c := mod[b].Compare(mod[a]); c != 0 {
			return c
		}
		return strings.Compare(b, a)
	})
	return out
}

// loadableHandoff reads path and reports whether this session may load it; an unreadable file is logged and skipped.
func (h *handler) loadableHandoff(path string, agent route.AgentID, repo, session string) (string, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		h.autoloadNote("skip", path, session, err.Error())
		return "", false
	}
	var hdr memo.HandoffHeader
	hdr.Parse(headOf(string(raw), autoloadHeadBytes))
	return string(raw), hdr.LoadableBy(agent, repo, session) && !h.loggedClaimed(path)
}

// loggedClaimed reports whether the autoload log has a "claimed" row for this handoff. A rewrite of the note by
// something outside the hook can drop its claim line; the log still remembers, so the handoff loads once.
func (h *handler) loggedClaimed(path string) bool {
	raw, err := os.ReadFile(h.memState(autoloadLog))
	if err != nil {
		return false
	}
	name := filepath.Base(path)
	for line := range strings.SplitSeq(string(raw), "\n") {
		var row struct{ What, Handoff string }
		if json.Unmarshal([]byte(line), &row) == nil && row.What == "claimed" && row.Handoff == name {
			return true
		}
	}
	return false
}

// claimHandoff writes this session's claim and returns the text before it. The lock is not waited for, and the file
// is read again under it, so of several simultaneous starts one claims and the rest move on to the next handoff.
func (h *handler) claimHandoff(path string, agent route.AgentID, repo, session string) (string, bool) {
	unlock, free := fsx.TryLock(path)
	if !free {
		h.autoloadNote("skip", path, session, "another session start is claiming it")
		return "", false
	}
	defer unlock()
	body, ok := h.loadableHandoff(path, agent, repo, session)
	if !ok { // claimed between the first read and the lock
		return "", false
	}
	updated, ok := withClaim(body, memo.HandoffClaim{Session: session, At: h.opts.Now()})
	if !ok {
		h.autoloadNote("skip", path, session, "no agent header line to claim under")
		return "", false
	}
	perm := os.FileMode(0o600)
	if info, err := os.Stat(path); err == nil {
		perm = info.Mode().Perm() // the claim is one added line; the file keeps the mode its writer gave it
	}
	if err := fsx.WriteAtomic(path, []byte(updated), perm); err != nil {
		h.autoloadNote("skip", path, session, err.Error())
		return "", false
	}
	h.autoloadNote("claimed", path, session, string(agent))
	return body, true
}

func (h *handler) handoffContext(path string, agent route.AgentID, body string) string {
	body = cutLines(nextFirst(h.opts.Scrubber.String(strings.TrimSpace(body))), autoloadMaxBytes)
	return fmt.Sprintf("A previous session left this handoff for the %s CLI. Begin with its Next items, after "+
		"checking the Status section against the repository.\n<handoff path=%q agent=%q>\n%s\n</handoff>",
		agent, path, agent, body)
}

// nextFirst moves the "## Next" section ahead of the rest, so a cut for the context budget drops other sections first.
func nextFirst(text string) string {
	lines := strings.Split(text, "\n")
	start, end := -1, len(lines)
	for i, line := range lines {
		title, ok := strings.CutPrefix(line, "## ")
		if !ok {
			continue
		}
		if start >= 0 {
			end = i
			break
		}
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(title)), "next") {
			start = i
		}
	}
	if start < 0 {
		return text
	}
	next := strings.TrimSpace(strings.Join(lines[start:end], "\n"))
	rest := strings.TrimSpace(strings.Join(slices.Concat(lines[:start], lines[end:]), "\n"))
	return strings.TrimSpace(next + "\n\n" + rest)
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
