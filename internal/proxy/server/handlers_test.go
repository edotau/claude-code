package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
	"github.com/edotau/claude-code/internal/routing/providers"
)

func TestAuthHintByAuthType(t *testing.T) {
	t.Setenv(providers.RemoteHostEnv, "wsl.test")
	cases := map[string]struct {
		p    providers.Provider
		want string
	}{
		"oauth": {
			providers.Provider{Name: "d", Auth: providers.Auth{Type: providers.AuthOAuth}},
			"claude-code --remote wsl.test databricks login --profile d",
		},
		"preset": {
			providers.Provider{Name: "d", Preset: providers.PresetDatabricks},
			"claude-code --remote wsl.test databricks login --profile d",
		},
		"dbx pat": {
			providers.Provider{
				Name:   "d",
				Preset: providers.PresetDatabricks,
				Auth:   providers.Auth{Type: providers.AuthPAT},
			},
			"--profile d --auth-type oauth",
		},
		"key": {
			providers.Provider{Name: "k", Auth: providers.Auth{Type: providers.AuthKey, Env: "K_KEY"}},
			"claude-code vault set secrets K_KEY",
		},
		"command": {
			providers.Provider{Name: "c", Auth: providers.Auth{Type: providers.AuthKey, Command: "op read x"}},
			"auth.command",
		},
		"other": {
			providers.Provider{Name: "o", Auth: providers.Auth{Type: providers.AuthCLI}},
			"claude-code vault ls providers o",
		},
	}
	for name, c := range cases {
		if got := authHint(&c.p); !strings.Contains(got, c.want) {
			t.Errorf("%s: authHint = %q, want %q", name, got, c.want)
		}
	}
}

func TestPeekBodyLeavesWholeBodyReadable(t *testing.T) {
	resp := &http.Response{Body: io.NopCloser(strings.NewReader("0123456789"))}
	if got := peekBody(resp, 4); string(got) != "0123" {
		t.Fatalf("peek = %q, want 0123", got)
	}
	rest, _ := io.ReadAll(resp.Body)
	if string(rest) != "0123456789" {
		t.Errorf("body after peek = %q, want the whole body", rest)
	}
}

func TestExhaustedSharesSendErrorReply(t *testing.T) {
	t.Setenv(providers.RemoteHostEnv, "wsl.test")
	p := &providers.Provider{Name: "up1", Preset: providers.PresetDatabricks}
	ladder := []providers.Target{{Provider: p, Model: "m"}}
	cases := map[string]struct {
		err    error
		status int
		body   string
	}{
		"auth": {
			&fallbackError{error: errors.New("denied"), auth: true},
			http.StatusUnauthorized,
			"proxy: up1: authentication failed; run `claude-code --remote wsl.test databricks login --profile up1`",
		},
		"other": {errors.New("boom"), http.StatusBadGateway, "proxy: up1: boom"},
	}
	for name, c := range cases {
		rec := httptest.NewRecorder()
		name2, model, n := exhausted(rec, ladder, c.err)
		if rec.Code != c.status || !strings.Contains(rec.Body.String(), c.body) || name2 != "up1" || model != "m" ||
			n != 1 {
			t.Errorf("%s: status %d body %q tuple %s/%s/%d", name, rec.Code, rec.Body.String(), name2, model, n)
		}
	}
}

// cutConn drops the upstream connection without finishing the response.
func cutConn(w http.ResponseWriter) {
	conn, _, _ := w.(http.Hijacker).Hijack()
	conn.Close()
}

// postBody is the response body of an authenticated POST, or "" when the transport failed.
func postBody(t *testing.T, url, body string) string {
	req := testRequest(t, http.MethodPost, url, strings.NewReader(body))
	req.Header.Set("X-Api-Key", secret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// A failure after bytes went out never tries another provider; one before any response is committed falls back.
func TestWalkAttemptsStopsAfterForwarding(t *testing.T) {
	cut := cutConn
	cases := map[string]struct {
		up1      func(http.ResponseWriter, *http.Request, int)
		fallback bool
		stream   string
	}{
		"after headers": {func(w http.ResponseWriter, _ *http.Request, _ int) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			cut(w)
		}, false, `"stream":true`},
		"partial body": {func(w http.ResponseWriter, _ *http.Request, _ int) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			io.WriteString(w, "event: message_start\ndata: {}\n\n")
			w.(http.Flusher).Flush()
			cut(w)
		}, false, `"stream":true`},
		"before any write": {func(w http.ResponseWriter, _ *http.Request, _ int) { cut(w) }, true, `"stream":true`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			up1 := newUpstream(t, c.up1)
			up2 := newUpstream(t, ok)
			t.Setenv("UP1_KEY", "k1")
			t.Setenv("UP2_KEY", "k2")
			srv := setup(t, failoverOverlay(up1.URL, up2.URL))
			body := `{"model":"m1-opus",` + c.stream + `}`
			if !c.fallback { // the proxy aborts the client's stream on a mid-body upstream failure: a transport error is right
				if got := postBody(t, srv.URL+"/p/up1/v1/messages", body); strings.Contains(got, "proxy:") {
					t.Errorf("body %q, want no exhaustion reply appended", got)
				}
				if up2.hits.Load() != 0 {
					t.Errorf("tried another provider after bytes were forwarded")
				}
				return
			}
			resp := post(t, srv.URL+"/p/up1/v1/messages", body, nil)
			{
				if resp.StatusCode != 200 || up2.hits.Load() != 1 {
					t.Fatalf("status %d up2 hits %d, want a 200 from the fallback", resp.StatusCode, up2.hits.Load())
				}
			}
		})
	}
}

