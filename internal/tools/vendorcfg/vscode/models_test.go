package vscode

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	dbx "github.com/edotau/claude-code/internal/provider/databricks"
)

func sampleVSCodeChecks() []dbx.ProfileCheck {
	return []dbx.ProfileCheck{
		{
			Profile: "dev", Login: route.ProviderDatabricks.Login("dev"),
			Surface: route.SurfaceServing, Host: "https://dev.example",
			Models: []reach.ServedModel{
				{ID: "databricks-claude-sonnet-5-5", Wire: route.WireAnthropic, Ready: true, Family: "claude"},
				{ID: "databricks-claude-opus-5-5", Wire: route.WireAnthropic, Ready: true, Family: "claude"},
			},
		},
		{
			Profile: "gw-dev", Login: route.ProviderAIGateway.Login("gw-dev"),
			Account: reach.AccountBinding{Provider: route.ProviderAIGateway, Profile: "gw-dev"},
			Surface: route.SurfaceGateway, Host: "https://dev.example",
			Models: []reach.ServedModel{
				{ID: "system.ai.claude-fable-5-2-pre-efs-zdr", Wire: route.WireAnthropic, Ready: true, Family: "claude"},
				{ID: "system.ai.gemini-4-carbon", Wire: route.WireGemini, Ready: true},
				{ID: "system.ai.unverified-model", Wire: route.WireAnthropic, Ready: true, Family: "claude"},
			},
		},
	}
}

func TestVSCodeModelsVerifiedFilter(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	verified := map[string]bool{
		VSCodeVerifiedKey("dev", "claude-sonnet-5-5"):               true,
		VSCodeVerifiedKey("gw-dev", "claude-fable-5-2-pre-efs-zdr"): true,
		VSCodeGatewayVerifiedKey("dev", "gemini-4-carbon"):          true,
	}
	resp := VSCodeModels(sampleVSCodeChecks(), nil, verified, filepath.Join(t.TempDir(), "state.json"), "127.0.0.1:18765", now)
	if len(resp.Profiles) != 1 || resp.Profiles[0].Profile != "dev" {
		t.Fatalf("Profiles = %+v, want 1 consolidated dev workspace tab", resp.Profiles)
	}
	got := resp.Profiles[0].Models
	if len(got) != 2 || got[0].ModelID != "databricks-claude-sonnet-5-5" || got[0].Name != "databricks-claude-sonnet-5-5 (◆ DBX)" {
		t.Fatalf("serving model in consolidated tab = %+v, want verified sonnet with ◆ DBX badge", got)
	}
	if got[1].ModelID != "system.ai.gemini-4-carbon" || got[1].Name != "system.ai.gemini-4-carbon (◆ AI Gateway)" ||
		got[1].Wire != "anthropic" || got[1].Path != "/v1/messages" || !got[1].Vision {
		t.Fatalf("gateway model in consolidated tab = %+v, want verified gemini translated to anthropic with ◆ AI Gateway badge", got[1])
	}
}

