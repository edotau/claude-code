package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
	"github.com/edotau/claude-code/internal/routing/catalog"
	"github.com/edotau/claude-code/internal/routing/providers"
)

func replyOf(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
}

// Only the explicit deprecated 400 on a Databricks row lands in the drop list, once, with a log line; undrop clears it.
func TestNoteDeprecatedDropsOnlyTheExplicitAnswer(t *testing.T) {
	vaulttest.Use(t)
	vaulttest.Put(t, vault.Overlay, "providers", `{"default":"dev","providers":{"databricks":{"dev":{"preset":"databricks",`+
		`"host":"https://dev.example.com","auth":{"type":"none"}}}}}`)
	r := newRouter("")
	reg, err := r.registry()
	if err != nil || reg.Providers["dev"] == nil {
		t.Fatalf("registry = %v, %v", reg, err)
	}
	dbx := reg.Providers["dev"]
	var log bytes.Buffer
	r.log = &log
	const dep = `{"error_code":"BAD_REQUEST","message":"This endpoint databricks-gpt-5-mini is deprecated."}`
	for _, c := range []*http.Response{replyOf(400, `{"message":"bad request shape"}`), replyOf(429, dep),
		replyOf(503, dep), replyOf(200, dep), replyOf(400, `{"message":"endpoint databricks-x is deprecated soon"}`)} {
		r.noteUnserved(dbx, c)
	}
	other := *dbx
	other.Preset = ""
	r.noteUnserved(&other, replyOf(400, dep))
	r.bg.Wait()
	if got, _ := catalog.PickerDropped(dbx); len(got) != 0 {
		t.Fatalf("dropped %v after non-qualifying replies, want none", got)
	}
	resp := replyOf(400, dep)
	r.noteUnserved(dbx, resp)
	r.noteUnserved(dbx, replyOf(400, dep))
	r.bg.Wait()
	got, _ := catalog.PickerDropped(dbx)
	if !slices.Equal(got, []string{"databricks-gpt-5-mini"}) || strings.Count(log.String(), "is deprecated; dropped") != 1 {
		t.Fatalf("dropped %v, log %q; want the id once and one log line", got, log.String())
	}
	if body, _ := io.ReadAll(resp.Body); string(body) != dep {
		t.Errorf("body after peek = %q, want it intact", body)
	}
	if why, _ := catalog.DroppedReasons(dbx); !strings.HasPrefix(why["databricks-gpt-5-mini"], "deprecated 20") {
		t.Errorf("reasons = %v, want a dated deprecated reason", why)
	}
	undropClears(t, dbx)
}

func undropClears(t *testing.T, dbx *providers.Provider) {
	t.Helper()
	if _, err := catalog.EditPickerDrops(dbx, []string{"databricks-gpt-5-mini"}, true, true); err != nil {
		t.Fatal(err)
	}
	got, _ := catalog.PickerDropped(dbx)
	why, _ := catalog.DroppedReasons(dbx)
	if len(got) != 0 || len(why) != 0 {
		t.Errorf("after undrop dropped %v reasons %v, want none", got, why)
	}
}

// A deprecated 400 seen on a routed copy of the row is recorded in the registry row's scope, where the CLI readers look.
func TestFailoverRecordsInTheScopeTheCLIReads(t *testing.T) {
	vaulttest.Use(t)
	vaulttest.Put(t, vault.Overlay, "providers", `{"default":"dev","providers":{"databricks":{"dev":{"preset":"databricks",`+
		`"host":"https://dev.example.com","auth":{"type":"none"},"models":{"opus":"databricks-gpt-5-mini"}}}}}`)
	r := newRouter(secret)
	r.log = io.Discard
	reg, err := r.registry()
	if err != nil || reg.Providers["dev"] == nil {
		t.Fatalf("registry = %v, %v", reg, err)
	}
	routed := *reg.Providers["dev"]
	routed.BaseURL, routed.Headers = "https://other.example.com/d/abc/", map[string]string{"X-Tag": "t"}
	const dep = `{"message":"This endpoint databricks-gpt-5-mini is deprecated."}`
	r.failover(nil, replyOf(400, dep), providers.Target{Provider: &routed, Model: "databricks-gpt-5-mini"}, true)
	r.bg.Wait()
	fresh, err := providers.Load()
	if err != nil {
		t.Fatal(err)
	}
	dropped, err := catalog.DroppedIDs(fresh.Providers["dev"])
	if err != nil || !dropped[catalog.ID("databricks-gpt-5-mini")] {
		t.Fatalf("CLI-side dropped = %v, %v; want the id", dropped, err)
	}
	if routedDropped, _ := catalog.PickerDropped(&routed); len(routedDropped) != 0 {
		t.Errorf("routed copy's scope holds %v, want the record only in the registry row's scope", routedDropped)
	}
}