// bumpMtime sets an exact timestamp to exercise second-granularity registry comparisons.
func bumpMtime(t *testing.T, path string, when time.Time) {
	t.Helper()
	if err := os.Chtimes(path, when, when); err != nil {
		t.Fatal(err)
	}
}

// A failed registry load keeps the previous table and is retried once per backoff window, not per request.
func TestRegistryBacksOffRetriesAfterAFailedLoad(t *testing.T) {
	vaulttest.Use(t)
	const good = `{"providers":{}}`
	vaulttest.Put(t, vault.Overlay, "providers", good)
	r := newRouter(secret)
	r.log = io.Discard
	clock := time.Now()
	r.now = func() time.Time { return clock }
	var loads int
	original := loadRegistry
	loadRegistry = func() (*providers.Registry, error) { loads++; return original() }
	t.Cleanup(func() { loadRegistry = original })

	reg1, err := r.registry()
	if err != nil {
		t.Fatalf("first registry() = %v", err)
	}
	badStamp := r.regStamp.Add(time.Second)
	vaulttest.Put(t, vault.Overlay, "providers", "not json")
	bumpMtime(t, vault.Path(), badStamp)

	loads = 0
	for range 3 {
		if reg, err := r.registry(); err != nil || reg != reg1 {
			t.Fatalf("registry() = %p, %v; want the previous registry on a bad overlay", reg, err)
		}
	}
	if loads != 1 {
		t.Fatalf("loads inside the backoff window = %d, want 1", loads)
	}

	vaulttest.Put(t, vault.Overlay, "providers", good)
	bumpMtime(t, vault.Path(), badStamp)
	if reg, _ := r.registry(); reg != reg1 || loads != 1 {
		t.Fatalf("registry() reloaded inside the window (loads=%d)", loads)
	}
	clock = clock.Add(registryRetry)
	reg3, err := r.registry()
	if err != nil || reg3 == reg1 || loads != 2 {
		t.Fatalf("after the window: reg changed=%v err=%v loads=%d, want a fresh load", reg3 != reg1, err, loads)
	}
}

func TestRegistryLoadRunsWithoutHoldingRouterMutex(t *testing.T) {
	vaulttest.Use(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	original := loadRegistry
	loadRegistry = func() (*providers.Registry, error) {
		calls.Add(1)
		entered <- struct{}{}
		<-release
		return &providers.Registry{}, nil
	}
	t.Cleanup(func() { loadRegistry = original })

	r := newRouter(secret)
	firstDone := make(chan error, 1)
	go func() {
		_, err := r.registry()
		firstDone <- err
	}()
	<-entered
	if !r.mu.TryLock() {
		close(release)
		t.Fatal("router mutex is held during registry load")
	}
	r.mu.Unlock()

	secondStarted := make(chan struct{})
	secondDone := make(chan error, 1)
	go func() {
		close(secondStarted)
		_, err := r.registry()
		secondDone <- err
	}()
	<-secondStarted
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatalf("first registry() = %v", err)
	}
	if err := <-secondDone; err != nil {
		t.Fatalf("second registry() = %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("registry load calls = %d, want 1", got)
	}
}

// u2mRow is a sealed-auth row with no sealed refresh token: minting yields providers.ErrNeedsLogin.
func u2mRow(base string) string {
	return fmt.Sprintf(
		`{"protocol":"anthropic","base_url":%q,"auth":{"type":"oauth"},"models":{"opus":"m1-opus","haiku":"m1-haiku"}}`,
		base)
}

func TestCondemnedRefreshMovesOnToNextTarget(t *testing.T) {
	g := useGate(t)
	up1 := newUpstream(t, ok)
	up2 := newUpstream(t, ok)
	t.Setenv("UP2_KEY", "k2")
	srv := setupRouter(t,
		`{"default":"up1","fallback":["up2"],"providers":{"databricks":{"up1":`+u2mRow(up1.URL)+`},"anthropic":{"up2":`+
			anthropicProvider(up2.URL, "UP2_KEY", `{"opus":"m2-opus","haiku":"m2-haiku"}`)+`}}}`,
		nil)

	resp := post(t, srv.URL+"/p/up1/v1/messages", `{"model":"m1-haiku"}`, nil)
	if resp.StatusCode != 200 || up1.hits.Load() != 0 || up2.hits.Load() != 1 {
		t.Fatalf("status %d hits up1=%d up2=%d, want 200 served by up2 only", resp.StatusCode, up1.hits.Load(),
			up2.hits.Load())
	}
	if reason, ok := g.marked("up1"); !ok || !strings.Contains(reason, "needs_login") ||
		!strings.Contains(reason, "databricks login --profile up1") {
		t.Fatalf("up1 mark = %q, %v; want a needs_login mark with the login hint", reason, ok)
	}
	if _, ok := g.marked("up2"); ok {
		t.Fatal("the healthy fallback was marked")
	}
	// attempts() now skips the marked provider: the next request goes straight to up2.
	if resp := post(t, srv.URL+"/p/up1/v1/messages", `{"model":"m1-haiku"}`, nil); resp.StatusCode != 200 ||
		up2.hits.Load() != 2 {
		t.Fatalf("second status %d up2 hits %d", resp.StatusCode, up2.hits.Load())
	}
}

func TestTransientRefreshFailureMovesOnWithoutMarking(t *testing.T) {
	g := useGate(t)
	up2 := newUpstream(t, ok)
	t.Setenv("UP2_KEY", "k2")
	srv := setupRouter(t,
		`{"default":"up1","fallback":["up2"],"providers":{"anthropic":{"up1":{"protocol":"anthropic","base_url":"`+up2.URL+
			`","auth":{"type":"key","command":"exit 1"},"models":{"opus":"m1"}},"up2":`+
			anthropicProvider(up2.URL, "UP2_KEY", `{"opus":"m2-opus"}`)+`}}}`,
		nil)

	resp := post(t, srv.URL+"/p/up1/v1/messages", `{"model":"m1"}`, nil)
	if resp.StatusCode != 200 || up2.hits.Load() != 1 {
		t.Fatalf("status %d up2 hits %d, want a plain failover", resp.StatusCode, up2.hits.Load())
	}
	if g.count() != 0 {
		t.Fatalf("a transient failure condemned an account: %d", g.count())
	}
}

func invalidTokenUp(t *testing.T) *upstream {
	return newUpstream(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.WriteHeader(400)
		io.WriteString(w, `{"message":"Invalid Token"}`)
	})
}

