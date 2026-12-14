package agents

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/subagents"
)

const (
	PresetReviewSwarm    = "review-swarm"
	PresetReviewSimplify = "review-simplify"
)

// SwarmFinding is a deduplicated, prioritized review finding aggregated across read-only swarm leaves.
type SwarmFinding struct {
	File       string   `json:"file"`
	Line       int      `json:"line,omitempty"`
	Symbol     string   `json:"symbol,omitempty"`
	Category   string   `json:"category"`
	Severity   string   `json:"severity"`
	Confidence string   `json:"confidence"`
	Bucket     string   `json:"bucket"`
	Issue      string   `json:"issue"`
	Why        string   `json:"why,omitempty"`
	Fix        string   `json:"fix,omitempty"`
	Assumption string   `json:"assumption,omitempty"`
	Reviewers  []string `json:"reviewers,omitempty"`
}

var swarmFindingSchema = json.RawMessage(`{"type":"object","properties":{` +
	`"findings":{"type":"array","items":{"type":"object","properties":{` +
	`"file":{"type":"string"},"line":{"type":"integer"},"symbol":{"type":"string"},` +
	`"category":{"type":"string"},"severity":{"type":"string","enum":["high","medium","low"]},` +
	`"confidence":{"type":"string","enum":["high","medium","low"]},` +
	`"issue":{"type":"string"},"why":{"type":"string"},"fix":{"type":"string"},` +
	`"assumption":{"type":"string"}},"required":["file","issue","severity","confidence"]}},` +
	`"open_questions":{"type":"array","items":{"type":"string"}}},"required":["findings"]}`)

const (
	swarmROTail = " Read-only review pass: do not edit files, apply patches, stage, or commit. " +
		"Report only concrete, high-signal issues with file, line or symbol, why it matters, recommended fix, " +
		"and confidence; skip nits and style churn. Do not file missing tests as techdebt (R39). " +
		"Return JSON matching the schema with findings (empty array if clean) and optional open_questions."
)

func boolPtr(v bool) *bool { return &v }

func expandSwarmPreset(req SwarmRequest) (SwarmRequest, error) {
	preset := strings.ToLower(strings.TrimSpace(req.Preset))
	if preset == "" {
		return req, nil
	}
	if preset == "review-and-simplify" || preset == "review-and-simplify-changes" {
		preset = PresetReviewSimplify
	}
	if preset != PresetReviewSwarm && preset != PresetReviewSimplify {
		return SwarmRequest{}, fmt.Errorf("swarm: unknown preset %q (want %s or %s)",
			req.Preset, PresetReviewSwarm, PresetReviewSimplify)
	}
	req.Preset = preset
	req.ReadOnly = boolPtr(true)
	if len(bytesTrim(req.Schema)) == 0 {
		req.Schema = swarmFindingSchema
	}
	if len(req.Tasks) == 0 {
		req.Tasks = defaultPresetTasks(preset, strings.TrimSpace(req.Context) != "")
	} else {
		req.Tasks = slices.Clone(req.Tasks)
		for i := range req.Tasks {
			req.Tasks[i].ReadOnly = boolPtr(true)
		}
	}
	return req, nil
}

func defaultPresetTasks(preset string, hasContext bool) []SwarmTask {
	if preset == PresetReviewSimplify {
		return reviewSimplifyTasks(hasContext)
	}
	return reviewSwarmTasks(hasContext)
}

func reviewSwarmTasks(hasContext bool) []SwarmTask {
	tools := !hasContext
	role := ""
	if !tools {
		role = string(subagents.RoleReviewer)
	}
	return []SwarmTask{
		{
			Key: "regression", Lens: "regression", Role: role, Tools: boolPtr(tools), ReadOnly: boolPtr(true),
			Brief: "Intent and Regression Review: check unintended behavior drift outside scope, broken edge cases " +
				"or fallbacks, caller/callee contract drift, and missing adjacent flow updates." + swarmROTail,
		},
		{
			Key: "security", Lens: "security", Role: role, Tools: boolPtr(tools), ReadOnly: boolPtr(true),
			Brief: "Security and Privacy Review: check missing authn/authz checks, unsafe input/injection/validation " +
				"gaps, secret/token exposure, and risky defaults or trust-boundary mistakes." + swarmROTail,
		},
		{
			Key: "reliability", Lens: "reliability", Role: role, Tools: boolPtr(tools), ReadOnly: boolPtr(true),
			Brief: "Performance and Reliability Review: check duplicate work or I/O, hot-path allocations, leaks, " +
				"missing cleanup, retry storms, and ordering, race, or cancellation bugs." + swarmROTail,
		},
		{
			Key: "contracts", Lens: "contracts", Role: role, Tools: boolPtr(tools), ReadOnly: boolPtr(true),
			Brief: "Contracts and Coverage Review: check API, schema, type, or config mismatches, compatibility " +
				"fallout, weakened assertions, and missing error-path guards." + swarmROTail,
		},
	}
}

