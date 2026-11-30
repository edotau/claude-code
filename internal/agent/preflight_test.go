package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/driver/copilotauth"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/route"
	"github.com/edotau/claude-code/internal/routing/router"
)

// TestCheckModel1MAliasPassesLikeBareAlias: codex on a Databricks profile treats <alias>[1m] exactly as the bare alias.
func TestCheckModel1MAliasPassesLikeBareAlias(t *testing.T) {
	vaulttest.Use(t)
	p := &providers.Provider{Name: "dev", Preset: providers.PresetDatabricks, Host: "https://dev.example.com"}
	now := time.Now()
	for _, alias := range []string{"opus", "sonnet", "haiku"} {
		bareWire, bareFailed, bareNote := checkModel("codex", p, alias, now)
		wire, failed, note := checkModel("codex", p, alias+"[1m]", now)
		if failed != nil || bareFailed != nil || note != bareNote || wire != alias+"[1m]" || bareWire != alias {
			t.Errorf("%s[1m]: wire %q failed %v note %q; bare %s: wire %q failed %v note %q",
				alias, wire, failed, note, alias, bareWire, bareFailed, bareNote)
		}
	}
}

// A preview leads only with an explicit lead; the session profile alone adds none (callers behave as before).
func TestPreviewRouteLeadsOnlyWhenAsked(t *testing.T) {
	vaulttest.UseKeyring(t)
	vaulttest.SetRecord(t, "codex", "profile", "chatgpt")
	t.Setenv("CLAUDE_PROFILE", "no-such-row")
	for _, lead := range []string{"", "no-such-row"} {
		q := RouteReq{Agent: "codex", Task: "x", Lead: lead, Fallback: route.FallbackAll, Preview: true}
		_, res, err := Resolve(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		var skips []string
		for _, s := range res.Skipped {
			skips = append(skips, s.Reason)
		}
		if got := strings.Contains(strings.Join(skips, "\n"), "no-such-row"); got != (lead != "") {
			t.Fatalf("lead %q: skip naming no-such-row = %v, skipped %+v", lead, got, res.Skipped)
		}
	}
}

// A candidate dropped after the pick must not lend its slot to the next survivor of the same agent and account.
func TestPreviewOutcomeMatchesByRungNotPosition(t *testing.T) {
	cell := func(m string) router.Cell { return router.Cell{Model: m} }
	pick := router.PickResult{Candidates: []router.Candidate{
		{Agent: "codex", Cell: cell("m1"), Profile: "A"},
		{Agent: "codex", Cell: cell("m2"), Profile: "B"},
	}}
	chain := Chain{Dispatches: []Dispatch{{Agent: &pinFallbackRunner{name: "codex"}, Model: "m2", rung: 2}}}
	got := previewOutcome(chain, pick).Candidates
	if len(got) != 1 || got[0].Profile != "B" || got[0].Model != "m2" {
		t.Fatalf("candidates = %+v, want only rung 2 (profile B, model m2)", got)
	}
}

func TestPreviewOutcomeKeepsConcreteClaudeDispatch(t *testing.T) {
	pick := router.PickResult{Candidates: []router.Candidate{{
		Agent: "claude", Profile: "dev", Model: "databricks-claude-opus-5-5",
	}}}
	chain := Chain{Dispatches: []Dispatch{{Model: "dev:databricks-claude-opus-5", rung: 1}}}
	got := previewOutcome(chain, pick).Candidates
	if len(got) != 1 || got[0].Model != "dev:databricks-claude-opus-5" {
		t.Fatalf("preview = %+v, want explicit dev:databricks-claude-opus-5", got)
	}
}

// plantDeadLogin writes the dead-login mark providers.LoginStatus reads for the profile.
func plantDeadLogin(t *testing.T, name string) {
	t.Helper()
	dir := filepath.Join(paths.StateDir(), "cache", "login-state")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	rec := fmt.Sprintf(`{"schema":1,"state":"needs_login","since":%q,"until":%q}`, now, now)
	if err := os.WriteFile(filepath.Join(dir, name+".json"), []byte(rec), 0o600); err != nil {
		t.Fatal(err)
	}
}

// dbxRow stores an OAuth databricks provider with a refresh token in the vault.
func dbxRow(t *testing.T, name, sp string) *providers.Provider {
	t.Helper()
	p := &providers.Provider{Name: name, Provider: "databricks", Preset: providers.PresetDatabricks,
		Auth: providers.Auth{Type: providers.AuthOAuth, SPClientID: sp}}
	if err := vault.Store(providers.AuthSecretName(p), `{"refresh":"x"}`); err != nil {
		t.Fatal(err)
	}
	return p
}

// A dead user login fails the local check when no service principal covers it; an SP or a healthy login passes.
func TestCheckWorkspaceFailsADeadLoginOnlyWithoutAServicePrincipal(t *testing.T) {
	vaulttest.Use(t)
	alone, paired, live := dbxRow(t, "dbx-alone", ""), dbxRow(t, "dbx-paired", "sp-client"), dbxRow(t, "dbx-live", "")
	if err := vault.Store(providers.SecretName("databricks", "dbx-paired", providers.AuthM2M), "secret"); err != nil {
		t.Fatal(err)
	}
	plantDeadLogin(t, "dbx-alone")
	plantDeadLogin(t, "dbx-paired")
	now := time.Now()

	fs := CheckWorkspace(alone, router.State{}, now)
	if len(fs) != 1 || fs[0].Check != "login" || fs[0].Profile != "dbx-alone" ||
		!strings.Contains(fs[0].Detail, "`"+providers.LoginCommand("dbx-alone")+"`") {
		t.Errorf("dead login, no SP: findings %+v, want one login finding naming the command", fs)
	}
	if fs := CheckWorkspace(paired, router.State{}, now); len(fs) != 0 {
		t.Errorf("dead login with a paired SP: findings %+v, want none", fs)
	}
	if fs := CheckWorkspace(live, router.State{}, now); len(fs) != 0 {
		t.Errorf("healthy login: findings %+v, want none", fs)
	}
}

// An id of no served family still names what the workspace serves, and the finding prints it.
func TestUnservedFindingNamesNearestIDs(t *testing.T) {
	setConfigDir(t)
	saveListing(t, "dev", []string{"databricks-glm-5-3", "databricks-claude-opus-5-5"})
	p := &providers.Provider{Name: "dev", Preset: providers.PresetDatabricks}
	f := failFinding(p, "nonesuch-9", "served", "dev"+listsNoEndpoint+"nonesuch-9", time.Now())
	if got := f.String(); !strings.Contains(got, "; nearest: ") || !strings.Contains(got, "databricks-glm-5-3") {
		t.Errorf("Finding = %q, want nearest served ids", got)
	}
}

// A refusal names served models of the same vendor beyond Claude, GPT and Gemini (kimi-k3-1-pro -> kimi-k3).
func TestServedAlternativesOtherVendor(t *testing.T) {
	setConfigDir(t)
	saveListing(t, "dev", []string{"databricks-kimi-k3", "databricks-glm-5-3", "databricks-claude-opus-5-5"})
	p := &providers.Provider{Name: "dev", Preset: providers.PresetDatabricks}
	if got := servedAlternatives(p, "databricks-kimi-k3-1-pro", time.Now()); !slices.Equal(got, []string{"databricks-kimi-k3"}) {
		t.Errorf("servedAlternatives = %v; want [databricks-kimi-k3]", got)
	}
}

type preflightTransport func(*http.Request) (*http.Response, error)

func (f preflightTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPreflightAuthCacheReprobesFailuresAndRotatedCredentials(t *testing.T) {
	vaulttest.Use(t)
	p := &providers.Provider{Name: "cache", Provider: "databricks", Preset: providers.PresetDatabricks,
		Host: "https://cache.example.com", Auth: providers.Auth{Type: providers.AuthPAT}}
	name := providers.AuthSecretName(p)
	if err := vault.Store(name, "fixture"); err != nil {
		t.Fatal(err)
	}
	calls, code := 0, http.StatusOK
	old := http.DefaultClient.Transport
	http.DefaultClient.Transport = preflightTransport(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"endpoints":[]}`))}, nil
	})
	t.Cleanup(func() { http.DefaultClient.Transport = old })
	check := func(wantFail bool) {
		t.Helper()
		f := workspaceAuth(context.Background(), p, time.Now())
		if (f != nil) != wantFail {
			t.Fatalf("finding = %v, want failure %v", f, wantFail)
		}
	}
	cold := time.Now()
	check(false)
	t.Logf("cold auth check: %s", time.Since(cold))
	warm := time.Now()
	check(false)
	t.Logf("warm auth check: %s", time.Since(warm))
	if calls != 1 {
		t.Fatalf("warm cache made %d probes", calls)
	}
	if err := vault.Store(name, "rotated-fixture"); err != nil {
		t.Fatal(err)
	}
	code = http.StatusUnauthorized
	check(true)
	code = http.StatusOK
	check(false)
	if calls != 3 {
		t.Fatalf("rotation and cached failure made %d probes, want 3", calls)
	}
	if err := os.WriteFile(router.StatePath(), []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	check(false)
	if calls != 4 {
		t.Fatal("corrupt cache did not fall back to live")
	}
}

// A stale auth mark is lifted once the workspace accepts the credential; a still-rejected one keeps refusing.
func TestPreflightAuthMarkClearsOnVerifiedProbe(t *testing.T) {
	vaulttest.Use(t)
	p := &providers.Provider{Name: "marked", Provider: "databricks", Preset: providers.PresetDatabricks,
		Host: "https://marked.example.com", Auth: providers.Auth{Type: providers.AuthPAT}}
	if err := vault.Store(providers.AuthSecretName(p), "fixture"); err != nil {
		t.Fatal(err)
	}
	calls, code := 0, http.StatusUnauthorized
	old := http.DefaultClient.Transport
	http.DefaultClient.Transport = preflightTransport(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"endpoints":[]}`))}, nil
	})
	t.Cleanup(func() { http.DefaultClient.Transport = old })
	account, ctx := router.AccountOf(p), context.Background()
	if err := router.MarkAuth(account, "login rejected"); err != nil {
		t.Fatal(err)
	}
	_, _ = authMarkFinding(ctx, p, router.LoadState(), time.Now())
	if f, marked := authMarkFinding(ctx, p, router.LoadState(), time.Now()); !marked || f.Check != "auth" || calls != 1 {
		t.Fatalf("rejected probe: finding %+v marked %v after %d probes, want the auth finding from 1 probe", f, marked, calls)
	}
	code = http.StatusOK
	if err := vault.Store(providers.AuthSecretName(p), "rotated-fixture"); err != nil {
		t.Fatal(err)
	}
	fs := checkWorkspace(ctx, p, router.LoadState(), time.Now(), time.Minute, nil, true)
	_, marked := router.LoadState().AuthMarked(account, time.Now())
	if len(fs) != 0 || marked || calls != 2 {
		t.Fatalf("verified probe: findings %+v, still marked %v, %d probes; want the mark lifted after 2 probes", fs, marked, calls)
	}
}

