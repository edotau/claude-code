package docsweep

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// FilterAndWriteReport validates candidates against live code/graph, writes a [TAG] report, and reindexes memory.
func FilterAndWriteReport(ctx context.Context, q graph.Querier, in ReportIn) (ReportOut, error) {
	out := ReportOut{TagsUsed: []string{}}
	if in.EarlyDone && len(in.Candidates) == 0 && len(in.WorkerItems) == 0 {
		return out, nil
	}
	root := cmp.Or(strings.TrimSpace(in.WorktreeDir), paths.RepoRootOrDir(in.Root))
	memDir, dbPath := resolveMemoryPaths(in.BankDir, in.DBPath)
	all := collectCandidates(in.Candidates, in.WorkerItems)
	out.TotalCandidates = len(all)
	retained, tags := filterCandidates(ctx, q, root, memDir, dbPath, in.CustomTag, all, &out)
	out.RetainedCount = len(retained)
	out.TagsUsed = tags
	if in.DryRun || len(retained) == 0 {
		return out, nil
	}
	path, err := writeTaggedReport(root, memDir, in.Slug, in.CustomTag, retained, tags)
	if err != nil {
		return out, err
	}
	out.ReportPath = path
	out.Indexed = reindexMemoryBank(ctx, memDir, dbPath)
	return out, nil
}

func resolveMemoryPaths(bankDir, dbPath string) (string, string) {
	defDir, defDB := bank.DefaultPaths()
	return cmp.Or(strings.TrimSpace(bankDir), defDir), cmp.Or(strings.TrimSpace(dbPath), defDB)
}

func collectCandidates(direct []DocCandidate, workerItems []any) []DocCandidate {
	out := append([]DocCandidate(nil), direct...)
	for _, item := range workerItems {
		raw, err := json.Marshal(item)
		if err != nil {
			continue
		}
		var wrapped struct {
			Candidates []DocCandidate `json:"candidates"`
		}
		if json.Unmarshal(raw, &wrapped) == nil && len(wrapped.Candidates) > 0 {
			out = append(out, wrapped.Candidates...)
		}
	}
	return out
}

func filterCandidates(
	ctx context.Context, q graph.Querier, root, memDir, dbPath, customTag string,
	all []DocCandidate, out *ReportOut,
) ([]DocCandidate, []string) {
	seenBatch := map[string]bool{}
	tagSet := map[string]bool{}
	var retained []DocCandidate
	for _, cand := range all {
		disp := strings.ToLower(strings.TrimSpace(cand.Disposition))
		cand.Claim = strings.TrimSpace(cand.Claim)
		if cand.Claim == "" || disp == "drop_trivial" {
			out.DroppedTrivial++
			continue
		}
		if disp == "drop_stale" || strings.EqualFold(strings.TrimSpace(cand.Tag), "[STALE]") {
			out.DroppedStale++
			continue
		}
		if !candidateStillValid(ctx, q, root, cand) {
			out.DroppedStale++
			continue
		}
		cand.Tag = normalizeDocTag(cand.Tag)
		key := strings.ToLower(cand.Symbol + "\x00" + cand.Claim)
		if seenBatch[key] || isDuplicateInBank(ctx, memDir, dbPath, cand) {
			out.Deduplicated++
			continue
		}
		seenBatch[key] = true
		tagSet[cand.Tag] = true
		if custom := normalizeCustomTag(customTag); custom != "" {
			tagSet[custom] = true
		}
		retained = append(retained, cand)
	}
	tags := make([]string, 0, len(tagSet))
	for t := range tagSet {
		tags = append(tags, t)
	}
	sort.Strings(tags)
	return retained, tags
}

func candidateStillValid(ctx context.Context, q graph.Querier, root string, cand DocCandidate) bool {
	if strings.TrimSpace(cand.File) == "" {
		return false
	}
	abs := cand.File
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(root, filepath.FromSlash(cand.File))
	}
	raw, err := os.ReadFile(abs)
	if err != nil {
		return false
	}
	sym := strings.TrimSpace(cand.Symbol)
	if sym == "" || strings.HasPrefix(sym, "file:") || strings.HasPrefix(sym, "pkg:") {
		return true
	}
	if short := symbolIdent(sym); short != "" && strings.Contains(string(raw), short) {
		return true
	}
	if q != nil && strings.HasPrefix(sym, "sym:") {
		res, err := q.Query(ctx, graph.Query{Op: graph.OpSlice, Root: root, Targets: []string{sym}}.Normalized())
		if err == nil && len(res.Unresolved) == 0 && len(res.Slices) > 0 {
			return true
		}
	}
	return false
}

func symbolIdent(sym string) string {
	trimmed := strings.TrimPrefix(sym, "sym:")
	if i := strings.LastIndexByte(trimmed, '.'); i >= 0 && i+1 < len(trimmed) {
		return trimmed[i+1:]
	}
	return trimmed
}

