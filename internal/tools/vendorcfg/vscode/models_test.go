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

func TestVSCodeModelsVerifiedFilter(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	checks := []dbx.ProfileCheck{
		{
			Profile: "dev", Login: route.ProviderDatabricks.Login("dev"),
			Surface: route.SurfaceServing, Host: "https://dev.example",
			Models: []reach.ServedModel{
				{ID: "databricks-claude-sonnet-5-5", Wire: route.WireAnthropic, Ready: true, Family: "claude"},
				{ID: "databricks-claude-opus-5-5", Wire: route.WireAnthropic, Ready: true, Family: "claude"},
			},
		},
		{
			Profile: "gw", Login: route.ProviderDatabricks.Login("gw"),
			Surface: route.SurfaceGateway, Host: "https://dev.example",
			Models: []reach.ServedModel{
				{ID: "system.ai.claude-fable-5-2-pre-efs-zdr", Wire: route.WireAnthropic, Ready: true, Family: "claude"},
			},
		},
	}
	verified := map[string]bool{VSCodeVerifiedKey("dev", "claude-sonnet-5-5"): true}
	resp := VSCodeModels(checks, nil, verified, filepath.Join(t.TempDir(), "state.json"), "127.0.0.1:18765", now)
	if len(resp.Profiles) != 2 {
		t.Fatalf("Profiles = %d, want 2", len(resp.Profiles))
	}
	if got := resp.Profiles[0].Models; len(got) != 1 || got[0].ModelID != "databricks-claude-sonnet-5-5" {
		t.Fatalf("serving models = %+v, want only verified sonnet", got)
	}
	if got := resp.Profiles[1].Models; len(got) != 1 || got[0].ModelID != "system.ai.claude-fable-5-2-pre-efs-zdr" {
		t.Fatalf("gateway models = %+v, want gateway entry preserved", got)
	}

	missing, err := LoadVSCodeVerified(context.Background(), filepath.Join(t.TempDir(), "missing.db"))
	if err == nil || len(missing) != 0 {
		t.Fatalf("LoadVSCodeVerified(missing) = (%v, %v), want empty map + error", missing, err)
	}
	emptyResp := VSCodeModels(checks, nil, missing, filepath.Join(t.TempDir(), "state.json"), "127.0.0.1:18765", now)
	if len(emptyResp.Profiles[0].Models) != 0 {
		t.Fatalf("serving models with missing store = %+v, want 0", emptyResp.Profiles[0].Models)
	}
	if len(emptyResp.Profiles[1].Models) != 1 {
		t.Fatalf("gateway models with missing store = %+v, want 1", emptyResp.Profiles[1].Models)
	}
}
