package remember

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/semroute"
	"github.com/edotau/claude-code/internal/platform/textx"
)

// safeID matches session ids usable as file names unchanged.
var safeID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

const maxPromptNeighbors = 2

// onPrompt settles a handoff offered at this session's start, retires its own compaction handoff, then recalls notes.
func (h *handler) onPrompt(ctx context.Context, in event.HookInput) (event.HookDecision, error) {
	note, sysMsg := h.settleOffer(ctx, in.SessionID)
	root, repo := repoOf(in.CWD)
	dir := h.handoffFolderAt(root)
	if in.CWD == "" {
		dir = h.handoffFolder("")
	}
	h.retireOwnHandoff(in.SessionID, dir)
	dec, err := h.recallPrompt(ctx, in, repo)
	if note != "" {
		if dec.Action == event.ActionContext {
			dec.AdditionalContext = note + "\n\n" + dec.AdditionalContext
		} else {
			dec = withContext(note)
		}
	}
	if sysMsg != "" {
		dec.SystemMessage = strings.TrimSpace(sysMsg + "\n" + dec.SystemMessage)
		if dec.Action == event.ActionAllow {
			dec.Action = event.ActionNotify
		}
	}
	return dec, err
}

// recallPrompt recalls unseen active notes ranked by the prompt's keywords and repo, plus graph neighbors.
func (h *handler) recallPrompt(ctx context.Context, in event.HookInput, repo string) (dec event.HookDecision, err error) {
	store, err := h.openRead()
	if err != nil || store == nil {
		return allow(), err
	}
	defer closeStore(store, &err)
	res, err := h.promptCandidates(ctx, store, in, repo)
	if err != nil || len(res.Hits) == 0 {
		return allow(), err
	}
	win := windowID(in)
	res.Hits = capHits(h.screenPrompt(ctx, store, in, h.unseen(win, res.Hits)), h.opts.Limit)
	return h.offer(win, "memory-recall", res, h.opts.MaxBytes)
}

// promptCandidates is the prompt's keyword recall narrowed to direct matches and their relevant neighbors.
func (h *handler) promptCandidates(
	ctx context.Context, store *bank.Store, in event.HookInput, repo string,
) (memo.RecallResult, error) {
	words := bank.Keywords(in.TypedPrompt())
	if len(words) == 0 {
		return memo.RecallResult{}, nil
	}
	req := memo.RecallRequest{Query: strings.Join(words, " "), Repo: repo, Limit: h.opts.Limit + 2}
	res, err := h.recall(ctx, store, req)
	if err != nil {
		return memo.RecallResult{}, err
	}
	res.Hits = selectPromptHits(res.Hits, words)
	return res, nil
}

// onTool injects notes linked to a repo file the tool reads or edits, each note once per session.
func (h *handler) onTool(ctx context.Context, in event.HookInput) (dec event.HookDecision, err error) {
	if !in.IsRead() && !in.IsWrite() {
		return allow(), nil
	}
	root, repo := repoOf(in.CWD)
	rel, ok := relUnder(root, toolPath(in))
	if !ok {
		return allow(), nil
	}
	store, err := h.openRead()
	if err != nil || store == nil {
		return allow(), err
	}
	defer closeStore(store, &err)
	req := memo.RecallRequest{
		Repo: repo, ActivePaths: []string{rel}, Limit: h.opts.Limit * 2,
		Weights: memo.RecallWeights{Scope: -1, Recency: -1},
	}
	res, err := h.recall(ctx, store, req)
	if err != nil {
		return allow(), err
	}
	win := windowID(in)
	res.Hits = capHits(h.unseen(win, linked(res.Hits)), h.opts.Limit)
	if len(res.Hits) == 0 {
		return allow(), nil
	}
	return h.offer(win, "memory-code", res, h.opts.MaxBytes)
}

