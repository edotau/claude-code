package router

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/route"
)

const routeDbxRow = `{"providers":{"databricks":{"dev":{"preset":"databricks","host":"https://dev.cloud.databricks.com",` +
	`"auth":{"type":"pat"}}}}}`

// dbxCandidates seeds a vault with Databricks row "dev", runs a codex pick with Lead=lead, and returns its accounts.
func dbxCandidates(t *testing.T, profile, lead string, menu []providers.OpencodeModel, st State) ([]string, PickResult) {
	t.Helper()
	tb := testTable(t)
	vaulttest.Use(t)
	t.Setenv("CLAUDE_PROFILE", profile)
	vaulttest.Put(t, vault.Overlay, "providers", routeDbxRow)
	vaulttest.Secret(t, "DATABRICKS_DEV_PAT", "test-pat")
	if err := providers.SetOpencodeMenu(menu); err != nil {
		t.Fatal(err)
	}
	opts := PickOpts{Configured: allConfigured, Now: func() time.Time { return now0 }, Lead: lead}
	r := tb.Pick(context.Background(), "sonnet", "codex", st, opts)
	var accts []string
	for _, c := range r.Candidates {
		if c.Agent == "codex" {
			accts = append(accts, c.Account)
		}
	}
	return accts, r
}

func hasDbxSkip(r PickResult, gate string) bool {
	return slices.ContainsFunc(r.Skipped, func(s Skip) bool {
		match := s.Agent == "codex·databricks·dev" || (s.Agent == "codex" && strings.Contains(s.Reason, dbxAcct))
		return match && (gate == "" || s.Gate == gate)
	})
}

var (
	dbxGPT          = providers.OpencodeModel{ID: "gpt-6-1-sol", Label: "GPT", Responses: true}
	dbxClaudeNoResp = providers.OpencodeModel{ID: "claude-opus-5-5", Label: "Opus"}
	dbxClaudeResp   = providers.OpencodeModel{ID: "claude-sonnet-5-5", Label: "Sonnet", Responses: true}
)

const (
	dbxChatgpt = "openai·chatgpt"
	dbxAcct    = "databricks·dev"
)

// Explicit Databricks lead with a Responses model leads before ChatGPT; untyped CLAUDE_PROFILE stays on ChatGPT.
func TestCodexDatabricksCandidateResponsesModel(t *testing.T) {
	accts, r := dbxCandidates(t, "dev", "dev", []providers.OpencodeModel{dbxClaudeNoResp, dbxGPT}, nil)
	if !slices.Equal(accts, []string{dbxAcct, dbxChatgpt}) {
		t.Fatalf("accounts = %v, want [%s %s]", accts, dbxAcct, dbxChatgpt)
	}
	d := r.Candidates[slices.IndexFunc(r.Candidates, func(c Candidate) bool { return c.Account == dbxAcct })]
	if d.Profile != "dev" || d.Model == "" || d.Model == dbxClaudeNoResp.ID || !slices.Contains([]string{dbxGPT.ID, "databricks-" + dbxGPT.ID, "databricks-gpt-6-1-terra"}, d.Model) {
		t.Errorf("databricks candidate = %+v, want profile dev and the GPT wire id, not the non-Responses Claude", d)
	}
	if untyped, _ := dbxCandidates(t, "dev", "", []providers.OpencodeModel{dbxClaudeNoResp, dbxGPT}, nil); !slices.Equal(untyped, []string{dbxChatgpt}) {
		t.Errorf("untyped CLAUDE_PROFILE=dev accounts = %v, want [%s]", untyped, dbxChatgpt)
	}
}

