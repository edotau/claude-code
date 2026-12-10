package guide_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/hooks/guide"
	"github.com/edotau/claude-code/internal/platform/jev"
	"github.com/edotau/claude-code/internal/tools/instruction"
)

func setupGuideRules(t *testing.T, rules map[string]string) guide.Options {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", tmp)
	rulesDir := filepath.Join(tmp, "rules")
	if err := os.MkdirAll(rulesDir, 0o755); err != nil {
		t.Fatalf("mkdir rules: %v", err)
	}
	for name, body := range rules {
		if err := os.WriteFile(filepath.Join(rulesDir, name), []byte(body), 0o600); err != nil {
			t.Fatalf("write rule %s: %v", name, err)
		}
	}
	ctx := context.Background()
	manifest := instruction.DefaultManifest()
	dbPath := filepath.Join(tmp, "instruction", "guidance.db")
	idx, err := instruction.Open(ctx, tmp, dbPath, manifest)
	if err != nil {
		t.Fatalf("open index: %v", err)
	}
	if _, err := idx.Build(ctx); err != nil {
		_ = idx.Close()
		t.Fatalf("build index: %v", err)
	}
	if err := idx.Close(); err != nil {
		t.Fatalf("close index: %v", err)
	}
	// Floor -1: tiny fixture corpora score under the default floor, and these tests are about what Jev does with the hits.
	return guide.Options{StateDir: tmp, ConfigDir: tmp, DBPath: dbPath, Manifest: &manifest, MaxBytes: 4096, Floor: -1}
}

func decodeJevRequest(t *testing.T, r *http.Request) jev.Request {
	t.Helper()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatalf("read request body: %v", err)
	}
	var req jev.Request
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatalf("unmarshal jev request: %v", err)
	}
	return req
}

func writeJevJSON(t *testing.T, w http.ResponseWriter, body any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(body); err != nil {
		t.Fatalf("encode jev response: %v", err)
	}
}

func mustJevClient(t *testing.T, baseURL string, timeout time.Duration) *jev.Client {
	t.Helper()
	client, err := jev.NewClient(baseURL+"/v1/systemone", timeout)
	if err != nil {
		t.Fatalf("jev.NewClient: %v", err)
	}
	return client
}

func stage1ProbsByName(pickOpts map[string]any) map[string]float64 {
	probs := make(map[string]float64, len(pickOpts))
	for id := range pickOpts {
		switch {
		case strings.Contains(id, "decoy"):
			probs[id] = 0.55
		case strings.Contains(id, "target"):
			probs[id] = 0.30
		default:
			probs[id] = 0.15
		}
	}
	return probs
}

func buildStage2VerifyAnswers(t *testing.T, req jev.Request) map[string]any {
	t.Helper()
	rawCands, ok := req.State.(map[string]any)["candidates"].([]any)
	if !ok || len(rawCands) != 3 {
		t.Fatalf("expected 3 shortlisted candidates in stage 2, got %#v", req.State)
	}
	answers := map[string]any{}
	pickProbs := map[string]float64{}
	for i, raw := range rawCands {
		cand := raw.(map[string]any)
		id, excerpt := cand["id"].(string), cand["excerpt"].(string)
		if utf8.RuneCountInString(excerpt) > 700 {
			t.Fatalf("candidate %s excerpt exceeds 700 chars: %d", id, utf8.RuneCountInString(excerpt))
		}
		if req.Questions[fmt.Sprintf("fits_%d", i)].Instructions.(map[string]any)["candidate"] == nil {
			t.Fatalf("fits_%d missing candidate metadata in instructions", i)
		}
		switch {
		case strings.Contains(id, "target"):
			answers[fmt.Sprintf("fits_%d", i)] = map[string]any{"type": "noul", "noul": 0.89}
			pickProbs[id] = 0.85
		case strings.Contains(id, "other"):
			answers[fmt.Sprintf("fits_%d", i)] = map[string]any{"type": "noul", "noul": 0.62}
			pickProbs[id] = 0.10
		default:
			answers[fmt.Sprintf("fits_%d", i)] = map[string]any{"type": "noul", "noul": 0.20}
			pickProbs[id] = 0.05
		}
	}
	answers["pick"] = map[string]any{"type": "choice", "probabilities": pickProbs}
	return answers
}

