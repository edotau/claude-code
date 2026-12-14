package bank

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/semroute"
	"github.com/edotau/claude-code/internal/platform/textx"
)

const (
	distillSchema         = 1
	reflectStateFile      = "reflect.json"
	candidatesLogFile     = "candidates.jsonl"
	nearDupCosineFloor    = 0.84
	coveredCosineFloor    = 0.86
	principleCoveredFloor = 0.80
	clusterCosineFloor    = 0.74
	minPrincipleRulings   = 3
)

// DuplicateGroup is two or more notes sharing a lowercased name or description.
type DuplicateGroup struct {
	Key   string   `json:"key"`
	Paths []string `json:"paths"`
}

// NearDuplicate is two same-scope notes with high semroute cosine similarity.
type NearDuplicate struct {
	Left   string  `json:"left"`
	Right  string  `json:"right"`
	Cosine float64 `json:"cosine"`
	Repo   string  `json:"repo,omitempty"`
}

// Nomination is a recurring feedback/report pattern nominated for a principle note or structural hook check.
type Nomination struct {
	Kind       string   `json:"kind"` // "principle" | "structural-hook"
	Slug       string   `json:"slug"`
	Title      string   `json:"title"`
	Scope      string   `json:"scope,omitempty"`
	Repo       string   `json:"repo,omitempty"`
	Category   string   `json:"category,omitempty"`
	Target     string   `json:"target"`
	Reason     string   `json:"reason"`
	Evidence   []string `json:"evidence,omitempty"`
	SubRulings int      `json:"sub_rulings,omitempty"`
	Promoted   bool     `json:"promoted,omitempty"`
}

// MeditateAuditOptions configures Store.AuditMeditate.
type MeditateAuditOptions struct {
	DryRun            bool
	Root              string
	StateDir          string
	Resolver          graph.Resolver
	PromotePrinciples bool
}

// MeditateAudit is the structured result of a full memory meditate audit pass.
type MeditateAudit struct {
	Schema            int              `json:"schema"`
	DryRun            bool             `json:"dry_run"`
	Duplicates        []DuplicateGroup `json:"duplicates"`
	NearDuplicates    []NearDuplicate  `json:"near_duplicates,omitempty"`
	Stale             []memo.StaleLink `json:"stale,omitempty"`
	StaleCount        int              `json:"stale_count"`
	IndexLines        int              `json:"index_lines"`
	IndexCap          int              `json:"index_cap"`
	Overflow          []memo.IndexRow  `json:"overflow"`
	Feedback          FeedbackAudit    `json:"feedback,omitzero"`
	Rotation          RotateReport     `json:"rotation,omitzero"`
	Nominations       []Nomination     `json:"nominations,omitempty"`
	PendingCandidates int              `json:"pending_candidates,omitempty"`
	SpillPath         string           `json:"spill_path,omitempty"`
}

// ReflectOptions configures Store.Reflect over candidates.jsonl and curated reports/.
type ReflectOptions struct {
	StateDir    string
	Root        string
	Resolver    graph.Resolver
	Apply       bool
	FromReports bool
}

// ReflectState persists reflected candidate hashes and report hashes under <StateDir>/memory/reflect.json.
type ReflectState struct {
	Schema       int               `json:"schema"`
	LastRun      string            `json:"last_run,omitempty"`
	Hashes       []string          `json:"hashes,omitempty"`
	ReportHashes map[string]string `json:"report_hashes,omitempty"`
}

// ReflectAction is one candidate or report finding routed to feedback, decisionLog, notes, or skipped.
type ReflectAction struct {
	Source     string   `json:"source"`
	Tag        string   `json:"tag"`
	Repo       string   `json:"repo,omitempty"`
	Kind       string   `json:"kind"` // feedback | decision | note | skip
	TargetPath string   `json:"target_path,omitempty"`
	Title      string   `json:"title,omitempty"`
	Summary    string   `json:"summary"`
	About      []string `json:"about,omitempty"`
	Applied    bool     `json:"applied,omitempty"`
}

