package server

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
	"github.com/edotau/claude-code/internal/proxy"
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

func gatewayRouter(t *testing.T, up *rawUp, tweak func(*Router)) (*httptest.Server, *Router, *lockedBuf) {
	t.Helper()
	t.Setenv("DBX_KEY", "dbx-token")
	log := &lockedBuf{}
	var router *Router
	srv := setupRouter(t, `{"default":"dbx","providers":{"databricks":{"dbx":{"preset":"databricks","host":"`+up.URL+`",`+
		`"base_url":"`+up.URL+`/serving-endpoints/anthropic","routes":{"openai":"`+up.URL+`/serving-endpoints",`+
		`"responses":"`+up.URL+`/serving-endpoints"},"auth":{"type":"key","env":"DBX_KEY"},`+
		`"models":{"opus":"databricks-gpt-6-2-sol"}}}}}`, func(r *Router) {
		r.client, r.log, router = up.Client(), log, r
		if tweak != nil {
			tweak(r)
		}
	})
	return srv, router, log
}

// vscodeHdr is what the VS Code chat-model extension sends; no other caller may reach the AI Gateway.
var vscodeHdr = map[string]string{proxy.AgentHeader: proxy.AgentVSCode}

// For the extension a gateway-only 403 marks the model, replays once on the gateway with the same bearer, persisted.
func TestGatewayOnly403RetriesOnTheGateway(t *testing.T) {
	up := newGatewayUp(t)
	srv, r, log := gatewayRouter(t, up, nil)
	resp := ptDo(t, http.MethodPost, srv.URL+"/p/dbx/responses/responses", `{"model":"databricks-gpt-6-2-sol","input":"hi"}`, vscodeHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want the gateway's 200", resp.StatusCode)
	}
	r.bg.Wait()
	g := up.got()
	last := g[len(g)-1]
	if last.uri != "/ai-gateway/mlflow/v1/responses" || passthroughModel([]byte(last.body)) != "system.ai.gpt-6-2-sol" {
		t.Fatalf("last upstream call %s %s, want the gateway path with model system.ai.gpt-6-2-sol", last.uri, last.body)
	}
	if first := g[0]; !strings.HasPrefix(first.uri, "/serving-endpoints/") ||
		first.hdr.Get("Authorization") != last.hdr.Get("Authorization") || last.hdr.Get("Authorization") != "Bearer dbx-token" {
		t.Errorf("first call %s auth %q, last auth %q; want serving first and the same bearer",
			first.uri, first.hdr.Get("Authorization"), last.hdr.Get("Authorization"))
	}
	if n := strings.Count(log.String(), "served via AI Gateway"); n != 1 {
		t.Errorf("log %q has %d gateway lines, want 1", log.String(), n)
	}
	fresh, err := providers.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !catalog.GatewayIDs(fresh.Providers["dbx"])["gpt-6-2-sol"] {
		t.Error("gateway mark not persisted in the picker record")
	}
}

// For the extension a pre-marked model goes straight to the gateway: the serving path is never called.
func TestGatewayMarkedModelSkipsServing(t *testing.T) {
	up := newGatewayUp(t)
	srv, _, _ := gatewayRouter(t, up, func(r *Router) {
		reg, err := r.registry()
		if err != nil {
			t.Fatal(err)
		}
		scope := gatewayScope(reg.Providers["dbx"])
		r.gateway[scope+":gpt-6-2-sol"], r.gatewayAt[scope] = time.Now(), time.Now()
	})
	resp := ptDo(t, http.MethodPost, srv.URL+"/p/dbx/openai/chat/completions",
		`{"model":"databricks-gpt-6-2-sol","messages":[]}`, vscodeHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200", resp.StatusCode)
	}
	g := up.got()
	if len(g) != 1 || g[0].uri != "/ai-gateway/mlflow/v1/chat/completions" ||
		passthroughModel([]byte(g[0].body)) != "system.ai.gpt-6-2-sol" {
		t.Fatalf("upstream calls %+v, want one gateway chat call with model system.ai.gpt-6-2-sol", g)
	}
}

// Any other caller never reaches the AI Gateway: the first answer is the 403 and marks the model, then it is refused.
func TestGatewayOnlyRefusedOutsideTheExtension(t *testing.T) {
	up := newGatewayUp(t)
	srv, r, _ := gatewayRouter(t, up, nil)
	body := `{"model":"databricks-gpt-6-2-sol","input":"hi"}`
	if resp := ptDo(t, http.MethodPost, srv.URL+"/p/dbx/responses/responses", body, nil); resp.StatusCode == http.StatusOK {
		t.Fatalf("status %d, want the workspace's refusal", resp.StatusCode)
	}
	r.bg.Wait()
	resp := ptDo(t, http.MethodPost, srv.URL+"/p/dbx/responses/responses", body, nil)
	if resp.StatusCode == http.StatusOK {
		t.Fatalf("marked model status %d, want a refusal", resp.StatusCode)
	}
	for _, c := range up.got() {
		if strings.HasPrefix(c.uri, "/ai-gateway/") {
			t.Fatalf("non-extension call reached %s", c.uri)
		}
	}
}