func TestInvalidToken400OnDatabricksRowIsAnAuthRejection(t *testing.T) {
	g := useGate(t)
	up := invalidTokenUp(t)
	vaulttest.UseKeyring(t)
	row := sealedPAT(t, up.URL)
	srv := setupRouter2(t, `{"default":"patrow","providers":{"databricks":{"patrow":`+row+`}}}`)

	resp := post(t, srv.URL+"/p/patrow/v1/messages", `{"model":"m1"}`, nil)
	b := body(t, resp)
	if resp.StatusCode != 401 || !strings.Contains(b, "authentication_error") {
		t.Fatalf("status %d body %s, want 401 authentication_error", resp.StatusCode, b)
	}
	if up.hits.Load() != 2 {
		t.Fatalf("upstream hits %d, want the request plus one replay after the re-mint", up.hits.Load())
	}
	if _, ok := g.marked("patrow"); !ok {
		t.Fatal("a persistent Invalid Token must mark the provider")
	}
}

func TestInvalidToken400OnOtherProviderIsRelayedAsIs(t *testing.T) {
	g := useGate(t)
	up := invalidTokenUp(t)
	t.Setenv("UP1_KEY", "k1")
	srv := setupRouter(t,
		`{"default":"up1","providers":{"anthropic":{"up1":`+anthropicProvider(up.URL, "UP1_KEY", `{"opus":"m1"}`)+`}}}`,
		nil)

	resp := post(t, srv.URL+"/p/up1/v1/messages", `{"model":"m1"}`, nil)
	if resp.StatusCode != 400 || !strings.Contains(body(t, resp), "Invalid Token") {
		t.Fatalf("status %d, want the upstream 400 relayed", resp.StatusCode)
	}
	if up.hits.Load() != 1 || g.count() != 0 {
		t.Fatalf("hits %d marks %d: a non-Databricks 400 must not remint or condemn", up.hits.Load(), g.count())
	}
}

// A bare 403 that survives the re-mint is a policy/WAF block: relayed to the caller as-is, never a mark.
func TestBareForbiddenAfterRemintIsRelayedNotCondemned(t *testing.T) {
	g := useGate(t)
	up := newUpstream(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, `{"message":"model not permitted"}`)
	})
	t.Setenv("UP1_KEY", "k1")
	srv := setupRouter(t,
		`{"default":"up1","providers":{"anthropic":{"up1":`+anthropicProvider(up.URL, "UP1_KEY", `{"opus":"m1"}`)+`}}}`,
		nil)

	resp := post(t, srv.URL+"/p/up1/v1/messages", `{"model":"m1"}`, nil)
	b := body(t, resp)
	if resp.StatusCode != 403 || !strings.Contains(b, "model not permitted") {
		t.Fatalf("status %d body %s, want the upstream 403 relayed", resp.StatusCode, b)
	}
	if _, ok := g.marked("up1"); ok {
		t.Fatal("a bare 403 after the re-mint must not mark the provider")
	}
}