func TestGuideJevNilPassthrough(t *testing.T) {
	opts := setupGuideRules(t, map[string]string{
		"alpha.md": "# Alpha Rule\n\nAlways verify widget checksums before deploying.\n",
		"beta.md":  "# Beta Rule\n\nArchive widget checksums after verification.\n",
	})
	dec, err := guide.New(opts).Handle(context.Background(), event.HookInput{
		Event:     event.UserPromptSubmit,
		SessionID: "nil-jev",
		Prompt:    "verify widget checksums",
	})
	if err != nil || dec.Action != event.ActionContext {
		t.Fatalf("Handle with nil Jev = (%+v, %v), want ActionContext", dec, err)
	}
	if !strings.Contains(dec.AdditionalContext, "Alpha Rule") || !strings.Contains(dec.AdditionalContext, "Beta Rule") {
		t.Fatalf("expected both sections in context, got %q", dec.AdditionalContext)
	}
}

func TestGuideJevNeedsSkillBelowThresholdSuppresses(t *testing.T) {
	opts := setupGuideRules(t, map[string]string{
		"alpha.md": "# Alpha Rule\n\nAlways verify widget checksums before deploying.\n",
		"beta.md":  "# Beta Rule\n\nArchive widget checksums after verification.\n",
	})
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		req := decodeJevRequest(t, r)
		pickOpts, ok := req.Questions["pick"].Criteria.(map[string]any)
		if !ok || len(pickOpts) != 2 {
			t.Fatalf("expected 2 pick options in stage 1, got %#v", req.Questions["pick"].Criteria)
		}
		for id, rawSummary := range pickOpts {
			if utf8.RuneCountInString(rawSummary.(string)) > 120 {
				t.Fatalf("stage1 summary for %s exceeds 120 chars", id)
			}
		}
		writeJevJSON(t, w, map[string]any{
			"model": "jev-2b",
			"answers": map[string]any{
				"needs_skill": map[string]any{"type": "noul", "noul": 0.25},
				"pick":        map[string]any{"type": "choice", "probabilities": map[string]float64{}},
			},
		})
	}))
	defer srv.Close()

	opts.Jev = mustJevClient(t, srv.URL, time.Second)
	in := event.HookInput{Event: event.UserPromptSubmit, SessionID: "suppress-s1", Prompt: "verify widget checksums"}
	dec, err := guide.New(opts).Handle(context.Background(), in)
	if err != nil || dec.Action != event.ActionAllow || dec.AdditionalContext != "" || len(dec.Items) != 0 {
		t.Fatalf("Handle suppressed = (%+v, %v), want silent ActionAllow", dec, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 Jev call (stage 2 skipped), got %d", calls.Load())
	}
	opts.Jev = nil
	if dec, err = guide.New(opts).Handle(context.Background(), in); err != nil || dec.Action != event.ActionContext {
		t.Fatalf("subsequent passthrough = (%+v, %v), want ActionContext", dec, err)
	}
}