func TestPreflightTokenBudgetRejectsShortFixture(t *testing.T) {
	vaulttest.Use(t)
	p := &providers.Provider{Name: "token-fixture", Auth: providers.Auth{Type: providers.AuthPAT}}
	dir := filepath.Join(paths.StateDir(), "cache", "token-expiry")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	raw := fmt.Sprintf(`{"schema":2,"exp":%d}`, now.Add(-time.Minute).Unix())
	if err := os.WriteFile(filepath.Join(dir, p.Name+".json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	f, _ := tokenFinding(context.Background(), p, now, 10*time.Minute)
	if f == nil || f.Check != "token" || !strings.Contains(f.Detail, providers.LoginCommand(p.Name)) {
		t.Fatalf("expired fixture finding = %v", f)
	}
	raw = fmt.Sprintf(`{"schema":2,"exp":%d}`, now.Add(9*time.Minute).Unix())
	if err := os.WriteFile(filepath.Join(dir, p.Name+".json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	if f, _ := tokenFinding(context.Background(), p, now, 5*time.Minute); f != nil {
		t.Fatalf("sufficient lifetime: %v", f)
	}
	if f, _ := tokenFinding(context.Background(), p, now, DefaultToolsTimeout); f == nil {
		t.Fatal("default run accepted a short token")
	}
}

func TestCommandTokenLifetimeWarnsWithoutMaskingAuthFailures(t *testing.T) {
	vaulttest.Use(t)
	p := &providers.Provider{Name: "command-life", Auth: providers.Auth{Type: providers.AuthNone}, TokenCommand: []string{"mint"}}
	dir := filepath.Join(paths.StateDir(), "cache", "token-expiry")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	raw := fmt.Sprintf(`{"schema":2,"exp":%d}`, now.Add(9*time.Minute).Unix())
	if err := os.WriteFile(filepath.Join(dir, p.Name+".json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	pf := &Preflight{}
	if fs := launchWorkspaceFindings(context.Background(), "codex", p, router.State{}, now, pf); len(fs) != 0 || len(pf.Notes) != 0 {
		t.Fatalf("command lifetime: findings %v, notes %v", fs, pf.Notes)
	}
	if fs := launchWorkspaceFindings(context.Background(), "claude", p, router.State{}, now, nil); len(fs) != 1 || fs[0].Check != "token" {
		t.Fatalf("static path accepted short lifetime: %v", fs)
	}
	p.TokenCommand = nil
	if fs := launchWorkspaceFindings(context.Background(), "codex", p, router.State{}, now, &Preflight{}); len(fs) != 1 || fs[0].Check != "token" {
		t.Fatalf("codex route without a credential command accepted short lifetime: %v", fs)
	}
	p.TokenCommand = []string{"mint"}
	st := router.State{router.AccountOf(p): {AuthReason: "rejected", AuthAt: now}}
	if fs := launchWorkspaceFindings(context.Background(), "codex", p, st, now, pf); len(fs) != 1 || fs[0].Check != "auth" {
		t.Fatalf("command masked auth failure: %v", fs)
	}
}

func TestLaunchWorkspaceRunTimeout(t *testing.T) {
	vaulttest.Use(t)
	p := &providers.Provider{Name: "run-timeout", Provider: "databricks", Preset: providers.PresetDatabricks,
		Host: "https://timeout.example.com", Auth: providers.Auth{Type: providers.AuthPAT}}
	calls, old := 0, http.DefaultClient.Transport
	http.DefaultClient.Transport = preflightTransport(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"endpoints":[]}`))}, nil
	})
	t.Cleanup(func() { http.DefaultClient.Transport = old })
	if err := vault.Store(providers.AuthSecretName(p), "fixture"); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(paths.StateDir(), "cache", "token-expiry")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for _, tc := range []struct {
		name          string
		timeout, life time.Duration
		wantFail      bool
	}{
		{"five minutes", 5 * time.Minute, 20 * time.Minute, false},
		{"two hours", 2 * time.Hour, time.Hour, true},
		{"default", 0, 9 * time.Minute, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := fmt.Sprintf(`{"schema":2,"exp":%d}`, now.Add(tc.life).Unix())
			if err := os.WriteFile(filepath.Join(dir, p.Name+".json"), []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx := context.WithValue(context.Background(), runTimeoutKey{}, tc.timeout)
			fs := launchWorkspaceFindings(ctx, "claude", p, router.LoadState(), now, nil)
			if got := len(fs) > 0 && fs[0].Check == "token"; got != tc.wantFail {
				t.Fatalf("timeout %s, token life %s: token refusal = %v, want %v; findings %v", tc.timeout, tc.life, got, tc.wantFail, fs)
			}
		})
	}
	if calls != 1 {
		t.Fatalf("auth probes = %d, want one cached success", calls)
	}
}

// A short stored token is replaced by a headless paired-SP mint; no pairing keeps the browser hint.
func TestLaunchWorkspaceMintsPairedServicePrincipal(t *testing.T) {
	vaulttest.Use(t)
	old := http.DefaultClient.Transport
	http.DefaultClient.Transport = preflightTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"endpoints":[]}`))}, nil
	})
	t.Cleanup(func() { http.DefaultClient.Transport = old })
	for _, tc := range []mintRow{
		{"covers", "", "", true, 0, 50 * time.Minute, time.Hour, 0, "", 0},
		{"short, minted", "", "", true, 0, 10 * time.Minute, time.Hour, 1, "", 0},
		{"short, mint fails", "", "", true, 0, 10 * time.Minute, 0, 1, "databricks login --profile mint-row", 0},
		{"short, minted still short", "", "", true, 2 * time.Hour, 10 * time.Minute, time.Hour, 1, "", 1},
		{"no pairing", "", "", false, 0, 10 * time.Minute, time.Hour, 0, providers.LoginCommand("mint-row"), 0},
		{"--as user", "", providers.IdentityUser, true, 0, 10 * time.Minute, time.Hour, 0, "token cannot cover", 0},
	} {
		t.Run(tc.name, tc.run)
	}
}