func multiAccountVSCodeFixture() []dbx.ProfileCheck {
	return []dbx.ProfileCheck{
		{
			Profile: "slot-m2m", Login: route.ProviderDatabricks.Login("slot-m2m"), Host: "https://ws.example/ai-gateway", Health: reach.HealthOK,
			Account: reach.AccountBinding{Provider: route.ProviderDatabricks, Profile: "slot-m2m", HostURL: "https://ws.example/ai-gateway", Auth: reach.AccountAuth{Kind: reach.AuthM2M, Health: reach.HealthOK, Identity: "sp"}},
			Models: []reach.ServedModel{
				{ID: "system.ai.gpt-6-astra", Wire: route.WireResponses, Ready: true, Family: "gpt"},
				{ID: "system.ai.gemini-4-argon", Wire: route.WireGemini, Ready: true, Family: "gemini"},
			},
		},
		{
			Profile: "slot-oauth-broken", Login: route.ProviderDatabricks.Login("slot-oauth-broken"), Host: "https://ws.example/ai-gateway", Health: reach.HealthOK,
			Account: reach.AccountBinding{Provider: route.ProviderDatabricks, Profile: "slot-oauth-broken", HostURL: "https://ws.example/ai-gateway", Auth: reach.AccountAuth{Kind: reach.AuthOAuth, Health: reach.HealthOK, Identity: "sp"}},
			Models:  []reach.ServedModel{{ID: "system.ai.gemini-4-argon", Wire: route.WireGemini, Ready: true, Family: "gemini"}},
		},
		{
			Profile: "gemini-api", Login: route.ProviderGoogle.Login("gemini-api"), Surface: route.SurfaceDirect, Host: "https://generativelanguage.googleapis.com/v1beta", Health: reach.HealthOK,
			Account: reach.AccountBinding{Provider: route.ProviderGoogle, Profile: "gemini-api", Auth: reach.AccountAuth{Kind: reach.AuthKey, Health: reach.HealthOK}},
			Models:  []reach.ServedModel{{ID: "gemini-4-carbon", Wire: route.WireGemini, Ready: true, Family: "gemini"}},
		},
		{
			Profile: "work", Login: route.ProviderGoogle.Login("work"), Surface: route.SurfaceDirect, Host: "https://generativelanguage.googleapis.com/v1beta", Health: reach.HealthOK,
			Account: reach.AccountBinding{Provider: route.ProviderGoogle, Profile: "work", Auth: reach.AccountAuth{Kind: reach.AuthKey, Health: reach.HealthOK, Identity: "@corp"}},
			Models:  []reach.ServedModel{{ID: "gemini-4-argon", Wire: route.WireGemini, Ready: true, Family: "gemini"}},
		},
	}
}

func TestVSCodeTabsPreferHealthyAuthAndSupportGoogleAccounts(t *testing.T) {
	now := time.Date(2026, 12, 12, 16, 0, 0, 0, time.UTC)
	checks := multiAccountVSCodeFixture()
	tabs := VSCodeTabChecks(checks, nil)
	if len(tabs) != 3 || tabs[0].Profile != "slot-m2m" || tabs[1].Profile != "gemini-api" || tabs[2].Profile != "work" {
		t.Fatalf("VSCodeTabChecks = %+v, want [slot-m2m, gemini-api, work]", tabs)
	}
	if ProfileCheckTabLabel(tabs[0]) != "[slot-m2m] - AI Gateway" || ProfileCheckTabLabel(tabs[1]) != "[gemini-api] - Google" || ProfileCheckTabLabel(tabs[2]) != "[work (@corp)] - Google" {
		t.Fatalf("unexpected tab labels: %q, %q, %q", ProfileCheckTabLabel(tabs[0]), ProfileCheckTabLabel(tabs[1]), ProfileCheckTabLabel(tabs[2]))
	}
	resp := VSCodeModels(checks, nil, map[string]bool{}, filepath.Join(t.TempDir(), "state.json"), "127.0.0.1:18765", now)
	if len(resp.Profiles) != 3 || len(resp.Profiles[0].Models) != 1 || resp.Profiles[0].Models[0].ModelID != "system.ai.gemini-4-argon" {
		t.Fatalf("endpoint-detected AI Gateway models = %+v, want only gemini-4-argon", resp.Profiles[0].Models)
	}
	if len(resp.Profiles[1].Models) != 1 || len(resp.Profiles[2].Models) != 1 {
		t.Fatalf("Google account models = (%+v, %+v), want 1 model each without reach.db filter", resp.Profiles[1].Models, resp.Profiles[2].Models)
	}
}

func TestVSCodeModelsMissingStore(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	missing, err := LoadVSCodeVerified(context.Background(), filepath.Join(t.TempDir(), "missing.db"))
	if err == nil || len(missing) != 0 {
		t.Fatalf("LoadVSCodeVerified(missing) = (%v, %v), want empty map + error", missing, err)
	}
	emptyResp := VSCodeModels(sampleVSCodeChecks(), nil, missing, filepath.Join(t.TempDir(), "state.json"), "127.0.0.1:18765", now)
	if len(emptyResp.Profiles) != 1 || len(emptyResp.Profiles[0].Models) != 0 {
		t.Fatalf("models with missing store = %+v, want 1 consolidated profile with 0 models", emptyResp.Profiles)
	}
}