func reviewSimplifyTasks(hasContext bool) []SwarmTask {
	otherTools := !hasContext
	otherRole := ""
	if !otherTools {
		otherRole = string(subagents.RoleReviewer)
	}
	return []SwarmTask{
		{
			// Reuse search inspects sibling helpers across the repo under strict read-only tool clamping.
			Key: "reuse", Lens: "reuse", Tools: boolPtr(true), ReadOnly: boolPtr(true),
			Brief: "Code Reuse Review: search existing helpers, utilities, or stdlib calls solving the same problem; " +
				"flag duplicated functions or inline re-implementations. State the assumption making any cut safe." +
				swarmROTail,
		},
		{
			Key: "quality", Lens: "quality", Role: otherRole, Tools: boolPtr(otherTools), ReadOnly: boolPtr(true),
			Brief: "Code Quality Review: check redundant/derived state, parameter sprawl, copy-paste variations, " +
				"leaky abstractions or layer violations, and stringly-typed values where typed contracts exist." +
				swarmROTail,
		},
		{
			Key: "efficiency", Lens: "efficiency", Role: otherRole, Tools: boolPtr(otherTools), ReadOnly: boolPtr(true),
			Brief: "Efficiency Review: check repeated work, duplicate reads/calls, sequential independent work that " +
				"can run concurrently, hot-path bloat, redundant pre-checks, and unbounded scans or leaks." +
				swarmROTail,
		},
		{
			Key: "clarity", Lens: "clarity", Role: otherRole, Tools: boolPtr(otherTools), ReadOnly: boolPtr(true),
			Brief: "Clarity and Standards Review: check local caps (<=50-line functions, <=4 nesting, downward " +
				"layers), needless complexity, overly clever compression, and dead abstractions." + swarmROTail,
		},
	}
}

func composeSwarmBrief(req SwarmRequest, t SwarmTask) string {
	var parts []string
	if intent := strings.TrimSpace(req.Intent); intent != "" {
		parts = append(parts, "## Intent\n"+intent)
	}
	if ctxText := strings.TrimSpace(req.Context); ctxText != "" {
		parts = append(parts, "## Scope\n"+ctxText)
	}
	parts = append(parts, strings.TrimSpace(t.Brief))
	return strings.Join(parts, "\n\n")
}

type swarmFindingsPayload struct {
	Findings      []SwarmFinding `json:"findings"`
	OpenQuestions []string       `json:"open_questions"`
}

func collectSwarmFindings(leaves []SwarmLeaf) ([]SwarmFinding, []string) {
	var merged []SwarmFinding
	var questions []string
	seenQ := map[string]bool{}
	for _, leaf := range leaves {
		payload, ok := parseLeafFindings(leaf)
		if !ok {
			continue
		}
		reviewer := cmp.Or(leaf.Lens, leaf.Key)
		for _, f := range payload.Findings {
			norm, valid := normalizeSwarmFinding(f, reviewer)
			if !valid {
				continue
			}
			merged = mergeSwarmFinding(merged, norm)
		}
		for _, q := range payload.OpenQuestions {
			trimmed := strings.TrimSpace(q)
			if trimmed != "" && !seenQ[trimmed] {
				seenQ[trimmed] = true
				questions = append(questions, trimmed)
			}
		}
	}
	sortSwarmFindings(merged)
	return merged, questions
}

func parseLeafFindings(leaf SwarmLeaf) (swarmFindingsPayload, bool) {
	raw := bytesTrim(leaf.Handback)
	if len(raw) == 0 {
		ans := strings.TrimSpace(leaf.Answer)
		if strings.HasPrefix(ans, "{") && json.Valid([]byte(ans)) {
			raw = json.RawMessage(ans)
		}
	}
	if len(raw) == 0 {
		return swarmFindingsPayload{}, false
	}
	var payload swarmFindingsPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return swarmFindingsPayload{}, false
	}
	return payload, len(payload.Findings) > 0 || len(payload.OpenQuestions) > 0
}

