package remember

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/textx"
)

// safeID matches session ids usable as file names unchanged.
var safeID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// A prompt recall shows at most maxPromptNeighbors linked notes and no match under promptScoreShare of the best.
const (
	maxPromptNeighbors = 2
	promptScoreShare   = 0.5
)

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

// recallPrompt recalls unseen active notes ranked by the prompt's keywords and repo; a brief's own index stands alone.
func (h *handler) recallPrompt(ctx context.Context, in event.HookInput, repo string) (dec event.HookDecision, err error) {
	win := in.WindowID()
	if carried, err := h.briefCarried(win, in.TypedPrompt()); carried {
		return allow(), err
	}
	store, err := h.openRead()
	if err != nil || store == nil {
		return allow(), err
	}
	defer closeStore(store, &err)
	res, err := h.candidates(ctx, store, in.TypedPrompt(), repo, nil)
	if err != nil || len(res.Hits) == 0 {
		return allow(), err
	}
	res.Hits = capHits(h.screenPrompt(ctx, in, h.unseen(win, res.Hits)), h.opts.Limit)
	return h.offer(win, "memory-recall", res, h.opts.MaxBytes)
}

// briefCarried reports a prompt that is a brief with a recall index, and marks its notes seen so no hook repeats them.
func (h *handler) briefCarried(session, prompt string) (bool, error) {
	refs := subagents.BriefText(prompt).Brief().Recall
	if len(refs) == 0 {
		return false, nil
	}
	var seen []memo.RecallHit
	for _, r := range refs {
		rel, err := filepath.Rel(h.opts.MemoryDir, r.Path)
		if r.Kind == subagents.RecallNote && err == nil && filepath.IsLocal(rel) {
			seen = append(seen, memo.RecallHit{Path: filepath.ToSlash(rel)})
		}
	}
	return true, h.markSeen(session, seen)
}

// candidates is the keyword and semantic recall for text, plus notes citing paths, narrowed to what the gate keeps.
func (h *handler) candidates(
	ctx context.Context, store *bank.Store, text, repo string, paths []string,
) (memo.RecallResult, error) {
	words := bank.Keywords(text)
	if len(words) == 0 && len(paths) == 0 {
		return memo.RecallResult{}, nil
	}
	req := memo.RecallRequest{
		Query: strings.Join(words, " "), Repo: repo, ActivePaths: paths, Limit: h.opts.Limit + 2,
		NoSnippet: h.opts.Jev == nil || h.opts.DetachScreen != nil,
	}
	res, err := h.recall(ctx, store, req)
	if err != nil {
		return memo.RecallResult{}, err
	}
	res.Hits = selectPromptHits(res.Hits, words)
	return res, nil
}

// BriefNotes picks the notes a brief's recall index points at: the prompt gate over its goal and its owned paths.
func BriefNotes(ctx context.Context, opts Options, goal, cwd string, owns []string, limit int) (hits []memo.RecallHit, err error) {
	opts.Jev, opts.DetachScreen = nil, nil
	h := &handler{opts: withDefaults(opts)}
	store, err := h.openRead()
	if err != nil || store == nil {
		return nil, err
	}
	defer closeStore(store, &err)
	_, repo := repoOf(cwd)
	res, err := h.candidates(ctx, store, goal, repo, owns)
	return capHits(res.Hits, limit), err
}

// EvalRecall scores each case as a new session's prompt from cwd, with no Jev screen and nothing recorded.
func EvalRecall(ctx context.Context, opts Options, cases memo.RecallCases, cwd string) (rep memo.RecallEval, err error) {
	opts.Jev, opts.DetachScreen = nil, nil
	h := &handler{opts: withDefaults(opts)}
	store, err := h.openRead()
	if err != nil {
		return rep, err
	}
	if store == nil {
		return rep, fmt.Errorf("remember: no memory database at %s", h.opts.DBPath)
	}
	defer closeStore(store, &err)
	_, repo := repoOf(cwd)
	for _, c := range cases.Cases {
		start := time.Now()
		res, err := h.candidates(ctx, store, c.Prompt, repo, nil)
		if err != nil {
			return rep, err
		}
		res.Hits, res.Notes = capHits(res.Hits, h.opts.Limit), nil
		text, shown := h.render("memory-recall", res, h.opts.MaxBytes)
		got := make([]string, len(shown))
		for i, hit := range shown {
			got[i] = hit.Path
		}
		rep.Add(c, got, len(text), time.Since(start).Microseconds())
	}
	rep.Close(cases.Floor)
	return rep, nil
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
		Repo: repo, ActivePaths: []string{rel}, Limit: h.opts.Limit * 2, NoSnippet: true,
		Weights: memo.RecallWeights{Scope: -1, Recency: -1},
	}
	res, err := h.recall(ctx, store, req)
	if err != nil {
		return allow(), err
	}
	win := in.WindowID()
	res.Hits = capHits(h.unseen(win, linked(res.Hits)), h.opts.Limit)
	if len(res.Hits) == 0 {
		return allow(), nil
	}
	return h.offer(win, "memory-code", res, h.opts.MaxBytes)
}

