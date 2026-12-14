package guide

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/platform/jev"
	"github.com/edotau/claude-code/internal/platform/semroute"
	"github.com/edotau/claude-code/internal/tools/instruction"
)

const (
	stage1MaxHits         = 12
	stage1SummaryMaxChars = 120
	stage2ExcerptMaxChars = 700
	defaultNeedsSkillMin  = 0.4
	defaultFitsMin        = 0.55
	defaultShortlist      = 3
)

type candidateMeta struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Summary string   `json:"summary"`
	Headers string   `json:"headers,omitempty"`
	Paths   []string `json:"paths,omitempty"`
	Excerpt string   `json:"excerpt"`
}

var loadSkillContract = sync.OnceValues(func() (jev.Contract, error) {
	reg, err := jev.LoadRegistry(assets.DecisionDefaults())
	if err != nil {
		return jev.Contract{}, err
	}
	contract, ok := reg.Contracts["skill_suggest"]
	if !ok {
		return jev.Contract{}, errors.New("guide: missing skill_suggest contract")
	}
	return contract, nil
})

// filterPromptLexicalHits keeps path/trigger hits intact; with the semantic table installed, multi-hit lexical rows
// are cut to the cosine shortlist (Jev verify only when skill_suggest.semantic_verify is set), else two-stage Jev.
func filterPromptLexicalHits(
	ctx context.Context, client *jev.Client, table *semroute.Table, prompt string, hits []instruction.Hit,
) ([]instruction.Hit, bool) {
	if client == nil || strings.TrimSpace(prompt) == "" {
		return hits, false
	}
	var keptMapped, lexical []instruction.Hit
	for _, h := range hits {
		if h.Reason == "lexical" {
			lexical = append(lexical, h)
		} else {
			keptMapped = append(keptMapped, h)
		}
	}
	if len(lexical) <= 1 {
		return hits, false
	}
	jctx, cancel := jevWindow(ctx, time.Now())
	defer cancel()
	if contract, err := loadSkillContract(); err == nil {
		if shortlist, ok := semanticShortlist(table, contract, prompt, lexical); ok {
			if contract.Threshold("semantic_verify", 0) <= 0 {
				// Jev cannot verify inside the window (measured 2026-12-14: 323-481 ms per stage-2 call against a
				// 400 ms window), so the cosine shortlist is the answer and Jev stays free for remember's filter.
				return append(keptMapped, shortlist...), false
			}
			verified, promoted := verifyShortlist(jctx, client, contract, prompt, shortlist)
			return append(keptMapped, verified...), promoted
		}
	}
	verified, promoted := rerankHits(jctx, client, prompt, lexical)
	return append(keptMapped, verified...), promoted
}

// verifyShortlist is stage 2 alone on a shortlist cut without Jev; a failed or late verify keeps the shortlist.
func verifyShortlist(
	ctx context.Context, client *jev.Client, contract jev.Contract, prompt string, shortlist []instruction.Hit,
) ([]instruction.Hit, bool) {
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) < stage2Floor {
		return shortlist, false
	}
	verified, err := stage2Verify(ctx, client, contract, prompt, shortlist)
	if err != nil {
		return shortlist, false
	}
	return verified, len(verified) > 0
}

// stage2Floor is the window left after stage 1 below which the verify call is not started (one call measured 210 ms on
// 2026-12-04 and 323-481 ms on 2026-12-14).
const stage2Floor = 250 * time.Millisecond

// jevReplyMargin is the part of the module deadline kept for the fail-open reply after Jev gives up.
const jevReplyMargin = 60 * time.Millisecond

// jevWindow is one deadline for both Jev stages: guideJevTimeout from now, ending jevReplyMargin before the module's
// own deadline, so a slow Jev falls back to the plain hits instead of the engine dropping the whole reply as overrun.
func jevWindow(ctx context.Context, now time.Time) (context.Context, context.CancelFunc) {
	end := now.Add(guideJevTimeout)
	if dl, ok := ctx.Deadline(); ok && dl.Add(-jevReplyMargin).Before(end) {
		end = dl.Add(-jevReplyMargin)
	}
	return context.WithDeadline(ctx, end)
}

// rerankHits runs two-stage Jev progressive disclosure on lexical hits and fails open to hits on error.
func rerankHits(ctx context.Context, client *jev.Client, prompt string, hits []instruction.Hit) ([]instruction.Hit, bool) {
	if client == nil || len(hits) <= 1 || strings.TrimSpace(prompt) == "" {
		return hits, false
	}
	contract, err := loadSkillContract()
	if err != nil {
		return hits, false
	}
	shortlisted, needed, err := stage1Skim(ctx, client, contract, prompt, hits)
	if err != nil {
		return hits, false
	}
	if !needed || len(shortlisted) == 0 {
		return nil, false
	}
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) < stage2Floor {
		return shortlisted, false // one Jev call takes ~210 ms: verify cannot finish, so stage 1's ranked cut stands
	}
	verified, err := stage2Verify(ctx, client, contract, prompt, shortlisted)
	if err != nil {
		return shortlisted, false
	}
	return verified, len(verified) > 0
}