func normalizeDocTag(raw string) string {
	cleaned := strings.ToUpper(strings.Trim(strings.TrimSpace(raw), "[]"))
	switch cleaned {
	case "GOTCHA", "INVARIANT", "WHY", "EDGE_CASE", "PERF", "SECURITY", "TODO", "NOTE":
		return "[" + cleaned + "]"
	default:
		if cleaned == "" {
			return "[NOTE]"
		}
		return "[" + cleaned + "]"
	}
}

func normalizeCustomTag(raw string) string {
	cleaned := strings.ToUpper(strings.Trim(strings.TrimSpace(raw), "[]"))
	if cleaned == "" {
		return ""
	}
	return "[" + cleaned + "]"
}

func isDuplicateInBank(ctx context.Context, memDir, dbPath string, cand DocCandidate) bool {
	if memDir == "" || dbPath == "" {
		return false
	}
	store, err := bank.OpenReadOnlyContext(ctx, memDir, dbPath)
	if err != nil {
		return false
	}
	defer func() { _ = store.Close() }()
	res, err := store.Recall(ctx, memo.RecallRequest{Query: cand.Claim, Limit: 5})
	if err != nil {
		return false
	}
	needle := strings.ToLower(cand.Claim)
	for _, h := range res.Hits {
		if strings.Contains(strings.ToLower(h.Snippet), needle) {
			return true
		}
	}
	return false
}

func writeTaggedReport(root, memDir, slug, customTag string, items []DocCandidate, tags []string) (string, error) {
	date := time.Now().UTC().Format("2006-01-02")
	cleanSlug := sanitizeSliceKey(cmp.Or(slug, "sweep"))
	name := fmt.Sprintf("doc-sweep-%s-%s", cleanSlug, date)
	repoName := filepath.Base(root)
	keywords := make([]string, 0, len(tags)+1)
	keywords = append(keywords, "doc-sweep")
	for _, t := range tags {
		keywords = append(keywords, strings.ToLower(strings.Trim(t, "[]")))
	}
	about := uniqueCodeRefs(items)
	var b strings.Builder
	writeReportFrontmatter(&b, name, repoName, len(items), keywords, about)
	fmt.Fprintf(&b, "\n# Doc-Sweep Report: %s (%s)\n\n", cleanSlug, date)
	prefix := normalizeCustomTag(customTag)
	for _, item := range items {
		tagLabel := item.Tag
		if prefix != "" && prefix != item.Tag {
			tagLabel = prefix + " " + item.Tag
		}
		ref := cmp.Or(item.Symbol, "file:"+item.File)
		line := fmt.Sprintf("- **%s** `%s` (`%s`) — %s", tagLabel, ref, item.File, item.Claim)
		if ev := strings.TrimSpace(item.Evidence); ev != "" {
			line += fmt.Sprintf(" *(verified: %s)*", ev)
		}
		b.WriteString(line + "\n")
	}
	dest := filepath.Join(memDir, "reports", fmt.Sprintf("%s-doc-sweep-%s.md", date, cleanSlug))
	if err := fsx.WriteAtomic(dest, []byte(b.String()), 0o644); err != nil {
		return "", err
	}
	return dest, nil
}

func writeReportFrontmatter(b *strings.Builder, name, repo string, count int, keywords, about []string) {
	b.WriteString("---\n")
	fmt.Fprintf(b, "name: %s\n", name)
	fmt.Fprintf(b, "description: Validated doc-sweep entries (%d retained) extracted from cleaned code comments\n", count)
	b.WriteString("metadata:\n  schema: 1\n  type: report\n")
	fmt.Fprintf(b, "  repo: %s\n", repo)
	if len(keywords) > 0 {
		b.WriteString("  keywords:\n")
		for _, k := range keywords {
			fmt.Fprintf(b, "    - %s\n", k)
		}
	}
	if len(about) > 0 {
		b.WriteString("  about:\n")
		for _, ref := range about {
			fmt.Fprintf(b, "    - %s\n", ref)
		}
	}
	b.WriteString("---\n")
}

func uniqueCodeRefs(items []DocCandidate) []string {
	seen := map[string]bool{}
	for _, it := range items {
		if it.Symbol != "" {
			seen[it.Symbol] = true
		}
		if it.File != "" {
			seen["file:"+filepath.ToSlash(it.File)] = true
		}
	}
	out := make([]string, 0, len(seen))
	for ref := range seen {
		out = append(out, ref)
	}
	sort.Strings(out)
	return out
}

func reindexMemoryBank(ctx context.Context, memDir, dbPath string) bool {
	store, err := bank.Open(ctx, memDir, dbPath)
	if err != nil {
		return false
	}
	defer func() { _ = store.Close() }()
	if _, err := store.Reindex(ctx); err != nil {
		return false
	}
	_, err = store.WriteIndex(ctx, bank.DefaultIndexRows)
	return err == nil
}