type mintRow struct {
	name, identity, as string
	paired             bool
	timeout, stored    time.Duration
	minted             time.Duration // the fresh token's life; 0 makes the mint fail
	wantMints          int
	wantFinding        string // substring of the token finding's detail; "" for none
	wantNotes          int
}

// seed stores the row's credentials and expiry records, returning the provider and a writer of the SP's expiry record.
func (tc mintRow) seed(t *testing.T) (*providers.Provider, func(name string, life time.Duration)) {
	sp := ""
	if tc.paired {
		sp = "sp-client"
	}
	p := &providers.Provider{Name: "mint-row", Provider: "databricks", Preset: providers.PresetDatabricks,
		Host: "https://mint.example.com", Auth: providers.Auth{Type: providers.AuthPAT, SPClientID: sp}}
	if err := vault.Store(providers.AuthSecretName(p), "fixture"); err != nil {
		t.Fatal(err)
	}
	if tc.paired {
		if err := vault.Store(providers.SecretName("databricks", p.Name, providers.AuthM2M), "secret"); err != nil {
			t.Fatal(err)
		}
	}
	writes := 0
	record := func(name string, life time.Duration) {
		writes++
		dir := filepath.Join(paths.StateDir(), "cache", "token-expiry")
		raw := fmt.Sprintf(`{"schema":2,"exp":%d}`, time.Now().Add(life).Unix())
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(dir, name+".json")
		if err := os.WriteFile(file, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		// Coarse fs clocks give back-to-back writes one mtime; the newer-record pick needs strict order.
		at := time.Now().Add(time.Duration(writes) * time.Second)
		if err := os.Chtimes(file, at, at); err != nil {
			t.Fatal(err)
		}
	}
	record(p.Name+".sp", tc.stored)
	record(p.Name, tc.stored)
	return p, record
}

func (tc mintRow) run(t *testing.T) {
	p, record := tc.seed(t)
	mints, oldMint := 0, mintPaired
	mintPaired = func(_ context.Context, _ *providers.Provider) error {
		mints++
		if tc.minted == 0 {
			return errors.New("rejected")
		}
		record(p.Name+".sp", tc.minted)
		return nil
	}
	t.Cleanup(func() { mintPaired = oldMint })
	ctx := context.WithValue(context.Background(), runTimeoutKey{}, tc.timeout)
	if tc.as != "" {
		ctx = providers.WithIdentity(ctx, tc.as)
	}
	pf := &Preflight{}
	fs := launchWorkspaceFindings(ctx, "opencode", p, router.State{}, time.Now(), pf)
	if mints != tc.wantMints || len(pf.Notes) != tc.wantNotes {
		t.Errorf("mints = %d, notes = %v; want %d mints, %d notes", mints, pf.Notes, tc.wantMints, tc.wantNotes)
	}
	if tc.wantFinding == "" && len(fs) != 0 {
		t.Fatalf("findings %v, want none", fs)
	}
	if tc.wantFinding != "" && (len(fs) != 1 || fs[0].Check != "token" || !strings.Contains(fs[0].Detail, tc.wantFinding)) {
		t.Fatalf("findings %v, want one token finding containing %q", fs, tc.wantFinding)
	}
}

func TestPreflightKeepaliveExtendsOnlyExpiringAuth(t *testing.T) {
	for _, extend := range []bool{false, true} {
		t.Run(strconv.FormatBool(extend), func(t *testing.T) {
			vaulttest.Use(t)
			now := time.Now()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !extend {
					w.WriteHeader(500)
					return
				}
				if err := json.NewEncoder(w).Encode(map[string]any{"access_token": "fixture-access", "expires_in": 3600}); err != nil {
					t.Error(err)
				}
			}))
			defer srv.Close()
			p := &providers.Provider{Name: "gate-refresh", Provider: "databricks", BaseURL: srv.URL + "/serving-endpoints/anthropic", Auth: providers.Auth{Type: providers.AuthOAuth}}
			hits, orig := 0, keepalive
			keepalive = func(context.Context, *providers.Provider) (bool, error) { // a renewal is its new expiry record
				hits++
				if !extend {
					return false, errors.New("refresh refused")
				}
				writeExpiryRecord(t, p, time.Now().Add(time.Hour))
				return true, nil
			}
			t.Cleanup(func() { keepalive = orig })
			seedPreflightToken(t, p, now.Add(5*time.Minute))
			f, _ := tokenFinding(context.Background(), p, now, DefaultToolsTimeout)
			if (f == nil) != extend || hits != 1 {
				t.Fatalf("extend=%v finding=%v refresh requests=%d", extend, f, hits)
			}
			// A token just refreshed is as long as it gets: too short for the run is a note, not a refusal.
			seedPreflightToken(t, p, now.Add(5*time.Minute))
			pf := &Preflight{}
			fs := checkWorkspace(t.Context(), p, router.State{}, now, 2*time.Hour, pf, false)
			if refused := len(fs) > 0 && fs[0].Check == "token"; refused == extend || (len(pf.Notes) == 1) != extend {
				t.Fatalf("extend=%v findings=%v notes=%v", extend, fs, pf.Notes)
			}
		})
	}
}

