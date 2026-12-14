package remember

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/jev"
	"github.com/edotau/claude-code/internal/platform/textx"
)

const (
	memoryFilterContract     = "memory_filter"
	memoryCaptureContract    = "memory_capture"
	maxFilterCandidates      = 3 // Jev answers one request at a time: 3 candidates x 2 questions took 365 ms (2026-12-14)
	maxCandidateBodyRunes    = 500
	maxCaptureUserRunes      = 500
	maxCaptureAssistantRunes = 2000
	defaultInjectionMax      = 0.7
	defaultContradictsMin    = 0.7
	defaultRelevantMin       = 0.45
	defaultActionableMin     = 0.55
	defaultCaptureMin        = 0.65
	defaultChoiceMinProb     = 0.6
)

// filterQuestionNames are asked per candidate. actionable and contradicts_premise were dropped on 2026-12-14: with
// them the batch took ~615 ms and timed out behind guide; relevance and injection screening fit in ~365 ms.
var filterQuestionNames = []string{"relevant", "prompt_injection"}

var loadMemoryRegistry = sync.OnceValues(func() (*jev.Registry, error) {
	return jev.LoadRegistry(assets.DecisionDefaults())
})

func loadContract(name string) (jev.Contract, bool) {
	reg, err := loadMemoryRegistry()
	if err != nil {
		return jev.Contract{}, false
	}
	c, ok := reg.Contracts[name]
	return c, ok
}

// filterPromptHits screens the top maxFilterCandidates recall hits in one prefix-cached Jev batch, failing open
// on errors; hits past the batch are not offered, since none of them was screened.
func filterPromptHits(
	ctx context.Context, client *jev.Client, prompt, cwd string, hits []memo.RecallHit,
) []memo.RecallHit {
	if client == nil || len(hits) == 0 || strings.TrimSpace(prompt) == "" {
		return hits
	}
	contract, ok := loadContract(memoryFilterContract)
	if !ok {
		return hits
	}
	batch := hits[:min(len(hits), maxFilterCandidates)]
	req, ok := buildFilterRequest(contract, prompt, cwd, batch)
	if !ok {
		return hits
	}
	resp, err := client.Ask(ctx, req)
	if err != nil || len(resp.Answers) == 0 {
		return hits
	}
	return rankFilteredHits(contract, batch, resp.Answers)
}

func buildFilterRequest(
	contract jev.Contract, prompt, cwd string, batch []memo.RecallHit,
) (jev.Request, bool) {
	candidates := make([]map[string]any, len(batch))
	questions := make(map[string]jev.Question, len(batch)*len(filterQuestionNames))
	for i, hit := range batch {
		candidates[i] = buildFilterCandidate(i, hit)
		for _, qName := range filterQuestionNames {
			q, ok := contract.Question(qName)
			if !ok {
				return jev.Request{}, false
			}
			questions[fmt.Sprintf("%s_%d", qName, i)] = cloneQuestionForCandidate(q, i)
		}
	}
	return jev.Request{
		State: map[string]any{
			"prompt":     prompt,
			"context":    map[string]any{"cwd": cwd},
			"candidates": candidates,
		},
		Questions: questions,
	}, true
}

func buildFilterCandidate(idx int, hit memo.RecallHit) map[string]any {
	id := string(hit.DocID)
	if id == "" {
		id = hit.Path
	}
	if id == "" {
		id = fmt.Sprintf("candidate-%d", idx)
	}
	body := hit.Snippet
	if strings.TrimSpace(body) == "" {
		body = hit.Description
	}
	kind := "note"
	if prefix, _, ok := strings.Cut(filepath.ToSlash(hit.Path), "/"); ok && prefix != "" {
		kind = prefix
	}
	out := map[string]any{
		"id":    id,
		"title": hit.Name,
		"body":  textx.Truncate(strings.TrimSpace(body), maxCandidateBodyRunes),
		"kind":  kind,
	}
	if hit.Category.IsValid() {
		out["category"] = string(hit.Category)
	}
	return out
}

func cloneQuestionForCandidate(q jev.Question, idx int) jev.Question {
	out := q
	ref := fmt.Sprintf("candidates[%d]", idx)
	if inst, ok := q.Instructions.(map[string]any); ok {
		cloned := maps.Clone(inst)
		cloned["candidate"] = ref
		out.Instructions = cloned
		return out
	}
	out.Instructions = map[string]any{"question": q.Instructions, "candidate": ref}
	return out
}