func TestFailoverOn429BeforeBytes(t *testing.T) {
	up1 := newUpstream(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(429)
		io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`)
	})
	up2 := newUpstream(t, ok)
	t.Setenv("UP1_KEY", "k1")
	t.Setenv("UP2_KEY", "k2")
	srv := setup(t, failoverOverlay(up1.URL, up2.URL))

	resp := post(t, srv.URL+"/p/up1/v1/messages", `{"model":"m1-haiku"}`, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if m := (*up2.body.Load())["model"]; m != "m2-haiku" {
		t.Errorf("failover model = %v, want same slot on up2", m)
	}
	// up1 is cooling down: the next request starts at up2.
	if resp := post(t, srv.URL+"/p/up1/v1/messages", `{"model":"m1-opus"}`, nil); resp.StatusCode != 200 {
		t.Fatalf("second status %d", resp.StatusCode)
	}
	if up1.hits.Load() != 1 || up2.hits.Load() != 2 {
		t.Fatalf("hits up1=%d up2=%d, want 1 and 2", up1.hits.Load(), up2.hits.Load())
	}
}

func TestLastAttemptRelaysUpstreamError(t *testing.T) {
	fail := func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.WriteHeader(529)
		io.WriteString(w, `{"type":"error","error":{"type":"overloaded_error","message":"busy"}}`)
	}
	up1, up2 := newUpstream(t, fail), newUpstream(t, fail)
	t.Setenv("UP1_KEY", "k1")
	t.Setenv("UP2_KEY", "k2")
	srv := setup(t, failoverOverlay(up1.URL, up2.URL))
	resp := post(t, srv.URL+"/p/up1/v1/messages", `{"model":"m1-opus"}`, nil)
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 529 || !strings.Contains(string(b), "busy") || up1.hits.Load() != 1 || up2.hits.Load() != 1 {
		t.Fatalf("got %d %s hits %d/%d", resp.StatusCode, b, up1.hits.Load(), up2.hits.Load())
	}
}

// Window and account exhaustion cool the provider without marking a model dead.
func TestExhaustionCoolsButDoesNotMarkDead(t *testing.T) {
	for name, msg := range map[string]string{
		"window":  "usage limit reached, try again in 60 seconds",
		"account": "402 payment required: insufficient_quota",
	} {
		t.Run(name, func(t *testing.T) {
			p := &providers.Provider{Name: "up1", Models: map[string]string{"opus": "m1-opus", "sonnet": "m1-sonnet"}}
			target := providers.Target{Provider: p, Model: "m1-opus"}
			vaulttest.Use(t) // the 60 s hold persists quota.json: keep it out of the shared home and later tests' dirs
			r := newRouter("s")
			t.Cleanup(r.bg.Wait)
			resp := &http.Response{
				StatusCode: 429,
				Header:     http.Header{"Retry-After": []string{"60"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"` + msg + `"}}`)),
			}
			moveOn, hard := r.failover(nil, resp, target, false)
			if hard {
				t.Error("an exhaustion 429 must not be classified hard (ModelDenied), only IsQuota")
			}
			if !moveOn {
				t.Error("a non-last retryable 429 must still move on to the next ladder entry")
			}
			if r.isDead(target) {
				t.Error("failover must not mark the model dead on exhaustion")
			}
			if _, cooling := r.cool[p.Name]; !cooling {
				t.Error("failover must cool the provider on exhaustion")
			}
		})
	}
}

// A 400 "prompt is too long" is not retried and is rewritten to invalid_request_error quoting only the limit text.
func TestFailoverPromptTooLong(t *testing.T) {
	p := &providers.Provider{Name: "up1", Models: map[string]string{"opus": "m1"}}
	body := `{"message":"prompt is too long: 1177204 tokens > 1000000 maximum","secret":"leak-me"}`
	resp := &http.Response{StatusCode: 400, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
	moveOn, _ := newRouter("s").failover(nil, resp, providers.Target{Provider: p, Model: "m1"}, false)
	if moveOn {
		t.Fatal("prompt-too-long must not fail over")
	}
	got, _ := io.ReadAll(resp.Body)
	var e struct {
		Error struct{ Type, Message string }
	}
	_ = json.Unmarshal(got, &e)
	if e.Error.Type != "invalid_request_error" ||
		e.Error.Message != "prompt is too long: 1177204 tokens > 1000000 maximum" ||
		strings.Contains(string(got), "leak-me") {
		t.Errorf("body = %s", got)
	}
}

// TestFailoverPromptTooLongNotOtherStatus pins that only a 400 is classified, and 400s without the text pass through.
func TestFailoverPromptTooLongNotOtherStatus(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
	}{
		"500 with text":    {500, `{"message":"prompt is too long"}`},
		"400 other reason": {400, `{"message":"bad field"}`},
	} {
		t.Run(name, func(t *testing.T) {
			resp := &http.Response{
				StatusCode: tc.status,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader(tc.body)),
			}
			if tooLong(resp) {
				t.Fatal("must not classify")
			}
			got, _ := io.ReadAll(resp.Body)
			if string(got) != tc.body {
				t.Errorf("body altered: %s", got)
			}
		})
	}
}

// A dev session token gets 401 on /p/qa before any upstream call, and reaches /serving-endpoints on dev.
func TestSessionTokenConfinedToItsProfile(t *testing.T) {
	useGate(t)
	up := newRawUp(t, okRaw)
	t.Setenv("DEV_TOKEN", "dev-workspace-token")
	t.Setenv("QA_TOKEN", "qa-workspace-token")
	row := func(env string) string {
		serving := up.URL + "/serving-endpoints"
		return `{"preset":"databricks","host":"https://example.cloud.databricks.com","base_url":"` + serving +
			`/anthropic","routes":{"openai":"` + serving + `","responses":"` + serving + `"},` +
			`"auth":{"type":"key","env":"` + env + `"},"models":{"opus":"databricks-claude-opus-5-5"}}`
	}
	var routed *Router
	srv := setupRouter(t, `{"default":"dev","providers":{"databricks":{"dev":`+row("DEV_TOKEN")+`,"qa":`+
		row("QA_TOKEN")+`}}}`, func(r *Router) { routed = r })
	token, err := routed.sessions.mintFenced([]string{"dev"}, os.Getpid(), "", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	const msg = `{"model":"databricks-claude-opus-5-5","max_tokens":5}`
	for _, path := range []string{"/p/qa/v1/messages", "/p/qa/openai/chat/completions", "/p/qa/responses/responses"} {
		hdr := map[string]string{"X-Api-Key": "", "Authorization": "Bearer " + token}
		resp := ptDo(t, http.MethodPost, srv.URL+path, msg, hdr)
		if got := body(t, resp); resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("dev token on %s = %d %s, want 401", path, resp.StatusCode, got)
		}
	}
	if n := len(up.got()); n != 0 {
		t.Fatalf("dev token on qa reached the upstream %d times, want 0", n)
	}
	cases := []struct{ path, hdr, val, want string }{
		{"/p/dev/v1/messages", "X-Api-Key", token, "/serving-endpoints/anthropic/v1/messages"},
		{"/p/dev/openai/chat/completions", "Authorization", "Bearer " + token, "/serving-endpoints/chat/completions"},
		{"/p/dev/responses/responses", "Authorization", "Bearer " + token, "/serving-endpoints/responses"},
	}
	for i, c := range cases {
		hdr := map[string]string{"X-Api-Key": "", c.hdr: c.val}
		if resp := ptDo(t, http.MethodPost, srv.URL+c.path, msg, hdr); resp.StatusCode != http.StatusOK {
			t.Fatalf("dev token on %s = %d %s, want 200", c.path, resp.StatusCode, body(t, resp))
		}
		got := up.got()
		if len(got) != i+1 || got[i].uri != c.want {
			t.Fatalf("%s reached upstream %d times, last %+v; want %s", c.path, len(got), got[len(got)-1].uri, c.want)
		}
		if a := got[i].hdr.Get("Authorization"); a != "Bearer dev-workspace-token" {
			t.Errorf("%s: upstream Authorization is not dev's workspace credential", c.path)
		}
	}
}