// ReflectReport summarizes one reflection pass over captured learnings and reports.
type ReflectReport struct {
	Schema         int             `json:"schema"`
	DryRun         bool            `json:"dry_run"`
	CandidatesRead int             `json:"candidates_read"`
	ReportsRead    int             `json:"reports_read"`
	Skipped        int             `json:"skipped"`
	Actions        []ReflectAction `json:"actions"`
	SpillPath      string          `json:"spill_path,omitempty"`
}

type candidateRow struct {
	At      string `json:"at"`
	Event   string `json:"event"`
	Session string `json:"session_id,omitempty"`
	Repo    string `json:"repo,omitempty"`
	Tag     string `json:"tag"`
	Text    string `json:"text"`
	Hash    string `json:"hash"`
}

// PendingCandidates counts candidates.jsonl rows whose hash is not yet recorded in reflect.json.
func PendingCandidates(stateDir string) int {
	if strings.TrimSpace(stateDir) == "" {
		return 0
	}
	st := readReflectState(stateDir)
	seen := hashSet(st.Hashes)
	rows := readCandidateRows(stateDir)
	n := 0
	for _, r := range rows {
		if r.Hash != "" && !seen[r.Hash] {
			n++
		}
	}
	return n
}

// AuditMeditate runs reindex/stale (unless dry-run), exact+semantic duplicate checks, feedback audit, and nominations.
func (s *Store) AuditMeditate(ctx context.Context, opts MeditateAuditOptions) (MeditateAudit, error) {
	rep := MeditateAudit{Schema: distillSchema, DryRun: opts.DryRun, IndexCap: HostIndexLineCap}
	var err error
	if opts.DryRun {
		rep.StaleCount, err = s.StaleCount(ctx)
	} else if _, err = s.Reindex(ctx); err == nil {
		rep.Stale, err = s.MarkStale(ctx, opts.Resolver, opts.Root)
		rep.StaleCount = len(rep.Stale)
	}
	if err != nil {
		return rep, err
	}
	idx, err := s.Index(ctx)
	if err != nil {
		return rep, err
	}
	rep.IndexLines = strings.Count(RenderHostIndex(idx, DefaultIndexRows), "\n")
	rep.Duplicates = duplicateNotes(idx)
	rep.Overflow = hostOverflowRows(idx)
	if rep.Feedback, err = s.AuditFeedback(ctx); err != nil {
		return rep, err
	}
	rep.NearDuplicates = s.findNearDuplicates(idx)
	rep.Nominations, err = s.buildNominations(ctx, idx)
	if err != nil {
		return rep, err
	}
	if opts.PromotePrinciples && !opts.DryRun {
		if err := s.promotePrincipleNominations(ctx, rep.Nominations); err != nil {
			return rep, err
		}
	}
	rep.PendingCandidates = PendingCandidates(opts.StateDir)
	return rep, nil
}

func duplicateNotes(idx memo.NoteIndex) []DuplicateGroup {
	byKey := map[string][]string{}
	var order []string
	for _, sec := range idx.Sections {
		for _, row := range sec.Rows {
			for _, kv := range [][2]string{{"name", row.Name}, {"description", row.Description}} {
				value := strings.ToLower(strings.TrimSpace(kv[1]))
				k := kv[0] + ": " + value
				if value == "" || slices.Contains(byKey[k], row.Path) {
					continue
				}
				if byKey[k] == nil {
					order = append(order, k)
				}
				byKey[k] = append(byKey[k], row.Path)
			}
		}
	}
	groups := []DuplicateGroup{}
	for _, k := range order {
		if len(byKey[k]) > 1 {
			groups = append(groups, DuplicateGroup{Key: k, Paths: byKey[k]})
		}
	}
	return groups
}

// hostOverflowRows returns Global rows that exceed the folded 200-line MEMORY.md window.
func hostOverflowRows(idx memo.NoteIndex) []memo.IndexRow {
	var globalRows []memo.IndexRow
	nonGlobal := 0
	for _, sec := range idx.Sections {
		if sec.Title == globalTitle {
			globalRows = sec.Rows
		} else {
			nonGlobal++
		}
	}
	capRows := min(DefaultIndexRows, max(1, HostIndexLineCap-5-4*nonGlobal))
	if len(globalRows) <= capRows {
		return []memo.IndexRow{}
	}
	return slices.Clone(globalRows[capRows:])
}