func TestCodexDatabricksCandidateGating(t *testing.T) {
	exhausted := State{dbxAcct: {UsedPct: 100, ExhaustedUntil: now0.Add(3600e9), Seen: now0}}
	for _, c := range []struct {
		name, profile, lead string
		menu                []providers.OpencodeModel
		st                  State
		accts               []string
		skipGate            string // "" = no skip noise, "-" = unchecked
	}{
		{"responses-flagged claude is usable", "dev", "dev", []providers.OpencodeModel{dbxClaudeResp}, nil, []string{dbxAcct, dbxChatgpt}, "-"},
		{"no responses model: routing unchanged", "dev", "", []providers.OpencodeModel{dbxClaudeNoResp}, nil, []string{dbxChatgpt}, ""},
		{"databricks off: chatgpt only", "personal", "", []providers.OpencodeModel{dbxGPT}, nil, []string{dbxChatgpt}, ""},
		{"exhausted account: one matching skip", "dev", "dev", []providers.OpencodeModel{dbxGPT}, exhausted, []string{dbxChatgpt}, GateExhausted},
	} {
		t.Run(c.name, func(t *testing.T) {
			accts, r := dbxCandidates(t, c.profile, c.lead, c.menu, c.st)
			skipOK := c.skipGate == "-" || hasDbxSkip(r, c.skipGate) == (c.skipGate != "")
			if !slices.Equal(accts, c.accts) || !skipOK {
				t.Errorf("accounts = %v want %v, skipped = %+v", accts, c.accts, r.Skipped)
			}
			if c.name == "no responses model: routing unchanged" {
				reg, err := providers.Load()
				if err != nil {
					t.Fatal(err)
				}
				if _, m, ok := (&pickGate{reg: reg, session: "dev", sessionRead: true}).databricksResponses(context.Background(), now0, func(string, *providers.Provider) bool { return true }); ok {
					t.Errorf("databricksResponses accepted non-Responses menu: model=%q", m)
				}
			}
		})
	}
}

// vendorPick runs a pick for want with codex and copilot pinned to Databricks row dev.
func vendorPick(t *testing.T, want string, pinned bool, st State, lead string) PickResult {
	t.Helper()
	tb := testTable(t)
	vaulttest.Use(t)
	t.Setenv("CLAUDE_PROFILE", "dev")
	vaulttest.Put(t, vault.Overlay, "providers", routeDbxRow)
	vaulttest.Secret(t, "DATABRICKS_DEV_PAT", "test-pat")
	o := PickOpts{Policy: testPolicy(route.FallbackAll), Configured: allConfigured, Now: func() time.Time { return now0 }, Lead: lead}
	if pinned {
		o.Pins = map[string]PinSpec{"codex": {Profile: "dev"}, "copilot": {Profile: "dev"}}
	}
	return tb.Pick(context.Background(), "sonnet", want, st, o)
}

func accountsOf(r PickResult, agent string) []string {
	var accts []string
	for _, c := range r.Candidates {
		if c.Agent == agent {
			accts = append(accts, c.Account)
		}
	}
	return accts
}

func TestPickVendorAfterDatabricksPin(t *testing.T) {
	r := vendorPick(t, "copilot", true, nil, "")
	if got := accountsOf(r, "codex"); !slices.Equal(got, []string{dbxAcct, dbxChatgpt}) {
		t.Errorf("non-want codex accounts = %v, want [%s %s] (skipped %+v)", got, dbxAcct, dbxChatgpt, r.Skipped)
	}
	if got := accountsOf(r, "copilot"); slices.Contains(got, "github·copilot") {
		t.Errorf("wanted copilot accounts = %v, want the pin only without Lead", got)
	}
}

func TestPickUnpinnedSessionDefaultOrder(t *testing.T) {
	for _, dispID := range []string{"", "disp-1"} {
		t.Setenv("HARNESS_DISPATCH_ID", dispID)
		if got := accountsOf(vendorPick(t, "codex", false, nil, ""), "codex"); !slices.Equal(got, []string{dbxChatgpt}) {
			t.Errorf("unpinned codex (dispatch=%q) = %v, want [%s] (no session lead)", dispID, got, dbxChatgpt)
		}
	}
	if got := accountsOf(vendorPick(t, "codex", false, nil, "dev"), "codex"); !slices.Equal(got, []string{dbxAcct, dbxChatgpt}) {
		t.Errorf("unpinned codex, lead dev = %v, want [%s %s]", got, dbxAcct, dbxChatgpt)
	}
}

