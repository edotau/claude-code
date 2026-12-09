package bank

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/platform/jev"
	"github.com/edotau/claude-code/internal/platform/textx"
)

const (
	feedbackClassifyContract = "feedback_classify"
	feedbackDedupContract    = "feedback_dedup"
	defaultClassifyProb      = 0.55
	defaultClassifyMargin    = 1.35
	defaultSameTopicMin      = 0.65
)

var loadBankDecisionRegistry = sync.OnceValues(func() (*jev.Registry, error) {
	return jev.LoadRegistry(assets.DecisionDefaults())
})

// refineFeedbackWithJev refines inferred category and top-3 target match in one prefix-cached batch (R40 fail-open).
func refineFeedbackWithJev(
	ctx context.Context, client *jev.Client, candidate memo.Note, res FeedbackResolution,
) FeedbackResolution {
	if client == nil {
		return res
	}
	reg, err := loadBankDecisionRegistry()
	if err != nil {
		return res
	}
	cls, hasCls := reg.Contracts[feedbackClassifyContract]
	dedup, hasDedup := reg.Contracts[feedbackDedupContract]
	req := buildFeedbackJevRequest(candidate, res, cls, hasCls, dedup, hasDedup)
	if len(req.Questions) == 0 {
		return res
	}
	resp, err := client.Ask(ctx, req)
	if err != nil || len(resp.Answers) == 0 {
		return res
	}
	return applyFeedbackJevAnswers(res, resp.Answers, cls, hasCls, dedup, hasDedup)
}

func buildFeedbackJevRequest(
	candidate memo.Note, res FeedbackResolution,
	cls jev.Contract, hasCls bool, dedup jev.Contract, hasDedup bool,
) jev.Request {
	questions := map[string]jev.Question{}
	if hasCls && res.Inferred {
		if q, ok := cls.Question("category"); ok {
			questions["category"] = q
		}
	}
	existing := make([]map[string]any, 0, len(res.Matches))
	if hasDedup && len(res.Matches) > 0 {
		if q, ok := dedup.Question("same_topic"); ok {
			for i, m := range res.Matches {
				existing = append(existing, map[string]any{
					"path": m.Path, "name": m.Name, "description": m.Description, "category": string(m.Category),
				})
				questions[fmt.Sprintf("same_topic_%d", i)] = bindExistingQuestion(q, i)
			}
		}
	}
	links := make([]string, 0, len(candidate.CodeLinks))
	for _, l := range candidate.CodeLinks {
		if ref := l.String(); ref != "" {
			links = append(links, ref)
		}
	}
	noteObj := map[string]any{
		"name":        candidate.Frontmatter.Name,
		"description": candidate.Frontmatter.Description,
		"body":        textx.Truncate(strings.TrimSpace(candidate.Body), 600),
		"links":       links,
	}
	return jev.Request{
		State:     map[string]any{"note": noteObj, "candidate": noteObj, "existing": existing},
		Questions: questions,
	}
}

func bindExistingQuestion(q jev.Question, idx int) jev.Question {
	out := q
	ref := fmt.Sprintf("existing[%d]", idx)
	if inst, ok := q.Instructions.(map[string]any); ok {
		cloned := maps.Clone(inst)
		cloned["existing"] = ref
		out.Instructions = cloned
		return out
	}
	out.Instructions = map[string]any{"question": q.Instructions, "existing": ref}
	return out
}

func applyFeedbackJevAnswers(
	res FeedbackResolution, answers map[string]jev.Answer,
	cls jev.Contract, hasCls bool, dedup jev.Contract, hasDedup bool,
) FeedbackResolution {
	if hasCls && res.Inferred {
		if ans, ok := answers["category"]; ok {
			minProb := cls.Threshold("choice_min_prob", defaultClassifyProb)
			minMargin := cls.Threshold("margin_min", defaultClassifyMargin)
			cat := memo.FeedbackCategory(strings.ToLower(strings.TrimSpace(ans.Choice)))
			if cat.IsValid() && ans.TopProb() >= minProb && ans.Margin() >= minMargin {
				res.Category = cat
			}
		}
	}
	if hasDedup && len(res.Matches) > 0 {
		minTopic := dedup.Threshold("same_topic_min", defaultSameTopicMin)
		bestIdx, bestProb := -1, minTopic
		for i := range res.Matches {
			if ans, ok := answers[fmt.Sprintf("same_topic_%d", i)]; ok && ans.Noul >= bestProb {
				bestIdx, bestProb = i, ans.Noul
			}
		}
		if bestIdx >= 0 {
			res.TargetPath = res.Matches[bestIdx].Path
		}
	}
	return res
}
