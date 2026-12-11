package vscode

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
)

func TestLocateAndBuildPickerInvariants(t *testing.T) {
	if _, err := Locate(Locations{OS: "linux"}); err == nil {
		t.Fatal("Locate without Home succeeded, want error")
	}
	if _, err := Locate(Locations{OS: "plan9", Home: t.TempDir()}); err == nil {
		t.Fatal("Locate unsupported OS succeeded, want error")
	}

	home, cfg := t.TempDir(), t.TempDir()
	stableDir := filepath.Join(cfg, "Code", "User")
	agyDir := filepath.Join(cfg, "Antigravity IDE", "User")
	if err := os.MkdirAll(stableDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(agyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	locs, err := Locate(Locations{OS: "linux", Home: home, Config: cfg})
	if err != nil || len(locs) != 5 || !locs[0].Exists || locs[0].Directory != stableDir {
		t.Fatalf("Locate = (%+v, %v)", locs, err)
	}
	if locs[2].Edition != Antigravity || !locs[2].Exists || locs[2].Directory != agyDir {
		t.Fatalf("Locate Antigravity = %+v, want exists at %s", locs[2], agyDir)
	}

	login := route.ProviderID("prov-a").Login("prof-1")
	inv := reach.Inventory{
		Entries: []reach.ReachEntry{
			{Agent: "claude", Provider: "prov-b", Profile: "prof-1", Model: "m-2", Wire: route.WireAnthropic},
			{Agent: "claude", Provider: "prov-a", Profile: "prof-1", Model: "m-1", Wire: route.WireOpenAI},
			{Agent: "codex", Provider: "prov-a", Profile: "prof-1", Model: "m-1", Wire: route.WireOpenAI},
		},
		Served: map[route.LoginID][]reach.ServedModel{
			login: {{ID: "m-1", Wire: route.WireOpenAI, ContextWindow: 128000, MaxOutput: 8192}},
		},
	}
	picker := BuildPicker(inv)
	if len(picker) != 2 || picker[0].Provider != "prov-a" || picker[0].ContextWindow != 128000 || picker[0].MaxOutputTokens != 8192 {
		t.Fatalf("BuildPicker = %+v", picker)
	}
}