func (s *Store) findNearDuplicates(idx memo.NoteIndex) []NearDuplicate {
	if s.sem == nil {
		return nil
	}
	type vecRow struct {
		path, repo string
		vec        []float32
	}
	var out []NearDuplicate
	for _, sec := range idx.Sections {
		var vecs []vecRow
		for _, r := range sec.Rows {
			if strings.HasPrefix(r.Path, "codegraph/") {
				continue
			}
			if v := s.sem.Embed(r.Name + " " + r.Description); v != nil {
				vecs = append(vecs, vecRow{path: r.Path, repo: r.Repo, vec: v})
			}
		}
		for i := range vecs {
			for j := i + 1; j < len(vecs); j++ {
				if cos := semroute.Cosine(vecs[i].vec, vecs[j].vec); cos >= nearDupCosineFloor {
					out = append(out, NearDuplicate{Left: vecs[i].path, Right: vecs[j].path, Cosine: cos, Repo: vecs[i].repo})
				}
			}
		}
	}
	slices.SortFunc(out, func(a, b NearDuplicate) int { return cmp.Compare(b.Cosine, a.Cosine) })
	if len(out) > 10 {
		out = out[:10]
	}
	return out
}

func (s *Store) buildNominations(ctx context.Context, idx memo.NoteIndex) ([]Nomination, error) {
	fbRecords, err := s.loadFeedbackRecords(ctx, "")
	if err != nil {
		return nil, err
	}
	existingPrinciples := s.loadPrincipleVecs(idx)
	var out []Nomination
	for _, rec := range fbRecords {
		rulings := countSubHeadings(rec.note.Body)
		if rulings < minPrincipleRulings {
			continue
		}
		if s.principleAlreadyCovered(rec.note, existingPrinciples) {
			continue
		}
		out = append(out, nominationForFeedback(rec.note, rulings))
	}
	out = append(out, s.clusterReportFeedbackNominations(fbRecords, idx, existingPrinciples)...)
	slices.SortFunc(out, func(a, b Nomination) int {
		return cmp.Or(cmp.Compare(b.SubRulings, a.SubRulings), cmp.Compare(a.Slug, b.Slug))
	})
	return out, nil
}

func (s *Store) loadPrincipleVecs(idx memo.NoteIndex) map[string][]float32 {
	out := map[string][]float32{}
	for _, sec := range idx.Sections {
		for _, r := range sec.Rows {
			if r.Type == memo.NotePrinciple || strings.HasPrefix(r.Path, "principles/") {
				if s.sem != nil {
					out[r.Path] = s.sem.Embed(r.Name + " " + r.Description)
				} else {
					out[r.Path] = nil
				}
			}
		}
	}
	return out
}

func (s *Store) principleAlreadyCovered(n memo.Note, existing map[string][]float32) bool {
	slug := strings.TrimPrefix(n.Frontmatter.Name, "feedback-")
	if _, ok := existing["principles/"+slug+".md"]; ok {
		return true
	}
	if s.sem == nil || len(existing) == 0 {
		return false
	}
	v := s.sem.Embed(n.Frontmatter.Name + " " + n.Frontmatter.Description)
	for _, ev := range existing {
		if semroute.Cosine(v, ev) >= principleCoveredFloor {
			return true
		}
	}
	return false
}