func TestGuideJevStage2PromotesTrueMatchAndFiltersFitsMin(t *testing.T) {
	longBody := strings.Repeat("Verify SHA-256 widget checksums before publishing release artifacts. ", 15)
	opts := setupGuideRules(t, map[string]string{
		"decoy.md":  "# Decoy Checksum Rule\n\nchecksums checksums checksums checksums for legacy UI themes.\n",
		"target.md": "# Release Checksum Rule\n\n" + longBody + "\n",
		"other.md":  "# Telemetry Checksum Rule\n\nLog widget checksums to metrics.\n",
	})
	baseDec, err := guide.New(opts).Handle(context.Background(), event.HookInput{
		Event: event.UserPromptSubmit, SessionID: "baseline", Prompt: "verify widget checksums before release",
	})
	if err != nil || baseDec.Action != event.ActionContext || len(baseDec.Items) < 3 {
		t.Fatalf("baseline Handle = (%+v, %v), want >= 3 items", baseDec, err)
	}

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := decodeJevRequest(t, r)
		if calls.Add(1) == 1 {
			probs := stage1ProbsByName(req.Questions["pick"].Criteria.(map[string]any))
			writeJevJSON(t, w, map[string]any{"answers": map[string]any{
				"needs_skill": map[string]any{"type": "noul", "noul": 0.91},
				"pick":        map[string]any{"type": "choice", "probabilities": probs},
			}})
			return
		}
		writeJevJSON(t, w, map[string]any{"answers": buildStage2VerifyAnswers(t, req)})
	}))
	defer srv.Close()

	opts.Jev = mustJevClient(t, srv.URL, time.Second)
	dec, err := guide.New(opts).Handle(context.Background(), event.HookInput{
		Event: event.UserPromptSubmit, SessionID: "rerank-s2", Prompt: "verify widget checksums before release",
	})
	if err != nil || dec.Action != event.ActionContext || calls.Load() != 2 {
		t.Fatalf("reranked Handle = (%+v, %v), calls=%d", dec, err, calls.Load())
	}
	if len(dec.Items) != 2 || !strings.Contains(dec.Items[0], "target") || !strings.Contains(dec.Items[1], "other") {
		t.Fatalf("unexpected reranked items %v, want [target, other]", dec.Items)
	}
	if strings.Contains(dec.AdditionalContext, "Decoy Checksum Rule") {
		t.Fatalf("decoy below fits_min leaked into context: %s", dec.AdditionalContext)
	}
}

func TestGuideJevStage2AllBelowFitsMinSuppresses(t *testing.T) {
	opts := setupGuideRules(t, map[string]string{
		"alpha.md": "# Alpha Rule\n\nVerify widget checksums before deploying.\n",
		"beta.md":  "# Beta Rule\n\nArchive widget checksums after deployment.\n",
	})
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := decodeJevRequest(t, r)
		if calls.Add(1) == 1 {
			writeJevJSON(t, w, map[string]any{"answers": map[string]any{
				"needs_skill": map[string]any{"type": "noul", "noul": 0.8},
				"pick":        map[string]any{"type": "choice", "probabilities": map[string]float64{}},
			}})
			return
		}
		cands := req.State.(map[string]any)["candidates"].([]any)
		answers := map[string]any{"pick": map[string]any{"type": "choice", "probabilities": map[string]float64{}}}
		for i := range cands {
			answers[fmt.Sprintf("fits_%d", i)] = map[string]any{"type": "noul", "noul": 0.40}
		}
		writeJevJSON(t, w, map[string]any{"answers": answers})
	}))
	defer srv.Close()

	opts.Jev = mustJevClient(t, srv.URL, time.Second)
	dec, err := guide.New(opts).Handle(context.Background(), event.HookInput{
		Event: event.UserPromptSubmit, SessionID: "all-filtered", Prompt: "verify widget checksums",
	})
	if err != nil || dec.Action != event.ActionAllow || dec.AdditionalContext != "" {
		t.Fatalf("Handle when all fits < fits_min = (%+v, %v), want silent ActionAllow", dec, err)
	}
}

func assertFailOpen(t *testing.T, opts guide.Options, session string, wantItems []string, timeout time.Duration, fn http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(fn)
	defer srv.Close()
	opts.Jev = mustJevClient(t, srv.URL, timeout)
	dec, err := guide.New(opts).Handle(context.Background(), event.HookInput{
		Event: event.UserPromptSubmit, SessionID: session, Prompt: "verify widget checksums",
	})
	if err != nil || dec.Action != event.ActionContext || !slices.Equal(dec.Items, wantItems) {
		t.Fatalf("fail-open %s = (%+v, %v), want %v", session, dec, err, wantItems)
	}
}

