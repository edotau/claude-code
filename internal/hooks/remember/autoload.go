package remember

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textx"
)

// Bounds on an auto-loaded handoff: the header sits in the first bytes, and the body is cut so a long one cannot
// flood a new session's context.
const (
	autoloadHeadBytes   = 4 << 10
	autoloadMaxBytes    = 6 << 10
	handoffPreviewRunes = 90
	autoloadLog         = "handoff-autoload.jsonl"
	claimLockTries      = 20 // with claimLockWait, a first prompt waits at most 200 ms for the handoff's lock
	claimLockWait       = 10 * time.Millisecond
)

// sessionAgent is the agent CLI this session runs under, from the hook dialect; "unknown" for a runner such as pi,
// which no handoff names, so that session writes an unaddressed handoff and loads none.
func (h *handler) sessionAgent() route.AgentID {
	if id := memo.HookAgent(h.opts.Agent).ID(); id != "" {
		return id
	}
	return "unknown"
}

// autoloadHandoff returns the newest handoff addressed to this session's agent and repo whose loader is gone or never
// came, as model context and a user-facing startup notice, offering it to this session until the first prompt
// (settleOffer) loads it. A handoff paused after two unfinished loads yields only a notice.
// Anything unreadable or unwritable is logged and skipped: the hook never blocks a session start.
func (h *handler) autoloadHandoff(in event.HookInput, repo string) (string, string) {
	if in.AgentID != "" || in.Source.Continues() || in.SessionID == "" {
		return "", ""
	}
	target := memo.HandoffTarget{Agent: h.sessionAgent(), Provider: h.sessionProvider(in.SessionID)}
	owner := ownerRef()
	files, _ := filepath.Glob(filepath.Join(h.handoffFolder(in.CWD), "*.md"))
	paused := ""
	for _, path := range newestFirst(files) {
		_, v, ok := h.verdictFor(path, target, owner, repo, in.SessionID)
		if v.Paused && paused == "" {
			paused = fmt.Sprintf("handoff: %s paused after two unfinished loads — claude-code memory handoff done %s, "+
				"or ask for it by name", filepath.Base(path), filepath.Base(path))
		}
		if !ok {
			continue
		}
		if body, v, ok := h.offerHandoff(path, target, owner, repo, in.SessionID); ok {
			scrubbed := h.opts.Scrubber.String(strings.TrimSpace(body))
			return h.handoffContext(path, target.Agent, scrubbed, v), handoffStartNotice(path, scrubbed)
		}
	}
	return "", paused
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

// verdictFor reads path and decides whether session, running as target in repo, may load it; ok is true when it may.
// An unreadable file is logged and skipped.
func (h *handler) verdictFor(path string, target memo.HandoffTarget, owner ids.TaskRef, repo, session string) (string, memo.Verdict, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		h.autoloadNote("skip", path, session, err.Error())
		return "", memo.Verdict{}, false
	}
	var hdr memo.HandoffHeader
	hdr.Parse(headOf(string(raw), autoloadHeadBytes))
	v := hdr.Verdict(target, owner, repo, session, h.loadAlive)
	return string(raw), v, v.Load
}

// offerHandoff writes this session's offer in place of any earlier one and returns the text before it. The lock is not
// waited for, and the file is read again under it, so of several simultaneous starts one offers and the rest move on.
func (h *handler) offerHandoff(path string, target memo.HandoffTarget, owner ids.TaskRef, repo, session string) (string, memo.Verdict, bool) {
	unlock, free := fsx.TryLock(path)
	if !free {
		h.autoloadNote("skip", path, session, "another session is writing its header")
		return "", memo.Verdict{}, false
	}
	defer unlock()
	body, v, ok := h.verdictFor(path, target, owner, repo, session)
	if !ok {
		return "", v, false
	}
	marker := h.offerFile(session)
	if err := fsx.WriteAtomic(marker, []byte(path+"\n"), 0o600); err != nil {
		h.autoloadNote("skip", path, session, "offer marker: "+err.Error())
		return "", v, false
	}
	offer := memo.HandoffClaim{Session: session, At: h.opts.Now()}
	if !h.rewriteHeader(path, body, session, func(text string) (string, bool) { return withHeaderLine(text, offer.OfferLine()) }) {
		_ = os.Remove(marker)
		return "", v, false
	}
	h.autoloadNote("offered", path, session, string(target.Agent))
	return body, v, true
}