func nominationForFeedback(n memo.Note, rulings int) Nomination {
	slug := strings.TrimPrefix(n.Frontmatter.Name, "feedback-")
	if slug == "" {
		slug = n.Frontmatter.Name
	}
	kind, target, reason := "principle", "principles/"+slug+".md", fmt.Sprintf("%d grouped rulings in %s", rulings, n.Path)
	if isStructuralCandidate(n.Body) {
		kind = "structural-hook"
		target = "internal/hooks/"
		reason = fmt.Sprintf("%d rulings citing hooks/lint/checks in %s", rulings, n.Path)
	}
	scope := n.Frontmatter.Scope
	if scope == "" && n.Frontmatter.Repo == "" {
		scope = globalScope
	}
	return Nomination{
		Kind: kind, Slug: slug, Title: n.Frontmatter.Description, Scope: scope, Repo: n.Frontmatter.Repo,
		Category: string(n.Frontmatter.Category), Target: target, Reason: reason,
		Evidence: []string{n.Path}, SubRulings: rulings,
	}
}

func (s *Store) clusterReportFeedbackNominations(
	fb []feedbackRecord, idx memo.NoteIndex, existing map[string][]float32,
) []Nomination {
	if s.sem == nil {
		return nil
	}
	var reports []memo.IndexRow
	for _, sec := range idx.Sections {
		for _, r := range sec.Rows {
			if isReportRow(r) {
				reports = append(reports, r)
			}
		}
	}
	if len(reports) == 0 {
		return nil
	}
	var out []Nomination
	seen := map[string]bool{}
	for _, r := range reports {
		rv := s.sem.Embed(r.Name + " " + r.Description)
		for _, rec := range fb {
			if countSubHeadings(rec.note.Body) >= minPrincipleRulings || seen[rec.note.Path] {
				continue
			}
			fv := s.sem.Embed(rec.note.Frontmatter.Name + " " + rec.note.Frontmatter.Description)
			if cos := semroute.Cosine(rv, fv); cos >= clusterCosineFloor && !s.principleAlreadyCovered(rec.note, existing) {
				seen[rec.note.Path] = true
				nom := nominationForFeedback(rec.note, 2)
				nom.Evidence = []string{rec.note.Path, r.Path}
				nom.Reason = fmt.Sprintf("echoed in report %s (cosine %.2f)", r.Path, cos)
				out = append(out, nom)
			}
		}
	}
	return out
}

func (s *Store) promotePrincipleNominations(ctx context.Context, noms []Nomination) error {
	promoted := 0
	for i := range noms {
		if noms[i].Kind != "principle" || promoted >= 3 {
			continue
		}
		target := filepath.Join(s.dir, filepath.FromSlash(noms[i].Target))
		if _, err := os.Stat(target); err == nil {
			continue
		}
		note := buildPrincipleNote(noms[i])
		batch := memo.Batch{
			ID:        "meditate-promote-" + s.now().UTC().Format("20060102T150405"),
			Ops:       []memo.Op{{Kind: memo.OpUpsert, Note: &note, Reason: "meditate principle promotion"}},
			CreatedAt: s.now().UTC(),
		}
		if _, err := s.Apply(ctx, batch, DefaultIndexRows); err != nil {
			return err
		}
		noms[i].Promoted = true
		promoted++
	}
	return nil
}

func buildPrincipleNote(nom Nomination) memo.Note {
	var links []string
	for _, ev := range nom.Evidence {
		links = append(links, "[["+strings.TrimSuffix(filepath.Base(ev), ".md")+"]]")
	}
	body := fmt.Sprintf("# %s\n\n- %s\n- Evidence: %s (%s)\n", nom.Slug, nom.Title, strings.Join(links, ", "), nom.Reason)
	return memo.Note{
		Path: nom.Target,
		Frontmatter: memo.Frontmatter{
			Name: nom.Slug, Description: textx.Truncate(nom.Title, 150), Type: memo.NotePrinciple,
			Repo: nom.Repo, Scope: nom.Scope,
		},
		Body: body,
	}
}

func isStructuralCandidate(body string) bool {
	low := strings.ToLower(body)
	for _, tok := range []string{"internal/hooks", "layers.toml", "graph check", "hook module", "golangci", "mdsmith"} {
		if strings.Contains(low, tok) {
			return true
		}
	}
	return false
}

func countSubHeadings(body string) int {
	n := 0
	for line := range strings.SplitSeq(body, "\n") {
		if strings.HasPrefix(line, "## ") {
			n++
		}
	}
	return n
}