// A token for {ultra, dev} reaches /p/dev on dev's credential; a profile prefix is 400 and /p/qa is 401.
func TestSessionTokenCoversItsProfileSet(t *testing.T) {
	useGate(t)
	up := newRawUp(t, okRaw)
	t.Setenv("ULTRA_KEY", "ultra-key")
	t.Setenv("DEV_TOKEN", "dev-workspace-token")
	t.Setenv("QA_TOKEN", "qa-workspace-token")
	row := func(env string) string {
		return `{"preset":"databricks","host":"https://example.cloud.databricks.com","base_url":"` + up.URL +
			`/serving-endpoints/anthropic","auth":{"type":"key","env":"` + env + `"},` +
			`"models":{"opus":"databricks-claude-opus-5-5"}}`
	}
	var routed *Router
	srv := setupRouter(t, `{"default":"ultra","providers":{"anthropic":{"ultra":`+
		anthropicProvider(up.URL, "ULTRA_KEY", `{"opus":"u-opus"}`)+`},"databricks":{"dev":`+row("DEV_TOKEN")+
		`,"qa":`+row("QA_TOKEN")+`}}}`, func(r *Router) { routed = r })
	token, err := routed.sessions.mintFenced([]string{"ultra", "dev", "ultra"}, os.Getpid(), "", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	hdr := map[string]string{"X-Api-Key": token}
	cases := []struct {
		path, model string
		want        int
	}{
		{"/p/dev/v1/messages", "databricks-claude-opus-5-5", http.StatusOK},
		{"/p/ultra/v1/messages", "dev:databricks-claude-opus-5-5", http.StatusBadRequest},
		{"/p/ultra/v1/messages", "qa:databricks-claude-opus-5-5", http.StatusBadRequest},
		{"/p/qa/v1/messages", "databricks-claude-opus-5-5", http.StatusUnauthorized},
	}
	for _, c := range cases {
		resp := post(t, srv.URL+c.path, `{"model":"`+c.model+`","max_tokens":5}`, hdr)
		if got := body(t, resp); resp.StatusCode != c.want {
			t.Errorf("%s model %s = %d %s, want %d", c.path, c.model, resp.StatusCode, got, c.want)
		}
	}
	got := up.got()
	if len(got) != 1 || got[0].hdr.Get("Authorization") != "Bearer dev-workspace-token" {
		t.Fatalf("upstream saw %d requests, want 1 on dev's workspace credential", len(got))
	}
}

func TestUnroutableLogin(t *testing.T) {
	p := &providers.Provider{
		Name:     "personal",
		Provider: "github",
		Protocol: providers.ProtocolOpenAI,
		BaseURL:  "https://x",
		Auth:     providers.Auth{Type: providers.AuthCLI, Login: "copilot"},
	}
	if why := unroutable(p, true); !strings.Contains(why, "copilot sign-in") {
		t.Errorf("a vendor login must never receive a forwarded client credential: %q", why)
	}
}

func TestPassthroughRefused(t *testing.T) {
	up := newUpstream(t, ok)
	srv := setup(t,
		`{"default":"sub","providers":{"anthropic":{"sub":{"protocol":"anthropic","base_url":"`+up.URL+`","auth":{"type":"cli"},"models":{"opus":"m"}}}}}`)
	resp := post(t, srv.URL+"/p/sub/v1/messages", `{"model":"m"}`, nil)
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 400 || !strings.Contains(string(b), "passthrough") || up.hits.Load() != 0 {
		t.Fatalf("got %d %s hits=%d", resp.StatusCode, b, up.hits.Load())
	}
}

func TestPassthroughWithoutAnyCredentialIsRefused(t *testing.T) {
	tsrv, up := tlsUpstream(t)
	pointAnthropicHostAt(t, tsrv.URL)
	srv := setupRouter(t, subOverlay(tsrv.URL), func(r *Router) { r.client = tsrv.Client() })
	resp := post(t, srv.URL+"/p/sub/v1/messages", `{"model":"m"}`, nil)
	if resp.StatusCode != 400 || len(up.got()) != 0 {
		t.Fatalf("status %d hits %d, want 400 and no upstream call without a client login or vault token",
			resp.StatusCode, len(up.got()))
	}
}

// A rejected static key names the vault remedy and the mark, never a Databricks login.
func TestRejectedKeyHintsVaultSetNotDatabricksLogin(t *testing.T) {
	g := useGate(t)
	up := newUpstream(t, func(w http.ResponseWriter, _ *http.Request, _ int) { w.WriteHeader(http.StatusUnauthorized) })
	t.Setenv("UP1_KEY", "k1")
	srv := setupRouter(t,
		`{"default":"up1","providers":{"anthropic":{"up1":`+anthropicProvider(up.URL, "UP1_KEY", `{"opus":"m1"}`)+`}}}`,
		nil)

	resp := post(t, srv.URL+"/p/up1/v1/messages", `{"model":"m1"}`, nil)
	b := body(t, resp)
	if resp.StatusCode != 401 || !strings.Contains(b, "run `claude-code vault set secrets UP1_KEY`") ||
		strings.Contains(b, "databricks") {
		t.Fatalf("status %d body %s, want 401 with the vault set hint", resp.StatusCode, b)
	}
	if reason, ok := g.marked("up1"); !ok || !strings.Contains(reason, "vault set secrets UP1_KEY") {
		t.Fatalf("mark = %q, %v; want the vault set hint", reason, ok)
	}
}

func TestLadderExhaustedReturns401WithLoginHint(t *testing.T) {
	t.Setenv(providers.RemoteHostEnv, "wsl.test")
	g := useGate(t)
	up1 := newUpstream(t, ok)
	srv := setupRouter(t, `{"default":"up1","providers":{"databricks":{"up1":`+u2mRow(up1.URL)+`}}}`, nil)

	resp := post(t, srv.URL+"/p/up1/v1/messages", `{"model":"m1-opus"}`, nil)
	b := body(t, resp)
	if resp.StatusCode != 401 || !strings.Contains(b, `"authentication_error"`) ||
		!strings.Contains(b, "run `claude-code --remote wsl.test databricks login --profile up1`") {
		t.Fatalf("status %d body %s, want 401 authentication_error with the login hint", resp.StatusCode, b)
	}
	if up1.hits.Load() != 0 {
		t.Fatalf("upstream reached %d times without a credential", up1.hits.Load())
	}
	if _, ok := g.marked("up1"); !ok {
		t.Fatal("exhausting the ladder must still record the mark")
	}
}

func TestScopedAuthDeadProviderReturnsForbidden(t *testing.T) {
	gate := useGate(t)
	up1 := newUpstream(t, ok)
	up2 := newUpstream(t, ok)
	t.Setenv("UP1_KEY", "k1")
	t.Setenv("UP2_KEY", "k2")
	var routed *Router
	srv := setupRouter(t, failoverOverlay(up1.URL, up2.URL), func(r *Router) { routed = r })
	token, err := routed.sessions.mintFenced([]string{"up1"}, os.Getpid(), "", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	gate.premark("up1") // attempts drops up1; session confinement then removes up2.

	resp := post(t, srv.URL+"/p/up1/v1/messages", `{"model":"m1-opus"}`, map[string]string{"X-Api-Key": token})
	got := body(t, resp)
	if resp.StatusCode != http.StatusForbidden ||
		!strings.Contains(got, "no provider in this session's scope is usable") {
		t.Fatalf("auth-dead scoped request = %d %s, want 403 without a panic", resp.StatusCode, got)
	}
	if up1.hits.Load() != 0 || up2.hits.Load() != 0 {
		t.Fatalf("scoped request escaped to upstreams: up1=%d up2=%d", up1.hits.Load(), up2.hits.Load())
	}
}

func TestUnservedModelErrorNamesIdsAndKeepsStatus(t *testing.T) {
	useGate(t)
	for _, status := range []int{http.StatusBadRequest, http.StatusNotFound} {
		up := newRawUp(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
			w.WriteHeader(status)
			io.WriteString(w, `{"message":"Endpoint databricks-claude-opus-5-5 does not exist"}`)
		})
		t.Setenv("DEV_TOKEN", "dev-workspace-token")
		srv := setupRouter(t, clientTokenOverlay(up.URL), nil)
		resp := post(t, srv.URL+"/p/dev/v1/messages", `{"model":"claude-opus-5-5","max_tokens":5}`, nil)
		got := body(t, resp)
		if resp.StatusCode != status || !strings.Contains(got, `does not serve model \"claude-opus-5-5\"`) ||
			!strings.Contains(got, "tried endpoint databricks-claude-opus-5-5") {
			t.Errorf("upstream %d: got %d %s, want the same status naming both ids", status, resp.StatusCode, got)
		}
	}
}

func TestUnservedOnlyDatabricksMissingEndpoint(t *testing.T) {
	dbx := &providers.Provider{Preset: providers.PresetDatabricks}
	for _, c := range []struct {
		p      *providers.Provider
		status int
		body   string
		want   bool
	}{
		{dbx, http.StatusNotFound, "Endpoint does not exist", true},
		{dbx, http.StatusBadRequest, "Passthrough is not supported for this model", true},
		{dbx, http.StatusBadRequest, "invalid request", false},
		{dbx, http.StatusInternalServerError, "does not exist", false},
		{&providers.Provider{}, http.StatusNotFound, "does not exist", false},
	} {
		resp := &http.Response{StatusCode: c.status, Body: io.NopCloser(strings.NewReader(c.body))}
		if got := unserved(resp, c.p); got != c.want {
			t.Errorf("unserved(%d %q, preset %q) = %v, want %v", c.status, c.body, c.p.Preset, got, c.want)
		}
	}
}

func TestLastHopStripsMarker(t *testing.T) {
	for _, c := range []struct {
		marker string
		status int
	}{
		{"[1m]", http.StatusOK},
		{"[1m][1m]", http.StatusOK},
		{"[1m]", http.StatusTooManyRequests},
	} {
		t.Run(fmt.Sprintf("%s/%d", c.marker, c.status), func(t *testing.T) {
			var up *rawUp
			up = newRawUp(t, func(w http.ResponseWriter, req *http.Request, n int) {
				if got := passthroughModel([]byte(up.got()[n-1].body)); got != "m" {
					t.Errorf("wire model = %q, want m", got)
				}
				if req.Header.Get("Anthropic-Beta") != "context-1m-test" {
					t.Error("lost beta header")
				}
				w.WriteHeader(c.status)
			})
			t.Setenv("LAST_HOP_KEY", "test")
			p := &providers.Provider{Name: "last", Auth: providers.Auth{Type: providers.AuthKey, Env: "LAST_HOP_KEY"}}
			r := newRouter("test")
			in := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			var resp *http.Response
			var err error
			if c.status == http.StatusTooManyRequests {
				srv := setupRouter(t, `{"default":"last","providers":{"anthropic":{"last":`+
					anthropicProvider(up.URL, "LAST_HOP_KEY", `{"opus":"m"}`)+`}}}`, nil)
				resp = post(t, srv.URL+"/p/last/v1/messages", `{"model":"m`+c.marker+`"}`,
					map[string]string{"Anthropic-Beta": "context-1m-test"})
			} else {
				resp, err = r.sendRequest(in, http.MethodPost, p, up.URL, []byte(`{"model":"m`+c.marker+`"}`),
					func(h http.Header) { h.Set("Anthropic-Beta", "context-1m-test") }, "")
			}
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			w := httptest.NewRecorder()
			relay(w, resp)
			if w.Code != c.status || len(up.got()) != 1 {
				t.Fatalf("status=%d calls=%d; want %d/1", w.Code, len(up.got()), c.status)
			}
		})
	}
}

func TestReadBodyKeepsItsLimitsWhateverContentLengthSays(t *testing.T) {
	cases := []struct {
		name   string
		length int64
		body   io.Reader
		want   int
		code   int
	}{
		{"exact", 5, strings.NewReader("hello"), 5, 0},
		{"unknown", -1, strings.NewReader("hello"), 5, 0},
		{"declared longer than sent", 1 << 30, strings.NewReader("hello"), 5, 0},
		{"declared shorter than sent", 2, strings.NewReader("hello"), 5, 0},
		{"empty", 0, strings.NewReader(""), 0, 0},
		{"oversize", 10, io.LimitReader(zeroReader{}, maxBody+1), 0, http.StatusRequestEntityTooLarge},
		{"read error", 10, io.MultiReader(strings.NewReader("ab"), iotest.ErrReader(io.ErrUnexpectedEOF)), 0,
			http.StatusBadRequest},
	}
	for _, c := range cases {
		in := httptest.NewRequest(http.MethodPost, "/", c.body)
		in.ContentLength = c.length
		rec := httptest.NewRecorder()
		body, ok := readBody(rec, in)
		if c.code != 0 {
			if ok || rec.Code != c.code {
				t.Errorf("%s: ok=%v code=%d, want code %d", c.name, ok, rec.Code, c.code)
			}
			continue
		}
		if !ok || len(body) != c.want {
			t.Errorf("%s: ok=%v len=%d, want %d", c.name, ok, len(body), c.want)
		}
	}
}

// D5: auto-failover token rejects direct sibling/cross-provider calls yet fails over internally within same provider.
func TestAutoFailoverTokenStrictlyBoundToPrimaryPath(t *testing.T) {
	srv, tok, devStatus, qaUp, antUp := setupAutoFailoverRig(t)
	const msg = `{"model":"databricks-claude-opus-5-5","max_tokens":5}`
	requireDirectCallsRejected(t, srv.URL, tok, msg, qaUp, antUp)
	resp := ptDo(t, http.MethodPost, srv.URL+"/p/dev/v1/messages", msg, map[string]string{"X-Api-Key": tok})
	if resp.StatusCode != http.StatusOK || len(qaUp.got()) != 1 || len(antUp.got()) != 0 {
		t.Fatalf("messages failover: status=%d qa=%d ant=%d", resp.StatusCode, len(qaUp.got()), len(antUp.got()))
	}
	devStatus.Store(http.StatusServiceUnavailable)
	resp = ptDo(t, http.MethodPost, srv.URL+"/p/dev/openai/chat/completions", msg, map[string]string{"X-Api-Key": "", "Authorization": "Bearer " + tok})
	if resp.StatusCode != http.StatusOK || len(qaUp.got()) != 2 || len(antUp.got()) != 0 {
		t.Fatalf("passthrough 503 failover: status=%d qa=%d ant=%d", resp.StatusCode, len(qaUp.got()), len(antUp.got()))
	}
}

func requireDirectCallsRejected(t *testing.T, base, tok, msg string, qaUp, antUp *rawUp) {
	t.Helper()
	for _, p := range []string{"/p/qa/v1/messages", "/p/qa/openai/chat/completions", "/p/ant/v1/messages"} {
		resp := ptDo(t, http.MethodPost, base+p, msg, map[string]string{"X-Api-Key": "", "Authorization": "Bearer " + tok})
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("direct %s = %d %s, want 401", p, resp.StatusCode, body(t, resp))
		}
	}
	if len(qaUp.got()) != 0 || len(antUp.got()) != 0 {
		t.Fatalf("rejected direct calls reached upstream: qa=%d ant=%d", len(qaUp.got()), len(antUp.got()))
	}
}

