package review

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/jev"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/proc"
)

const (
	reviewVerifyContract = "review_verify"
	reviewJevTimeout     = 1500 * time.Millisecond
	defaultRiskFlagMin   = 0.45
	defaultBugMin        = 0.30
	defaultStyleMatchMin = 0.50
	defaultDedupeMin     = 0.75
	verifyWorkers        = 4
	maxDedupePairs       = 15
	maxVerifyFileBytes   = 256 << 10
	hunkRadiusLines      = 8
	contextRadiusLines   = 20
	maxHunkRunes         = 950
	maxContextRunes      = 1150
)

// OpenOptInJev returns a training-guarded loopback Jev client when "review" is opted in under stateDir.
func OpenOptInJev(stateDir string) *jev.Client {
	opt, ok := proc.ReadJevOptIn(stateDir)
	if !ok || !opt.HasModule("review") {
		return nil
	}
	client, err := jev.NewClient(opt.Endpoint, reviewJevTimeout)
	if err != nil {
		return nil
	}
	return client.WithSkip(func() error {
		if _, active, reason := proc.JevGuard(stateDir, "review"); !active {
			return errors.New("jev: " + reason)
		}
		return nil
	})
}

// TriageAndVerify runs semantic deduplication and advisory factual verification via Jev when client is non-nil.
func TriageAndVerify(
	ctx context.Context, client *jev.Client, findings []subagents.Finding, bar status.Severity, maxFindings int,
) []subagents.Finding {
	return TriageAndVerifyInRepo(ctx, client, "", "", findings, bar, maxFindings)
}