// Reflect drains unreflected candidates.jsonl rows and curated reports/ findings into feedback, decisions, or notes.
func (s *Store) Reflect(ctx context.Context, opts ReflectOptions) (ReflectReport, error) {
	rep := ReflectReport{Schema: distillSchema, DryRun: !opts.Apply, Actions: []ReflectAction{}}
	st := readReflectState(opts.StateDir)
	seen := hashSet(st.Hashes)
	if st.ReportHashes == nil {
		st.ReportHashes = map[string]string{}
	}
	existingVecs := s.loadExistingNoteVecs(ctx)
	fbRecords, _ := s.loadFeedbackRecords(ctx, "")
	rows := readCandidateRows(opts.StateDir)
	for _, row := range rows {
		if row.Hash == "" || seen[row.Hash] {
			continue
		}
		rep.CandidatesRead++
		act := s.routeCandidate(ctx, row, existingVecs, &fbRecords, opts)
		if act.Kind == "skip" {
			rep.Skipped++
		}
		rep.Actions = append(rep.Actions, act)
		seen[row.Hash] = true
		st.Hashes = append(st.Hashes, row.Hash)
	}
	if opts.FromReports {
		if err := s.reflectReports(ctx, &st, existingVecs, &fbRecords, opts, &rep); err != nil {
			return rep, err
		}
	}
	if opts.Apply {
		st.Schema = distillSchema
		st.LastRun = s.now().UTC().Format(time.RFC3339)
		if err := writeReflectState(opts.StateDir, st); err != nil {
			return rep, err
		}
	}
	return rep, nil
}