func normalizeSwarmFinding(f SwarmFinding, reviewer string) (SwarmFinding, bool) {
	f.File = strings.TrimSpace(f.File)
	f.Symbol = strings.TrimSpace(f.Symbol)
	f.Issue = strings.TrimSpace(f.Issue)
	if f.File == "" || f.Issue == "" {
		return SwarmFinding{}, false
	}
	f.Category = strings.ToLower(cmp.Or(strings.TrimSpace(f.Category), reviewer))
	f.Severity = normalizeSwarmRank(f.Severity, "medium")
	f.Confidence = normalizeSwarmRank(f.Confidence, "medium")
	f.Bucket = findingBucket(f.Severity, f.Confidence)
	f.Why = strings.TrimSpace(f.Why)
	f.Fix = strings.TrimSpace(f.Fix)
	f.Assumption = strings.TrimSpace(f.Assumption)
	if reviewer != "" {
		f.Reviewers = []string{reviewer}
	}
	return f, true
}

func normalizeSwarmRank(raw, fallback string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "critical", "high":
		return "high"
	case "medium", "med":
		return "medium"
	case "low":
		return "low"
	default:
		return fallback
	}
}

func findingBucket(severity, confidence string) string {
	if severity == "high" && confidence == "high" {
		return "fix_now"
	}
	if severity == "high" || severity == "medium" {
		return "fix_soon"
	}
	return "optional"
}

func mergeSwarmFinding(list []SwarmFinding, cand SwarmFinding) []SwarmFinding {
	for i := range list {
		if !sameSwarmFinding(list[i], cand) {
			continue
		}
		if rankScore(cand.Severity) > rankScore(list[i].Severity) {
			list[i].Severity = cand.Severity
		}
		if rankScore(cand.Confidence) > rankScore(list[i].Confidence) {
			list[i].Confidence = cand.Confidence
		}
		list[i].Bucket = findingBucket(list[i].Severity, list[i].Confidence)
		if list[i].Fix == "" {
			list[i].Fix = cand.Fix
		}
		if list[i].Why == "" {
			list[i].Why = cand.Why
		}
		for _, r := range cand.Reviewers {
			if !slices.Contains(list[i].Reviewers, r) {
				list[i].Reviewers = append(list[i].Reviewers, r)
			}
		}
		return list
	}
	return append(list, cand)
}

func sameSwarmFinding(a, b SwarmFinding) bool {
	if !strings.EqualFold(a.File, b.File) {
		return false
	}
	if a.Symbol != "" && b.Symbol != "" && !strings.EqualFold(a.Symbol, b.Symbol) {
		return false
	}
	nearLine := a.Line > 0 && b.Line > 0 && absInt(a.Line-b.Line) <= 3
	sameSym := a.Symbol != "" && strings.EqualFold(a.Symbol, b.Symbol)
	if !nearLine && !sameSym {
		return false
	}
	return sameNormalizedIssue(a.Issue, b.Issue)
}

func sameNormalizedIssue(a, b string) bool {
	na, nb := normalizeIssueTokens(a), normalizeIssueTokens(b)
	if len(na) == 0 || len(nb) == 0 {
		return false
	}
	// Shared prose is not evidence that two distinct resources or identifiers describe the same defect.
	return slices.Equal(na, nb)
}

func normalizeIssueTokens(s string) []string {
	var out []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			tok := cur.String()
			if !slices.Contains(out, tok) {
				out = append(out, tok)
			}
			cur.Reset()
		}
	}
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return out
}

func sortSwarmFindings(list []SwarmFinding) {
	slices.SortStableFunc(list, func(a, b SwarmFinding) int {
		return cmp.Or(
			cmp.Compare(bucketOrder(a.Bucket), bucketOrder(b.Bucket)),
			cmp.Compare(rankScore(b.Severity), rankScore(a.Severity)),
			cmp.Compare(rankScore(b.Confidence), rankScore(a.Confidence)),
			strings.Compare(a.File, b.File),
			cmp.Compare(a.Line, b.Line),
		)
	})
}

func bucketOrder(bucket string) int {
	switch bucket {
	case "fix_now":
		return 0
	case "fix_soon":
		return 1
	default:
		return 2
	}
}

func rankScore(rank string) int {
	switch rank {
	case "high":
		return 3
	case "medium":
		return 2
	default:
		return 1
	}
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