func TestPickGeminiStaysOnGoogle(t *testing.T) {
	// no lead: the default path stays on Google
	got := accountsOf(vendorPick(t, "gemini", true, nil, ""), "gemini")
	if len(got) == 0 {
		t.Fatal("no gemini candidate")
	}
	for _, a := range got {
		if !strings.HasPrefix(a, "google·") {
			t.Errorf("gemini on %s, want google only", a)
		}
	}
}

func TestPickVendorSkipsExhausted(t *testing.T) {
	st := State{dbxChatgpt: Entry{UsedPct: 100, Seen: now0, ResetsAt: now0.Add(time.Hour)}}
	r := vendorPick(t, "copilot", true, st, "")
	if got := accountsOf(r, "codex"); !slices.Equal(got, []string{dbxAcct}) {
		t.Errorf("codex accounts = %v, want [%s]", got, dbxAcct)
	}
	if !slices.ContainsFunc(r.Skipped, func(s Skip) bool { return s.Gate == GateExhausted }) {
		t.Errorf("no exhausted skip: %+v", r.Skipped)
	}
}

func leadPick(t *testing.T, want, lead string) PickResult {
	t.Helper()
	tb := testTable(t)
	vaulttest.Use(t)
	t.Setenv("CLAUDE_PROFILE", "")
	vaulttest.Put(t, vault.Overlay, "providers", routeDbxRow)
	vaulttest.Secret(t, "DATABRICKS_DEV_PAT", "test-pat")
	return tb.Pick(context.Background(), "sonnet", want, State{}, PickOpts{
		Policy: testPolicy(route.FallbackAll), Configured: allConfigured, Now: func() time.Time { return now0 }, Lead: lead})
}

// A lead naming a Databricks row runs gemini there (the all-Databricks arm, on command).
func TestPickLeadGeminiLeadsOnNamedDatabricksRow(t *testing.T) {
	r := leadPick(t, "gemini", "dev")
	if len(r.Candidates) == 0 || r.Candidates[0].Agent != "gemini" || r.Candidates[0].Profile != "dev" {
		t.Fatalf("gemini did not lead on dev: %+v (skipped %+v)", r.Candidates, r.Skipped)
	}
}

func TestGeminiRow(t *testing.T) {
	dbx := func(a providers.Auth) *providers.Provider {
		return &providers.Provider{Preset: providers.PresetDatabricks, Auth: a}
	}
	reg := &providers.Registry{Providers: map[string]*providers.Provider{
		"chatgpt":  {Name: "chatgpt", Provider: "openai", Auth: providers.Auth{Login: "codex", Type: "cli"}},
		"g":        {Name: "g", Provider: "google"},
		"dev":      dbx(providers.Auth{Type: providers.AuthPAT}),
		"dbxlogin": dbx(providers.Auth{Type: providers.AuthPAT, Login: "databricks"}),
		"dbxnone":  dbx(providers.Auth{Type: providers.AuthNone}),
		"dbxcli":   dbx(providers.Auth{Type: providers.AuthCLI}),
	}}
	for name, want := range map[string]bool{"g": true, "dev": true, "chatgpt": false, "missing": false,
		"dbxlogin": false, "dbxnone": false, "dbxcli": false} {
		if got := geminiRow(reg, name); got != want {
			t.Errorf("geminiRow(%q) = %v, want %v: Google rows and credentialed Databricks rows only", name, got, want)
		}
	}
}

