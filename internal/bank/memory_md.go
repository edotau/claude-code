package bank

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/textx"
)

// Index limits: maxIndexBytes keeps MEMORY.md under the 24.4 KB host load limit, hostIndexBytes is the folded target.
const (
	globalTitle      = "Global"
	maxIndexReports  = 5
	maxIndexBytes    = 24000
	hostIndexBytes   = 12000
	HostIndexLineCap = 200
)

// indexDescCaps are the description widths tried widest first until the rendered index fits maxIndexBytes.
var indexDescCaps = []int{160, 120, 100, 90, 80, 70, 60, 50, 40}

// Index builds the pointer index of live notes: Global for no repo or project, then one per repo or project.
func (s *Store) Index(ctx context.Context) (memo.NoteIndex, error) {
	noteGraph, err := s.loadNoteGraph(ctx)
	if err != nil {
		return memo.NoteIndex{}, err
	}
	reposByDoc, projsByDoc, err := s.loadIndexScopes(ctx)
	if err != nil {
		return memo.NoteIndex{}, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT d.path, d.name, d.description, d.type
		FROM docs d WHERE d.kind <> 'record' AND d.path NOT LIKE 'archive/%' AND d.description NOT LIKE 'SUPERSEDED%'
		ORDER BY d.pinned DESC,
		  (d.path LIKE 'codegraph/%') DESC,
		  (d.type IN ('feedback','principle') OR d.path LIKE 'feedback/%' OR d.path LIKE 'principles/%') DESC,
		  (d.type = 'report' OR d.path LIKE 'reports/%') ASC,
		  d.mod_ns DESC, d.path`)
	if err != nil {
		return memo.NoteIndex{}, fmt.Errorf("bank: read index rows: %w", err)
	}
	defer func() { _ = rows.Close() }()
	sections := map[string]*memo.IndexSection{}
	reportCounts := map[string]int{}
	for rows.Next() {
		var row memo.IndexRow
		var typ string
		if err := rows.Scan(&row.Path, &row.Name, &row.Description, &typ); err != nil {
			return memo.NoteIndex{}, err
		}
		row.Description = oneLine(row.Description)
		row.Type = memo.NoteType(typ)
		row.Links = noteGraph[row.Path]
		placeIndexRow(sections, reportCounts, row, reposByDoc[row.Path], projsByDoc[row.Path])
	}
	return memo.NoteIndex{GeneratedAt: s.now().UTC(), Sections: orderSections(sections)}, rows.Err()
}

// loadIndexScopes fetches repo and project scopes in one indexed pass, replacing two correlated subqueries per doc.
func (s *Store) loadIndexScopes(ctx context.Context) (repos, projects map[string][]string, err error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT doc, scope_kind, scope_val FROM doc_scopes WHERE scope_kind IN ('repo', 'project')`)
	if err != nil {
		return nil, nil, fmt.Errorf("bank: read index scopes: %w", err)
	}
	defer func() { _ = rows.Close() }()
	repos, projects = map[string][]string{}, map[string][]string{}
	for rows.Next() {
		var doc, kind, val string
		if err := rows.Scan(&doc, &kind, &val); err != nil {
			return nil, nil, err
		}
		if kind == "repo" {
			repos[doc] = append(repos[doc], val)
		} else {
			projects[doc] = append(projects[doc], val)
		}
	}
	return repos, projects, rows.Err()
}

func isReportRow(row memo.IndexRow) bool {
	return row.Type == memo.NoteReport || strings.HasPrefix(row.Path, "reports/")
}

func placeIndexRow(
	sections map[string]*memo.IndexSection, reportCounts map[string]int,
	row memo.IndexRow, repos, projects []string,
) {
	isRep := isReportRow(row)
	add := func(title string, kind memo.ScopeKind, r memo.IndexRow) {
		if isRep {
			if reportCounts[title] >= maxIndexReports {
				return
			}
			reportCounts[title]++
		}
		sec := sections[title]
		if sec == nil {
			sec = &memo.IndexSection{Title: title, ScopeKind: kind}
			if kind != memo.ScopeGlobal {
				sec.ScopeValue = title
			}
			sections[title] = sec
		}
		sec.Rows = append(sec.Rows, r)
	}
	switch {
	case len(repos) > 0:
		for _, r := range repos {
			row.Repo = r
			add(r, memo.ScopeRepo, row)
		}
	case len(projects) > 0:
		for _, p := range projects {
			row.Project = p
			add(p, memo.ScopeProject, row)
		}
	default:
		add(globalTitle, memo.ScopeGlobal, row)
	}
}

