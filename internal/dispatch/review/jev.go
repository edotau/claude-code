package review

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"strings"
	"sync"
	"time"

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
	defaultDedupeMin     = 0.75
	verifyWorkers        = 4
	maxDedupePairs       = 15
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
	if client == nil {
		return Triage(findings, bar, maxFindings)
	}
	deduped := DedupeSemantic(ctx, client, findings)
	triaged := Triage(deduped, bar, maxFindings)
	snippets := snippetsFromCitations(triaged)
	if len(snippets) == 0 {
		return triaged
	}
	verified := VerifyFindings(ctx, client, snippets, triaged)
	for i := 0; i < len(triaged) && i < len(verified); i++ {
		vf := verified[i]
		if vf.LowConfidence && strings.TrimSpace(triaged[i].Reason) == "" {
			triaged[i].Reason = fmt.Sprintf(
				"jev advisory: low factual confidence (risk=%.2f, match=%.2f)",
				vf.Risk, vf.CodeMatches,
			)
		}
	}
	return triaged
}

func snippetsFromCitations(findings []subagents.Finding) map[string]string {
	snippets := map[string]string{}
	for _, f := range findings {
		text := strings.TrimSpace(f.CiteText)
		if text == "" {
			continue
		}
		if f.ID != "" {
			snippets[string(f.ID)] = text
		} else if f.File != "" {
			snippets[f.File] = text
		}
	}
	return snippets
}

// VerifiedFinding pairs a finding with System One factual-grounding and guard checks.
type VerifiedFinding struct {
	Finding        subagents.Finding `json:"finding"`
	Risk           float64           `json:"risk"`
	CodeMatches    float64           `json:"code_matches"`
	CorrectnessBug float64           `json:"correctness_bug"`
	AlreadyGuarded float64           `json:"already_guarded"`
	LowConfidence  bool              `json:"low_confidence"`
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
	out, err := parallel.Map(ctx, verifyWorkers, findings, func(c context.Context, f subagents.Finding) (VerifiedFinding, error) {
		return verifyOne(c, client, snippets, spec, riskFlagMin, f), nil
	})
	if err != nil {
		return unverifiedFindings(findings)
	}
	return out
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
		return dedupeFileGroup(c, client, sameQ, dedupeMin, g), nil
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
	ctx context.Context, client *jev.Client, snippets map[string]string,
	spec verifySpec, riskFlagMin float64, f subagents.Finding,
) VerifiedFinding {
	snippet := snippetFor(snippets, f)
	req := jev.Request{
		State: map[string]any{
			"diff":    map[string]any{"hunk": snippet},
			"code":    map[string]any{"context": snippet},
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
	codeMatches := clampUnit(matchAns.Noul)
	correctnessBug := clampUnit(resp.Answers["correctness_bug"].Noul)
	alreadyGuarded := clampUnit(resp.Answers["already_guarded"].Noul)
	risk := clampUnit(max(1-codeMatches, alreadyGuarded))
	return VerifiedFinding{
		Finding:        f,
		Risk:           risk,
		CodeMatches:    codeMatches,
		CorrectnessBug: correctnessBug,
		AlreadyGuarded: alreadyGuarded,
		LowConfidence:  risk >= riskFlagMin,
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
	ctx context.Context, client *jev.Client, sameQ jev.Question, dedupeMin float64, g fileGroup,
) []int {
	pairs := buildPairs(len(g.findings), maxDedupePairs)
	questions := make(map[string]jev.Question, len(pairs))
	for _, p := range pairs {
		questions[pairKey(p.i, p.j)] = pairQuestion(sameQ, g.findings[p.i], g.findings[p.j])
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
		return nil
	}
	return collectDropped(g.indices, pairs, resp.Answers, dedupeMin)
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

func pairKey(i, j int) string {
	return fmt.Sprintf("pair_%d_%d", i, j)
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
	for _, p := range pairs {
		if localDrop[p.i] || localDrop[p.j] {
			continue
		}
		ans, ok := answers[pairKey(p.i, p.j)]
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
