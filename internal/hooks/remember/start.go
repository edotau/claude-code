package remember

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// The rolling session note a new session starts from, and how much of it SessionStart carries.
const (
	activeContextFile  = "activeContext.md"
	activeContextBytes = 2048
	// dispatchedIndexBytes: 689 of 995 session starts in four days were dispatched children, at 5.8 KB each.
	dispatchedIndexBytes = 1000
)

// onStart injects the repo's MEMORY.md section and a report-only stale count, and marks the shown notes seen.
// A dispatched child starts from a brief, so it gets a short excerpt and none of the host session's status or notes.
func (h *handler) onStart(ctx context.Context, in event.HookInput) (dec event.HookDecision, err error) {
	root, repo := repoOf(in.CWD)
	if root != "" {
		h.triggerGraphSync(ctx, root)
	}
	store, err := h.openRead() // one read-only open serves the index and the host status
	if err != nil {
		return allow(), err
	}
	defer closeStore(store, &err)
	var b strings.Builder
	if err := h.startIndex(ctx, store, in.SessionID, repo, &b); err != nil {
		return allow(), err
	}
	active, loaded, notice := "", "", ""
	if !h.opts.Dispatched {
		loaded, notice = h.autoloadHandoff(in, repo)
		if err := h.hostStatus(ctx, store, in, repo, &b); err != nil {
			return allow(), err
		}
		if loaded == "" { // a loaded handoff is newer than the rolling note and covers the same ground
			active = h.activeContext(repo)
		}
	}
	out := loaded // first: SessionStart modules share one budget that cuts the end, and the offer is already written
	if b.Len() > 0 {
		out = strings.TrimLeft(out+"\n\n<memory-index>\n"+strings.TrimRight(b.String(), "\n")+"\n</memory-index>", "\n")
	}
	if active != "" {
		out = strings.TrimLeft(out+"\n\n<active-context>\n"+active+"\n</active-context>", "\n")
	}
	dec = withContext(out)
	if notice != "" {
		dec.SystemMessage = notice
		if dec.Action == event.ActionAllow {
			dec.Action = event.ActionNotify
		}
	}
	return dec, nil
}

// hostStatus adds what only a host session acts on: the stale count, the meditate status and its own handoff.
func (h *handler) hostStatus(ctx context.Context, store *bank.Store, in event.HookInput, repo string, b *strings.Builder) error {
	if store != nil && repo != "" {
		if n, staleErr := store.RepoStaleCount(ctx, repo); staleErr == nil && n > 0 {
			fmt.Fprintf(b, "\n%d %s notes cite links that no longer resolve (report only): "+
				"`claude-code memory stale`\n", n, repo)
		}
	}
	b.WriteString(h.meditateStatus())
	if path := h.sessionHandoff(in.SessionID, h.handoffFolder(in.CWD)); path != "" { // set when this session was compacted before
		fmt.Fprintf(b, "\nHandoff for this session, written before its last compaction: %s\n", path)
	}
	return nil
}

// indexRow matches one pointer row of the generated index: "- [name](path) — description".
var indexRow = regexp.MustCompile(`(?m)^- \[[^\]]*\]\(([^)]+)\)`)

// excerptHits reads generated Markdown pointers so only rows within the index budget count as shown.
func excerptHits(excerpt string) []memo.RecallHit {
	var hits []memo.RecallHit
	for _, match := range indexRow.FindAllStringSubmatch(excerpt, -1) {
		hits = append(hits, memo.RecallHit{Path: match[1]})
	}
	return hits
}

// activeContext is the rolling session note, scrubbed, kept to the repo's own section (D4) and cut on a line within
// its budget; a new session has no transcript of its own, so this note is where it learns what the last one left open.
func (h *handler) activeContext(repo string) string {
	raw, err := os.ReadFile(filepath.Join(h.opts.MemoryDir, activeContextFile))
	if err != nil {
		return ""
	}
	repos, _ := paths.PlanRepos(filepath.Dir(h.opts.MemoryDir)) // no plans folders: every section is shared
	text := repoSections(strings.TrimSpace(h.opts.Scrubber.String(string(raw))), repo, repos)
	return wholeSections(text, activeContextBytes)
}