// offerFile names the handoff this session was offered at its start, until its first prompt settles the offer.
func (h *handler) offerFile(session string) string {
	return h.memState(filepath.Join("handoff-offers", safeName(session)))
}

// settleOffer acts once per offered session, at its first prompt: the offer becomes the load, or, when a newer start
// replaced the offer or another session loaded the handoff, it returns context and a user notice naming that session.
func (h *handler) settleOffer(_ context.Context, session string) (string, string) {
	if session == "" {
		return "", ""
	}
	marker := h.offerFile(session)
	raw, err := os.ReadFile(marker)
	if err != nil {
		return "", ""
	}
	note, sysMsg, done := h.claimOffered(strings.TrimSpace(string(raw)), session)
	if done {
		_ = os.Remove(marker) // a failed remove settles again at the next prompt, which then finds its own load
	}
	return note, sysMsg
}

// claimOffered replaces this session's offer with its load under the handoff's lock; done is false when the lock is
// busy (with a note to hold the work) or the load could not be written, so the next prompt tries again.
func (h *handler) claimOffered(path, session string) (note, sysMsg string, done bool) {
	unlock, free := lockWithin(path)
	if !free {
		h.autoloadNote("skip", path, session, "another session is writing its header; the next prompt loads it")
		note = fmt.Sprintf("The handoff loaded at this session's start (%s) is not loaded yet: another session is "+
			"writing its header. Hold its Next items; it is this session's if the next prompt brings no note that "+
			"it was taken.", path)
		sysMsg = fmt.Sprintf("handoff: %s load pending (another session is writing its header)", filepath.Base(path))
		return note, sysMsg, false
	}
	defer unlock()
	raw, err := os.ReadFile(path)
	if err != nil {
		h.autoloadNote("skip", path, session, err.Error())
		return "", "", true
	}
	var hdr memo.HandoffHeader
	hdr.Parse(headOf(string(raw), autoloadHeadBytes))
	if taker := h.takenBy(hdr, session); taker != "" {
		h.autoloadNote("skip", path, session, "taken by "+taker)
		note = fmt.Sprintf("The handoff loaded at this session's start (%s) was taken by session %s; leave its Next "+
			"items to that session.", path, taker)
		sysMsg = fmt.Sprintf("handoff: %s was taken by session %s; skipping", filepath.Base(path), sessionSlug(taker))
		return note, sysMsg, true
	}
	if hdr.Status != memo.HandoffOpen {
		h.autoloadNote("skip", path, session, "status "+string(hdr.Status))
		note = fmt.Sprintf("The handoff loaded at this session's start (%s) is now %s; do not run its Next items.",
			path, hdr.Status)
		sysMsg = fmt.Sprintf("handoff: %s is %s; skipping", filepath.Base(path), hdr.Status)
		return note, sysMsg, true
	}
	if slices.ContainsFunc(hdr.Loads, func(l memo.HandoffLoad) bool { return l.Session == session }) {
		return "", "", true
	}
	if !h.rewriteHeader(path, string(raw), session, func(text string) (string, bool) { return memo.HandoffHeader{}.WithLoad(text, h.newLoad(session)) }) {
		return "", "", false
	}
	h.autoloadNote("loaded", path, session, string(h.sessionAgent()))
	return "", "", true
}

// lockWithin takes path's lock, retrying for a moment: a header write holds it for milliseconds.
func lockWithin(path string) (func(), bool) {
	unlock, free := fsx.TryLock(path)
	for try := 0; !free && try < claimLockTries; try++ {
		time.Sleep(claimLockWait)
		unlock, free = fsx.TryLock(path)
	}
	return unlock, free
}