func seedPreflightToken(t *testing.T, p *providers.Provider, exp time.Time) {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"refresh": "fixture-refresh", "access": "fixture-access"})
	if err != nil {
		t.Fatal(err)
	}
	vaulttest.Secret(t, providers.AuthSecretName(p), string(raw))
	writeExpiryRecord(t, p, exp)
}

// writeExpiryRecord stores p's token-expiry record at exp, as a mint would.
func writeExpiryRecord(t *testing.T, p *providers.Provider, exp time.Time) {
	t.Helper()
	dir := filepath.Join(paths.StateDir(), "cache", "token-expiry")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	raw := fmt.Appendf(nil, `{"schema":2,"exp":%d,"method":"u2m"}`, exp.Unix())
	if err := os.WriteFile(filepath.Join(dir, p.Name+".json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
}

// nopT lets TestMain install the default stub; it has no test to clean up after.
type nopT struct{}

func (nopT) Helper()        {}
func (nopT) Cleanup(func()) {}

// stubNoCopilot gives every test no Copilot snapshot, as when copilot was not linked.
func stubNoCopilot() { copilotauth.StubRead(nopT{}, nil, nil) }

func TestPreflightWorkspaceCacheDeduplicatesCheck(t *testing.T) {
	vaulttest.Use(t)
	p := &providers.Provider{Name: "dedup", Provider: "databricks", Preset: providers.PresetDatabricks,
		Host: "https://dedup.example.com", Auth: providers.Auth{Type: providers.AuthPAT}}
	if err := vault.Store(providers.AuthSecretName(p), "fixture"); err != nil {
		t.Fatal(err)
	}
	calls := 0
	old := http.DefaultClient.Transport
	http.DefaultClient.Transport = preflightTransport(func(*http.Request) (*http.Response, error) {
		calls++
		return nil, errors.New("network unreachable")
	})
	t.Cleanup(func() { http.DefaultClient.Transport = old })
	ctx, stop := WithWorkspaceCache(context.Background())
	defer stop()
	now := time.Now()
	_ = CheckWorkspace(p, router.State{}, now)
	_ = launchWorkspaceFindings(ctx, "claude", p, router.State{}, now, &Preflight{})
	if calls != 1 {
		t.Fatalf("workspace probes within cache scope = %d, want 1", calls)
	}
}

// A peek skips the probe, so its cached findings must not answer a live admission in the same scope.
func TestPreflightWorkspaceCacheKeepsPeekApart(t *testing.T) {
	vaulttest.Use(t)
	p := &providers.Provider{Name: "peekkey", Provider: "databricks", Preset: providers.PresetDatabricks,
		Host: "https://peekkey.example.com", Auth: providers.Auth{Type: providers.AuthPAT}}
	if err := vault.Store(providers.AuthSecretName(p), "fixture"); err != nil {
		t.Fatal(err)
	}
	calls := 0
	old := http.DefaultClient.Transport
	http.DefaultClient.Transport = preflightTransport(func(*http.Request) (*http.Response, error) {
		calls++
		return nil, errors.New("network unreachable")
	})
	t.Cleanup(func() { http.DefaultClient.Transport = old })
	ctx, stop := WithWorkspaceCache(context.Background())
	defer stop()
	now := time.Now()
	_ = launchWorkspaceFindings(PeekContext(ctx), "claude", p, router.State{}, now, &Preflight{})
	if calls != 0 {
		t.Fatalf("a peek probed %d times, want 0", calls)
	}
	_ = launchWorkspaceFindings(ctx, "claude", p, router.State{}, now, &Preflight{})
	if calls != 1 {
		t.Fatalf("live probes after a peek = %d, want 1", calls)
	}
}

// pairedOAuth is a paired OAuth row with a stored user record of userLife and SP record of spLife.
func pairedOAuth(t *testing.T, userLife, spLife time.Duration) *providers.Provider {
	t.Helper()
	vaulttest.Use(t)
	p := &providers.Provider{Name: "paired-oauth", Provider: "databricks", Preset: providers.PresetDatabricks,
		Host: "https://mint.example.com", Auth: providers.Auth{Type: providers.AuthOAuth, SPClientID: "sp-client"}}
	if err := vault.Store(providers.SecretName("databricks", p.Name, providers.AuthM2M), "secret"); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(paths.StateDir(), "cache", "token-expiry")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, life := range map[string]time.Duration{p.Name: userLife, p.Name + ".sp": spLife} {
		raw := fmt.Appendf(nil, `{"schema":2,"exp":%d}`, time.Now().Add(life).Unix())
		if err := os.WriteFile(filepath.Join(dir, name+".json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return p
}

// --user on a paired profile renews the user login: the keepalive context carries the identity and the user record
// is judged.
func TestTokenFindingUserRenewsUserOnPairedProfile(t *testing.T) {
	p := pairedOAuth(t, 5*time.Minute, 5*time.Hour)
	var got string
	orig := keepalive
	keepalive = func(ctx context.Context, p *providers.Provider) (bool, error) {
		got = providers.IdentityFrom(ctx)
		dir := filepath.Join(paths.StateDir(), "cache", "token-expiry")
		raw := fmt.Appendf(nil, `{"schema":2,"exp":%d}`, time.Now().Add(time.Hour).Unix())
		return true, os.WriteFile(filepath.Join(dir, p.Name+".json"), raw, 0o600)
	}
	t.Cleanup(func() { keepalive = orig })
	ctx := providers.WithIdentity(context.Background(), providers.IdentityUser)
	if f, _ := tokenFinding(ctx, p, time.Now(), DefaultToolsTimeout); f != nil || got != providers.IdentityUser {
		t.Fatalf("finding %v, keepalive identity %q; want none, %q", f, got, providers.IdentityUser)
	}
}

// A rejected SP (inside its skip window) falls back to the user token: the short SP record does not refuse the launch.
func TestTokenFindingRejectedSPJudgesUserToken(t *testing.T) {
	p := pairedOAuth(t, 5*time.Hour, 5*time.Minute)
	orig := keepalive
	keepalive = func(context.Context, *providers.Provider) (bool, error) { return false, nil }
	t.Cleanup(func() { keepalive = orig })
	providers.SkipSPFor(p, time.Hour)
	t.Cleanup(func() { providers.SkipSPFor(p, -time.Hour) })
	if f, _ := tokenFinding(context.Background(), p, time.Now(), DefaultToolsTimeout); f != nil {
		t.Fatalf("finding %v, want none: the user token covers the run", f)
	}
}
