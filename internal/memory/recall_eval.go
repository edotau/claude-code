package memory

import (
	"context"
	"strings"
	"sync"
	"time"
)

// EvalParams are one sweep variant's recall settings; zero values keep the production defaults.
type EvalParams struct {
	PointerRunes int             // pointer rune cap; 0 = default 100
	Sentence     bool            // pointers end at their first full sentence
	NoSnippet    bool            // pointers show the entry title instead of its best-matching sentence
	BlockCap     int             // total block cap in chars; 0 = default 600
	Floor        float64         // relative score floor; 0 = default 0.5
	Embed        bool            // run the embedding stage; eval never writes backoff markers or the query-vector cache
	EmbedWait    time.Duration   // query-embedding budget; 0 = production 150ms
	FreshQuery   bool            // skip the cached query vector, so every call pays the endpoint
	Seen         map[string]bool // in-memory seen set, updated after each call; nil = no dedup, nothing recorded
}

// tune is the live recall settings for p's prompt.
func (p EvalParams) tune() recallParams {
	t := recallTune
	if p.PointerRunes > 0 {
		t.pointerRunes = p.PointerRunes
	}
	t.sentence = p.Sentence
	if p.BlockCap > 0 {
		t.capChars, t.warmCapChars = p.BlockCap, p.BlockCap*recallWarmCapChars/recallTotalCapChars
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
	recallTune = p.tune()
	savedWait := embedRecallWait
	if p.EmbedWait > 0 {
		embedRecallWait = p.EmbedWait
	}
	evalMode, evalFreshQuery = true, p.FreshQuery
	defer func() { embedRecallWait, evalMode, evalFreshQuery = savedWait, false, false }()
	if promptSkipped(strings.TrimSpace(prompt)) {
		return "", nil
	}
	seen := p.Seen
	if seen == nil {
		seen = map[string]bool{}
	}
	picks, trace := recallPicksSeen(ctx, seen, prompt, p.Embed, false)
	terms := trace.terms
	if p.NoSnippet {
		terms = nil
	}
	text, hits := recallContextFor(picks, !seen[expandKey], seen["turn:3"], terms)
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

// EmbedQueryEval times one uncached query embedding with the given budget; it writes no backoff marker or vector.
func EmbedQueryEval(ctx context.Context, query string, wait time.Duration) (time.Duration, error) {
	evalMu.Lock()
	defer evalMu.Unlock()
	saved := embedRecallWait
	if wait > 0 {
		embedRecallWait = wait
	}
	evalMode, evalFreshQuery = true, true
	defer func() { embedRecallWait, evalMode, evalFreshQuery = saved, false, false }()
	start := time.Now()
	_, err := embedQuery(ctx, query)
	return time.Since(start), err
}