func TestGateLeadKeepsOtherAgentOnLeadAccount(t *testing.T) {
	tb := testTable(t)
	vaulttest.Use(t)
	vaulttest.Put(t, vault.Overlay, "providers", routeDbxRow)
	vaulttest.Secret(t, "DATABRICKS_DEV_PAT", "test-pat")
	reg, _ := providers.Load()
	hop := Candidate{Agent: "copilot", Account: "databricks·dev", Model: "hop-marker"}
	var res PickResult
	got := tb.gateLead(context.Background(), &pickGate{reg: reg, held: map[string]bool{}}, "sonnet", "codex", PinSpec{},
		[]Candidate{hop}, State{}, PickOpts{Lead: "dev"}, now0, allConfigured, &res)
	has := func(agent string) bool {
		return slices.ContainsFunc(got, func(c Candidate) bool { return c.Agent == agent && c.Account == "databricks·dev" })
	}
	if !has("copilot") || !has("codex") {
		t.Fatalf("want both codex lead row and copilot hop on the lead account: %+v (skipped %+v)", got, res.Skipped)
	}
}

func TestPickLeadKeepsBaseRoutesOnceAndLeavesOtherAgents(t *testing.T) {
	r := leadPick(t, "codex", "dev")
	seen := map[string]int{}
	for _, c := range r.Candidates {
		seen[c.Agent+"|"+c.Account]++
		if c.Agent != "codex" && c.Profile != "" {
			t.Errorf("Lead moved non-wanted agent %s onto profile %q", c.Agent, c.Profile)
		}
	}
	if seen["codex|openai·chatgpt"] != 1 || seen["copilot|github·work-user"] != 1 {
		t.Fatalf("base routes lost or repeated: %v", seen)
	}
}

func TestGateLeadWithoutRegistryRecordsSkip(t *testing.T) {
	var res PickResult
	base := []Candidate{{Agent: "codex"}}
	got := (&RouteTable{}).gateLead(context.Background(), &pickGate{}, "sonnet", "codex", PinSpec{}, base,
		State{}, PickOpts{Lead: "dev"}, now0, allConfigured, &res)
	if len(got) != 1 || len(res.Skipped) != 1 || !strings.Contains(res.Skipped[0].Reason, "no provider registry") {
		t.Fatalf("got %+v skipped %+v, want base kept and a registry skip", got, res.Skipped)
	}
}

func TestGateLeadKeepsDistinctBaseAndDropsRepeats(t *testing.T) {
	tb := testTable(t)
	vaulttest.Use(t)
	vaulttest.Put(t, vault.Overlay, "providers", routeDbxRow)
	vaulttest.Secret(t, "DATABRICKS_DEV_PAT", "test-pat")
	reg, _ := providers.Load()
	base := []Candidate{{Agent: "codex", Account: "x·other"}, {Agent: "codex", Account: "openai·chatgpt", Model: "gpt-6.1-sol"}}
	var res PickResult
	got := tb.gateLead(context.Background(), &pickGate{reg: reg, held: map[string]bool{}}, "sonnet", "codex", PinSpec{},
		base, State{}, PickOpts{Lead: "dev"}, now0, allConfigured, &res)
	var accts []string
	for _, c := range got {
		accts = append(accts, c.Account)
	}
	want := []string{"databricks·dev", "openai·chatgpt", "x·other"}
	if !slices.Equal(accts, want) {
		t.Fatalf("accounts = %v, want %v (skipped %+v)", accts, want, res.Skipped)
	}
}

func TestPickPinnedVendorFailsClosedWhenPinExhausted(t *testing.T) {
	st := State{dbxAcct: {UsedPct: 100, ExhaustedUntil: now0.Add(time.Hour), Seen: now0}}
	r := vendorPick(t, "codex", true, st, "")
	if got := accountsOf(r, "codex"); len(got) != 0 {
		t.Fatalf("pin exhausted: codex accounts = %v, want none (no own-login fallback)", got)
	}
}