// newLoad is this session's load of a handoff: its host process (hostPID) holds the lease.
func (h *handler) newLoad(session string) memo.HandoffLoad {
	pid := hostPID()
	start, _ := proc.StartTime(pid)
	h.touchSeen(session)
	return memo.HandoffLoad{
		Session: session, Agent: h.sessionAgent(), Provider: h.sessionProvider(session), PID: pid, Start: start, At: h.opts.Now(),
	}
}

// retireOwnHandoff marks this session's compaction handoff superseded by itself at a prompt after the compaction: the
// session kept going, so the handoff was its own resume point and is not left for the next session. A handoff another
// start was offered stays with that session; a later compaction rewrites the file open.
func (h *handler) retireOwnHandoff(session, dir string) {
	path := h.sessionHandoff(session, dir)
	if path == "" {
		return
	}
	unlock, free := fsx.TryLock(path)
	if !free {
		return
	}
	defer unlock()
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var hdr memo.HandoffHeader
	hdr.Parse(headOf(string(raw), autoloadHeadBytes))
	if hdr.Session != session || hdr.Status != memo.HandoffOpen || hdr.Offer != nil ||
		h.otherLoader(hdr.Loads, session) != "" {
		return
	}
	self := func(text string) (string, bool) {
		return memo.HandoffHeader{}.WithStatus(text, memo.HandoffSuperseded, filepath.Base(path))
	}
	if h.rewriteHeader(path, string(raw), session, self) {
		h.autoloadNote("retired", path, session, "its own session continued after the compaction")
	}
}

// takenBy names the session holding the handoff instead of this one: its schema-1 claimant, a loader still running,
// or the session whose newer start replaced this one's offer; "" when this session may load it.
func (h *handler) takenBy(hdr memo.HandoffHeader, session string) string {
	switch {
	case hdr.Claim != nil && hdr.Claim.Session != session:
		return hdr.Claim.Session
	case h.otherLoader(hdr.Loads, session) != "":
		return h.otherLoader(hdr.Loads, session)
	case hdr.Offer != nil && hdr.Offer.Session != session:
		return hdr.Offer.Session
	}
	return ""
}

// otherLoader is the session of the first load not made by session whose loader is still running, or "".
func (h *handler) otherLoader(loads []memo.HandoffLoad, session string) string {
	for _, l := range loads {
		if l.Session != session && h.loadAlive(l) {
			return l.Session
		}
	}
	return ""
}

// rewriteHeader applies edit to body's header and writes the file, keeping its mode.
func (h *handler) rewriteHeader(path, body, session string, edit func(string) (string, bool)) bool {
	updated, ok := edit(body)
	if !ok {
		h.autoloadNote("skip", path, session, "no agent header line to write under")
		return false
	}
	if err := writeKeepMode(path, updated); err != nil {
		h.autoloadNote("skip", path, session, err.Error())
		return false
	}
	return true
}

// writeKeepMode writes text over path atomically; the header changes by a line, so the file keeps its writer's mode.
func writeKeepMode(path, text string) error {
	perm := os.FileMode(0o600)
	if info, err := os.Stat(path); err == nil {
		perm = info.Mode().Perm()
	}
	return fsx.WriteAtomic(path, []byte(text), perm)
}

// handoffContext is the model context for a loaded handoff, naming the earlier loader when its session did not finish.
func (h *handler) handoffContext(path string, agent route.AgentID, scrubbed string, v memo.Verdict) string {
	body := cutLines(nextFirst(scrubbed), autoloadMaxBytes)
	lapsed := ""
	if n := len(v.Lapsed); n > 0 {
		lapsed = fmt.Sprintf("Loaded before by %s (%s), not finished.\n", v.Lapsed[n-1].Session, v.Lapsed[n-1].Agent)
	}
	return fmt.Sprintf("A previous session left this handoff for the %s CLI. Begin with its Next items, after "+
		"checking the Status section against the repository.\n%s<handoff path=%q agent=%q>\n%s\n</handoff>",
		agent, lapsed, path, agent, body)
}