const gatewayOnlyBody = `{"error_code":"PERMISSION_DENIED","message":"Foundation model endpoint 'databricks-gpt-6-2-sol' ` +
	`is a newly launched model available only via Unity Gateway"}`

// newGatewayUp answers 403 gateway-only on /serving-endpoints and 200 on /ai-gateway; its URL is the host.
func newGatewayUp(t *testing.T) *rawUp {
	t.Helper()
	u := &rawUp{}
	u.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.reqs = append(u.reqs, recorded{r.Method, r.RequestURI, string(b), r.Header.Clone()})
		u.mu.Unlock()
		if strings.HasPrefix(r.URL.Path, "/ai-gateway/") {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"ok":true}`)
			return
		}
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, gatewayOnlyBody)
	}))
	t.Cleanup(u.Close)
	return u
}

// gatewayRouter serves dbx plus a configured sibling dbx2 on the same host; dbx mints through a counted command.
func gatewayRouter(t *testing.T, up *rawUp, tweak func(*Router)) (srv *httptest.Server, router *Router, log *lockedBuf, mints string) {
	t.Helper()
	t.Setenv("DBX_KEY", "dbx-token")
	log = &lockedBuf{}
	mints = filepath.Join(t.TempDir(), "n")
	cmd := fmt.Sprintf(`n=$(cat %q 2>/dev/null || echo 0); n=$((n+1)); echo $n > %q; echo key$n`, mints, mints)
	row := func(auth string) string {
		return `{"preset":"databricks","host":"` + up.URL + `","base_url":"` + up.URL + `/serving-endpoints/anthropic",` +
			`"routes":{"openai":"` + up.URL + `/serving-endpoints","responses":"` + up.URL + `/serving-endpoints"},` +
			`"auth":` + auth + `,"models":{"opus":"databricks-gpt-6-2-sol"}}`
	}
	cmdAuth, _ := json.Marshal(map[string]any{"type": "key", "header": "bearer", "command": cmd, "ttl": 3600})
	srv = setupRouter(t, `{"default":"dbx","fallback":["dbx2"],"providers":{"databricks":{"dbx":`+row(string(cmdAuth))+
		`,"dbx2":`+row(`{"type":"key","env":"DBX_KEY"}`)+`}}}`, func(r *Router) {
		r.client, r.log, router = up.Client(), log, r
		if tweak != nil {
			tweak(r)
		}
	})
	return srv, router, log, mints
}

const gatewayRefusalText = "databricks-gpt-6-2-sol is served only via Unity AI Gateway, which the harness never routes to; use another model"

func refusalBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// The first gateway-only 403 is one upstream call and the refusal; the next call is refused without any upstream call.
func TestGatewayOnly403MarksAndRefuses(t *testing.T) {
	up := newGatewayUp(t)
	srv, r, log, mints := gatewayRouter(t, up, nil)
	body := `{"model":"databricks-gpt-6-2-sol","input":"hi"}`
	resp := ptDo(t, http.MethodPost, srv.URL+"/p/dbx/responses/responses", body, nil)
	if got := refusalBody(t, resp); resp.StatusCode != http.StatusForbidden || !strings.Contains(got, gatewayRefusalText) {
		t.Fatalf("first answer %d %q, want 403 with %q", resp.StatusCode, got, gatewayRefusalText)
	}
	r.bg.Wait()
	if n := len(up.got()); n != 1 {
		t.Fatalf("first request made %d upstream calls, want exactly 1 (no sibling, no replay)", n)
	}
	if n, _ := os.ReadFile(mints); strings.TrimSpace(string(n)) != "1" {
		t.Fatalf("mints %q, want 1 (the initial mint, no remint after the refusal)", n)
	}
	resp = ptDo(t, http.MethodPost, srv.URL+"/p/dbx/responses/responses", body, nil)
	if got := refusalBody(t, resp); resp.StatusCode != http.StatusForbidden || !strings.Contains(got, gatewayRefusalText) {
		t.Fatalf("marked answer %d %q, want 403 with %q", resp.StatusCode, got, gatewayRefusalText)
	}
	for _, c := range up.got() {
		if strings.HasPrefix(c.uri, "/ai-gateway/") {
			t.Fatalf("a call reached %s; the harness never routes to AI Gateway", c.uri)
		}
	}
	if n := len(up.got()); n != 1 {
		t.Errorf("marked model sent %d upstream calls in total, want 1", n)
	}
	checkGatewayMark(t, log.String())
}

// checkGatewayMark asserts the mark was logged once and persisted in the picker record.
func checkGatewayMark(t *testing.T, log string) {
	t.Helper()
	if n := strings.Count(log, "gateway-only; refused"); n != 1 {
		t.Errorf("log %q has %d gateway lines, want 1", log, n)
	}
	fresh, err := providers.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !catalog.GatewayIDs(fresh.Providers["dbx"])["gpt-6-2-sol"] {
		t.Error("gateway mark not persisted in the picker record")
	}
}

// A system.ai id in the body or an /ai-gateway path never leaves the proxy, marked or not.
func TestGatewayPathAndIDRefusedWithoutUpstreamCall(t *testing.T) {
	up := newGatewayUp(t)
	srv, _, _, _ := gatewayRouter(t, up, nil)
	for _, c := range []struct{ path, body string }{
		// an id with no serving name; a known one normalizes to its /serving-endpoints name, which is not the gateway
		{"/p/dbx/responses/responses", `{"model":"system.ai.gateway-only-model","input":"hi"}`},
		{"/p/dbx/openai/ai-gateway/mlflow/v1/chat/completions", `{"model":"databricks-gpt-6-2-sol","messages":[]}`},
	} {
		resp := ptDo(t, http.MethodPost, srv.URL+c.path, c.body, nil)
		if got := refusalBody(t, resp); resp.StatusCode != http.StatusForbidden || !strings.Contains(got, "Unity AI Gateway") {
			t.Errorf("%s answered %d %q, want a 403 gateway refusal", c.path, resp.StatusCode, got)
		}
	}
	if n := len(up.got()); n != 0 {
		t.Errorf("%d upstream calls, want none: %v", n, up.got())
	}
}

// The translated web-search chat round is refused and marked like any serving call, then refused without a call.
func TestChatRoundRefusesGatewayOnly(t *testing.T) {
	up := newGatewayUp(t)
	_, r, _, _ := gatewayRouter(t, up, nil)
	reg, err := r.registry()
	if err != nil {
		t.Fatal(err)
	}
	target := providers.Target{Provider: reg.Providers["dbx"], Model: "databricks-gpt-6-2-sol"}
	for range 2 {
		in := httptest.NewRequest(http.MethodPost, "/p/dbx/v1/messages", nil)
		_, _, err := r.chatRound(nil, in, target, []byte(`{}`), true)
		if _, ok := errors.AsType[*gatewayRefusal](err); !ok {
			t.Fatalf("chatRound err = %v, want a gateway refusal", err)
		}
	}
	r.bg.Wait()
	if n := len(up.got()); n != 1 {
		t.Errorf("%d upstream calls, want 1 (the marking 403, then none)", n)
	}
}

// A marked primary keeps a one-row ladder: no sibling, fallback or demotion can take its place.
func TestAttemptsMarkedPrimaryHasNoSibling(t *testing.T) {
	up := newGatewayUp(t)
	_, r, _, _ := gatewayRouter(t, up, nil)
	reg, err := r.registry()
	if err != nil {
		t.Fatal(err)
	}
	target := providers.Target{Provider: reg.Providers["dbx"], Model: "databricks-gpt-6-2-sol"}
	r.markGateway(target.Provider, target.Model, target.Model)
	r.bg.Wait()
	in := httptest.NewRequest(http.MethodPost, "/p/dbx/v1/messages", nil)
	if rows := r.attempts(in, reg, target, false).rows; len(rows) != 1 || rows[0].Provider.Name != "dbx" {
		t.Fatalf("ladder rows = %+v, want only the marked primary", rows)
	}
}

// markedSiblingRig is a Databricks primary answering first plus a marked-gateway fallback whose upstream counts calls.
func markedSiblingRig(t *testing.T, first func(http.ResponseWriter, *http.Request, int)) (*httptest.Server, *rawUp, *rawUp) {
	t.Helper()
	primary, sibling := newRawUp(t, first), newRawUp(t, okMsg)
	t.Setenv("MARKED_KEY", "workspace-credential")
	const model = "databricks-test-model"
	row := func(up *rawUp, host string) string {
		return `{"preset":"databricks","host":"https://` + host + `.example.test","base_url":"` + up.URL +
			`/serving-endpoints/anthropic","routes":{"openai":"` + up.URL + `/serving-endpoints"},` +
			`"auth":{"type":"key","env":"MARKED_KEY"},"models":{"opus":"` + model + `"}}`
	}
	var routed *Router
	srv := setupRouter(t, `{"default":"first","fallback":["second"],"providers":{"databricks":{"first":`+
		row(primary, "first")+`,"second":`+row(sibling, "second")+`}}}`, func(r *Router) { routed = r })
	reg, err := routed.registry()
	if err != nil {
		t.Fatal(err)
	}
	routed.markGateway(reg.Providers["second"], model, model)
	routed.bg.Wait()
	return srv, primary, sibling
}

