package remember

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/textx"
)

// safeID matches session ids usable as file names unchanged.
var safeID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// onPrompt recalls notes ranked by the prompt's keywords and the current repo, within the shared byte budget.
func (h *handler) onPrompt(ctx context.Context, in event.HookInput) (event.HookDecision, error) {
	words := bank.Keywords(in.TypedPrompt())
	if len(words) == 0 {
		return allow(), nil
	}
	_, repo := repoOf(in.CWD)
	req := memo.RecallRequest{Query: strings.Join(words, " "), Repo: repo, Limit: h.opts.Limit, MaxBytes: h.opts.MaxBytes}
	res, err := h.recall(ctx, req)
	if err != nil || len(res.Hits) == 0 {
		return allow(), err
	}
	var hits []memo.RecallHit
	for _, hit := range res.Hits {
		if hit.Relevant(words) {
			hits = append(hits, hit)
		}
	}
	res.Hits = h.unseen(in.SessionID, hits)
	return h.offer(in.SessionID, "memory-recall", res, h.opts.MaxBytes)
}

// onTool injects the notes linked to a repo file the tool reads or edits, each note once per session.
func (h *handler) onTool(ctx context.Context, in event.HookInput) (event.HookDecision, error) {
	if !in.IsRead() && !in.IsWrite() {
		return allow(), nil
	}
	root, repo := repoOf(in.CWD)
	rel, ok := relUnder(root, toolPath(in))
	if !ok {
		return allow(), nil
	}
	req := memo.RecallRequest{Repo: repo, ActivePaths: []string{rel}, Limit: h.opts.Limit, MaxBytes: h.opts.MaxBytes}
	res, err := h.recall(ctx, req)
	if err != nil {
		return allow(), err
	}
	res.Hits = h.unseen(in.SessionID, linked(res.Hits))
	if len(res.Hits) == 0 {
		return allow(), nil
	}
	return h.offer(in.SessionID, "memory-code", res, h.opts.MaxBytes)
}

// onSubagent gives a starting subagent a short repo-scoped recall keyed by its prompt and agent name.
func (h *handler) onSubagent(ctx context.Context, in event.HookInput) (event.HookDecision, error) {
	if len(subagents.BriefText(in.Prompt).Brief().Recall) > 0 {
		return allow(), nil
	}
	_, repo := repoOf(in.CWD)
	words := bank.Keywords(in.Prompt + " " + in.AgentName)
	if repo == "" && len(words) == 0 {
		return allow(), nil
	}
	req := memo.RecallRequest{Query: strings.Join(words, " "), Repo: repo, Limit: subagentLimit, MaxBytes: subagentBytes}
	res, err := h.recall(ctx, req)
	if err != nil || len(res.Hits) == 0 {
		return allow(), err
	}
	res.Hits = h.unseen(in.SessionID, res.Hits)
	return h.offer(in.SessionID, "memory-recall", res, subagentBytes)
}

// offer records only pointers that fit the rendered block, so unseen notes remain eligible next time.
func (h *handler) offer(session, tag string, res memo.RecallResult, budget int) (event.HookDecision, error) {
	res.Notes = nil
	text := h.render(tag, res, budget)
	dec := withContext(text)
	var shown []memo.RecallHit
	for _, hit := range res.Hits {
		if strings.Contains(text, h.hitLine(hit)) {
			shown = append(shown, hit)
			dec.Items = append(dec.Items, hit.Path)
		}
	}
	return dec, h.markSeen(session, shown)
}

// recall runs one read-only query; a missing bank yields an empty result.
func (h *handler) recall(ctx context.Context, req memo.RecallRequest) (res memo.RecallResult, err error) {
	store, err := h.openRead()
	if err != nil || store == nil {
		return res, err
	}
	defer closeStore(store, &err)
	return store.Recall(ctx, req)
}

// linked keeps the hits that cite the touched code; repo scope alone would list every repo note.
func linked(hits []memo.RecallHit) []memo.RecallHit {
	var out []memo.RecallHit
	for _, hit := range hits {
		if len(hit.MatchedLinks) > 0 {
			out = append(out, hit)
		}
	}
	return out
}

// render formats hits with their match scores inside a tag, stopping before the block exceeds budget bytes.
func (h *handler) render(tag string, res memo.RecallResult, budget int) string {
	open, end := "<"+tag+">\n", "Read a note at its path; more: `claude-code memory recall <terms>`\n</"+tag+">"
	var b strings.Builder
	b.WriteString(open)
	shown := 0
	for _, hit := range res.Hits {
		line := h.hitLine(hit)
		if b.Len()+len(line)+len(end) > budget {
			break
		}
		b.WriteString(line)
		shown++
	}
	if shown == 0 {
		return ""
	}
	for _, note := range res.Notes {
		if line := "- " + note + "\n"; b.Len()+len(line)+len(end) <= budget {
			b.WriteString(line)
		}
	}
	b.WriteString(end)
	return b.String()
}

// hitLine is one pointer: name, absolute path, description and the fused score with its nonzero parts.
func (h *handler) hitLine(hit memo.RecallHit) string {
	var b strings.Builder
	fmt.Fprintf(&b, "- %s · %s", hit.Name, filepath.Join(h.opts.MemoryDir, filepath.FromSlash(hit.Path)))
	if hit.Description != "" {
		fmt.Fprintf(&b, " — %s", textx.Truncate(strings.Join(strings.Fields(hit.Description), " "), 160))
	}
	fmt.Fprintf(&b, " (score %.4f", hit.Score)
	parts := []struct {
		name string
		v    float64
	}{{"lex", hit.LexScore}, {"code", hit.GraphScore}, {"scope", hit.ScopeScore}}
	for _, p := range parts {
		if p.v > 0 {
			fmt.Fprintf(&b, " %s %.4f", p.name, p.v)
		}
	}
	if hit.Stale {
		b.WriteString(" stale")
	}
	b.WriteString(")\n")
	return b.String()
}

// seenFile shares recall history across hooks so the session never receives duplicate pointers.
func (h *handler) seenFile(session string) string {
	return h.memState(filepath.Join("recall-seen", safeName(session)+".txt"))
}

// unseen drops hits this session already saw; with no session id nothing is deduplicated.
func (h *handler) unseen(session string, hits []memo.RecallHit) []memo.RecallHit {
	if session == "" || len(hits) == 0 {
		return hits
	}
	raw, err := os.ReadFile(h.seenFile(session))
	if err != nil {
		return hits
	}
	seen := map[string]bool{}
	for line := range strings.SplitSeq(string(raw), "\n") {
		seen[line] = true
	}
	var out []memo.RecallHit
	for _, hit := range hits {
		if !seen[hit.Path] {
			out = append(out, hit)
		}
	}
	return out
}

// markSeen records injected note paths for this session in one locked append.
func (h *handler) markSeen(session string, hits []memo.RecallHit) error {
	if session == "" || len(hits) == 0 {
		return nil
	}
	var b strings.Builder
	for _, hit := range hits {
		b.WriteString(hit.Path)
		b.WriteByte('\n')
	}
	return fsx.AppendLine(h.seenFile(session), []byte(b.String()), 0o644)
}

// safeName maps a session id to a file name; ids with other characters, or overlong ones, fall back to a hash.
func safeName(id string) string {
	if len(id) <= 128 && safeID.MatchString(id) {
		return id
	}
	return fsx.SHA256Bytes([]byte(id))[:32]
}