// onSubagent gives a starting subagent a short repo-scoped recall keyed by its prompt and agent name.
func (h *handler) onSubagent(ctx context.Context, in event.HookInput) (dec event.HookDecision, err error) {
	if len(subagents.BriefText(in.Prompt).Brief().Recall) > 0 {
		return allow(), nil
	}
	_, repo := repoOf(in.CWD)
	words := bank.Keywords(in.Prompt + " " + in.AgentName)
	if repo == "" && len(words) == 0 {
		return allow(), nil
	}
	store, err := h.openRead()
	if err != nil || store == nil {
		return allow(), err
	}
	defer closeStore(store, &err)
	req := memo.RecallRequest{
		Query: strings.Join(words, " "), Repo: repo, Limit: subagentLimit,
		Weights: memo.RecallWeights{Semantic: -1},
	}
	res, err := h.recall(ctx, store, req)
	if err != nil {
		return allow(), err
	}
	hits := res.Hits
	if len(words) > 0 {
		hits = selectPromptHits(hits, words)
	}
	if len(words) > 0 && len(hits) == 0 {
		if semRes, semErr := h.recall(ctx, store, memo.RecallRequest{Query: req.Query, Repo: repo, Limit: subagentLimit}); semErr == nil {
			res, hits = semRes, selectPromptHits(semRes.Hits, words)
		}
	}
	if len(hits) == 0 {
		return allow(), nil
	}
	win := windowID(in)
	candidates := h.unseen(win, hits)
	res.Hits = filterPromptHits(ctx, h.opts.Jev, in.Prompt, in.CWD, candidates)
	return h.offer(win, "memory-recall", res, subagentBytes)
}

// selectPromptHits keeps active direct matches, then up to maxPromptNeighbors 1-hop neighbors when one exists.
func selectPromptHits(hits []memo.RecallHit, words []string) []memo.RecallHit {
	var direct, neighbors []memo.RecallHit
	for _, hit := range hits {
		if strings.HasPrefix(hit.Path, "archive/") {
			continue
		}
		switch {
		case hit.Relevant(words):
			direct = append(direct, hit)
		case hit.GraphScore > 0 && len(hit.MatchedLinks) > 0:
			neighbors = append(neighbors, hit)
		}
	}
	if len(direct) == 0 {
		return nil
	}
	return append(direct, capHits(neighbors, maxPromptNeighbors)...)
}

func capHits(hits []memo.RecallHit, limit int) []memo.RecallHit {
	if limit > 0 && len(hits) > limit {
		return hits[:limit]
	}
	return hits
}

// offer records only pointers that fit the rendered block, so unseen notes remain eligible next time.
func (h *handler) offer(session, tag string, res memo.RecallResult, budget int) (event.HookDecision, error) {
	res.Notes = nil
	text, shown := h.render(tag, res, budget)
	if len(shown) == 0 {
		return allow(), nil
	}
	dec := withContext(text)
	dec.Items = make([]string, len(shown))
	for i, hit := range shown {
		dec.Items[i] = hit.Path
	}
	return dec, h.markSeen(session, shown)
}

// recall runs one read-only query, enriching with in-process semroute hits when available.
func (h *handler) recall(ctx context.Context, store *bank.Store, req memo.RecallRequest) (memo.RecallResult, error) {
	if strings.TrimSpace(req.Query) != "" && len(req.SemanticHits) == 0 && req.Weights.Effective().Semantic > 0 {
		store.SetSemroute(h.semanticTable())
		if semHits, _ := store.SemanticRank(ctx, req.Query, req.Repo, max(req.Limit+2, 6), 0.52); len(semHits) > 0 {
			req.SemanticHits = semHits
		}
	}
	return store.Recall(ctx, req)
}

