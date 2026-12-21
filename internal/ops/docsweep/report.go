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
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// FilterAndWriteReport validates candidates against live code/graph, writes a [TAG] report, and reindexes memory.
func FilterAndWriteReport(ctx context.Context, q graph.Querier, in ReportIn) (ReportOut, error) {
	out := ReportOut{TagsUsed: []string{}}
	if in.EarlyDone && len(in.Candidates) == 0 && len(in.SubtreeIndex) == 0 && len(in.WorkerItems) == 0 {
		return out, nil
	}
	root := cmp.Or(strings.TrimSpace(in.WorktreeDir), paths.RepoRootOrDir(in.Root))
	memDir, dbPath := resolveMemoryPaths(in.BankDir, in.DBPath)
	all, subtreeCount := collectCandidatesAndSubtrees(in.Candidates, in.SubtreeIndex, in.WorkerItems)
	out.SubtreeEntries = subtreeCount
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

func collectCandidatesAndSubtrees(
	direct []DocCandidate, directSubtrees []subagents.SubtreeEntry, workerItems []any,
) ([]DocCandidate, int) {
	out := append([]DocCandidate(nil), direct...)
	subtrees := append([]subagents.SubtreeEntry(nil), directSubtrees...)
	for _, item := range workerItems {
		raw, err := json.Marshal(item)
		if err != nil {
			continue
		}
		var wrapped struct {
			Candidates   json.RawMessage `json:"candidates"`
			SubtreeIndex json.RawMessage `json:"subtree_index"`
		}
		if json.Unmarshal(raw, &wrapped) != nil {
			continue
		}
		var cands []DocCandidate
		if json.Unmarshal(wrapped.Candidates, &cands) == nil {
			out = append(out, cands...)
		}
		var entries []subagents.SubtreeEntry
		if json.Unmarshal(wrapped.SubtreeIndex, &entries) == nil {
			subtrees = append(subtrees, entries...)
		}
	}
	for _, entry := range subtrees {
		out = append(out, subtreeEntryCandidates(entry)...)
	}
	return out, len(subtrees)
}

func subtreeEntryCandidates(entry subagents.SubtreeEntry) []DocCandidate {
	var out []DocCandidate
	for _, bullet := range entry.Invariants {
		if cand, ok := candidateFromSubtreeBullet(entry, "[INVARIANT]", bullet); ok {
			out = append(out, cand)
		}
	}
	for _, bullet := range entry.SideEffects {
		if cand, ok := candidateFromSubtreeBullet(entry, "[SIDE_EFFECT]", bullet); ok {
			out = append(out, cand)
		}
	}
	return out
}

func candidateFromSubtreeBullet(entry subagents.SubtreeEntry, tag, bullet string) (DocCandidate, bool) {
	trimmed := strings.TrimSpace(bullet)
	if trimmed == "" || strings.EqualFold(trimmed, "none") {
		return DocCandidate{}, false
	}
	file, symbol, claim := parseSubtreeCitation(entry, trimmed)
	if claim == "" {
		return DocCandidate{}, false
	}
	return DocCandidate{
		Symbol:      symbol,
		File:        file,
		Tag:         tag,
		Claim:       claim,
		Disposition: "retain",
		Evidence:    strings.TrimSpace("subtree_index " + entry.Path),
	}, true
}

func parseSubtreeCitation(entry subagents.SubtreeEntry, bullet string) (string, string, string) {
	if strings.HasPrefix(bullet, "[") {
		if closeIdx := strings.IndexByte(bullet, ']'); closeIdx > 1 {
			ref := bullet[1:closeIdx]
			rest := strings.TrimSpace(bullet[closeIdx+1:])
			if filePart, symPart, ok := strings.Cut(ref, ":"); ok {
				return resolveSubtreeRef(entry, filePart, symPart, rest)
			}
		}
	}
	file := strings.TrimSpace(entry.Path)
	if len(entry.KeyFiles) > 0 && strings.TrimSpace(entry.KeyFiles[0]) != "" {
		file = strings.TrimSpace(entry.KeyFiles[0])
	}
	symbol := ""
	if p := filepath.ToSlash(strings.TrimSpace(entry.Path)); p != "" {
		symbol = "pkg:" + p
	}
	return filepath.ToSlash(file), symbol, bullet
}

func resolveSubtreeRef(entry subagents.SubtreeEntry, filePart, symPart, rest string) (string, string, string) {
	file := filepath.ToSlash(strings.TrimSpace(filePart))
	entryPath := filepath.ToSlash(strings.TrimSpace(entry.Path))
	if !strings.Contains(file, "/") && entryPath != "" && !strings.HasSuffix(entryPath, ".go") {
		file = filepath.ToSlash(filepath.Join(entryPath, file))
	}
	sym := strings.TrimSpace(symPart)
	symbol := ""
	if sym != "" {
		pkgDir := filepath.ToSlash(filepath.Dir(file))
		if pkgDir == "." || pkgDir == "" {
			symbol = "sym:" + sym
		} else {
			symbol = "sym:" + pkgDir + "." + sym
		}
	}
	claim := cmp.Or(rest, strings.TrimSpace(entry.Summary))
	return file, symbol, claim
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
	case "GOTCHA", "INVARIANT", "SIDE_EFFECT", "WHY", "EDGE_CASE", "PERF", "SECURITY", "TODO", "NOTE":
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
	repoName := paths.RepoName(root)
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
		if ref := qualifyDocSymbol(it.File, it.Symbol); ref != "" {
			seen[ref] = true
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

func qualifyDocSymbol(file, sym string) string {
	sym = strings.TrimSpace(sym)
	if sym == "" {
		return ""
	}
	if strings.HasPrefix(sym, "sym:") || strings.HasPrefix(sym, "pkg:") || strings.HasPrefix(sym, "file:") {
		return sym
	}
	dir := filepath.ToSlash(filepath.Dir(strings.TrimSpace(file)))
	if dir == "." || dir == "" || dir == "/" {
		return ""
	}
	return "sym:" + dir + "." + sym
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
