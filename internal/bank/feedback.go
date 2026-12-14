package bank

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/platform/semroute"
	"github.com/edotau/claude-code/internal/platform/textx"
)

const (
	feedbackTargetThreshold = 5.5
	feedbackAuditThreshold  = 9.0
	feedbackAuditMinRatio   = 0.50
	maxFeedbackMatches      = 3
)

// FeedbackMatch ranks one existing feedback note as a candidate append target for a new feedback record.
type FeedbackMatch struct {
	Path        string                `json:"path"`
	Name        string                `json:"name"`
	Description string                `json:"description,omitempty"`
	Category    memo.FeedbackCategory `json:"category,omitempty"`
	Score       float64               `json:"score"`
	SharedTerms []string              `json:"shared_terms,omitempty"`
	SharedLinks []string              `json:"shared_links,omitempty"`
}

// FeedbackResolution holds the resolved category and ranked existing-file targets for a feedback candidate.
type FeedbackResolution struct {
	Category   memo.FeedbackCategory `json:"category"`
	Inferred   bool                  `json:"inferred,omitempty"`
	TargetPath string                `json:"target_path,omitempty"`
	Matches    []FeedbackMatch       `json:"matches,omitempty"`
}

// FeedbackWriteResult describes how RememberFeedback resolved and applied (or dry-ran) a feedback write.
type FeedbackWriteResult struct {
	Action     string             `json:"action"` // appended, created, unchanged, dry-run
	Path       string             `json:"path"`
	File       string             `json:"file,omitempty"`
	Resolution FeedbackResolution `json:"resolution"`
	Batch      *memo.Batch        `json:"batch,omitempty"`
}

// FeedbackUncategorized names a feedback note lacking an explicit valid metadata.category field.
type FeedbackUncategorized struct {
	Path      string                `json:"path"`
	Name      string                `json:"name"`
	Suggested memo.FeedbackCategory `json:"suggested"`
}

// FeedbackOverlap names two feedback notes in the same category with high topic overlap.
type FeedbackOverlap struct {
	Category    memo.FeedbackCategory `json:"category"`
	Left        string                `json:"left"`
	Right       string                `json:"right"`
	Score       float64               `json:"score"`
	SharedTerms []string              `json:"shared_terms,omitempty"`
}

// FeedbackAudit summarizes missing categories and high-overlap pairs across active feedback notes.
type FeedbackAudit struct {
	Uncategorized []FeedbackUncategorized `json:"uncategorized,omitempty"`
	Overlaps      []FeedbackOverlap       `json:"overlaps,omitempty"`
}

type feedbackRecord struct {
	note        memo.Note
	explicitCat bool
	titleTerms  map[string]bool
	detailTerms map[string]bool
	links       map[string]bool
	vec         []float32
}

var feedbackStopwords = map[string]bool{
	"feedback": true, "owner": true, "ruling": true, "rulings": true, "apply": true,
	"how": true, "related": true, "see": true, "note": true, "notes": true,
	"always": true, "never": true, "when": true, "only": true, "must": true,
	"keep": true, "use": true, "uses": true, "using": true, "one": true,
	"new": true, "all": true, "not": true, "for": true, "with": true, "from": true,
	"into": true, "that": true, "this": true, "before": true, "after": true,
}

// ParseFeedbackNote parses raw note Markdown and reports whether frontmatter carried an explicit valid category.
func ParseFeedbackNote(rel string, raw []byte) (memo.Note, bool) {
	text := string(raw)
	fm, body, hasFM := textx.SplitFrontmatter(text)
	n := memo.Note{ID: memo.DocID(rel), Path: rel, Body: body}
	var about []string
	explicit := false
	if hasFM {
		n.Frontmatter, about = parseFrontmatter(fm)
		explicit = hasExplicitValidCategory(fm)
	}
	_, n.CodeLinks = scanLinks(rel, text, strings.Count(text, "\n")-strings.Count(body, "\n"))
	for _, ref := range about {
		if l := linkOf(rel, ref, 0); realRef(l) {
			n.CodeLinks = appendLink(n.CodeLinks, l)
		}
	}
	return n, explicit
}