func TestGateLeadBaseCandidateWinsDedup(t *testing.T) {
	tb := testTable(t)
	vaulttest.Use(t)
	vaulttest.Put(t, vault.Overlay, "providers", routeDbxRow)
	vaulttest.Secret(t, "DATABRICKS_DEV_PAT", "test-pat")
	reg, _ := providers.Load()
	base := []Candidate{{Agent: "codex", Account: dbxChatgpt, Model: "gpt-6.1-sol", Billing: "base-marker"}}
	var res PickResult
	got := tb.gateLead(context.Background(), &pickGate{reg: reg, held: map[string]bool{}}, "sonnet", "codex", PinSpec{},
		base, State{}, PickOpts{Lead: "dev"}, now0, allConfigured, &res)
	i := slices.IndexFunc(got, func(c Candidate) bool { return c.Account == dbxChatgpt })
	if i < 0 || got[i].Billing != "base-marker" || got[i].Profile != "" {
		t.Fatalf("login row = %+v, want the base candidate kept", got)
	}
}

// A gemini pin on a Databricks row is the owner's choice and runs there.
func TestPickPinnedGeminiOnDatabricksRowRuns(t *testing.T) {
	tb := testTable(t)
	vaulttest.Use(t)
	t.Setenv("CLAUDE_PROFILE", "")
	vaulttest.Put(t, vault.Overlay, "providers", routeDbxRow)
	vaulttest.Secret(t, "DATABRICKS_DEV_PAT", "test-pat")
	r := tb.Pick(context.Background(), "sonnet", "gemini", State{}, PickOpts{Configured: allConfigured,
		Now: func() time.Time { return now0 }, Pins: map[string]PinSpec{"gemini": {Profile: "dev"}}})
	if !slices.ContainsFunc(r.Candidates, func(c Candidate) bool { return c.Agent == "gemini" && c.Profile == "dev" }) {
		t.Fatalf("pinned gemini not on dev: %+v (skipped %+v)", r.Candidates, r.Skipped)
	}
}

func TestPickPinnedVendorOffersEveryLoginRow(t *testing.T) {
	tb := testTable(t)
	vaulttest.Use(t)
	t.Setenv("CLAUDE_PROFILE", "dev")
	rows := `{"providers":{"databricks":{"dev":{"preset":"databricks","host":"https://dev.cloud.databricks.com",` +
		`"auth":{"type":"pat"}}},"github":{"zz-second":{"protocol":"openai","base_url":"https://api.githubcopilot.com",` +
		`"auth":{"type":"cli","login":"copilot"}}}}}`
	vaulttest.Put(t, vault.Overlay, "providers", rows)
	vaulttest.Secret(t, "DATABRICKS_DEV_PAT", "test-pat")
	r := tb.Pick(context.Background(), "sonnet", "codex", State{}, PickOpts{Policy: testPolicy(route.FallbackAll), Configured: allConfigured,
		Now: func() time.Time { return now0 }, Pins: map[string]PinSpec{"copilot": {Profile: "dev"}}})
	got := accountsOf(r, "copilot")
	if !slices.Contains(got, "github·copilot") || !slices.Contains(got, "github·zz-second") {
		t.Fatalf("copilot accounts = %v, want every login row (skipped %+v)", got, r.Skipped)
	}
}

const routeDbx3Rows = `{"providers":{"databricks":{` +
	`"dev":{"preset":"databricks","host":"https://dev.cloud.databricks.com","auth":{"type":"pat"}},` +
	`"qa":{"preset":"databricks","host":"https://qa.cloud.databricks.com","auth":{"type":"pat"}},` +
	`"prod":{"preset":"databricks","host":"https://prod.cloud.databricks.com","auth":{"type":"pat"}}}}}`

