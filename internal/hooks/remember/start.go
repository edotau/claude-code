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

// staleScanLimit caps the repo notes SessionStart inspects for stale citations.
const staleScanLimit = 500

// The rolling session note a new session starts from, and how much of it SessionStart carries.
const (
	activeContextFile  = "activeContext.md"
	activeContextBytes = 3072
)

// onStart injects the repo-scoped MEMORY.md excerpt and a report-only stale count, and marks the excerpt's notes seen.
func (h *handler) onStart(ctx context.Context, in event.HookInput) (dec event.HookDecision, err error) {
	_, repo := repoOf(in.CWD)
	var b strings.Builder
	if raw, readErr := os.ReadFile(filepath.Join(h.opts.MemoryDir, bank.IndexFile)); readErr == nil {
		if excerpt := strings.TrimRight(indexExcerpt(string(raw), repo, h.opts.IndexBytes), "\n"); excerpt != "" {
			b.WriteString(excerpt)
			b.WriteString("\n")
			if err := h.markSeen(in.SessionID, excerptHits(excerpt)); err != nil {
				return allow(), err
			}
		}
	}
	store, err := h.openRead()
	if err != nil {
		return allow(), err
	}
	defer closeStore(store, &err)
	if store != nil {
		if n, staleErr := repoStale(ctx, store, repo); staleErr == nil && n > 0 {
			fmt.Fprintf(&b, "\n%d %s notes cite links that no longer resolve (report only): "+
				"`claude-code memory stale`\n", n, repo)
		}
	}
	b.WriteString(h.meditateStatus())
	if path := h.sessionHandoff(in.SessionID); path != "" { // set when this session was compacted before
		fmt.Fprintf(&b, "\nHandoff for this session, written before its last compaction: %s\n", path)
	}
	out := ""
	if b.Len() > 0 {
		out = "<memory-index>\n" + strings.TrimRight(b.String(), "\n") + "\n</memory-index>"
	}
	if active := h.activeContext(repo); active != "" {
		out = strings.TrimLeft(out+"\n\n<active-context>\n"+active+"\n</active-context>", "\n")
	}
	if out == "" {
		return allow(), nil
	}
	return withContext(out), nil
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
	var b strings.Builder
	for line := range strings.SplitSeq(text, "\n") {
		if b.Len()+len(line)+1 > activeContextBytes {
			break
		}
		b.WriteString(line)
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n")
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

// indexExcerpt keeps the MEMORY.md header, the repo's section, then the Global section, cut on a line within budget.
// The repo's section goes first so a long Global section cannot crowd it out of the budget.
func indexExcerpt(raw, repo string, budget int) string {
	var head, own, global []string
	dst := &head
	for line := range strings.SplitSeq(raw, "\n") {
		if title, ok := strings.CutPrefix(line, "## "); ok {
			switch title = strings.TrimSpace(title); {
			case repo != "" && title == repo:
				dst = &own
			case title == "Global":
				dst = &global
			default:
				dst = nil
			}
		}
		if dst != nil {
			*dst = append(*dst, line)
		}
	}
	kept := append(append(head, own...), global...)
	var b strings.Builder
	for i, line := range kept {
		if b.Len()+len(line)+1 > budget {
			fmt.Fprintf(&b, "- %d more index lines: read MEMORY.md or `claude-code memory recall <terms>`\n", len(kept)-i)
			break
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

// repoStale counts the repo's notes whose links are marked stale; with no repo it counts nothing.
func repoStale(ctx context.Context, store *bank.Store, repo string) (int, error) {
	if repo == "" {
		return 0, nil
	}
	res, err := store.Recall(ctx, memo.RecallRequest{Repo: repo, IncludeStale: true, Limit: staleScanLimit})
	if err != nil {
		return 0, err
	}
	n := 0
	for _, hit := range res.Hits {
		if hit.Stale {
			n++
		}
	}
	return n, nil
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
	return b.String()
}