func hasExplicitValidCategory(fm string) bool {
	var top map[string]any
	if err := yaml.Unmarshal([]byte(fm), &top); err != nil || top == nil {
		return false
	}
	meta, _ := top["metadata"].(map[string]any)
	raw := scalar(meta["category"])
	if raw == "" {
		raw = scalar(top["category"])
	}
	cat := memo.FeedbackCategory(strings.ToLower(strings.TrimSpace(raw)))
	return cat.IsValid()
}

// ResolveFeedbackTarget classifies candidate's category and ranks existing feedback files it should append to.
func (s *Store) ResolveFeedbackTarget(
	ctx context.Context, candidate memo.Note, excludePath string,
) (FeedbackResolution, error) {
	records, err := s.loadFeedbackRecords(ctx, excludePath)
	if err != nil {
		return FeedbackResolution{}, err
	}
	return s.resolveFeedbackWithRecords(ctx, candidate, records, true), nil
}

func (s *Store) resolveFeedbackWithRecords(
	ctx context.Context, candidate memo.Note, records []feedbackRecord, useJev bool,
) FeedbackResolution {
	cat := candidate.Frontmatter.Category
	inferred := false
	if !cat.IsValid() {
		cat = candidate.Frontmatter.ClassifyFeedback(candidate.Body)
		inferred = true
	}
	catCounts := map[memo.FeedbackCategory]int{}
	for _, r := range records {
		catCounts[r.note.Frontmatter.Category]++
	}
	candRec := buildFeedbackRecord(candidate, !inferred)
	matches := s.scoreFeedbackMatches(candRec, records, cat, catCounts[cat] == 1)
	targetPath, targetMatch := pickFeedbackTarget(matches, cat)
	if len(matches) > maxFeedbackMatches {
		matches = matches[:maxFeedbackMatches]
		if targetPath != "" && !slices.ContainsFunc(matches, func(m FeedbackMatch) bool { return m.Path == targetPath }) {
			matches[maxFeedbackMatches-1] = targetMatch
		}
	}
	res := FeedbackResolution{Category: cat, Inferred: inferred, TargetPath: targetPath, Matches: matches}
	if useJev && s.jev != nil {
		res = refineFeedbackWithJev(ctx, s.jev, candidate, res)
	}
	return res
}

func (s *Store) scoreFeedbackMatches(
	candRec feedbackRecord, records []feedbackRecord, cat memo.FeedbackCategory, singleton bool,
) []FeedbackMatch {
	var candVec []float32
	if s.sem != nil {
		candVec = s.sem.Embed(feedbackEmbedText(candRec.note))
	}
	var matches []FeedbackMatch
	for _, rec := range records {
		m := scoreFeedbackMatch(candRec, rec, cat, singleton)
		if len(candVec) > 0 && sameFeedbackRepo(candRec.note, rec.note) {
			recVec := rec.vec
			if len(recVec) == 0 && s.sem != nil {
				recVec = s.sem.Embed(feedbackEmbedText(rec.note))
			}
			if cos := semroute.Cosine(candVec, recVec); cos >= 0.60 {
				m.Score += cos * 4.0
			}
		}
		if m.Score > 3.0 {
			matches = append(matches, m)
		}
	}
	slices.SortFunc(matches, func(a, b FeedbackMatch) int {
		return cmp.Or(cmp.Compare(b.Score, a.Score), cmp.Compare(a.Path, b.Path))
	})
	return matches
}

func pickFeedbackTarget(matches []FeedbackMatch, cat memo.FeedbackCategory) (string, FeedbackMatch) {
	for _, m := range matches {
		if m.Score >= feedbackTargetThreshold && (m.Category == cat || len(m.SharedLinks) > 0) {
			return m.Path, m
		}
	}
	return "", FeedbackMatch{}
}

// RememberFeedback classifies a feedback note, appends to a matching existing file (unless forceNew), or creates it.
func (s *Store) RememberFeedback(
	ctx context.Context, note memo.Note, intoPath string, forceNew, dryRun bool,
) (FeedbackWriteResult, error) {
	records, err := s.loadFeedbackRecords(ctx, "")
	if err != nil {
		return FeedbackWriteResult{}, err
	}
	return s.rememberFeedbackWithRecords(ctx, note, records, intoPath, forceNew, dryRun, true)
}

