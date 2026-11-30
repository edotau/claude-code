package memory

import (
	"context"
	"sync"
)

// EvalParams are one sweep variant's recall settings; zero values keep the production defaults.
type EvalParams struct {
	PointerRunes int             // pointer rune cap; 0 = default 100
	Sentence     bool            // pointers end at their first full sentence
	Snippet      bool            // pointers show the body sentence with the most query terms
	BlockCap     int             // total block cap in chars; 0 = default 900
	Floor        float64         // relative score floor; 0 = default 0.5
	Embed        bool            // run the embedding stage (it may write the query-vector cache)
	Seen         map[string]bool // in-memory seen set, updated after each call; nil = no dedup, nothing recorded
}

// tune is the live recall settings for p's prompt.
func (p EvalParams) tune(prompt string) recallParams {
	t := recallTune
	if p.PointerRunes > 0 {
		t.pointerRunes = p.PointerRunes
	}
	t.sentence = p.Sentence
	if p.Snippet {
		t.snippetTerms = contentTerms(prompt)
	}
	if p.BlockCap > 0 {
		t.capChars = p.BlockCap
	}
	if p.Floor > 0 {
		t.floor = p.Floor
	}
	return t
}

var evalMu sync.Mutex

// RecallEval runs the prompt recall with p and returns the block and the injected ids; it writes no session state.
func RecallEval(ctx context.Context, prompt string, p EvalParams) (text string, ids []string) {
	evalMu.Lock()
	defer evalMu.Unlock()
	saved := recallTune
	defer func() { recallTune = saved }()
	recallTune = p.tune(prompt)
	seen := p.Seen
	if seen == nil {
		seen = map[string]bool{}
	}
	picks, _ := recallPicksSeen(ctx, seen, prompt, p.Embed, false)
	text, hits := recallContextFor(picks, !seen[expandKey], seen["turn:3"])
	bodies, _, _, _ := recallBudget(seen["turn:3"])
	for i, h := range hits {
		ids = append(ids, h.ID)
		if p.Seen == nil {
			continue
		}
		key, idKey := h.key(), "id:"+h.ID
		if i >= bodies { // mirrors markSeen's body/pointer keys
			key, idKey = "p:"+key, "pid:"+h.ID
		}
		seen[key], seen[idKey] = true, true
	}
	if p.Seen != nil && len(hits) > 0 {
		seen[expandKey] = true
	}
	return text, ids
}
