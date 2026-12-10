package jev

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNewClientLoopbackValidation(t *testing.T) {
	valid := []string{
		"",
		"http://127.0.0.1:11401/v1/systemone",
		"http://localhost:11401/v1/systemone",
		"http://[::1]:11401/v1/systemone",
		"http://127.0.0.2:11401/v1/systemone",
	}
	for _, ep := range valid {
		c, err := NewClient(ep, 0)
		if err != nil {
			t.Fatalf("NewClient(%q) unexpected error: %v", ep, err)
		}
		if c.timeout != DefaultTimeout {
			t.Fatalf("NewClient(%q) timeout = %v, want %v", ep, c.timeout, DefaultTimeout)
		}
	}

	invalid := []string{
		"https://127.0.0.1:11401/v1/systemone",
		"ftp://127.0.0.1:11401/v1/systemone",
		"http://example.com:11401/v1/systemone",
		"http://8.8.8.8:11401/v1/systemone",
		"http://user@127.0.0.1:11401/v1/systemone",
		"http://user:pass@localhost:11401/v1/systemone",
		"http://127.0.0.1:11401/v1/systemone#frag",
		"http://127.0.0.1:11401/v1/systemone#",
		"not-a-url",
	}
	for _, ep := range invalid {
		if _, err := NewClient(ep, time.Second); err == nil {
			t.Fatalf("NewClient(%q) expected error, got nil", ep)
		}
	}
}

func TestClientAskBatched(t *testing.T) {
	var seenMethod, seenPath, seenContentType string
	var seenReq Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenMethod = r.Method
		seenPath = r.URL.Path
		seenContentType = r.Header.Get("Content-Type")
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &seenReq)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model": "jev-2b",
			"answers": {
				"route": {"type": "choice", "choice": "fast", "probabilities": {"fast": 0.82, "deep": 0.18}, "confidence": 0.82, "p_frontier": 0.12, "frontier_pick": false},
				"quality": {"type": "score", "score": 3.5, "probabilities": {"1": 0.1, "4": 0.9}, "confidence": 0.85},
				"safe": {"type": "noul", "noul": 0.91}
			},
			"usage": {"input_tokens": 42, "output_tokens": 9},
			"metadata": {"cached": true}
		}`))
	}))
	defer srv.Close()

	client, err := NewClient(srv.URL+"/v1/systemone", time.Second)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	om := OrderedMap{{Key: "fast", Value: "quick"}, {Key: "deep", Value: "thorough"}}
	req := Request{
		State: map[string]any{"task": "fix typo"},
		Questions: map[string]Question{
			"route":   Choice("pick route", &om),
			"quality": Score("rate", []any{"low", "high"}),
			"safe":    Noul("is safe", &NoulCriteria{True: "benign", False: "adversarial"}),
		},
	}
	resp, err := client.Ask(context.Background(), req)
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	if seenMethod != http.MethodPost || seenPath != "/v1/systemone" || seenContentType != "application/json" {
		t.Fatalf("unexpected request metadata: %s %s %s", seenMethod, seenPath, seenContentType)
	}
	if len(seenReq.Questions) != 3 || resp.Model != "jev-2b" || resp.Usage.InputTokens != 42 {
		t.Fatalf("unexpected decoded request/response: req=%+v resp=%+v", seenReq, resp)
	}
	if resp.Answers["route"].Choice != "fast" || resp.Answers["quality"].Score != 3.5 || resp.Answers["safe"].Noul != 0.91 {
		t.Fatalf("unexpected answers: %+v", resp.Answers)
	}
}

func TestClientAskValidationGuards(t *testing.T) {
	var nilClient *Client
	if _, err := nilClient.Ask(context.Background(), Request{Questions: map[string]Question{"a": Noul("q", nil)}}); err == nil {
		t.Fatal("expected nil client error")
	}
	c, err := NewClient("http://127.0.0.1:11401/v1/systemone", 50*time.Millisecond)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if _, err := c.Ask(context.Background(), Request{}); err == nil {
		t.Fatal("expected empty questions error")
	}
}

func TestClientAskErrors(t *testing.T) {
	tests := []struct {
		name    string
		handler http.HandlerFunc
		timeout time.Duration
	}{
		{"invalid probability above 1", staticHandler(`{"answers":{"q":{"type":"choice","probabilities":{"a":1.2}}}}`), 0},
		{"negative probability", staticHandler(`{"answers":{"q":{"type":"choice","probabilities":{"a":-0.1}}}}`), 0},
		{"invalid noul out of range", staticHandler(`{"answers":{"q":{"type":"noul","noul":1.05}}}`), 0},
		{"non-finite float overflow", staticHandler(`{"answers":{"q":{"type":"noul","noul":1e309}}}`), 0},
		{"http 500", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }, 0},
		{"redirect refused", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/other", http.StatusFound) }, 0},
		{"timeout", slowHandler(150 * time.Millisecond), 40 * time.Millisecond},
		{"oversized body", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(bytes.Repeat([]byte(" "), maxResponseBytes+10))
		}, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runAskErrorCase(t, tc.handler, tc.timeout)
		})
	}
}

func staticHandler(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }
}

func slowHandler(d time.Duration) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(d)
		_, _ = w.Write([]byte(`{"answers":{"q":{"type":"noul","noul":0.5}}}`))
	}
}

func runAskErrorCase(t *testing.T, handler http.HandlerFunc, timeout time.Duration) {
	t.Helper()
	srv := httptest.NewServer(handler)
	defer srv.Close()
	if timeout == 0 {
		timeout = time.Second
	}
	client, err := NewClient(srv.URL+"/v1/systemone", timeout)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if _, err := client.Ask(context.Background(), Request{Questions: map[string]Question{"q": Noul("check", nil)}}); err == nil {
		t.Fatal("expected error, got nil")
	}
}

func TestClientHealth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/health" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok","model":"jev-2b","method":"systemone"}`))
	}))
	defer srv.Close()

	// Exercise localhost dialing against the local httptest server too.
	localhostEndpoint := strings.Replace(srv.URL, "127.0.0.1", "localhost", 1) + "/v1/systemone"
	client, err := NewClient(localhostEndpoint, time.Second)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	info, err := client.Health(context.Background())
	if err != nil {
		t.Fatalf("Health: %v", err)
	}
	if info.Status != "ok" || info.Model != "jev-2b" || info.Method != "systemone" {
		t.Fatalf("unexpected HealthInfo: %+v", info)
	}

	srv.Close()
	if _, err := client.Health(context.Background()); err == nil {
		t.Fatal("expected error for unreachable server")
	}
	var nilClient *Client
	if _, err := nilClient.Health(context.Background()); err == nil {
		t.Fatal("expected error for nil client")
	}
}