// TriageAndVerifyInRepo deduplicates and verifies findings against CiteText or committed --head blobs via Jev.
func TriageAndVerifyInRepo(
	ctx context.Context, client *jev.Client, repo, head string, findings []subagents.Finding,
	bar status.Severity, maxFindings int,
) []subagents.Finding {
	if client == nil {
		return Triage(findings, bar, maxFindings)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	candidates := filterFindingsByBar(findings, bar)
	deduped := DedupeSemantic(ctx, client, candidates)
	triaged := Triage(deduped, bar, maxFindings)
	windows, anyWindow := resolveVerifyWindows(ctx, repo, head, triaged)
	if !anyWindow {
		return triaged
	}
	bugMin, matchMin := defaultBugMin, defaultStyleMatchMin
	if contract, err := loadReviewVerify(); err == nil {
		bugMin = contract.Threshold("bug_min", defaultBugMin)
		matchMin = contract.Threshold("style_match_min", defaultStyleMatchMin)
	}
	verified := verifyWithWindows(ctx, client, triaged, windows)
	for i := 0; i < len(triaged) && i < len(verified); i++ {
		applyVerifyAdvisory(&triaged[i], verified[i], bugMin, matchMin)
	}
	return triaged
}

func applyVerifyAdvisory(target *subagents.Finding, vf VerifiedFinding, bugMin, matchMin float64) {
	if strings.TrimSpace(target.Reason) != "" {
		return
	}
	if vf.LowConfidence {
		target.Reason = fmt.Sprintf(
			"jev advisory: low factual confidence (risk=%.2f, match=%.2f, guarded=%.2f, bug=%.2f)",
			vf.Risk, vf.CodeMatches, vf.AlreadyGuarded, vf.CorrectnessBug,
		)
		return
	}
	if vf.hasBugScore && vf.CodeMatches >= matchMin && vf.CorrectnessBug < bugMin {
		target.Reason = fmt.Sprintf(
			"jev advisory: likely style/refactor preference rather than correctness bug (bug=%.2f, match=%.2f)",
			vf.CorrectnessBug, vf.CodeMatches,
		)
	}
}

type codeWindow struct {
	hunk    string
	context string
}

func resolveVerifyWindows(ctx context.Context, repo, head string, findings []subagents.Finding) ([]codeWindow, bool) {
	if len(findings) == 0 {
		return nil, false
	}
	blobCache := loadHeadBlobLinesBatch(ctx, repo, head, findings)
	windows := make([]codeWindow, len(findings))
	anyWindow := false
	for i, f := range findings {
		win := buildFindingWindowFromCache(repo, f, blobCache)
		if win.hunk != "" || win.context != "" {
			windows[i] = win
			anyWindow = true
		}
	}
	return windows, anyWindow
}

func buildFindingWindowFromCache(repo string, f subagents.Finding, cache map[string][]string) codeWindow {
	cite := strings.TrimSpace(f.CiteText)
	var lines []string
	if rel, ok := safeRepoRelSlash(repo, f.File); ok {
		lines = cache[rel]
	}
	if len(lines) == 0 {
		if cite == "" {
			return codeWindow{}
		}
		return codeWindow{hunk: truncateRunes(cite, maxHunkRunes), context: truncateRunes(cite, maxContextRunes)}
	}
	lineNo := max(1, f.Line)
	ctxWin := formatLineWindow(lines, lineNo, contextRadiusLines, maxContextRunes)
	if cite != "" {
		return codeWindow{hunk: truncateRunes(cite, maxHunkRunes), context: ctxWin}
	}
	hunkWin := formatLineWindow(lines, lineNo, hunkRadiusLines, maxHunkRunes)
	return codeWindow{hunk: hunkWin, context: ctxWin}
}

type batchBlobMeta struct {
	rel string
	oid string
}

// loadHeadBlobLinesBatch resolves --head and all unique finding blobs in at most two git cat-file calls.
func loadHeadBlobLinesBatch(ctx context.Context, repo, head string, findings []subagents.Finding) map[string][]string {
	repo = strings.TrimSpace(repo)
	if repo == "" {
		return nil
	}
	rels := collectUniqueVerifyRels(repo, findings)
	if len(rels) == 0 {
		return nil
	}
	ref := strings.TrimSpace(head)
	if ref == "" {
		ref = "HEAD"
	}
	blobs := checkBatchBlobSizes(ctx, repo, ref, rels)
	if len(blobs) == 0 {
		return nil
	}
	return readBatchBlobs(ctx, repo, blobs)
}

func collectUniqueVerifyRels(repo string, findings []subagents.Finding) []string {
	seen := make(map[string]bool, len(findings))
	rels := make([]string, 0, len(findings))
	for _, f := range findings {
		// An embedded line break would add a cat-file output line and void the line-count check for every finding.
		if rel, ok := safeRepoRelSlash(repo, f.File); ok && !seen[rel] && !strings.ContainsAny(rel, "\r\n") {
			seen[rel] = true
			rels = append(rels, rel)
		}
	}
	return rels
}

func checkBatchBlobSizes(ctx context.Context, repo, ref string, rels []string) []batchBlobMeta {
	var in strings.Builder
	commitSpec := ref + "^{commit}"
	in.WriteString(commitSpec)
	in.WriteByte('\n')
	for _, rel := range rels {
		in.WriteString(commitSpec)
		in.WriteByte(':')
		in.WriteString(rel)
		in.WriteByte('\n')
	}
	res, err := proc.Run(ctx, proc.Spec{
		Name:  "git",
		Args:  []string{"-C", repo, "--no-optional-locks", "cat-file", "--batch-check"},
		Stdin: strings.NewReader(in.String()),
	})
	if err != nil {
		return nil
	}
	lines := strings.Split(strings.TrimSuffix(string(res.Stdout), "\n"), "\n")
	if len(lines) != len(rels)+1 || !isBatchCommitHeader(lines[0]) {
		return nil
	}
	out := make([]batchBlobMeta, 0, len(rels))
	for i, rel := range rels {
		if oid, ok := parseBatchBlobHeader(lines[i+1]); ok {
			out = append(out, batchBlobMeta{rel: rel, oid: oid})
		}
	}
	return out
}

func isBatchCommitHeader(line string) bool {
	fields := strings.Fields(line)
	return len(fields) == 3 && fields[1] == "commit"
}

func parseBatchBlobHeader(line string) (string, bool) {
	fields := strings.Fields(line)
	if len(fields) != 3 || fields[1] != "blob" {
		return "", false
	}
	sz, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil || sz <= 0 || sz > maxVerifyFileBytes {
		return "", false
	}
	return fields[0], true
}

func readBatchBlobs(ctx context.Context, repo string, blobs []batchBlobMeta) map[string][]string {
	var in strings.Builder
	for _, b := range blobs {
		in.WriteString(b.oid)
		in.WriteByte('\n')
	}
	res, err := proc.Run(ctx, proc.Spec{
		Name:  "git",
		Args:  []string{"-C", repo, "--no-optional-locks", "cat-file", "--batch"},
		Stdin: strings.NewReader(in.String()),
	})
	if err != nil {
		return nil
	}
	return decodeBatchBlobStream(res.Stdout, blobs)
}

func decodeBatchBlobStream(raw []byte, blobs []batchBlobMeta) map[string][]string {
	out := make(map[string][]string, len(blobs))
	pos := 0
	for _, b := range blobs {
		nl := indexByteAt(raw, pos, '\n')
		if nl < 0 {
			break
		}
		fields := strings.Fields(string(raw[pos:nl]))
		// A "<oid> missing" header has no body; skip it so the blobs after it still decode.
		if len(fields) == 2 && fields[1] == "missing" {
			pos = nl + 1
			continue
		}
		if len(fields) != 3 || fields[1] != "blob" {
			break
		}
		sz, err := strconv.Atoi(fields[2])
		bodyStart := nl + 1
		bodyEnd := bodyStart + sz
		if err != nil || sz < 0 || bodyEnd > len(raw) {
			break
		}
		content := strings.ReplaceAll(string(raw[bodyStart:bodyEnd]), "\r\n", "\n")
		out[b.rel] = strings.Split(content, "\n")
		pos = bodyEnd
		if pos < len(raw) && raw[pos] == '\n' {
			pos++
		}
	}
	return out
}

func indexByteAt(b []byte, start int, target byte) int {
	for i := start; i < len(b); i++ {
		if b[i] == target {
			return i
		}
	}
	return -1
}

func safeRepoRelSlash(repo, file string) (string, bool) {
	file = strings.TrimSpace(file)
	if file == "" {
		return "", false
	}
	var rel string
	if filepath.IsAbs(file) {
		if strings.TrimSpace(repo) == "" {
			return "", false
		}
		var err error
		rel, err = filepath.Rel(filepath.Clean(repo), filepath.Clean(file))
		if err != nil {
			return "", false
		}
	} else {
		rel = filepath.Clean(file)
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

func formatLineWindow(lines []string, lineNo, radius, maxRunes int) string {
	lo := max(0, lineNo-radius-1)
	hi := min(len(lines), lineNo+radius)
	if lo >= hi {
		return ""
	}
	size := 0
	for idx := lo; idx < hi; idx++ {
		size += len(lines[idx]) + 8
	}
	buf := make([]byte, 0, size)
	for idx := lo; idx < hi; idx++ {
		if idx > lo {
			buf = append(buf, '\n')
		}
		buf = strconv.AppendInt(buf, int64(idx+1), 10)
		buf = append(buf, ':', ' ')
		buf = append(buf, lines[idx]...)
	}
	return truncateRunes(string(buf), maxRunes)
}

func truncateRunes(s string, limit int) string {
	if limit <= 0 || utf8.RuneCountInString(s) <= limit {
		return s
	}
	count := 0
	for idx := range s {
		if count == limit {
			return s[:idx]
		}
		count++
	}
	return s
}

// VerifiedFinding pairs a finding with System One factual-grounding and guard checks.
type VerifiedFinding struct {
	Finding        subagents.Finding `json:"finding"`
	Risk           float64           `json:"risk"`
	CodeMatches    float64           `json:"code_matches"`
	CorrectnessBug float64           `json:"correctness_bug"`
	AlreadyGuarded float64           `json:"already_guarded"`
	LowConfidence  bool              `json:"low_confidence"`
	hasBugScore    bool
}

type verifySpec struct {
	codeMatches    jev.Question
	correctnessBug jev.Question
	alreadyGuarded jev.Question
}

type fileGroup struct {
	file     string
	indices  []int
	findings []subagents.Finding
}

type indexPair struct {
	i int
	j int
}

var loadReviewVerify = sync.OnceValues(func() (jev.Contract, error) {
	reg, err := jev.LoadRegistry(assets.DecisionDefaults())
	if err != nil {
		return jev.Contract{}, err
	}
	c, ok := reg.Contracts[reviewVerifyContract]
	if !ok {
		return jev.Contract{}, fmt.Errorf("jev: missing %q contract", reviewVerifyContract)
	}
	return c, nil
})

// VerifyFindings checks each finding against code snippets via System One, failing open without dropping findings.
func VerifyFindings(
	ctx context.Context, client *jev.Client, snippets map[string]string, findings []subagents.Finding,
) []VerifiedFinding {
	if len(findings) == 0 {
		return []VerifiedFinding{}
	}
	windows := make([]codeWindow, len(findings))
	for i, f := range findings {
		s := snippetFor(snippets, f)
		windows[i] = codeWindow{hunk: s, context: s}
	}
	return verifyWithWindows(ctx, client, findings, windows)
}

func verifyWithWindows(
	ctx context.Context, client *jev.Client, findings []subagents.Finding, windows []codeWindow,
) []VerifiedFinding {
	if len(findings) == 0 {
		return []VerifiedFinding{}
	}
	if client == nil {
		return unverifiedFindings(findings)
	}
	contract, err := loadReviewVerify()
	if err != nil {
		return unverifiedFindings(findings)
	}
	spec, ok := verifyQuestions(contract)
	if !ok {
		return unverifiedFindings(findings)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	riskFlagMin := contract.Threshold("risk_flag_min", defaultRiskFlagMin)
	items := make([]verifyItem, len(findings))
	for i, f := range findings {
		var w codeWindow
		if i < len(windows) {
			w = windows[i]
		}
		items[i] = verifyItem{finding: f, window: w}
	}
	out, err := parallel.Map(ctx, verifyWorkers, items, func(c context.Context, it verifyItem) (VerifiedFinding, error) {
		return verifyOne(c, client, it.window, spec, riskFlagMin, it.finding), nil
	})
	if err != nil {
		return unverifiedFindings(findings)
	}
	return out
}

type verifyItem struct {
	finding subagents.Finding
	window  codeWindow
}

// DedupeSemantic runs lexical Triage then collapses semantically duplicate same-file findings via System One.
func DedupeSemantic(ctx context.Context, client *jev.Client, findings []subagents.Finding) []subagents.Finding {
	ordered := Triage(findings, "", 0)
	if client == nil || len(ordered) < 2 {
		return ordered
	}
	contract, err := loadReviewVerify()
	if err != nil {
		return ordered
	}
	sameQ, ok := contract.Question("same_issue")
	if !ok {
		return ordered
	}
	groups := groupByFile(ordered)
	if len(groups) == 0 {
		return ordered
	}
	if ctx == nil {
		ctx = context.Background()
	}
	dedupeMin := contract.Threshold("dedupe_min", defaultDedupeMin)
	droppedLists, err := parallel.Map(ctx, verifyWorkers, groups, func(c context.Context, g fileGroup) ([]int, error) {
		return dedupeFileGroup(c, client, contract, sameQ, dedupeMin, g), nil
	})
	if err != nil {
		return ordered
	}
	return filterDropped(ordered, droppedLists)
}

func verifyQuestions(contract jev.Contract) (verifySpec, bool) {
	qMatch, ok1 := contract.Question("code_matches_claim")
	qBug, ok2 := contract.Question("correctness_bug")
	qGuard, ok3 := contract.Question("already_guarded")
	if !ok1 || !ok2 || !ok3 {
		return verifySpec{}, false
	}
	return verifySpec{
		codeMatches:    qMatch,
		correctnessBug: qBug,
		alreadyGuarded: qGuard,
	}, true
}

func verifyOne(
	ctx context.Context, client *jev.Client, win codeWindow,
	spec verifySpec, riskFlagMin float64, f subagents.Finding,
) VerifiedFinding {
	if win.hunk == "" && win.context == "" {
		return VerifiedFinding{Finding: f}
	}
	req := jev.Request{
		State: map[string]any{
			"diff":    map[string]any{"hunk": win.hunk},
			"code":    map[string]any{"context": win.context},
			"finding": map[string]any{"file": f.File, "line": f.Line, "claim": f.Claim},
		},
		Questions: map[string]jev.Question{
			"code_matches_claim": spec.codeMatches,
			"correctness_bug":    spec.correctnessBug,
			"already_guarded":    spec.alreadyGuarded,
		},
	}
	resp, err := client.Ask(ctx, req)
	if err != nil {
		return VerifiedFinding{Finding: f}
	}
	matchAns, hasMatch := resp.Answers["code_matches_claim"]
	if !hasMatch {
		// Fail open when code_matches_claim is missing so malformed replies do not flag findings via 1-0.
		return VerifiedFinding{Finding: f}
	}
	bugAns, hasBug := resp.Answers["correctness_bug"]
	codeMatches := clampUnit(matchAns.Noul)
	correctnessBug := clampUnit(bugAns.Noul)
	alreadyGuarded := clampUnit(resp.Answers["already_guarded"].Noul)
	risk := clampUnit(max(1-codeMatches, alreadyGuarded))
	return VerifiedFinding{
		Finding:        f,
		Risk:           risk,
		CodeMatches:    codeMatches,
		CorrectnessBug: correctnessBug,
		AlreadyGuarded: alreadyGuarded,
		LowConfidence:  risk >= riskFlagMin,
		hasBugScore:    hasBug,
	}
}

func snippetFor(snippets map[string]string, f subagents.Finding) string {
	if len(snippets) == 0 {
		return ""
	}
	if f.File != "" && f.Line > 0 {
		if s, ok := snippets[fmt.Sprintf("%s:%d", f.File, f.Line)]; ok {
			return s
		}
	}
	if f.ID != "" {
		if s, ok := snippets[string(f.ID)]; ok {
			return s
		}
	}
	if f.Key != "" {
		if s, ok := snippets[string(f.Key)]; ok {
			return s
		}
	}
	return snippets[f.File]
}

func unverifiedFindings(findings []subagents.Finding) []VerifiedFinding {
	out := make([]VerifiedFinding, len(findings))
	for i, f := range findings {
		out[i] = VerifiedFinding{Finding: f}
	}
	return out
}

func clampUnit(v float64) float64 {
	if math.IsNaN(v) || v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func groupByFile(ordered []subagents.Finding) []fileGroup {
	byFile := map[string]int{}
	var groups []fileGroup
	for idx, f := range ordered {
		pos, exists := byFile[f.File]
		if !exists {
			pos = len(groups)
			byFile[f.File] = pos
			groups = append(groups, fileGroup{file: f.File})
		}
		groups[pos].indices = append(groups[pos].indices, idx)
		groups[pos].findings = append(groups[pos].findings, f)
	}
	multi := groups[:0]
	for _, g := range groups {
		if len(g.findings) >= 2 {
			multi = append(multi, g)
		}
	}
	return multi
}

func dedupeFileGroup(
	ctx context.Context, client *jev.Client, contract jev.Contract, sameQ jev.Question, dedupeMin float64, g fileGroup,
) []int {
	pairs, autoDropped := prefilterDedupePairs(ctx, contract, g)
	if len(pairs) == 0 {
		return autoDropped
	}
	questions := make(map[string]jev.Question, len(pairs))
	for idx, p := range pairs {
		questions[sameIssueKey(idx)] = pairQuestion(sameQ, g.findings[p.i], g.findings[p.j])
	}
	req := jev.Request{
		State: map[string]any{
			"file":     g.file,
			"findings": g.findings,
		},
		Questions: questions,
	}
	resp, err := client.Ask(ctx, req)
	if err != nil {
		return autoDropped
	}
	return append(autoDropped, collectDropped(g.indices, pairs, resp.Answers, dedupeMin)...)
}

func buildPairs(n, limit int) []indexPair {
	var pairs []indexPair
	for i := range n {
		for j := i + 1; j < n; j++ {
			pairs = append(pairs, indexPair{i: i, j: j})
			if len(pairs) >= limit {
				return pairs
			}
		}
	}
	return pairs
}

func sameIssueKey(idx int) string {
	return fmt.Sprintf("same_issue_%d", idx)
}

func pairQuestion(base jev.Question, a, b subagents.Finding) jev.Question {
	instr := map[string]any{}
	if src, ok := base.Instructions.(map[string]any); ok {
		maps.Copy(instr, src)
	} else if base.Instructions != nil {
		instr["base"] = base.Instructions
	}
	instr["pair"] = map[string]any{"a": a, "b": b}
	return jev.Question{
		Type:         base.Type,
		Instructions: instr,
		Criteria:     base.Criteria,
	}
}

func collectDropped(
	indices []int, pairs []indexPair, answers map[string]jev.Answer, dedupeMin float64,
) []int {
	localDrop := make([]bool, len(indices))
	var dropped []int
	for idx, p := range pairs {
		if localDrop[p.i] || localDrop[p.j] {
			continue
		}
		ans, ok := answers[sameIssueKey(idx)]
		if ok && ans.Noul >= dedupeMin {
			localDrop[p.j] = true
			dropped = append(dropped, indices[p.j])
		}
	}
	return dropped
}

func filterDropped(ordered []subagents.Finding, droppedLists [][]int) []subagents.Finding {
	drop := make([]bool, len(ordered))
	for _, list := range droppedLists {
		for _, idx := range list {
			drop[idx] = true
		}
	}
	kept := make([]subagents.Finding, 0, len(ordered))
	for idx, f := range ordered {
		if !drop[idx] {
			kept = append(kept, f)
		}
	}
	return kept
}