// A retryable primary failure followed by a marked fallback answers the primary's error; the fallback is never called.
func TestMarkedFallbackKeepsPrimaryError(t *testing.T) {
	srv, primary, sibling := markedSiblingRig(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, `{"error":"boom"}`)
	})
	resp := ptDo(t, http.MethodPost, srv.URL+"/p/first/v1/messages",
		`{"model":"databricks-test-model","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`, nil)
	got := refusalBody(t, resp)
	if resp.StatusCode != http.StatusBadGateway || strings.Contains(got, "Unity AI Gateway") || !strings.Contains(got, "Bad Gateway") {
		t.Fatalf("answer %d %q, want the primary's 502 error, not the sibling's gateway refusal", resp.StatusCode, got)
	}
	if n := len(primary.got()); n == 0 {
		t.Error("primary got no call")
	}
	if n := len(sibling.got()); n != 0 {
		t.Errorf("marked fallback got %d upstream calls, want 0", n)
	}
}

// A passthrough 429 that hops to a marked sibling answers the 429 and its Retry-After, not the sibling's 403.
func TestPassthroughMarkedSiblingRelays429(t *testing.T) {
	srv, _, sibling := markedSiblingRig(t, func(w http.ResponseWriter, _ *http.Request, _ int) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":"slow down"}`)
	})
	resp := ptDo(t, http.MethodPost, srv.URL+"/p/first/openai/chat/completions",
		`{"model":"databricks-test-model","messages":[]}`, nil)
	got := refusalBody(t, resp)
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") != "7" || strings.Contains(got, "Unity AI Gateway") {
		t.Fatalf("answer %d retry-after %q %q, want 429 with Retry-After 7", resp.StatusCode, resp.Header.Get("Retry-After"), got)
	}
	if n := len(sibling.got()); n != 0 {
		t.Errorf("marked sibling got %d upstream calls, want 0", n)
	}
}