func setupAutoFailoverRig(t *testing.T) (*httptest.Server, string, *atomic.Int32, *rawUp, *rawUp) {
	t.Helper()
	useGate(t)
	var devStatus atomic.Int32
	devStatus.Store(http.StatusTooManyRequests)
	devUp := newRawUp(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.WriteHeader(int(devStatus.Load()))
		_, _ = io.WriteString(w, "dev busy")
	})
	qaUp, antUp := newRawUp(t, okRaw), newRawUp(t, okRaw)
	t.Setenv("DEV_TOKEN", "dev-tok")
	t.Setenv("QA_TOKEN", "qa-tok")
	t.Setenv("ANT_KEY", "ant-tok")
	row := func(url, env string) string {
		s := url + "/serving-endpoints"
		return `{"preset":"databricks","host":"https://example.cloud.databricks.com","base_url":"` + s +
			`/anthropic","routes":{"openai":"` + s + `","responses":"` + s + `"},"auth":{"type":"key","env":"` + env +
			`"},"models":{"opus":"databricks-claude-opus-5-5"}}`
	}
	overlay := `{"default":"dev","fallback":["ant"],"providers":{"databricks":{"dev":` + row(devUp.URL, "DEV_TOKEN") +
		`,"qa":` + row(qaUp.URL, "QA_TOKEN") + `},"anthropic":{"ant":` + anthropicProvider(antUp.URL, "ANT_KEY", `{"opus":"claude-opus-5-5"}`) + `}}}`
	var routed *Router
	srv := setupRouter(t, overlay, func(r *Router) { routed = r })
	tok, err := routed.sessions.mintFenced([]string{"dev"}, os.Getpid(), "databricks", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	return srv, tok, &devStatus, qaUp, antUp
}

