package remember

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/jev"
)

const (
	screenFile        = "screen.json"
	screenSchema      = 1
	screenMaxChunks   = 12
	screenChildBudget = 30 * time.Second
	screenRestFile    = "screen.rest"
	screenCooldown    = 5 * time.Minute
)

// screenCache is <StateDir>/memory/screen.json: Jev's prompt-injection verdict per note path and content hash.
type screenCache struct {
	Schema int                      `json:"schema"`
	Notes  map[string]screenVerdict `json:"notes"`
}

// screenVerdict is the content hash Jev screened for one note and whether it flagged that text.
type screenVerdict struct {
	Hash     string    `json:"hash"`
	Injected bool      `json:"injected"`
	At       time.Time `json:"at"`
}

// screenPrompt applies Jev's prompt screening: cached verdicts plus a detached refresh, else the inline filter.
func (h *handler) screenPrompt(
	ctx context.Context, store *bank.Store, in event.HookInput, hits []memo.RecallHit,
) []memo.RecallHit {
	if h.opts.Jev == nil || len(hits) == 0 {
		return hits
	}
	if h.opts.DetachScreen != nil {
		kept, pending, err := h.screened(ctx, store, hits)
		if err == nil && (!pending || h.screenResting() || h.opts.DetachScreen(in) == nil) {
			return kept
		}
	}
	if len(hits) > maxFilterCandidates {
		hits = orderSemanticCandidates(h.semanticTable(), in.TypedPrompt(), hits)
	}
	return filterPromptHits(ctx, h.opts.Jev, in.TypedPrompt(), in.CWD, hits)
}

// screenResting reports that the last detached screen saved no verdict less than screenCooldown ago.
func (h *handler) screenResting() bool {
	info, err := os.Stat(h.memState(screenRestFile))
	return err == nil && h.opts.Now().Sub(info.ModTime()).Abs() < screenCooldown
}

// screened drops hits whose current text Jev flagged and reports whether an indexed hit's text is still unscreened.
func (h *handler) screened(
	ctx context.Context, store *bank.Store, hits []memo.RecallHit,
) ([]memo.RecallHit, bool, error) {
	texts, err := noteTexts(ctx, store, hits)
	if err != nil {
		return hits, false, err
	}
	cache := h.loadScreen()
	kept := make([]memo.RecallHit, 0, len(hits))
	pending := false
	for _, hit := range hits {
		text, indexed := texts[hit.Path]
		v, seen := cache.Notes[hit.Path]
		fresh := seen && v.Hash == text.Hash
		if indexed && fresh && v.Injected {
			continue
		}
		pending = pending || (indexed && !fresh)
		kept = append(kept, hit)
	}
	return kept, pending, nil
}

// ScreenDetached screens one prompt's unscreened recall candidates outside the hook and caches Jev's verdicts.
func ScreenDetached(ctx context.Context, opts Options, in event.HookInput) (n int, err error) {
	if dir := strings.TrimSpace(opts.StateDir); opts.Jev == nil && dir != "" {
		opts.Jev = openRememberJev(dir, detachedJevTimeout)
	}
	h, ok := New(opts).(*handler)
	if !ok || h.opts.Jev == nil {
		return 0, nil
	}
	ctx, cancel := context.WithTimeout(ctx, screenChildBudget)
	defer cancel()
	store, err := h.openRead()
	if err != nil || store == nil {
		return 0, err
	}
	defer closeStore(store, &err)
	res, err := h.promptCandidates(ctx, store, in, repoName(in.CWD))
	if err != nil || len(res.Hits) == 0 {
		return 0, err
	}
	texts, err := noteTexts(ctx, store, res.Hits)
	if err != nil {
		return 0, err
	}
	err = fsx.WithFileLock(h.memState(screenFile)+".lock", func() error {
		var werr error
		if n, werr = h.screenTexts(ctx, in, texts); n == 0 && werr == nil {
			return os.WriteFile(h.memState(screenRestFile), nil, 0o600)
		}
		return werr
	})
	return n, err
}

