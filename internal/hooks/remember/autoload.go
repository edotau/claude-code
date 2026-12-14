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
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/fsx"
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

// autoloadHandoff returns the newest unclaimed handoff addressed to this session's agent and repo as model context and
// a user-facing startup notice, offering it to this session until the first prompt (settleOffer) claims it.
// Anything unreadable or unwritable is logged and skipped: the hook never blocks a session start.
func (h *handler) autoloadHandoff(in event.HookInput, repo string) (string, string) {
	if in.AgentID != "" { // a subagent payload names its agent id; only the owner's own session loads a handoff
		return "", ""
	}
	if in.Source.Continues() { // a resumed or compacted session carries its own work; it is not the next session
		return "", ""
	}
	if in.SessionID == "" { // an offer with no session does not parse as one, so the handoff would load at every start
		return "", ""
	}
	agent := h.sessionAgent()
	files, _ := filepath.Glob(filepath.Join(h.opts.MemoryDir, handoffsDir, "*.md"))
	for _, path := range newestFirst(files) {
		if _, ok := h.loadableHandoff(path, agent, repo, in.SessionID); !ok {
			continue
		}
		if body, ok := h.offerHandoff(path, agent, repo, in.SessionID); ok {
			scrubbed := h.opts.Scrubber.String(strings.TrimSpace(body))
			return h.handoffContext(path, agent, scrubbed), handoffStartNotice(path, scrubbed)
		}
	}
	return "", ""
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
	return string(raw), hdr.Verdict(memo.HandoffTarget{Agent: agent}, repo, session, nil).Load && h.loggedClaim(path) == ""
}

// loggedClaim is the session of the autoload log's first "claimed" row for this handoff, or "". A rewrite of the note
// by something outside the hook can drop its claim line; the log still remembers, so the handoff loads once.
func (h *handler) loggedClaim(path string) string {
	raw, err := os.ReadFile(h.memState(autoloadLog))
	if err != nil {
		return ""
	}
	name := filepath.Base(path)
	for line := range strings.SplitSeq(string(raw), "\n") {
		var row struct{ What, Handoff, Session string }
		if json.Unmarshal([]byte(line), &row) == nil && row.What == "claimed" && row.Handoff == name {
			return row.Session
		}
	}
	return ""
}

// offerHandoff writes this session's offer in place of any earlier one and returns the text before it. The lock is not
// waited for, and the file is read again under it, so of several simultaneous starts one offers and the rest move on.
func (h *handler) offerHandoff(path string, agent route.AgentID, repo, session string) (string, bool) {
	unlock, free := fsx.TryLock(path)
	if !free {
		h.autoloadNote("skip", path, session, "another session is writing its header")
		return "", false
	}
	defer unlock()
	body, ok := h.loadableHandoff(path, agent, repo, session)
	if !ok { // claimed between the first read and the lock
		return "", false
	}
	// The marker comes first: a session that loads a handoff without one could never claim it or learn it was taken.
	marker := h.offerFile(session)
	if err := fsx.WriteAtomic(marker, []byte(path+"\n"), 0o600); err != nil {
		h.autoloadNote("skip", path, session, "offer marker: "+err.Error())
		return "", false
	}
	offer := memo.HandoffClaim{Session: session, At: h.opts.Now()}
	if !h.rewriteHeader(path, body, session, func(text string) (string, bool) { return withHeaderLine(text, offer.OfferLine()) }) {
		_ = os.Remove(marker)
		return "", false
	}
	h.autoloadNote("offered", path, session, string(agent))
	return body, true
}

// offerFile names the handoff this session was offered at its start, until its first prompt settles the offer.
func (h *handler) offerFile(session string) string {
	return h.memState(filepath.Join("handoff-offers", safeName(session)))
}

// settleOffer acts once per offered session, at its first prompt: the offer becomes the claim, or, when a newer start
// replaced the offer or another session claimed the handoff, it returns context and a user notice naming that session.
func (h *handler) settleOffer(ctx context.Context, session string) (string, string) {
	if session == "" {
		return "", ""
	}
	marker := h.offerFile(session)
	raw, err := os.ReadFile(marker)
	if err != nil {
		return "", ""
	}
	note, sysMsg, done := h.claimOffered(ctx, strings.TrimSpace(string(raw)), session)
	if done {
		_ = os.Remove(marker) // a failed remove settles again at the next prompt, which then finds its own claim
	}
	return note, sysMsg
}

