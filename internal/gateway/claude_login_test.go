package gateway

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/dispatch/launch"
	"github.com/edotau/claude-code/internal/provider/inventory"
)

func resetClaudeLoginProbe(t *testing.T, probe func(context.Context, string) bool) {
	t.Helper()
	prev := probeClaudeKeychain
	probeClaudeKeychain = probe
	claudeLoginCache.mu.Lock()
	claudeLoginCache.found = nil
	claudeLoginCache.mu.Unlock()
	t.Cleanup(func() {
		probeClaudeKeychain = prev
		claudeLoginCache.mu.Lock()
		claudeLoginCache.found = nil
		claudeLoginCache.mu.Unlock()
	})
}

func TestHasClaudeCredentialsFileAndKeychainService(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		raw  string
		want bool
	}{
		{"refresh token", `{"claudeAiOauth":{"refreshToken":"r1"}}`, true},
		{"future access", `{"claudeAiOauth":{"accessToken":"a1","expiresAt":1893456000000}}`, true},
		{"expired access only", `{"claudeAiOauth":{"accessToken":"a1","expiresAt":1000}}`, false},
		{"empty json", `{}`, false},
		{"invalid json", `{`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, ".credentials.json"), []byte(tc.raw), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := hasClaudeCredentialsFile(dir, now); got != tc.want {
				t.Fatalf("hasClaudeCredentialsFile(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
	home := filepath.Join(t.TempDir(), "home")
	if got := claudeKeychainService(filepath.Join(home, ".claude"), home); got != "Claude Code-credentials" {
		t.Fatalf("default keychain service = %q, want Claude Code-credentials", got)
	}
	if got := claudeKeychainService(filepath.Join(home, "custom"), home); !strings.HasPrefix(got, "Claude Code-credentials-") || len(got) != len("Claude Code-credentials-")+8 {
		t.Fatalf("custom keychain service = %q, want 8-hex suffix", got)
	}
}

func TestClaudeUsesClaudeAILoginAndSnapshotGuard(t *testing.T) {
	ctx := context.Background()
	dir := seedTestReachDB(t, testReachCheck("qa", reach.GroupServing, "claude-sonnet-5-5", "databricks-claude-sonnet-5-5"))
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	vaultPath := filepath.Join(dir, "no-vault.db")
	sc := inventory.NewServedCache(filepath.Join(dir, "state", "providers", "served-cache.json"), 0)
	_ = sc.Put(string(route.ProviderAnthropic.Login("ultra")), []reach.ServedModel{
		{ID: "claude-opus-5-5", Served: "claude-opus-5-5", Ready: true},
	}, time.Now().UTC())

	directUltra := route.Resolved{
		Agent: route.AgentClaude, Provider: route.ProviderAnthropic, Profile: "ultra",
		Login: route.ProviderAnthropic.Login("ultra"), Model: "claude-opus-5-5",
		Served: "claude-opus-5-5", CLIModel: "claude-opus-5-5",
	}
	proxyDbx := completeTestRoute("qa", "https://qa.example/serving-endpoints")

	// No credentials file and no Keychain entry -> headless fallback disables remoteControlAtStartup.
	resetClaudeLoginProbe(t, func(context.Context, string) bool { return false })
	if claudeUsesClaudeAILogin(ctx, directUltra, vaultPath) {
		t.Fatal("claudeUsesClaudeAILogin = true without login, want false")
	}
	if got := snapshotRemoteControl(t, ctx, &launch.Target{Agent: route.AgentClaude, Route: directUltra}, vaultPath); got != "false" {
		t.Fatalf("headless snapshot remoteControlAtStartup = %q, want false", got)
	}

	// File-backed or Keychain claude.ai login -> direct ultra keeps remoteControlAtStartup; Databricks proxy disables it.
	if runtime.GOOS == "darwin" {
		resetClaudeLoginProbe(t, func(context.Context, string) bool { return true })
	} else {
		resetClaudeLoginProbe(t, func(context.Context, string) bool { return false })
		_ = os.WriteFile(filepath.Join(dir, ".credentials.json"), []byte(`{"claudeAiOauth":{"refreshToken":"r1"}}`), 0o600)
	}
	if !claudeUsesClaudeAILogin(ctx, directUltra, vaultPath) {
		t.Fatal("claudeUsesClaudeAILogin(direct ultra with login) = false, want true")
	}
	if claudeUsesClaudeAILogin(ctx, proxyDbx, vaultPath) {
		t.Fatal("claudeUsesClaudeAILogin(proxied databricks) = true, want false")
	}
	if got := snapshotRemoteControl(t, ctx, &launch.Target{Agent: route.AgentClaude, Route: directUltra}, vaultPath); got != "unset" {
		t.Fatalf("claude.ai snapshot remoteControlAtStartup = %q, want unset", got)
	}
	dbxCell := reach.Cell{Provider: route.ProviderDatabricks, Profile: "qa", Group: reach.GroupServing, Model: "claude-sonnet-5-5"}.ID()
	if got := snapshotRemoteControl(t, ctx, &launch.Target{Agent: route.AgentClaude, Route: proxyDbx, Cells: []reach.CellID{dbxCell}}, vaultPath); got != "false" {
		t.Fatalf("databricks snapshot remoteControlAtStartup = %q, want false", got)
	}
}

func snapshotRemoteControl(t *testing.T, ctx context.Context, target *launch.Target, vaultPath string) string {
	t.Helper()
	target.Args = append(target.Args, "--no-session-persistence")
	if err := claudeLaunchSetup(ctx, target, vaultPath, false); err != nil {
		t.Fatalf("claudeLaunchSetup: %v", err)
	}
	raw, err := os.ReadFile(target.SettingsSnapshot)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", target.SettingsSnapshot, err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("Unmarshal snapshot: %v", err)
	}
	v, ok := doc["remoteControlAtStartup"]
	if !ok {
		return "unset"
	}
	if b, ok := v.(bool); ok && !b {
		return "false"
	}
	return "true"
}