func rankFilteredHits(
	contract jev.Contract, batch []memo.RecallHit, answers map[string]jev.Answer,
) []memo.RecallHit {
	injMax := contract.Threshold("injection_max", defaultInjectionMax)
	conMin := contract.Threshold("contradicts_min", defaultContradictsMin)
	relMin := contract.Threshold("relevant_min", defaultRelevantMin)
	actMin := contract.Threshold("actionable_min", defaultActionableMin)

	var conflicts, actionable, relevant []memo.RecallHit
	for i, hit := range batch {
		inj, okInj := answers[fmt.Sprintf("prompt_injection_%d", i)]
		if okInj && inj.Noul >= injMax {
			continue
		}
		con, okCon := answers[fmt.Sprintf("contradicts_premise_%d", i)]
		if okCon && con.Noul >= conMin {
			conflicts = append(conflicts, withConflictPrefix(hit))
			continue
		}
		rel, okRel := answers[fmt.Sprintf("relevant_%d", i)]
		act, okAct := answers[fmt.Sprintf("actionable_%d", i)]
		if okRel && rel.Noul >= relMin {
			if okAct && act.Noul >= actMin {
				actionable = append(actionable, hit)
			} else {
				relevant = append(relevant, hit)
			}
		}
	}
	out := make([]memo.RecallHit, 0, len(conflicts)+len(actionable)+len(relevant))
	out = append(out, conflicts...)
	out = append(out, actionable...)
	out = append(out, relevant...)
	return out
}

func withConflictPrefix(hit memo.RecallHit) memo.RecallHit {
	if strings.HasPrefix(hit.Description, "[conflict]") {
		return hit
	}
	if hit.Description == "" {
		hit.Description = "[conflict]"
		return hit
	}
	hit.Description = "[conflict] " + hit.Description
	return hit
}

// captureWithJev falls back to System One semantic capture when regex tags matched nothing, failing open on errors.
func captureWithJev(ctx context.Context, h *handler, in event.HookInput) (int, error) {
	if h == nil || h.opts.Jev == nil {
		return 0, nil
	}
	userText, assistantText := captureTurnSnippets(in)
	if userText == "" && assistantText == "" {
		return 0, nil
	}
	contract, ok := loadContract(memoryCaptureContract)
	if !ok {
		return 0, nil
	}
	resp, err := h.opts.Jev.Ask(ctx, jev.Request{
		State: map[string]any{
			"turn": map[string]any{
				"user":      userText,
				"assistant": assistantText,
				"outcome":   string(in.Event),
			},
		},
		Questions: contract.Questions,
	})
	if err != nil {
		return 0, nil
	}
	fact, okFact := resp.Answers["lasting_fact"]
	if !okFact || fact.Noul < contract.Threshold("capture_min", defaultCaptureMin) {
		return 0, nil
	}
	tag := mapCaptureKind(resp.Answers["kind"], contract.Threshold("choice_min_prob", defaultChoiceMinProb))
	if tag == "" {
		return 0, nil
	}
	summary := assistantText
	if summary == "" {
		summary = userText
	}
	oneLine := strings.Join(strings.Fields(summary), " ")
	file := h.memState(candidatesFile)
	known := fsx.Tail(file, candidatesTail)
	row := h.candidate(h.newLearningBase(in), tag, oneLine)
	_, added, err := h.appendCandidate(file, known, row)
	if err != nil {
		return 0, err
	}
	if added {
		return 1, nil
	}
	return 0, nil
}

func captureTurnSnippets(in event.HookInput) (userText, assistantText string) {
	userText = textx.Truncate(strings.TrimSpace(in.TypedPrompt()), maxCaptureUserRunes)
	texts := assistantTexts(in.TranscriptPath, true)
	if last := strings.TrimSpace(in.LastAssistantMessage); last != "" {
		if len(texts) == 0 || strings.TrimSpace(texts[len(texts)-1]) != last {
			texts = append(texts, last)
		}
	}
	assistantText = textx.Truncate(strings.TrimSpace(strings.Join(texts, "\n")), maxCaptureAssistantRunes)
	return userText, assistantText
}

func mapCaptureKind(kind jev.Answer, minProb float64) string {
	if kind.Choice == "" || kind.Choice == "none" || kind.TopProb() < minProb {
		return ""
	}
	switch kind.Choice {
	case "feedback":
		return "NOTE"
	case "decision":
		return "DECISION"
	case "gotcha":
		return "BUG"
	default:
		return ""
	}
}