// wholeSections keeps the leading "##"/"###" sections that fit budget whole, so a note is never cut mid-paragraph.
func wholeSections(text string, budget int) string {
	var b, sec strings.Builder
	body := false // a heading with no body yet stays attached to the block below it
	for line := range strings.SplitSeq(text+"\n## ", "\n") {
		heading := strings.HasPrefix(line, "## ") || strings.HasPrefix(line, "### ")
		if heading && body {
			if b.Len()+sec.Len() > budget {
				break
			}
			b.WriteString(sec.String())
			sec.Reset()
			body = false
		}
		body = body || (!heading && strings.TrimSpace(line) != "")
		sec.WriteString(line)
		sec.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}

// startIndex writes the repo's index section into b and marks its rows, plus the host-loaded Global rows, seen.
func (h *handler) startIndex(ctx context.Context, store *bank.Store, session, repo string, b *strings.Builder) error {
	budget := h.opts.IndexBytes
	if h.opts.Dispatched {
		budget = min(budget, dispatchedIndexBytes)
	}
	excerpt, err := repoIndex(ctx, store, repo, budget)
	if err != nil {
		return err
	}
	if excerpt = strings.TrimRight(excerpt, "\n"); excerpt != "" {
		b.WriteString(excerpt)
		b.WriteString("\n")
	}
	shown := excerptHits(excerpt)
	if !h.opts.Dispatched {
		shown = append(shown, h.hostLoadedHits()...)
	}
	return h.markSeen(session, shown)
}

// hostLoadedHits are MEMORY.md's Global rows: the host loads that file itself, so its rows count as shown.
func (h *handler) hostLoadedHits() []memo.RecallHit {
	raw, err := os.ReadFile(filepath.Join(h.opts.MemoryDir, bank.IndexFile))
	if err != nil {
		return nil
	}
	_, global, _ := strings.Cut(hostLoaded(string(raw)), "\n## Global\n")
	global, _, _ = strings.Cut(global, "\n## ")
	return excerptHits(global)
}

// The host loads MEMORY.md's first 200 lines within about 24.4 KB and cuts the rest, so later rows were not shown.
const (
	hostLoadLines = 200
	hostLoadBytes = 24000
)

// hostLoaded is the part of MEMORY.md the host loads: whole lines, at most hostLoadLines and hostLoadBytes.
func hostLoaded(raw string) string {
	var b strings.Builder
	n := 0
	for line := range strings.SplitAfterSeq(raw, "\n") {
		if n == hostLoadLines || b.Len()+len(line) > hostLoadBytes {
			break
		}
		b.WriteString(line)
		n++
	}
	return b.String()
}

// repoIndex renders the session repo's MEMORY.md section from the bank within budget; the host already loaded the
// file's Global section, so it is not repeated here.
func repoIndex(ctx context.Context, store *bank.Store, repo string, budget int) (string, error) {
	if repo == "" || store == nil {
		return "", nil
	}
	idx, err := store.Index(ctx)
	if err != nil {
		return "", err
	}
	return bank.RepoIndex(idx, repo, budget), nil
}

// repoSections keeps the text before the first "## " heading and every section except those headed by another
// repo's name, so a note with no repo sections reads as before and each repo sees only its own.
func repoSections(text, repo string, repos []string) string {
	var b strings.Builder
	keep := true
	for line := range strings.SplitSeq(text, "\n") {
		if title, ok := strings.CutPrefix(line, "## "); ok {
			title = strings.TrimSpace(title)
			keep = title == repo || !slices.Contains(repos, title)
		}
		if keep {
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// meditateStatus reports the last meditate pass's stale-link count and whether a pass is due at the next Stop.
func (h *handler) meditateStatus() string {
	st, ok := h.readMeditate()
	var b strings.Builder
	if ok && st.StaleLinks > 0 {
		fmt.Fprintf(&b, "\nLast meditate (%s) found %d stale links across the bank (report only).\n",
			st.LastRun.Format("2006-01-02"), st.StaleLinks)
	}
	if h.meditateDue(st, ok) {
		b.WriteString("Memory meditate is due; it runs at the end of the next turn.\n")
	}
	if pending := bank.PendingCandidates(h.opts.StateDir); pending > 0 {
		fmt.Fprintf(&b, "%d captured learnings await reflection: `claude-code memory update --reflect`\n", pending)
	}
	return b.String()
}
