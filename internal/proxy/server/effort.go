package server

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/routing/catalog"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
)

const (
	effortNoneTTL = time.Hour
	effortNoneCap = 256
)

// stripGeminiEffort removes reasoning_effort on Databricks Gemini chat completions, which reject the field.
func stripGeminiEffort(p *providers.Provider, model string, body []byte, chat bool) ([]byte, string) {
	if !chat || p == nil || p.Preset != providers.PresetDatabricks || models.FamilyKind(model) != models.FamilyGemini {
		return body, ""
	}
	if stripped, ok := withoutReasoningEffort(body); ok {
		return stripped, " -reasoning_effort"
	}
	return body, ""
}

// withoutReasoningEffort deletes reasoning_effort from a JSON object body; ok is false when absent or non-object.
func withoutReasoningEffort(body []byte) ([]byte, bool) {
	var top map[string]json.RawMessage
	if json.Unmarshal(body, &top) != nil || top == nil {
		return nil, false
	}
	if _, has := top["reasoning_effort"]; !has {
		return nil, false
	}
	delete(top, "reasoning_effort")
	out, err := json.Marshal(top)
	if err != nil {
		return nil, false
	}
	return out, true
}

// withEffortNone is body with reasoning_effort "none" (nil when not a JSON object) and whether it carries tools.
func withEffortNone(body []byte) ([]byte, bool) {
	var top map[string]json.RawMessage
	if json.Unmarshal(body, &top) != nil || top == nil {
		return nil, false
	}
	top["reasoning_effort"] = json.RawMessage(`"none"`) // deleting it leaves the model default, refused the same
	out, err := json.Marshal(top)
	if err != nil {
		return nil, false
	}
	_, tools := top["tools"]
	return out, tools
}

func effortKey(provider, model string) string { return provider + "\x00" + model }

func (r *Router) effortRefused(provider, model string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.now().Before(r.effortNone[effortKey(provider, model)])
}

// markEffortRefused remembers (on) or forgets a pair; a write prunes expired entries and stays under effortNoneCap.
func (r *Router) markEffortRefused(provider, model string, on bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := effortKey(provider, model)
	if !on {
		delete(r.effortNone, key)
		return
	}
	now := r.now()
	for k, until := range r.effortNone {
		if !now.Before(until) {
			delete(r.effortNone, k)
		}
	}
	if r.effortNone == nil {
		r.effortNone = map[string]time.Time{}
	}
	if _, ok := r.effortNone[key]; !ok && len(r.effortNone) >= effortNoneCap {
		return // full of live pairs: this one keeps the retry path
	}
	jitter := time.Duration((rand.Float64()*0.2 - 0.1) * float64(effortNoneTTL)) // ±10% so pairs don't expire together
	r.effortNone[key] = now.Add(effortNoneTTL + jitter)
}

// tryCachedEffortNone sends reasoning_effort "none" up front for pairs remembered as rejecting tool+effort.
func (r *Router) tryCachedEffortNone(in *http.Request, p *providers.Provider, target, model string,
	body []byte, chat bool) (*http.Response, []byte, string, error, bool) {
	if !chat || models.ResponsesOnly(model) || !r.effortRefused(p.Name, model) {
		return nil, nil, "", nil, false
	}
	none, tools := withEffortNone(body)
	if none == nil || !tools {
		return nil, nil, "", nil, false
	}
	resp, err := r.sendMethod(in, in.Method, p, target, none, copyClientHeaders(in))
	if err != nil || resp.StatusCode != http.StatusBadRequest {
		return resp, none, " reasoning_effort=none", err, true
	}
	_ = resp.Body.Close()
	r.markEffortRefused(p.Name, model, false)
	return nil, nil, "", nil, false
}

// retryWithoutEffort resends a chat body once on 400: reasoning_effort "none" for tool refusals, or deleted if unknown.
func (r *Router) retryWithoutEffort(in *http.Request, p *providers.Provider, target, model string,
	resp *http.Response, body []byte) (*http.Response, []byte, string) {
	if resp.StatusCode != http.StatusBadRequest || models.ResponsesOnly(model) {
		return resp, body, ""
	}
	msg := strings.ToLower(string(peekBody(resp, 64<<10)))
	var stripped []byte
	var note string
	switch {
	case strings.Contains(msg, "function tools with reasoning_effort"):
		stripped, _ = withEffortNone(body)
		note = " reasoning_effort=none"
	case strings.Contains(msg, "unknown name") && strings.Contains(msg, "reasoning_effort"):
		stripped, _ = withoutReasoningEffort(body)
		note = " -reasoning_effort"
	default:
		return resp, body, ""
	}
	if stripped == nil {
		return resp, body, ""
	}
	retry, err := r.sendMethod(in, in.Method, p, target, stripped, copyClientHeaders(in))
	if err != nil {
		return resp, body, ""
	}
	_ = resp.Body.Close()
	if retry.StatusCode < http.StatusMultipleChoices && note == " reasoning_effort=none" {
		r.markEffortRefused(p.Name, model, true)
	}
	fmt.Fprintf(r.log, "proxy: %s: model %s rejected reasoning_effort; retried (%s)\n",
		p.Name, agentToken(model), strings.TrimSpace(note))
	return retry, stripped, note
}

// servingRoutes lists fresh <provider>·<profile> registry rows serving model, excluding failed profile exclude.
func servingRoutes(model, exclude string, now time.Time) []string {
	reg, err := providers.Load()
	if err != nil {
		return nil
	}
	entries, _ := catalog.Inventory(context.Background(), reg, catalog.Query{Now: now})
	keys := catalog.Serving(entries, model, []string{exclude})
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k.Account())
	}
	return out
}