func stage1Skim(
	ctx context.Context,
	client *jev.Client,
	contract jev.Contract,
	prompt string,
	hits []instruction.Hit,
) ([]instruction.Hit, bool, error) {
	needsQ, ok := contract.Question("needs_skill")
	if !ok {
		return nil, false, errors.New("guide: missing needs_skill question")
	}
	skimmed := slices.Clone(hits[:min(len(hits), stage1MaxHits)])
	req := jev.Request{
		State: map[string]any{"prompt": prompt},
		Questions: map[string]jev.Question{
			"needs_skill": needsQ,
			"pick": jev.Choice(map[string]any{
				"question": "Which skill or rule section best fits `prompt`?",
				"inspect":  "`prompt`",
			}, buildChoiceOptions(skimmed)),
		},
	}
	resp, err := client.Ask(ctx, req)
	if err != nil {
		return nil, false, err
	}
	needsMin := contract.Threshold("needs_skill_min", defaultNeedsSkillMin)
	if needs, has := resp.Answers["needs_skill"]; has && needs.Noul < needsMin {
		return nil, false, nil
	}
	sortByPickProb(skimmed, resp.Answers["pick"].Probabilities)
	shortlist := max(int(contract.Threshold("shortlist", defaultShortlist)), 1)
	if len(skimmed) > shortlist {
		skimmed = skimmed[:shortlist]
	}
	return skimmed, true, nil
}

func stage2Verify(
	ctx context.Context,
	client *jev.Client,
	contract jev.Contract,
	prompt string,
	shortlisted []instruction.Hit,
) ([]instruction.Hit, error) {
	fitsQ, ok := contract.Question("fits")
	if !ok {
		return nil, errors.New("guide: missing fits question")
	}
	candidates := make([]candidateMeta, len(shortlisted))
	questions := make(map[string]jev.Question, len(shortlisted)+1)
	questions["pick"] = jev.Choice(map[string]any{
		"question": "Which candidate in `candidates` best fits `prompt`?",
		"inspect":  "`prompt` and `candidates`",
	}, buildChoiceOptions(shortlisted))
	for i, hit := range shortlisted {
		candidates[i] = buildCandidate(hit.Section)
		questions[fmt.Sprintf("fits_%d", i)] = cloneFitsQuestion(fitsQ, i, candidates[i])
	}
	resp, err := client.Ask(ctx, jev.Request{
		State:     map[string]any{"prompt": prompt, "candidates": candidates},
		Questions: questions,
	})
	if err != nil {
		return nil, err
	}
	fitsMin := contract.Threshold("fits_min", defaultFitsMin)
	var kept []instruction.Hit
	for i, hit := range shortlisted {
		if ans, has := resp.Answers[fmt.Sprintf("fits_%d", i)]; has && ans.Noul >= fitsMin {
			kept = append(kept, hit)
		}
	}
	if len(kept) == 0 {
		return nil, nil
	}
	sortByPickProb(kept, resp.Answers["pick"].Probabilities)
	return kept, nil
}

func buildChoiceOptions(hits []instruction.Hit) jev.OrderedMap {
	opts := make(jev.OrderedMap, 0, len(hits))
	for _, hit := range hits {
		opts = append(opts, jev.OrderedEntry{
			Key:   string(hit.Section.ID),
			Value: stage1Summary(hit.Section),
		})
	}
	return opts
}

func sortByPickProb(hits []instruction.Hit, probs map[string]float64) {
	slices.SortStableFunc(hits, func(a, b instruction.Hit) int {
		return cmp.Compare(probs[string(b.Section.ID)], probs[string(a.Section.ID)])
	})
}

func buildCandidate(sec instruction.Section) candidateMeta {
	name := strings.TrimSpace(sec.Title)
	if name == "" {
		name = strings.TrimSpace(sec.Heading)
	}
	if name == "" {
		name = string(sec.Source)
	}
	return candidateMeta{
		ID:      string(sec.ID),
		Name:    name,
		Summary: stage1Summary(sec),
		Headers: strings.TrimSpace(sec.Heading),
		Paths:   slices.Clone(sec.Paths),
		Excerpt: truncateRunes(strings.TrimSpace(sec.Body), stage2ExcerptMaxChars),
	}
}

func cloneFitsQuestion(fits jev.Question, index int, cand candidateMeta) jev.Question {
	out := fits
	inst := make(map[string]any)
	if src, ok := fits.Instructions.(map[string]any); ok {
		for k, v := range src {
			inst[k] = v
		}
	}
	inst["candidate_index"] = index
	inst["candidate"] = cand
	out.Instructions = inst
	return out
}

func stage1Summary(sec instruction.Section) string {
	title := strings.TrimSpace(sec.Title)
	if title == "" {
		title = strings.TrimSpace(sec.Heading)
	}
	body := strings.Join(strings.Fields(sec.Body), " ")
	var summary string
	switch {
	case title != "" && body != "":
		summary = title + ": " + body
	case title != "":
		summary = title
	case body != "":
		summary = body
	default:
		summary = string(sec.ID)
	}
	if utf8.RuneCountInString(summary) <= stage1SummaryMaxChars {
		return summary
	}
	return truncateRunes(summary, stage1SummaryMaxChars-3) + "..."
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	count := 0
	for idx := range s {
		if count == maxRunes {
			return s[:idx]
		}
		count++
	}
	return s
}
