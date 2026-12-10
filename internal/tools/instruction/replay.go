package instruction

import (
	"cmp"
	"context"
	"slices"
)

// ReplaySession is one recorded session's typed prompts, oldest first; it stands for one context window.
type ReplaySession struct {
	ID      string
	Prompts []string
}

// ReplayPolicy says which prompts of a window trigger recall and which lexical hits are kept.
type ReplayPolicy struct {
	Name      string  `json:"name"`
	FirstOnly bool    `json:"first_only,omitempty"` // only a window's first prompt triggers
	Floor     float64 `json:"floor,omitempty"`      // a lexical hit scoring below it is left out
	RulesOnly bool    `json:"rules_only,omitempty"` // a lexical hit from outside a rules directory is left out
}

// ReplayLeft is one section the first policy offered in a window and this policy never did.
type ReplayLeft struct {
	Prompt  string    `json:"prompt"`
	Section SectionID `json:"section"`
	Score   float64   `json:"score"`
	Reason  string    `json:"reason"`
}

// ReplayRow is one policy's totals over every session, and what it left out against the first policy.
type ReplayRow struct {
	Policy   ReplayPolicy `json:"policy"`
	Triggers int          `json:"triggers"` // prompts that received at least one section
	Sections int          `json:"sections"`
	Bytes    int          `json:"bytes"`
	LeftOut  int          `json:"left_out"`
	Left     []ReplayLeft `json:"left,omitempty"` // highest scores first: the closest calls
}

// ReplayReport compares recall trigger policies on the same recorded prompts.
type ReplayReport struct {
	Schema   int         `json:"schema"`
	Sessions int         `json:"sessions"`
	Prompts  int         `json:"prompts"`
	Rows     []ReplayRow `json:"rows"`
}

// Replay runs each policy over each session with its own seen list, as the guide hook would; it writes nothing.
// The first policy is the baseline the others are compared against; samples caps each row's Left list.
func (idx *Index) Replay(
	ctx context.Context, sessions []ReplaySession, policies []ReplayPolicy, samples int,
) (ReplayReport, error) {
	report := ReplayReport{Schema: 1, Sessions: len(sessions), Rows: make([]ReplayRow, len(policies))}
	for i, policy := range policies {
		report.Rows[i].Policy = policy
	}
	for _, session := range sessions {
		report.Prompts += len(session.Prompts)
		var base map[SectionID]ReplayLeft
		for i, policy := range policies {
			offered, err := idx.replaySession(ctx, session, policy, &report.Rows[i])
			if err != nil {
				return report, err
			}
			if i == 0 {
				base = offered
				continue
			}
			for id, left := range base {
				if _, ok := offered[id]; !ok {
					report.Rows[i].LeftOut++
					report.Rows[i].Left = append(report.Rows[i].Left, left)
				}
			}
		}
	}
	for i := range report.Rows {
		left := report.Rows[i].Left
		slices.SortFunc(left, func(a, b ReplayLeft) int {
			return cmp.Or(cmp.Compare(b.Score, a.Score), cmp.Compare(a.Section, b.Section))
		})
		report.Rows[i].Left = left[:min(len(left), max(samples, 0))]
	}
	return report, nil
}

// replaySession adds one session's totals to row and returns the sections the policy offered, by first offer.
func (idx *Index) replaySession(
	ctx context.Context, session ReplaySession, policy ReplayPolicy, row *ReplayRow,
) (map[SectionID]ReplayLeft, error) {
	offered := map[SectionID]ReplayLeft{}
	var seen []SectionID
	for i, prompt := range session.Prompts {
		if policy.FirstOnly && i > 0 {
			break
		}
		res, err := idx.Select(ctx, Request{For: ForPrompt, Text: prompt, Exclude: seen, Floor: policy.Floor, RulesOnly: policy.RulesOnly})
		if err != nil {
			return offered, err
		}
		for _, hit := range res.Hits {
			row.Sections++
			row.Bytes += len(hit.Section.Body)
			seen = append(seen, hit.Section.ID)
			offered[hit.Section.ID] = ReplayLeft{Prompt: prompt, Section: hit.Section.ID, Score: hit.Score, Reason: hit.Reason}
		}
		if len(res.Hits) > 0 {
			row.Triggers++
		}
	}
	return offered, nil
}