func workspacePick(t *testing.T, want, lead, pin, fb string) []string {
	t.Helper()
	tb := testTable(t)
	vaulttest.Use(t)
	t.Setenv("CLAUDE_PROFILE", "")
	vaulttest.Put(t, vault.Overlay, "providers", routeDbx3Rows)
	for _, n := range []string{"DEV", "QA", "PROD"} {
		vaulttest.Secret(t, "DATABRICKS_"+n+"_PAT", "test-pat")
	}
	r := tb.Pick(context.Background(), "sonnet", want, State{}, PickOpts{
		Configured: allConfigured, Now: func() time.Time { return now0 }, Lead: lead, Policy: testPolicy(fb),
		Pins: map[string]PinSpec{want: {Profile: pin}}})
	var accts []string
	for _, c := range r.Candidates {
		if c.Agent == want {
			accts = append(accts, c.Account)
		}
	}
	return accts
}

func TestPickLeadOrdersWorkspacesThenOwnLogin(t *testing.T) {
	got := workspacePick(t, "codex", "prod", "dev", route.FallbackAll)
	want := []string{"databricks·prod", "databricks·dev", "databricks·qa", "openai·chatgpt"}
	if len(got) < len(want) || !slices.Equal(got[:len(want)], want) {
		t.Fatalf("codex accounts = %v, want prefix %v", got, want)
	}
}

func TestPickPinnedWithoutLeadAddsSiblingWorkspaces(t *testing.T) {
	got := workspacePick(t, "codex", "", "dev", route.FallbackAll)
	want := []string{"databricks·dev", "databricks·qa", "databricks·prod"}
	if len(got) < len(want) || !slices.Equal(got[:len(want)], want) {
		t.Fatalf("codex accounts = %v, want prefix %v", got, want)
	}
}

// Under --fallback none a lead adds no sibling workspace; its own-login row stays, as before the sweep.
func TestPickLeadFallbackNoneSkipsSiblingWorkspaces(t *testing.T) {
	got := workspacePick(t, "codex", "prod", "prod", route.FallbackNone)
	if want := []string{"databricks·prod", "openai·chatgpt"}; !slices.Equal(got, want) {
		t.Fatalf("codex accounts = %v, want %v", got, want)
	}
}

func TestPickRecordFallbackRunsWithoutPin(t *testing.T) {
	tb := testTable(t)
	vaulttest.Use(t)
	t.Setenv("CLAUDE_PROFILE", "")
	vaulttest.Put(t, vault.Overlay, "providers", routeDbx3Rows)
	vaulttest.Secret(t, "DATABRICKS_QA_PAT", "test-pat")
	noOwnLogin := func(agent string, c Cell) error {
		if agent == "codex" && c.Account == "openai·chatgpt" {
			return errors.New("not signed in")
		}
		return nil
	}
	r := tb.Pick(context.Background(), "sonnet", "codex", State{}, PickOpts{Configured: noOwnLogin, Policy: testPolicy(route.FallbackAll),
		Now: func() time.Time { return now0 }, Pins: map[string]PinSpec{"codex": {Fallback: "qa"}}})
	if got := accountsOf(r, "codex"); !slices.Contains(got, "databricks·qa") {
		t.Fatalf("codex accounts = %v, want the record fallback databricks·qa (skipped %+v)", got, r.Skipped)
	}
}

func BenchmarkDatabricksPick(b *testing.B) {
	tb := testTable(b)
	vaulttest.Use(b)
	vaulttest.Put(b, vault.Overlay, "providers", routeDbxRow)
	vaulttest.Secret(b, "DATABRICKS_DEV_PAT", "test-pat")
	vaulttest.SetRecord(b, "claude", "profile", "dev")
	if err := providers.SetOpencodeMenu([]providers.OpencodeModel{dbxClaudeNoResp, dbxGPT}); err != nil {
		b.Fatal(err)
	}
	o := PickOpts{Configured: allConfigured, Now: func() time.Time { return now0 },
		Policy: testPolicy(route.FallbackAll), WorkRepo: func() bool { return true }}
	b.ReportAllocs()
	for b.Loop() {
		tb.Pick(context.Background(), "sonnet", "codex", nil, o)
	}
}