// The proxy's overflow rewrite reads the one shared phrase list: local and vendor wording, loose text on 400/413 only.
func TestOverflowRewriteSharedPhrases(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
		want   bool
	}{
		"llama.cpp":        {400, `{"error":{"code":400,"message":"the request exceeds the available context size, try increasing it","type":"exceed_context_size_error"}}`, true},
		"lm studio":        {400, `{"error":"The number of tokens to keep from the initial prompt is greater than the context length"}`, true},
		"openai":           {400, `{"error":{"message":"Your input exceeds the context window of this model","code":"context_length_exceeded"}}`, true},
		"copilot 413":      {413, `{"error":{"message":"prompt token count of 140001 exceeds the limit of 128000"}}`, true},
		"databricks":       {400, `{"message":"Input length of 140001 tokens exceeds model context length (131072)"}`, true},
		"copilot 500":      {500, `{"error":{"message":"prompt token count of 140001 exceeds the limit of 128000"}}`, false},
		"unrelated 400":    {400, `{"message":"bad field x"}`, false},
		"nginx 413":        {413, `<html><head><title>413 Request Entity Too Large</title></head></html>`, false},
		"bad input value":  {400, `{"error":{"message":"Invalid value for 'input': expected a string"}}`, false},
		"prompt too long":  {400, `{"error":{"message":"prompt is too long: 9 tokens > 5 maximum"}}`, false}, // tooLong's
		"wording on a 200": {200, `{"message":"maximum context length is 5 tokens"}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			resp := &http.Response{StatusCode: tc.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tc.body))}
			if got := overflowRewrite(resp); got != tc.want {
				t.Fatalf("overflowRewrite = %v, want %v", got, tc.want)
			}
			got, _ := io.ReadAll(resp.Body)
			if tc.want && (!strings.Contains(string(got), `"context_length_exceeded"`) || !strings.Contains(string(got), "prompt is too long: ")) {
				t.Fatalf("not the compact form: %s", got)
			}
			if !tc.want && string(got) != tc.body {
				t.Fatalf("altered: %s", got)
			}
		})
	}
	resp := &http.Response{StatusCode: 400, Header: http.Header{},
		Body: io.NopCloser(strings.NewReader(`{"message":"prompt is too long: 9 tokens > 5 maximum"}`))}
	if !tooLong(resp) {
		t.Fatal("tooLong must still classify the Anthropic wording")
	}
}

// promptTooLong quotes the limit text, its tail only when complete, as the regex it replaced did.
func TestPromptTooLongExtracts(t *testing.T) {
	for in, want := range map[string]string{
		`{"message":"prompt is too long: 1177204 tokens > 1000000 maximum"}`: "prompt is too long: 1177204 tokens > 1000000 maximum",
		`{"message":"prompt is too long: 12 tokens > x maximum"}`:            "prompt is too long",
		`{"message":"prompt is too long"}`:                                   "prompt is too long",
		"x prompt is too long: 12 tokens > 9 maximum":                        "prompt is too long: 12 tokens > 9 maximum",
		"prompt is too long: 12 tokens > 9":                                  "prompt is too long",
		"prompt is too long: ":                                               "prompt is too long",
		`{"message":"Prompt is too long"}`:                                   "",
	} {
		if got := string(promptTooLong([]byte(in))); got != want {
			t.Errorf("promptTooLong(%q) = %q, want %q", in, got, want)
		}
	}
}