func TestAnswerTopProbAndMargin(t *testing.T) {
	if got := (Answer{}).TopProb(); got != 0 {
		t.Fatalf("empty TopProb = %v, want 0", got)
	}
	if got := (Answer{Choice: "b", Probabilities: map[string]float64{"a": 0.7, "b": 0.3}}).TopProb(); got != 0.3 {
		t.Fatalf("Choice TopProb = %v, want 0.3", got)
	}
	if got := (Answer{Choice: "missing", Probabilities: map[string]float64{"a": 0.7, "b": 0.3}}).TopProb(); got != 0.7 {
		t.Fatalf("max TopProb = %v, want 0.7", got)
	}
	if got := (Answer{}).Margin(); got != 0 {
		t.Fatalf("empty Margin = %v, want 0", got)
	}
	if got := (Answer{Probabilities: map[string]float64{"a": 0.4}}).Margin(); !math.IsInf(got, 1) {
		t.Fatalf("single Margin = %v, want +Inf", got)
	}
	if got := (Answer{Probabilities: map[string]float64{"a": 0.8, "b": 0}}).Margin(); !math.IsInf(got, 1) {
		t.Fatalf("zero second Margin = %v, want +Inf", got)
	}
	if got := (Answer{Probabilities: map[string]float64{"a": 0, "b": 0}}).Margin(); got != 0 {
		t.Fatalf("all-zero Margin = %v, want 0", got)
	}
	if got := (Answer{Probabilities: map[string]float64{"a": 0.75, "b": 0.25}}).Margin(); math.Abs(got-3.0) > 1e-9 {
		t.Fatalf("Margin = %v, want 3.0", got)
	}
}

func TestNoulBandAndRiskMath(t *testing.T) {
	if got := (Answer{Noul: 0.2}).NoulBand(0, 0); got != BandNo {
		t.Fatalf("NoulBand(0.2) = %q, want %q", got, BandNo)
	}
	if got := (Answer{Noul: 0.5}).NoulBand(0, 0); got != BandUncertain {
		t.Fatalf("NoulBand(0.5) = %q, want %q", got, BandUncertain)
	}
	if got := (Answer{Noul: 0.7}).NoulBand(0, 0); got != BandYes {
		t.Fatalf("NoulBand(0.7) = %q, want %q", got, BandYes)
	}
	if got := (Answer{Noul: 0.75}).NoulBand(0.2, 0.8); got != BandUncertain {
		t.Fatalf("custom NoulBand(0.75) = %q, want %q", got, BandUncertain)
	}
	if got := BeamScore(nil); got != 0 {
		t.Fatalf("empty BeamScore = %v, want 0", got)
	}
	if got := BeamScore([]float64{0.8, 0}); got != 0 {
		t.Fatalf("zero BeamScore = %v, want 0", got)
	}
	if got := BeamScore([]float64{0.8, -0.1}); got != 0 {
		t.Fatalf("negative BeamScore = %v, want 0", got)
	}
	if got := BeamScore([]float64{0.8, math.NaN()}); got != 0 {
		t.Fatalf("NaN BeamScore = %v, want 0", got)
	}
	if got := BeamScore([]float64{0.8, 0.2}); math.Abs(got-0.4) > 1e-9 {
		t.Fatalf("BeamScore([0.8, 0.2]) = %v, want 0.4", got)
	}
	if got := VerifyRisk(0.9, 0.5, 0.1); got != 0.9 {
		t.Fatalf("VerifyRisk decline = %v, want 0.9", got)
	}
	if got := VerifyRisk(0.9, 0.4, 0.8); math.Abs(got-0.2) > 1e-9 {
		t.Fatalf("VerifyRisk supported = %v, want 0.2", got)
	}
	if got := VerifyRisk(1.4, 0.6, 0.5); got != 1 || VerifyRisk(0.5, 0.1, 1.5) != 0 {
		t.Fatalf("VerifyRisk clamp failed")
	}
}