// refusedHop returns a later refusal and a send error to its caller, answering only a first hop's final 403.
func TestRefusedHopKeepsOtherPaths(t *testing.T) {
	t.Parallel()
	refusal, plain := error(&gatewayRefusal{"gw"}), errors.New("dial failed")
	for name, c := range map[string]struct {
		err, prev error
		first     bool
		wantErr   error
		wantDone  bool
	}{
		"later refusal, no earlier error": {refusal, nil, false, refusal, false},
		"send error":                      {plain, refusal, false, plain, false},
		"later refusal, earlier error":    {refusal, plain, false, plain, false},
		"first refusal":                   {refusal, nil, true, nil, true},
	} {
		rec := httptest.NewRecorder()
		err, done := refusedHop(&statusWriter{ResponseWriter: rec}, "hop", c.err, c.prev, c.first)
		if err != c.wantErr || done != c.wantDone || (rec.Body.Len() > 0) != c.wantDone {
			t.Errorf("%s: = %v, %v, body %q; want %v, %v", name, err, done, rec.Body, c.wantErr, c.wantDone)
		}
	}
}

// relayOnRefusal answers only a refusal that follows a saved upstream status.
func TestRelayOnRefusalNeedsSavedStatus(t *testing.T) {
	t.Parallel()
	refusal, plain := error(&gatewayRefusal{"gw"}), errors.New("dial failed")
	for name, c := range map[string]struct {
		prev prevStatus
		err  error
	}{"no saved response": {prevStatus{}, refusal}, "send error": {prevStatus{name: "a", code: http.StatusTooManyRequests}, plain}} {
		out := httptest.NewRecorder()
		if c.prev.relayOnRefusal(out, c.err) || out.Body.Len() != 0 {
			t.Errorf("%s: relayed %q, want no relay", name, out.Body)
		}
	}
	out := httptest.NewRecorder()
	prev := prevStatus{"first", "429 Too Many Requests", http.StatusTooManyRequests, "7"}
	if !prev.relayOnRefusal(out, refusal) || out.Code != http.StatusTooManyRequests || out.Header().Get("Retry-After") != "7" {
		t.Errorf("saved 429 relay = %d retry-after %q, want 429 and 7", out.Code, out.Header().Get("Retry-After"))
	}
}