// orderSemanticCandidates brings the semantically closest hits first so Jev's 3-hit batch screens the best candidates.
func orderSemanticCandidates(tbl *semroute.Table, prompt string, hits []memo.RecallHit) []memo.RecallHit {
	if tbl == nil || len(hits) <= 1 || strings.TrimSpace(prompt) == "" {
		return hits
	}
	q := tbl.Embed(prompt)
	if q == nil {
		return hits
	}
	byPath := make(map[string]memo.RecallHit, len(hits))
	routes := make([]semroute.Route, 0, len(hits))
	for _, hit := range hits {
		byPath[hit.Path] = hit
		routes = append(routes, semroute.Route{Key: hit.Path, Vec: tbl.Embed(hit.Name + " " + hit.Description + " " + hit.Section)})
	}
	ranked := semroute.Rank(q, routes)
	out := make([]memo.RecallHit, 0, len(ranked))
	for _, sc := range ranked {
		out = append(out, byPath[sc.Key])
	}
	return out
}

// linked keeps the hits that cite the touched code or link directly from a cited note.
func linked(hits []memo.RecallHit) []memo.RecallHit {
	var out []memo.RecallHit
	for _, hit := range hits {
		if len(hit.MatchedLinks) > 0 {
			out = append(out, hit)
		}
	}
	return out
}

// render formats hits inside a tag, stopping before the block exceeds budget bytes, and returns the included hits.
func (h *handler) render(tag string, res memo.RecallResult, budget int) (string, []memo.RecallHit) {
	open, end := "<"+tag+">\n", "Read a note at its path; more: `claude-code memory recall <terms>`\n</"+tag+">"
	var b strings.Builder
	b.Grow(min(budget, 2048))
	b.WriteString(open)
	shown := make([]memo.RecallHit, 0, len(res.Hits))
	for _, hit := range res.Hits {
		line := h.hitLine(hit)
		if b.Len()+len(line)+len(end) > budget {
			break
		}
		b.WriteString(line)
		shown = append(shown, hit)
	}
	if len(shown) == 0 {
		return "", nil
	}
	for _, note := range res.Notes {
		if line := "- " + note + "\n"; b.Len()+len(line)+len(end) <= budget {
			b.WriteString(line)
		}
	}
	b.WriteString(end)
	return b.String(), shown
}

// hitLine is one concise pointer: name, path (+ matched line span), section, truncated description, and minimal tags.
func (h *handler) hitLine(hit memo.RecallHit) string {
	var b strings.Builder
	b.Grow(len(h.opts.MemoryDir) + len(hit.Path) + len(hit.Name) + 200)
	b.WriteString("- ")
	b.WriteString(hit.Name)
	b.WriteString(" · ")
	b.WriteString(filepath.Join(h.opts.MemoryDir, filepath.FromSlash(hit.Path)))
	if hit.StartLine > 0 && hit.EndLine >= hit.StartLine {
		b.WriteString("#L")
		b.WriteString(strconv.Itoa(hit.StartLine))
		b.WriteString("-L")
		b.WriteString(strconv.Itoa(hit.EndLine))
	}
	if hit.Section != "" {
		b.WriteString(" [§ ")
		b.WriteString(textx.Truncate(strings.Join(strings.Fields(hit.Section), " "), 40))
		b.WriteByte(']')
	}
	if hit.Description != "" {
		b.WriteString(" — ")
		b.WriteString(textx.Truncate(strings.Join(strings.Fields(hit.Description), " "), 140))
	}
	if hit.Size > 4096 {
		b.WriteString(" [ctx_search]")
	}
	if hit.LexScore == 0 && hit.GraphScore > 0 {
		b.WriteString(" [linked]")
	}
	if hit.Stale {
		b.WriteString(" [stale]")
	}
	b.WriteByte('\n')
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

// windowID isolates subagent recall-seen state from the parent session while keeping host sessions keyed by SessionID.
func windowID(in event.HookInput) string {
	sid := strings.TrimSpace(in.SessionID)
	if agent := strings.TrimSpace(in.AgentID); sid != "" && agent != "" {
		return sid + "-agent-" + agent
	}
	return sid
}

// safeName maps a session id to a file name; ids with other characters, or overlong ones, fall back to a hash.
func safeName(id string) string {
	if len(id) <= 128 && safeID.MatchString(id) {
		return id
	}
	return fsx.SHA256Bytes([]byte(id))[:32]
}