func (s *Store) reflectReports(
	ctx context.Context, st *ReflectState, existingVecs [][]float32, fbRecords *[]feedbackRecord, opts ReflectOptions, rep *ReflectReport,
) error {
	rows, err := s.db.QueryContext(ctx, `SELECT path, hash FROM docs WHERE kind = 'note' AND (type = 'report' OR path LIKE 'reports/%') ORDER BY mod_ns DESC LIMIT 10`)
	if err != nil {
		return fmt.Errorf("bank: read reports for reflect: %w", err)
	}
	defer func() { _ = rows.Close() }()
	type rdoc struct{ path, hash string }
	var docs []rdoc
	for rows.Next() {
		var d rdoc
		if err := rows.Scan(&d.path, &d.hash); err != nil {
			return err
		}
		if st.ReportHashes[d.path] != d.hash {
			docs = append(docs, d)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, d := range docs {
		raw, err := os.ReadFile(filepath.Join(s.dir, filepath.FromSlash(d.path)))
		if err != nil {
			continue
		}
		rep.ReportsRead++
		note, _ := ParseFeedbackNote(d.path, raw)
		for _, bullet := range extractReportFindings(note.Body) {
			row := candidateRow{Tag: "BUG", Repo: note.Frontmatter.Repo, Text: bullet, At: s.now().UTC().Format("2006-01-02")}
			act := s.routeCandidate(ctx, row, existingVecs, fbRecords, opts)
			act.Source = d.path
			if act.Kind == "skip" {
				rep.Skipped++
			}
			rep.Actions = append(rep.Actions, act)
		}
		st.ReportHashes[d.path] = d.hash
	}
	return nil
}

func extractReportFindings(body string) []string {
	var out []string
	for _, sec := range splitMarkdownSections(body) {
		low := strings.ToLower(sec.heading)
		if low != "high" && low != "findings" && low != "verdict" && low != "next" {
			continue
		}
		for line := range strings.SplitSeq(sec.body, "\n") {
			t := strings.TrimSpace(line)
			if strings.HasPrefix(t, "- ") && len(t) > 24 {
				out = append(out, strings.TrimSpace(strings.TrimPrefix(t, "- ")))
				if len(out) >= 3 {
					return out
				}
			}
		}
	}
	return out
}

func (s *Store) routeCandidate(
	ctx context.Context, row candidateRow, existingVecs [][]float32, fbRecords *[]feedbackRecord, opts ReflectOptions,
) ReflectAction {
	summary := textx.Truncate(strings.Join(strings.Fields(row.Text), " "), 180)
	act := ReflectAction{Source: candidatesLogFile, Tag: row.Tag, Repo: row.Repo, Summary: summary}
	if isTrivialCandidate(row.Text) || s.alreadyCoveredByVecs(row.Text, existingVecs) {
		act.Kind = "skip"
		return act
	}
	links := resolveMentionedCodeLinks(ctx, opts.Resolver, opts.Root, row.Text)
	for _, l := range links {
		act.About = append(act.About, l.String())
	}
	switch strings.ToUpper(row.Tag) {
	case "NOTE":
		return s.routeFeedbackCandidate(ctx, row, act, links, fbRecords, opts.Apply)
	case "DECISION":
		return s.routeDecisionCandidate(ctx, row, act, opts.Apply)
	default:
		return s.routeBugCandidate(ctx, row, act, links, fbRecords, opts.Apply)
	}
}

func (s *Store) routeFeedbackCandidate(
	ctx context.Context, row candidateRow, act ReflectAction, links []memo.LinkRef, fbRecords *[]feedbackRecord, apply bool,
) ReflectAction {
	slug := distillSlug(row.Text)
	note := memo.Note{
		Path:        "feedback/" + slug + ".md",
		Frontmatter: memo.Frontmatter{Name: slug, Description: textx.Truncate(act.Summary, 140), Type: memo.NoteFeedback, Repo: row.Repo},
		Body:        row.Text + "\n",
		CodeLinks:   links,
	}
	res, err := s.rememberFeedbackWithRecords(ctx, note, *fbRecords, "", false, !apply, false)
	if err != nil {
		act.Kind = "skip"
		return act
	}
	if apply && res.Action != "unchanged" {
		if fresh, loadErr := s.loadFeedbackRecords(ctx, ""); loadErr == nil {
			*fbRecords = fresh
		}
	}
	act.Kind, act.TargetPath, act.Title, act.Applied = "feedback", res.Path, slug, apply && res.Action != "unchanged"
	return act
}

func (s *Store) routeDecisionCandidate(ctx context.Context, row candidateRow, act ReflectAction, apply bool) ReflectAction {
	date := s.now().UTC().Format("2006-01-02")
	if len(row.At) >= 10 {
		date = row.At[:10]
	}
	title := date + " " + distillSlug(row.Text)
	if row.Repo != "" {
		title = date + " [" + row.Repo + "] " + distillSlug(row.Text)
	}
	act.Kind, act.TargetPath, act.Title = "decision", "decisionLog.md", title
	if apply {
		entry := memo.Entry{Path: "decisionLog.md", Title: title, Body: row.Text}
		batch := memo.Batch{
			ID:        "reflect-dec-" + s.now().UTC().Format("20060102T150405"),
			Ops:       []memo.Op{{Kind: memo.OpAppend, Path: "decisionLog.md", Entry: &entry, Reason: "reflect decision"}},
			CreatedAt: s.now().UTC(),
		}
		if _, err := s.Apply(ctx, batch, DefaultIndexRows); err == nil {
			act.Applied = true
		}
	}
	return act
}

func (s *Store) routeBugCandidate(
	ctx context.Context, row candidateRow, act ReflectAction, links []memo.LinkRef, fbRecords *[]feedbackRecord, apply bool,
) ReflectAction {
	if len(links) == 0 {
		return s.routeFeedbackCandidate(ctx, row, act, nil, fbRecords, apply)
	}
	slug := distillSlug(row.Text)
	rel := "notes/" + slug + ".md"
	act.Kind, act.TargetPath, act.Title = "note", rel, slug
	if apply {
		note := memo.Note{
			Path:        rel,
			Frontmatter: memo.Frontmatter{Name: slug, Description: textx.Truncate(act.Summary, 140), Type: memo.NoteProject, Repo: row.Repo},
			Body:        fmt.Sprintf("# %s\n\n- %s\n", slug, strings.TrimSpace(row.Text)),
			CodeLinks:   links,
		}
		batch := memo.Batch{
			ID:        "reflect-note-" + s.now().UTC().Format("20060102T150405"),
			Ops:       []memo.Op{{Kind: memo.OpUpsert, Note: &note, Reason: "reflect bug/finding"}},
			CreatedAt: s.now().UTC(),
		}
		if _, err := s.Apply(ctx, batch, DefaultIndexRows); err == nil {
			if row.Repo != "" {
				_ = s.SetScope(ctx, memo.DocScope{DocID: memo.DocID(rel), Kind: memo.ScopeRepo, Value: row.Repo, Source: "reflect"})
			}
			act.Applied = true
		}
	}
	return act
}

var pathTokenRe = regexp.MustCompile(`\b(?:internal|cmd|rules|skills|docs)/[A-Za-z0-9_./-]+\.(?:go|md|toml|json|ts)\b`)

func resolveMentionedCodeLinks(ctx context.Context, resolver graph.Resolver, root, text string) []memo.LinkRef {
	matches := pathTokenRe.FindAllString(text, 4)
	var out []memo.LinkRef
	seen := map[string]bool{}
	for _, m := range matches {
		ref := memo.LinkRef{Kind: memo.LinkFile, Target: m}
		if resolver != nil && root != "" {
			if _, ok := resolver.Resolve(ctx, root, ref.String()); !ok {
				continue
			}
		}
		if !seen[ref.String()] {
			seen[ref.String()] = true
			out = append(out, ref)
		}
	}
	return out
}

func (s *Store) loadExistingNoteVecs(ctx context.Context) [][]float32 {
	if s.sem == nil {
		return nil
	}
	rows, err := s.semanticDocRows(ctx, "")
	if err != nil {
		return nil
	}
	out := make([][]float32, 0, len(rows))
	for _, r := range rows {
		if v := s.sem.Embed(r.text); v != nil {
			out = append(out, v)
		}
	}
	return out
}

func (s *Store) alreadyCoveredByVecs(text string, vecs [][]float32) bool {
	if s.sem == nil || len(vecs) == 0 {
		return false
	}
	v := s.sem.Embed(text)
	for _, ev := range vecs {
		if semroute.Cosine(v, ev) >= coveredCosineFloor {
			return true
		}
	}
	return false
}

func isTrivialCandidate(text string) bool {
	low := strings.ToLower(strings.TrimSpace(text))
	if len(domainTerms(low)) < 4 {
		return true
	}
	for _, prefix := range []string{"yes ", "sounds good", "ok ", "great ", "continue"} {
		if strings.HasPrefix(low, prefix) && len(low) < 70 {
			return true
		}
	}
	return false
}

func distillSlug(s string) string {
	words := strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9')
	})
	if len(words) == 0 {
		return "reflected-note"
	}
	return strings.Join(words[:min(len(words), 6)], "-")
}