// screenTexts saves Jev's verdict on each stale note within screenMaxChunks; one longer note may take a whole run.
func (h *handler) screenTexts(ctx context.Context, in event.HookInput, texts map[string]bank.NoteText) (int, error) {
	contract, ok := loadContract(memoryFilterContract)
	if !ok {
		return 0, nil
	}
	cache := h.loadScreen()
	budget, n := screenMaxChunks, 0
	for _, path := range slices.Sorted(maps.Keys(texts)) {
		text := texts[path]
		if v, seen := cache.Notes[path]; seen && v.Hash == text.Hash {
			continue
		}
		chunks := textChunks(text.Text, maxCandidateBodyRunes)
		if len(chunks) > budget && budget < screenMaxChunks {
			continue
		}
		injected, ok := h.injected(ctx, contract, in, chunks)
		if !ok {
			continue
		}
		budget -= len(chunks)
		cache.Notes[path] = screenVerdict{Hash: text.Hash, Injected: injected, At: h.opts.Now().UTC()}
		n++
	}
	if n == 0 {
		return 0, nil
	}
	raw, err := json.Marshal(cache)
	if err != nil {
		return 0, err
	}
	return n, fsx.WriteAtomic(h.memState(screenFile), raw, 0o600)
}

// injected asks prompt_injection about each chunk of one note, maxFilterCandidates per request; ok is false on error.
func (h *handler) injected(ctx context.Context, contract jev.Contract, in event.HookInput, chunks []string) (bool, bool) {
	q, ok := contract.Question("prompt_injection")
	if !ok {
		return false, false
	}
	injMax := contract.Threshold("injection_max", defaultInjectionMax)
	for start := 0; start < len(chunks); start += maxFilterCandidates {
		batch := chunks[start:min(start+maxFilterCandidates, len(chunks))]
		candidates := make([]map[string]any, len(batch))
		questions := make(map[string]jev.Question, len(batch))
		for i, body := range batch {
			candidates[i] = map[string]any{"id": fmt.Sprintf("chunk-%d", start+i), "body": body, "kind": "note"}
			questions[fmt.Sprintf("prompt_injection_%d", i)] = cloneQuestionForCandidate(q, i)
		}
		resp, err := h.opts.Jev.Ask(ctx, jev.Request{State: map[string]any{
			"prompt": in.TypedPrompt(), "context": map[string]any{"cwd": in.CWD}, "candidates": candidates,
		}, Questions: questions})
		if err != nil {
			return false, false
		}
		for i := range batch {
			if a, ok := resp.Answers[fmt.Sprintf("prompt_injection_%d", i)]; ok && a.Noul >= injMax {
				return true, true
			}
		}
	}
	return false, true
}

// noteTexts reads the indexed hash and text of each hit from the bank.
func noteTexts(ctx context.Context, store *bank.Store, hits []memo.RecallHit) (map[string]bank.NoteText, error) {
	paths := make([]string, len(hits))
	for i, hit := range hits {
		paths[i] = hit.Path
	}
	return store.NoteTexts(ctx, paths)
}

// loadScreen reads the verdict cache; a missing, unreadable or older-schema file starts empty.
func (h *handler) loadScreen() screenCache {
	var c screenCache
	raw, err := os.ReadFile(h.memState(screenFile))
	if err != nil || json.Unmarshal(raw, &c) != nil || c.Schema != screenSchema || c.Notes == nil {
		return screenCache{Schema: screenSchema, Notes: map[string]screenVerdict{}}
	}
	return c
}

// textChunks splits s into pieces of at most size runes so every part of a note is screened.
func textChunks(s string, size int) []string {
	r := []rune(strings.TrimSpace(s))
	var out []string
	for len(r) > 0 {
		n := min(size, len(r))
		out = append(out, string(r[:n]))
		r = r[n:]
	}
	return out
}