// claimOffered replaces this session's offer with its claim under the handoff's lock; done is false when the lock is
// busy (with a note to hold the work) or the claim could not be written, so the next prompt tries again.
func (h *handler) claimOffered(ctx context.Context, path, session string) (note, sysMsg string, done bool) {
	unlock, free := fsx.TryLock(path)
	for try := 0; !free && try < claimLockTries; try++ { // a header write holds the lock for milliseconds
		time.Sleep(claimLockWait)
		unlock, free = fsx.TryLock(path)
	}
	if !free {
		h.autoloadNote("skip", path, session, "another session is writing its header; the next prompt claims it")
		note = fmt.Sprintf("The handoff loaded at this session's start (%s) is not claimed yet: another session is "+
			"writing its header. Hold its Next items; it is this session's if the next prompt brings no note that "+
			"it was taken.", path)
		sysMsg = fmt.Sprintf("handoff: %s claim pending (another session is writing its header)", filepath.Base(path))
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
	if taker := h.takenBy(hdr, path, session); taker != "" {
		h.autoloadNote("skip", path, session, "taken by "+taker)
		note = fmt.Sprintf("The handoff loaded at this session's start (%s) was taken by session %s; leave its Next "+
			"items to that session.", path, taker)
		sysMsg = fmt.Sprintf("handoff: %s was taken by session %s; skipping", filepath.Base(path), sessionSlug(taker))
		return note, sysMsg, true
	}
	if hdr.Status != memo.HandoffOpen {
		return "", "", true
	}
	load := memo.HandoffLoad{Session: session, Agent: h.sessionAgent(), PID: os.Getppid(), At: h.opts.Now()}
	if !h.rewriteHeader(path, string(raw), session, func(text string) (string, bool) { return claimText(text, load) }) {
		return "", "", false // the marker stays, so the next prompt writes the claim before a newer start takes the offer
	}
	h.autoloadNote("claimed", path, session, string(h.sessionAgent()))
	h.dropClaimed(ctx, path, session)
	return "", "", true
}

// dropClaimed reindexes the bank so a claimed handoff with frontmatter leaves MEMORY.md and recall at once
// (bank.claimedHandoff); a failure is logged, and the next reindex drops it.
func (h *handler) dropClaimed(ctx context.Context, path, session string) {
	if _, err := h.reindex(ctx, handoffsDir+"/"+filepath.Base(path), ""); err != nil {
		h.autoloadNote("skip", path, session, "reindex after claim: "+err.Error())
	}
}

// retireOwnHandoff claims this session's compaction handoff in its own name at a prompt after the compaction: the
// session kept going, so the handoff was its own resume point and is not left for the next session. A handoff another
// start was offered stays with that session; a later compaction rewrites the file unclaimed.
func (h *handler) retireOwnHandoff(session string) {
	path := h.sessionHandoff(session)
	if path == "" {
		return
	}
	unlock, free := fsx.TryLock(path)
	if !free {
		return // the next prompt retires it
	}
	defer unlock()
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var hdr memo.HandoffHeader
	hdr.Parse(headOf(string(raw), autoloadHeadBytes))
	if hdr.Session != session || hdr.Status != memo.HandoffOpen || hdr.Offer != nil {
		return
	}
	done := func(text string) (string, bool) { return memo.WithStatus(text, memo.HandoffDone, "") }
	if h.rewriteHeader(path, string(raw), session, done) {
		h.autoloadNote("retired", path, session, "its own session continued after the compaction")
	}
}

// takenBy names the session holding the handoff instead of this one: its claimant, the logged claimant, or the session
// whose newer start replaced this one's offer; "" when this session may claim it.
func (h *handler) takenBy(hdr memo.HandoffHeader, path, session string) string {
	switch {
	case hdr.Claim != nil && hdr.Claim.Session != session:
		return hdr.Claim.Session
	case otherLoader(hdr.Loads, session) != "":
		return otherLoader(hdr.Loads, session)
	case hdr.Offer != nil && hdr.Offer.Session != session:
		return hdr.Offer.Session
	}
	if logged := h.loggedClaim(path); logged != session {
		return logged
	}
	return ""
}

// otherLoader is the session of the first load not made by session, or "".
func otherLoader(loads []memo.HandoffLoad, session string) string {
	for _, l := range loads {
		if l.Session != session {
			return l.Session
		}
	}
	return ""
}

// claimText records l as a load, drops the offer line and marks the handoff done, so no later start loads it.
func claimText(text string, l memo.HandoffLoad) (string, bool) {
	loaded, ok := memo.WithLoad(text, l)
	if !ok {
		return text, false
	}
	done, _ := memo.WithStatus(loaded, memo.HandoffDone, "")
	return done, true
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

func (h *handler) handoffContext(path string, agent route.AgentID, scrubbed string) string {
	body := cutLines(nextFirst(scrubbed), autoloadMaxBytes)
	return fmt.Sprintf("A previous session left this handoff for the %s CLI. Begin with its Next items, after "+
		"checking the Status section against the repository.\n<handoff path=%q agent=%q>\n%s\n</handoff>",
		agent, path, agent, body)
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