// orderSections puts Global first and the rest by title.
func orderSections(sections map[string]*memo.IndexSection) []memo.IndexSection {
	out := make([]memo.IndexSection, 0, len(sections))
	for _, sec := range sections {
		out = append(out, *sec)
	}
	slices.SortFunc(out, func(a, b memo.IndexSection) int {
		if (a.Title == globalTitle) != (b.Title == globalTitle) {
			if a.Title == globalTitle {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Title, b.Title)
	})
	return out
}

// RenderIndex writes the index as Markdown; maxRows > 0 keeps each section's newest pinned rows and counts the rest.
func RenderIndex(idx memo.NoteIndex, maxRows int) string {
	return fitIndex(idx, maxRows, 0, false)
}

// RenderHostIndex renders the folded MEMORY.md form that WriteIndex persists for the host's 200-line loader.
func RenderHostIndex(idx memo.NoteIndex, maxRows int) string {
	return fitIndex(idx, maxRows, 0, true)
}

// fitIndex renders with the widest description cap that fits maxIndexBytes; fold makes non-Global sections one line.
func fitIndex(idx memo.NoteIndex, maxRows, sizeHint int, fold bool) string {
	return fitIndexLimit(idx, maxRows, sizeHint, fold, 0)
}

func fitIndexLimit(idx memo.NoteIndex, maxRows, sizeHint int, fold bool, budget int) string {
	limit := maxIndexBytes
	if fold {
		limit = hostIndexBytes
	}
	if budget > 0 && budget < limit {
		limit = budget
	}
	var b strings.Builder
	growHint := max(sizeHint, 4096)
	for _, descCap := range indexDescCaps {
		b.Reset()
		b.Grow(growHint)
		renderIndex(&b, idx, maxRows, 0, descCap, fold)
		if b.Len() <= limit && (!fold || strings.Count(b.String(), "\n") <= HostIndexLineCap) {
			return b.String()
		}
	}
	if !fold {
		return b.String()
	}
	minDesc := indexDescCaps[len(indexDescCaps)-1]
	for keep := globalKeepStart(idx, limit, b.Len()); keep >= 1; keep-- {
		b.Reset()
		b.Grow(growHint)
		renderIndex(&b, idx, maxRows, keep, minDesc, fold)
		if b.Len() <= limit {
			break
		}
	}
	return boundHostIndex(b.String(), limit, HostIndexLineCap)
}

// boundHostIndex drops complete trailing lines when shrinking Global alone cannot fit the host budget.
func boundHostIndex(text string, budget, lines int) string {
	if len(text) <= budget && strings.Count(text, "\n") <= lines {
		return text
	}
	const footer = "- More: `claude-code memory recall <terms>`\n"
	if lines < 2 || budget < len("# Memory\n")+len(footer) {
		return "# Memory\n"
	}
	end := 0
	for line := range strings.SplitAfterSeq(text, "\n") {
		if lines <= 1 || end+len(line)+len(footer) > budget {
			break
		}
		end += len(line)
		lines--
	}
	return text[:end] + footer
}

func globalKeepStart(idx memo.NoteIndex, limit, curLen int) int {
	for _, sec := range idx.Sections {
		if sec.Title == globalTitle && len(sec.Rows) > 1 && curLen > 0 {
			est := len(sec.Rows)*limit/curLen + 2
			return min(len(sec.Rows)-1, max(1, est))
		}
	}
	return 0
}

// renderIndex accepts a sized builder so repeated writes can reuse the previous output size estimate.
func renderIndex(b *strings.Builder, idx memo.NoteIndex, maxRows, globalCap, descCap int, fold bool) {
	total, nonGlobal := 0, 0
	for _, sec := range idx.Sections {
		if !fold || sec.Title == globalTitle {
			total += len(sec.Rows)
		} else {
			nonGlobal++
		}
	}
	b.WriteString("# Memory\n")
	for _, sec := range idx.Sections {
		b.WriteString("\n## ")
		b.WriteString(sec.Title)
		b.WriteString("\n\n")
		if fold && sec.Title != globalTitle {
			fmt.Fprintf(b, "- %d notes: listed at session start in %s; `claude-code memory recall <terms>`\n",
				len(sec.Rows), sec.Title)
			continue
		}
		keep := len(sec.Rows)
		if maxRows > 0 && total > maxRows {
			keep = max(1, len(sec.Rows)*maxRows/total)
		}
		if fold && sec.Title == globalTitle {
			if capRows := max(1, HostIndexLineCap-5-4*nonGlobal); keep > capRows {
				keep = capRows
			}
			if globalCap > 0 && keep > globalCap {
				keep = globalCap
			}
		}
		renderSectionRows(b, sec.Rows, keep, descCap, !fold)
	}
}

// renderSectionRows writes the first keep rows and a count line for the rest; links adds each row's linked notes.
func renderSectionRows(b *strings.Builder, rows []memo.IndexRow, keep, descCap int, links bool) {
	for _, row := range rows[:keep] {
		renderIndexRow(b, row, descCap, links)
	}
	if left := len(rows) - keep; left > 0 {
		fmt.Fprintf(b, "- %d more: `claude-code memory recall <terms>`\n", left)
	}
}

// RepoIndex renders one section's rows within budget bytes for a session start; "" when the section is missing.
func RepoIndex(idx memo.NoteIndex, title string, budget int) string {
	for _, sec := range idx.Sections {
		if sec.Title != title || title == globalTitle {
			continue
		}
		var b strings.Builder
		render := func(keep, descCap int) bool {
			b.Reset()
			b.WriteString("## ")
			b.WriteString(title)
			b.WriteString("\n\n")
			renderSectionRows(&b, sec.Rows, keep, descCap, true)
			return b.Len() <= budget
		}
		for _, descCap := range indexDescCaps {
			if render(len(sec.Rows), descCap) {
				return b.String()
			}
		}
		for keep := range slices.Backward(sec.Rows) {
			if render(keep, indexDescCaps[len(indexDescCaps)-1]) {
				return b.String()
			}
		}
		return ""
	}
	return ""
}

// renderIndexRow avoids format argument allocations for the common pointer rows.
func renderIndexRow(b *strings.Builder, row memo.IndexRow, descCap int, links bool) {
	b.WriteString("- [")
	b.WriteString(row.Name)
	b.WriteString("](")
	b.WriteString(row.Path)
	b.WriteByte(')')
	if row.Description != "" {
		b.WriteString(" — ")
		b.WriteString(textx.Truncate(oneLine(row.Description), descCap))
	}
	if links && len(row.Links) > 0 {
		b.WriteString(" → ")
		for i, link := range row.Links {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(link)
		}
	}
	b.WriteByte('\n')
}

// oneLine folds a description onto one line so a pointer never spans two.
func oneLine(s string) string {
	if s == "" {
		return ""
	}
	if s[0] != ' ' && s[len(s)-1] != ' ' && !strings.ContainsAny(s, "\r\n\t") && !strings.Contains(s, "  ") {
		return s
	}
	return strings.Join(strings.Fields(s), " ")
}

// manualTailMarker separates the generated pointer index from owner-maintained text below it.
const manualTailMarker = "<!-- end of generated text -->"

// DefaultIndexRows keeps MEMORY.md under the host's 200-line cap for a memory index file.
const DefaultIndexRows = 180

// WriteIndex regenerates MEMORY.md under the bank lock; it reports a byte change and returns false if ctx ends first.
func (s *Store) WriteIndex(ctx context.Context, maxRows int) (bool, error) {
	release, err := lockBank(ctx, s.lockPath)
	if errors.Is(err, errBusy) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer release()
	return s.writeIndexHeld(ctx, maxRows)
}

// writeIndexHeld regenerates MEMORY.md while the caller holds the bank lock.
func (s *Store) writeIndexHeld(ctx context.Context, maxRows int) (bool, error) {
	idx, err := s.Index(ctx)
	if err != nil {
		return false, err
	}
	target := filepath.Join(s.dir, IndexFile)
	have, readErr := os.ReadFile(target)
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		return false, fmt.Errorf("bank: read %s: %w", target, readErr)
	}
	budget, lines := hostIndexBytes, HostIndexLineCap
	tail := ""
	if pos := strings.Index(string(have), manualTailMarker); pos >= 0 {
		tail = "\n" + string(have[pos:])
		budget -= len(tail)
		lines -= strings.Count(tail, "\n")
		if !strings.HasSuffix(tail, "\n") {
			lines--
		}
		if budget < len("# Memory\n") || lines < 1 {
			return false, fmt.Errorf("bank: manual text leaves no room for the header in %s; shorten it before reindexing", target)
		}
	}
	body := fitIndexLimit(idx, maxRows, min(len(have), budget), true, budget)
	want := boundHostIndex(body, budget, lines) + tail
	if len(want) > hostIndexBytes || strings.Count(want, "\n")+1 > HostIndexLineCap {
		if readErr == nil && string(have) == want {
			return false, nil
		}
		return false, fmt.Errorf("bank:MEMORY.md exceeds %d bytes or %d lines", hostIndexBytes, HostIndexLineCap)
	}
	if readErr == nil && string(have) == want {
		return false, nil
	}
	if err := fsx.WriteAtomicNoSync(target, []byte(want), 0o644); err != nil {
		return false, fmt.Errorf("bank: write %s: %w", target, err)
	}
	return true, nil
}