// handoffStartNotice tells the owner at SessionStart that an offered handoff runs on the next message.
func handoffStartNotice(path, scrubbed string) string {
	base := fmt.Sprintf("handoff: %s staged — loads and executes with your next message", filepath.Base(path))
	if preview := handoffPreview(scrubbed); preview != "" {
		return base + " (next: " + preview + ")"
	}
	return base
}

func handoffPreview(scrubbed string) string {
	if line := firstSectionLine(scrubbed, "next"); line != "" {
		return textx.Truncate(line, handoffPreviewRunes)
	}
	if line := firstSectionLine(scrubbed, "task"); line != "" {
		return textx.Truncate(line, handoffPreviewRunes)
	}
	for raw := range strings.SplitSeq(scrubbed, "\n") {
		if title, ok := strings.CutPrefix(strings.TrimSpace(raw), "# "); ok {
			if clean := strings.Join(strings.Fields(title), " "); clean != "" {
				return textx.Truncate(clean, handoffPreviewRunes)
			}
		}
	}
	return ""
}

func firstSectionLine(text, prefix string) string {
	inSection := false
	for raw := range strings.SplitSeq(text, "\n") {
		line := strings.TrimSpace(raw)
		if title, ok := strings.CutPrefix(line, "## "); ok {
			if inSection {
				return ""
			}
			inSection = strings.HasPrefix(strings.ToLower(strings.TrimSpace(title)), prefix)
			continue
		}
		if !inSection || line == "" || strings.HasPrefix(line, "<!--") || strings.HasPrefix(line, "#") {
			continue
		}
		if clean := strings.Join(strings.Fields(trimListPrefix(line)), " "); clean != "" && clean != "none recorded" {
			return clean
		}
	}
	return ""
}

func trimListPrefix(s string) string {
	for _, p := range []string{"- [ ] ", "* [ ] ", "- ", "* "} {
		if rest, ok := strings.CutPrefix(s, p); ok {
			return rest
		}
	}
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i > 0 && i < len(s) && (s[i] == '.' || s[i] == ')') {
		return strings.TrimSpace(s[i+1:])
	}
	return s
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

// withHeaderLine drops the offer comment from the header and inserts line after the agent comment; false when the
// text has no agent comment line. Only the comments right after the agent's are searched: the hook writes there.
func withHeaderLine(text, line string) (string, bool) {
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		var hdr memo.HandoffHeader
		hdr.Parse(l)
		if hdr.Agent == "" {
			continue
		}
		end := i + 1
		for end < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[end]), "<!--") {
			end++
		}
		kept := slices.DeleteFunc(slices.Clone(lines[i+1:end]), isOfferLine)
		return strings.Join(slices.Concat(lines[:i+1], []string{line}, kept, lines[end:]), "\n"), true
	}
	return text, false
}

// isOfferLine reports whether line is an offer comment.
func isOfferLine(line string) bool {
	var hdr memo.HandoffHeader
	hdr.Parse(line)
	return hdr.Offer != nil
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

// onSessionEnd leaves a new handoff when this session loaded one and then edited files or committed; otherwise the
// load lapses with the session's process.
func (h *handler) onSessionEnd(ctx context.Context, in event.HookInput) (event.HookDecision, error) {
	if in.AgentID != "" || in.SessionID == "" || h.loadedHandoff(h.handoffFolder(in.CWD), in.SessionID) == "" {
		return allow(), nil
	}
	if facts := h.collectHandoff(ctx, in); len(facts.files) == 0 && len(facts.commits) == 0 {
		return allow(), nil
	}
	path, err := h.writeHandoff(ctx, in)
	if path == "" {
		return allow(), err
	}
	return notify("memory: handoff written to " + path), err
}
