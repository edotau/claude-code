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
		VSCodeVerifiedKey("gw-dev", "gemini-4-carbon"):              true,
	}
	resp := VSCodeModels(sampleVSCodeChecks(), nil, verified, filepath.Join(t.TempDir(), "state.json"), "127.0.0.1:18765", now)
	if len(resp.Profiles) != 2 {
		t.Fatalf("Profiles = %d, want 2", len(resp.Profiles))
	}
	if got := resp.Profiles[0].Models; len(got) != 1 || got[0].ModelID != "databricks-claude-sonnet-5-5" {
		t.Fatalf("serving models = %+v, want only verified sonnet", got)
	}
	gotGW := resp.Profiles[1].Models
	if len(gotGW) != 2 || gotGW[0].ModelID != "system.ai.claude-fable-5-2-pre-efs-zdr" ||
		gotGW[1].ModelID != "system.ai.gemini-4-carbon" || gotGW[1].Wire != "anthropic" || gotGW[1].Path != "/v1/messages" || !gotGW[1].Vision {
		t.Fatalf("gateway models = %+v, want verified fable + gemini translated to anthropic with vision", gotGW)
	}
}

func TestVSCodeModelsMissingStore(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	missing, err := LoadVSCodeVerified(context.Background(), filepath.Join(t.TempDir(), "missing.db"))
	if err == nil || len(missing) != 0 {
		t.Fatalf("LoadVSCodeVerified(missing) = (%v, %v), want empty map + error", missing, err)
	}
	emptyResp := VSCodeModels(sampleVSCodeChecks(), nil, missing, filepath.Join(t.TempDir(), "state.json"), "127.0.0.1:18765", now)
	if len(emptyResp.Profiles[0].Models) != 0 || len(emptyResp.Profiles[1].Models) != 0 {
		t.Fatalf("models with missing store = (%d, %d), want (0, 0)", len(emptyResp.Profiles[0].Models), len(emptyResp.Profiles[1].Models))
	}
}