// onSubagent gives a starting subagent a short repo-scoped recall keyed by its prompt and agent name.
func (h *handler) onSubagent(ctx context.Context, in event.HookInput) (dec event.HookDecision, err error) {
	if carried, err := h.briefCarried(in.WindowID(), in.Prompt); carried {
		return allow(), err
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
		Query: strings.Join(words, " "), Repo: repo, Limit: subagentLimit, NoSnippet: h.opts.Jev == nil,
	}
	res, err := h.recall(ctx, store, req)
	if err != nil {
		return allow(), err
	}
	hits := res.Hits
	if len(words) > 0 {
		hits = selectPromptHits(hits, words)
	}
	if len(hits) == 0 {
		return allow(), nil
	}
	win := in.WindowID()
	candidates := h.unseen(win, hits)
	res.Hits = filterPromptHits(ctx, h.opts.Jev, in.Prompt, in.CWD, candidates)
	return h.offer(win, "memory-recall", res, subagentBytes)
}

// selectPromptHits keeps active matches near the best score, then up to maxPromptNeighbors notes they link by name.
func selectPromptHits(hits []memo.RecallHit, words []string) []memo.RecallHit {
	var direct, neighbors []memo.RecallHit
	for _, hit := range hits {
		if strings.HasPrefix(hit.Path, "archive/") {
			continue
		}
		switch {
		case hit.Relevant(words) && (len(direct) == 0 || hit.Score >= promptScoreShare*direct[0].Score):
			direct = append(direct, hit)
		case hit.Neighbor && linkedFrom(hit, direct):
			neighbors = append(neighbors, hit)
		}
	}
	if len(direct) == 0 {
		return nil
	}
	return append(direct, capHits(neighbors, maxPromptNeighbors)...)
}

// linkedFrom reports a note link between hit and one of the shown notes, by its path or name.
func linkedFrom(hit memo.RecallHit, shown []memo.RecallHit) bool {
	for _, l := range hit.MatchedLinks {
		if l.Kind != memo.LinkNote {
			continue
		}
		for _, s := range shown {
			if l.Target == s.Name || l.Target == s.Path || l.Target == strings.TrimSuffix(s.Path, ".md") {
				return true
			}
		}
	}
	return false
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

// recall runs one read-only query, with the in-process embedding table attached when the request has text.
func (h *handler) recall(ctx context.Context, store *bank.Store, req memo.RecallRequest) (memo.RecallResult, error) {
	if strings.TrimSpace(req.Query) != "" {
		store.SetSemroute(h.semanticTable())
	}
	return store.Recall(ctx, req)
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

// render formats hits inside a tag that names the bank directory once, stopping before budget bytes; it returns them.
func (h *handler) render(tag string, res memo.RecallResult, budget int) (string, []memo.RecallHit) {
	open := "<" + tag + " dir=" + strconv.Quote(h.opts.MemoryDir) + ">\n"
	end := "Paths are under dir; more: `claude-code memory recall <terms>`\n</" + tag + ">"
	var b strings.Builder
	b.Grow(min(budget, 2048))
	b.WriteString(open)
	shown := make([]memo.RecallHit, 0, len(res.Hits))
	for _, hit := range res.Hits {
		line := hitLine(hit)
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

// hitLine is one pointer: bank-relative path (+ matched line span), section, a name the path lacks, description, tags.
func hitLine(hit memo.RecallHit) string {
	var b strings.Builder
	b.Grow(len(hit.Path) + len(hit.Name) + 200)
	b.WriteString("- ")
	b.WriteString(hit.Path)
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
	if !strings.Contains(hit.Path, hit.Name) {
		b.WriteString(" · ")
		b.WriteString(hit.Name)
	}
	if hit.Description != "" {
		b.WriteString(" — ")
		b.WriteString(textx.Truncate(strings.Join(strings.Fields(hit.Description), " "), 140))
	}
	if hit.Size > 4096 {
		b.WriteString(" [ctx_search]")
	}
	if hit.Neighbor || (hit.LexScore == 0 && hit.SemanticScore == 0 && hit.GraphScore > 0) {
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

// safeName maps a session id to a file name; ids with other characters, or overlong ones, fall back to a hash.
func safeName(id string) string {
	if len(id) <= 128 && safeID.MatchString(id) {
		return id
	}
	return fsx.SHA256Bytes([]byte(id))[:32]
}