func TestGuideJevFailOpenOnErrorsAndTimeout(t *testing.T) {
	opts := setupGuideRules(t, map[string]string{
		"alpha.md": "# Alpha Rule\n\nVerify widget checksums before deploying.\n",
		"beta.md":  "# Beta Rule\n\nArchive widget checksums after verification.\n",
	})
	baseDec, err := guide.New(opts).Handle(context.Background(), event.HookInput{
		Event: event.UserPromptSubmit, SessionID: "base-failopen", Prompt: "verify widget checksums",
	})
	if err != nil || baseDec.Action != event.ActionContext || len(baseDec.Items) != 2 {
		t.Fatalf("baseline Handle = (%+v, %v), want 2 items", baseDec, err)
	}

	assertFailOpen(t, opts, "err-500-s1", baseDec.Items, time.Second, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	var calls atomic.Int32
	assertFailOpen(t, opts, "err-500-s2", baseDec.Items, time.Second, func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			writeJevJSON(t, w, map[string]any{"answers": map[string]any{
				"needs_skill": map[string]any{"type": "noul", "noul": 0.9},
				"pick":        map[string]any{"type": "choice", "probabilities": map[string]float64{}},
			}})
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	})
	assertFailOpen(t, opts, "err-timeout", baseDec.Items, 20*time.Millisecond, func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(120 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	})
}

func makeNumberedRules(count int) map[string]string {
	rules := make(map[string]string, count)
	for i := range count {
		rules[fmt.Sprintf("rule-%02d.md", i)] = fmt.Sprintf(
			"# Rule %02d\n\nAlways verify widget checksums in step %02d.\n", i, i,
		)
	}
	return rules
}

func TestGuideJevSkimsMax12AndSkipsPreToolUse(t *testing.T) {
	opts := setupGuideRules(t, makeNumberedRules(15))
	var stage1Opts int
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := decodeJevRequest(t, r)
		if calls.Add(1) == 1 {
			stage1Opts = len(req.Questions["pick"].Criteria.(map[string]any))
			writeJevJSON(t, w, map[string]any{"answers": map[string]any{
				"needs_skill": map[string]any{"type": "noul", "noul": 0.9},
				"pick":        map[string]any{"type": "choice", "probabilities": map[string]float64{}},
			}})
			return
		}
		cands := req.State.(map[string]any)["candidates"].([]any)
		answers := map[string]any{"pick": map[string]any{"type": "choice", "probabilities": map[string]float64{}}}
		for i := range cands {
			answers[fmt.Sprintf("fits_%d", i)] = map[string]any{"type": "noul", "noul": 0.9}
		}
		writeJevJSON(t, w, map[string]any{"answers": answers})
	}))
	defer srv.Close()

	opts.Jev = mustJevClient(t, srv.URL, time.Second)
	h := guide.New(opts)
	if _, err := h.Handle(context.Background(), event.HookInput{
		Event: event.PreToolUse, SessionID: "pretool-skip", ToolName: "Bash",
		ToolInput: map[string]any{"command": "verify widget checksums"},
	}); err != nil || calls.Load() != 0 {
		t.Fatalf("PreToolUse calls=%d, err=%v; want 0 calls", calls.Load(), err)
	}
	dec, err := h.Handle(context.Background(), event.HookInput{
		Event: event.UserPromptSubmit, SessionID: "cap-12", Prompt: "verify widget checksums",
	})
	if err != nil || dec.Action != event.ActionContext || stage1Opts != 12 || len(dec.Items) != 3 {
		t.Fatalf("Handle=(%+v, %v) stage1Opts=%d items=%d", dec, err, stage1Opts, len(dec.Items))
	}
}