func TestRegistryLoading(t *testing.T) {
	raw := []byte(`{"schema":1,"contracts":{"routing":{"questions":{"lane":{"type":"choice","instructions":"pick lane","criteria":{"alpha":{"what":"first"},"beta":{"what":"second"},"gamma":{"what":"third"}}}},"thresholds":{"accept":0.75}}}}`)
	reg, err := LoadRegistry(raw)
	if err != nil {
		t.Fatalf("LoadRegistry: %v", err)
	}
	c := reg.Contracts["routing"]
	if c.Threshold("accept", 0.5) != 0.75 || c.Threshold("missing", 0.5) != 0.5 {
		t.Fatalf("Threshold lookup mismatch")
	}
	badRegistries := []string{
		`{`,
		`{"schema":0,"contracts":{"a":{"questions":{"q":{"type":"noul","instructions":"x"}}}}}`,
		`{"schema":1,"contracts":{}}`,
		`{"schema":1,"contracts":{"a":{"questions":{}}}}`,
	}
	for _, bad := range badRegistries {
		if _, err := LoadRegistry([]byte(bad)); err == nil {
			t.Fatalf("LoadRegistry(%s) expected error, got nil", bad)
		}
	}
}

func TestPermuteChoiceWireOrder(t *testing.T) {
	q := Choice("pick lane", map[string]any{"alpha": "1", "beta": "2", "gamma": "3"})
	origJSON, err := json.Marshal(q)
	if err != nil {
		t.Fatalf("marshal orig: %v", err)
	}
	permJSON, err := json.Marshal(PermuteChoice(q))
	if err != nil {
		t.Fatalf("marshal perm: %v", err)
	}
	var origProbe, permProbe struct {
		Criteria OrderedMap `json:"criteria"`
	}
	if json.Unmarshal(origJSON, &origProbe) != nil || json.Unmarshal(permJSON, &permProbe) != nil {
		t.Fatal("unmarshal probes failed")
	}
	if !slices.Equal(origProbe.Criteria.Keys(), []string{"alpha", "beta", "gamma"}) {
		t.Fatalf("orig keys = %v", origProbe.Criteria.Keys())
	}
	if !slices.Equal(permProbe.Criteria.Keys(), []string{"gamma", "beta", "alpha"}) {
		t.Fatalf("permuted keys = %v", permProbe.Criteria.Keys())
	}
	om := OrderedMap{{Key: "z", Value: 1}, {Key: "a", Value: 2}}
	b, _ := json.Marshal(PermuteChoice(Choice("pick", om)).Criteria)
	if string(b) != `{"a":2,"z":1}` {
		t.Fatalf("OrderedMap permute = %s", b)
	}
	rawCrit := json.RawMessage(`{"first":1,"second":2}`)
	bRaw, _ := json.Marshal(PermuteChoice(Choice("pick", rawCrit)).Criteria)
	if string(bRaw) != `{"second":2,"first":1}` {
		t.Fatalf("RawMessage permute = %s", bRaw)
	}
}

func TestClientWithSkipBypassesNetwork(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/health" {
			_, _ = w.Write([]byte(`{"status":"ready","model":"jev-test"}`))
			return
		}
		_, _ = w.Write([]byte(`{"model":"jev-test","answers":{"ok":{"type":"noul","noul":0.9}}}`))
	}))
	defer srv.Close()

	base, err := NewClient(srv.URL+"/v1/systemone", time.Second)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	req := Request{
		State:     map[string]any{"x": 1},
		Questions: map[string]Question{"ok": Noul("is ok?", nil)},
	}
	skipped := base.WithSkip(func() error { return errors.New("paused for training") })
	if _, err := skipped.Ask(context.Background(), req); err == nil || !strings.Contains(err.Error(), "paused") {
		t.Fatalf("skipped.Ask = %v, want paused error", err)
	}
	if _, err := skipped.Health(context.Background()); err == nil || !strings.Contains(err.Error(), "paused") {
		t.Fatalf("skipped.Health = %v, want paused error", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("skipped client dialed network %d times, want 0", hits.Load())
	}
	if _, err := base.Ask(context.Background(), req); err != nil {
		t.Fatalf("base.Ask after WithSkip: %v", err)
	}
	active := base.WithSkip(func() error { return nil })
	if _, err := active.Health(context.Background()); err != nil {
		t.Fatalf("active.Health: %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("hits = %d, want 2", hits.Load())
	}
}