func (s *Store) rememberFeedbackWithRecords(
	ctx context.Context, note memo.Note, records []feedbackRecord, intoPath string, forceNew, dryRun, useJev bool,
) (FeedbackWriteResult, error) {
	res := s.resolveFeedbackWithRecords(ctx, note, records, useJev)
	note.Frontmatter.Category = res.Category
	targetRel := strings.TrimSpace(filepath.ToSlash(intoPath))
	if targetRel == "" && !forceNew {
		targetRel = res.TargetPath
	}
	if dryRun {
		chosen := cmp.Or(targetRel, note.Path)
		return FeedbackWriteResult{Action: "dry-run", Path: chosen, Resolution: res}, nil
	}
	if targetRel != "" {
		return s.appendFeedbackTarget(ctx, targetRel, note, res)
	}
	return s.createFeedbackFile(ctx, note, res)
}

func (s *Store) appendFeedbackTarget(
	ctx context.Context, targetRel string, note memo.Note, res FeedbackResolution,
) (FeedbackWriteResult, error) {
	abs := filepath.Join(s.dir, filepath.FromSlash(targetRel))
	existing, err := os.ReadFile(abs)
	if err != nil {
		return FeedbackWriteResult{}, fmt.Errorf("bank: read feedback target %s: %w", targetRel, err)
	}
	body := formatFeedbackAppendBody(note)
	if feedbackAlreadyPresent(string(existing), note) {
		return FeedbackWriteResult{Action: "unchanged", Path: targetRel, File: abs, Resolution: res}, nil
	}
	now := s.now().UTC()
	entry := memo.Entry{Path: targetRel, Title: note.Frontmatter.Name, Body: body}
	batch := memo.Batch{
		ID:        "remember-" + now.Format("20060102T150405.000"),
		Ops:       []memo.Op{{Kind: memo.OpAppend, Path: targetRel, Entry: &entry, Reason: "memory remember feedback"}},
		CreatedAt: now,
	}
	done, err := s.Apply(ctx, batch, DefaultIndexRows)
	if err != nil {
		return FeedbackWriteResult{}, err
	}
	return FeedbackWriteResult{Action: "appended", Path: targetRel, File: abs, Resolution: res, Batch: &done}, nil
}

func feedbackAlreadyPresent(existing string, note memo.Note) bool {
	if !strings.Contains(existing, strings.TrimSpace(note.Body)) {
		return false
	}
	for _, l := range note.CodeLinks {
		if ref := l.String(); ref != "" && !strings.Contains(existing, ref) {
			return false
		}
	}
	return true
}

func (s *Store) createFeedbackFile(
	ctx context.Context, note memo.Note, res FeedbackResolution,
) (FeedbackWriteResult, error) {
	abs := filepath.Join(s.dir, filepath.FromSlash(note.Path))
	if _, err := os.Lstat(abs); err == nil {
		return FeedbackWriteResult{}, fmt.Errorf("%s exists; pass --into or another --name", note.Path)
	}
	now := s.now().UTC()
	batch := memo.Batch{
		ID:        "remember-" + now.Format("20060102T150405.000"),
		Ops:       []memo.Op{{Kind: memo.OpUpsert, Note: &note, Reason: "memory remember feedback"}},
		CreatedAt: now,
	}
	done, err := s.Apply(ctx, batch, DefaultIndexRows)
	if err != nil {
		return FeedbackWriteResult{}, err
	}
	return FeedbackWriteResult{Action: "created", Path: note.Path, File: abs, Resolution: res, Batch: &done}, nil
}

func formatFeedbackAppendBody(note memo.Note) string {
	body := strings.TrimSpace(note.Body)
	if len(note.CodeLinks) == 0 {
		return body
	}
	refs := make([]string, 0, len(note.CodeLinks))
	for _, l := range note.CodeLinks {
		if s := l.String(); s != "" && !strings.Contains(body, s) {
			refs = append(refs, "`"+s+"`")
		}
	}
	if len(refs) == 0 {
		return body
	}
	return body + "\n- Refs: " + strings.Join(refs, ", ")
}