func readCandidateRows(stateDir string) []candidateRow {
	raw, err := os.ReadFile(filepath.Join(stateDir, "memory", candidatesLogFile))
	if err != nil {
		return nil
	}
	var out []candidateRow
	for line := range strings.SplitSeq(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var r candidateRow
		if json.Unmarshal([]byte(line), &r) == nil {
			out = append(out, r)
		}
	}
	return out
}

func readReflectState(stateDir string) ReflectState {
	var st ReflectState
	raw, err := os.ReadFile(filepath.Join(stateDir, "memory", reflectStateFile))
	if err != nil || json.Unmarshal(raw, &st) != nil {
		return ReflectState{Schema: distillSchema, ReportHashes: map[string]string{}}
	}
	if st.ReportHashes == nil {
		st.ReportHashes = map[string]string{}
	}
	return st
}

func writeReflectState(stateDir string, st ReflectState) error {
	if strings.TrimSpace(stateDir) == "" {
		return nil
	}
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return fsx.WriteAtomic(filepath.Join(stateDir, "memory", reflectStateFile), append(raw, '\n'), 0o600)
}

func hashSet(hashes []string) map[string]bool {
	out := make(map[string]bool, len(hashes))
	for _, h := range hashes {
		out[h] = true
	}
	return out
}