// InspectFeedbackWrite returns a report-only notice when a feedback file lacks a category or overlaps another.
func (s *Store) InspectFeedbackWrite(ctx context.Context, rel string, isNew bool) (string, error) {
	if !strings.HasPrefix(rel, "feedback/") {
		return "", nil
	}
	raw, err := os.ReadFile(filepath.Join(s.dir, filepath.FromSlash(rel)))
	if err != nil {
		return "", nil
	}
	note, explicit := ParseFeedbackNote(rel, raw)
	var notices []string
	if !explicit {
		suggested := note.Frontmatter.ClassifyFeedback(note.Body)
		notices = append(notices, fmt.Sprintf("memory: %s lacks a valid metadata.category (suggested: %s)", rel, suggested))
	}
	if isNew {
		res, err := s.ResolveFeedbackTarget(ctx, note, rel)
		if err != nil {
			return strings.Join(notices, "; "), err
		}
		if res.TargetPath != "" {
			score := 0.0
			for _, m := range res.Matches {
				if m.Path == res.TargetPath {
					score = m.Score
					break
				}
			}
			notices = append(notices, fmt.Sprintf(
				"memory: new %s overlaps %s (category %s, score %.1f); fold into %s instead of keeping a duplicate file (notice only)",
				rel, res.TargetPath, res.Category, score, res.TargetPath))
		}
	}
	return strings.Join(notices, "; "), nil
}

// AuditFeedback reports active feedback notes missing metadata.category and same-category pairs with high overlap.
func (s *Store) AuditFeedback(ctx context.Context) (FeedbackAudit, error) {
	records, err := s.loadFeedbackRecords(ctx, "")
	if err != nil {
		return FeedbackAudit{}, err
	}
	var audit FeedbackAudit
	for _, r := range records {
		if !r.explicitCat {
			audit.Uncategorized = append(audit.Uncategorized, FeedbackUncategorized{
				Path:      r.note.Path,
				Name:      r.note.Frontmatter.Name,
				Suggested: r.note.Frontmatter.ClassifyFeedback(r.note.Body),
			})
		}
	}
	for i := range records {
		for j := i + 1; j < len(records); j++ {
			cat := records[i].note.Frontmatter.Category
			if !cat.IsValid() || cat != records[j].note.Frontmatter.Category {
				continue
			}
			m := scoreFeedbackMatch(records[i], records[j], cat, false)
			if m.Score >= feedbackAuditThreshold && overlapRatio(records[i], records[j], len(m.SharedTerms)) >= feedbackAuditMinRatio {
				audit.Overlaps = append(audit.Overlaps, FeedbackOverlap{
					Category: cat, Left: records[i].note.Path, Right: records[j].note.Path,
					Score: m.Score, SharedTerms: m.SharedTerms,
				})
			}
		}
	}
	return audit, nil
}

func overlapRatio(left, right feedbackRecord, shared int) float64 {
	denom := min(len(mergeTerms(left.titleTerms, left.detailTerms)), len(mergeTerms(right.titleTerms, right.detailTerms)))
	if denom == 0 {
		return 0
	}
	return float64(shared) / float64(denom)
}

func (s *Store) loadFeedbackRecords(ctx context.Context, excludePath string) ([]feedbackRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT path FROM docs
		WHERE kind = 'note' AND path NOT LIKE 'archive/%'
		  AND (type = 'feedback' OR path LIKE 'feedback/%')
		ORDER BY path`)
	if err != nil {
		return nil, fmt.Errorf("bank: list feedback notes: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var paths []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		if p != excludePath {
			paths = append(paths, p)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]feedbackRecord, 0, len(paths))
	for _, rel := range paths {
		raw, err := os.ReadFile(filepath.Join(s.dir, filepath.FromSlash(rel)))
		if err != nil {
			continue
		}
		note, explicit := ParseFeedbackNote(rel, raw)
		rec := buildFeedbackRecord(note, explicit)
		if s.sem != nil {
			rec.vec = s.sem.Embed(feedbackEmbedText(note))
		}
		out = append(out, rec)
	}
	return out, nil
}

func buildFeedbackRecord(n memo.Note, explicit bool) feedbackRecord {
	titleTokens := domainTerms(n.Frontmatter.Name + " " + headingText(n.Body))
	detailParts := n.Frontmatter.Description + " " + strings.Join(n.Frontmatter.Keywords, " ")
	if len(titleTokens) == 0 || n.Path == "" {
		detailParts += " " + n.Body
	}
	detailTokens := domainTerms(detailParts)
	links := make(map[string]bool, len(n.CodeLinks))
	for _, l := range n.CodeLinks {
		if ref := l.String(); ref != "" {
			links[ref] = true
		}
	}
	return feedbackRecord{
		note: n, explicitCat: explicit, titleTerms: titleTokens, detailTerms: detailTokens, links: links,
	}
}

func sameFeedbackRepo(a, b memo.Note) bool {
	return a.Frontmatter.Repo == "" || b.Frontmatter.Repo == "" || a.Frontmatter.Repo == b.Frontmatter.Repo
}

func feedbackEmbedText(n memo.Note) string {
	return n.Frontmatter.Name + " " + n.Frontmatter.Description + " " + headingText(n.Body)
}

func scoreFeedbackMatch(cand, existing feedbackRecord, targetCat memo.FeedbackCategory, singleton bool) FeedbackMatch {
	if !sameFeedbackRepo(cand.note, existing.note) {
		return FeedbackMatch{}
	}
	score := 0.0
	sameCat := existing.note.Frontmatter.Category == targetCat
	if sameCat {
		score += 3.0
	}
	var sharedLinks []string
	for link := range cand.links {
		if existing.links[link] {
			sharedLinks = append(sharedLinks, link)
			score += 3.0
		}
	}
	candAll := mergeTerms(cand.titleTerms, cand.detailTerms)
	sharedTerms, titleScore, detailScore := overlapScores(candAll, existing.titleTerms, existing.detailTerms)
	score += titleScore + detailScore
	if sameCat && singleton && (len(sharedTerms) > 0 || hasTriggerOverlap(candAll, targetCat)) {
		score += 1.5
	}
	sort.Strings(sharedLinks)
	sort.Strings(sharedTerms)
	return FeedbackMatch{
		Path: existing.note.Path, Name: existing.note.Frontmatter.Name,
		Description: existing.note.Frontmatter.Description, Category: existing.note.Frontmatter.Category,
		Score: score, SharedTerms: sharedTerms, SharedLinks: sharedLinks,
	}
}

func overlapScores(cand, titleTerms, detailTerms map[string]bool) ([]string, float64, float64) {
	var shared []string
	var titleScore, detailScore float64
	for tok := range cand {
		switch {
		case titleTerms[tok]:
			shared = append(shared, tok)
			titleScore = min(6.0, titleScore+1.5)
		case detailTerms[tok]:
			shared = append(shared, tok)
			detailScore = min(4.0, detailScore+1.0)
		}
	}
	return shared, titleScore, detailScore
}

func hasTriggerOverlap(terms map[string]bool, cat memo.FeedbackCategory) bool {
	for tok := range terms {
		if cat.HasTriggerTerm(tok) {
			return true
		}
	}
	return false
}

func mergeTerms(a, b map[string]bool) map[string]bool {
	out := make(map[string]bool, len(a)+len(b))
	for k := range a {
		out[k] = true
	}
	for k := range b {
		out[k] = true
	}
	return out
}

func domainTerms(s string) map[string]bool {
	out := map[string]bool{}
	for _, tok := range textx.Tokenize(s) {
		if len(tok) > 2 && !feedbackStopwords[tok] {
			out[tok] = true
		}
	}
	return out
}

func headingText(body string) string {
	var parts []string
	for line := range strings.SplitSeq(body, "\n") {
		if strings.HasPrefix(line, "## ") || strings.HasPrefix(line, "# ") {
			parts = append(parts, strings.TrimLeft(line, "# "))
		}
	}
	return strings.Join(parts, " ")
}
