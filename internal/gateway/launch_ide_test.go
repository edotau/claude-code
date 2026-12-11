package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
)

func TestLaunchIDEFlags(t *testing.T) {
	lf, help, err := parseLaunchArgs([]string{"--ide", "--ai-gateway", "--dry-run", "/tmp/work"})
	if err != nil || help || !lf.ide || lf.provider != route.ProviderAIGateway || !lf.dryRun {
		t.Fatalf("parse --ide --ai-gateway = (%+v, help=%v, err=%v)", lf, help, err)
	}
	if !slices.Equal(lf.rest, []string{"/tmp/work"}) {
		t.Fatalf("rest = %v, want [/tmp/work]", lf.rest)
	}
	lf2, _, err := parseLaunchArgs([]string{"--ide", "--databricks"})
	if err != nil || lf2.provider != route.ProviderDatabricks {
		t.Fatalf("parse --ide --databricks = (%+v, err=%v)", lf2, err)
	}
	lf3, _, err := parseLaunchArgs([]string{"--vscode", "--ai-gateway"})
	if err != nil || !lf3.vscode || lf3.provider != route.ProviderAIGateway {
		t.Fatalf("parse --vscode --ai-gateway = (%+v, err=%v)", lf3, err)
	}
	for _, bad := range [][]string{
		{"--ide", "--desktop"},
		{"--vscode", "--ide"},
		{"--vscode", "--desktop"},
		{"--ai-gateway", "--databricks"},
		{"--ai-gateway", "--provider", "anthropic"},
		{"--databricks", "--provider", "ai-gateway"},
	} {
		if _, _, err := parseLaunchArgs(bad); err == nil {
			t.Errorf("parseLaunchArgs(%v) succeeded, want conflict error", bad)
		}
	}
	if err := checkLaunchGUI(route.AgentClaude, launchFlags{ide: true}); err == nil {
		t.Fatal("checkLaunchGUI(claude, --ide) succeeded, want error")
	}
	if err := checkLaunchGUI(route.AgentClaude, launchFlags{vscode: true}); err == nil {
		t.Fatal("checkLaunchGUI(claude, --vscode) succeeded, want error")
	}
	if err := checkLaunchGUI(route.AgentGemini, launchFlags{vscode: true}); err != nil {
		t.Fatalf("checkLaunchGUI(gemini, --vscode) = %v, want nil", err)
	}
}

func TestElectronLocked(t *testing.T) {
	dir := t.TempDir()
	if electronLocked(dir) {
		t.Fatal("empty dir reported locked")
	}
	lockPath := filepath.Join(dir, "SingletonLock")
	if err := os.Symlink(fmt.Sprintf("host-%d", os.Getpid()), lockPath); err != nil {
		t.Fatal(err)
	}
	if !electronLocked(dir) {
		t.Fatal("live PID SingletonLock reported unlocked")
	}
	_ = os.Remove(lockPath)
	if err := os.Symlink("host-99999999", lockPath); err != nil {
		t.Fatal(err)
	}
	if electronLocked(dir) {
		t.Fatal("dead PID SingletonLock reported locked")
	}
	_ = os.Remove(lockPath)
	codeLock := filepath.Join(dir, "code.lock")
	if err := os.WriteFile(codeLock, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !electronLocked(dir) {
		t.Fatal("live PID code.lock reported unlocked")
	}
	if err := os.WriteFile(codeLock, []byte("99999999\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if electronLocked(dir) {
		t.Fatal("dead PID code.lock reported locked")
	}
}

func TestAgyHubBridge(t *testing.T) {
	const hubSecret = "hub-secret-csrf"
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("x-codeium-csrf-token"); got != hubSecret {
			http.Error(w, "bad csrf: "+got, http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer hub.Close()
	hubURL, _ := url.Parse(hub.URL)
	act := &hubActivity{}
	bridge := httptest.NewServer(newAgyHubBridge(hubURL, hubSecret, act))
	defer bridge.Close()

	req, _ := http.NewRequest(http.MethodPost, bridge.URL+"/rpc", nil)
	req.Header.Set("x-codeium-csrf-token", "vscode-random-uuid")
	req.Header.Set("Origin", "vscode-webview://antigravity-panel")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("bridge webview call = (%v, err=%v), want 200", resp, err)
	}
	_ = resp.Body.Close()
	if !act.seen.Load() || act.inflight.Load() != 0 {
		t.Fatalf("activity = seen:%v inflight:%d, want seen:true inflight:0", act.seen.Load(), act.inflight.Load())
	}

	badReq, _ := http.NewRequest(http.MethodPost, bridge.URL+"/rpc", nil)
	badReq.Header.Set("Origin", "https://evil.example")
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil || badResp.StatusCode != http.StatusForbidden {
		t.Fatalf("bridge cross-origin = (%v, err=%v), want 403", badResp, err)
	}
	_ = badResp.Body.Close()
}

func TestTempVSCodeWorkspace(t *testing.T) {
	tmpDir, wsPath, err := writeTempVSCodeWorkspace([]string{"/tmp/myrepo"}, "http://127.0.0.1:43210")
	if err != nil {
		t.Fatalf("writeTempVSCodeWorkspace: %v", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	raw, err := os.ReadFile(wsPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Folders []struct {
			Path string `json:"path"`
		} `json:"folders"`
		Settings map[string]string `json:"settings"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc.Folders) != 1 || doc.Folders[0].Path != "/tmp/myrepo" ||
		doc.Settings["antigravity.serverUrl"] != "http://127.0.0.1:43210" {
		t.Fatalf("workspace JSON = %s, err=%v", raw, err)
	}
}

func TestLaunchModelListAIGateway(t *testing.T) {
	c1 := testReachCheck("dev", reach.GroupGateway, "gemini-4-carbon", "system.ai.gemini-4-carbon")
	c1.Wire = route.WireGemini
	c1.Endpoint = "https://dev.example/ai-gateway/gemini/v1beta"
	c2 := testReachCheck("dev", reach.GroupGateway, "gemini-3-8-flash", "system.ai.gemini-3-8-flash")
	c2.Wire = route.WireGemini
	c2.Endpoint = "https://dev.example/ai-gateway/gemini/v1beta"
	c3 := testReachCheck("dev", reach.GroupGateway, "claude-fable-5-2-pre-efs-zdr", "system.ai.claude-fable-5-2-pre-efs-zdr")
	c3.Wire = route.WireAnthropic
	c3.Endpoint = "https://dev.example/ai-gateway/anthropic"
	seedTestReachDB(t, c1, c2, c3)
	r := route.Resolved{
		Agent: route.AgentGemini, Provider: route.ProviderAIGateway, Profile: "gw-dev",
		Model: "gemini-4-carbon", Served: "system.ai.gemini-4-carbon", Wire: route.WireGemini, ViaProxy: true,
	}
	got := launchModelList(context.Background(), r, []route.ProfileID{"gw-dev"})
	if !slices.Equal(got, []string{"gemini-3-8-flash"}) {
		t.Fatalf("launchModelList(ai-gateway) = %v, want [gemini-3-8-flash]", got)
	}
}

func TestDefaultLaunchEffortIfAvailable(t *testing.T) {
	cat, err := LoadModelCatalog(nil)
	if err != nil {
		t.Fatalf("LoadModelCatalog: %v", err)
	}
	for _, id := range []route.ModelID{"claude-opus-5-5", "claude-sonnet-5-5", "gemini-4-carbon", "gpt-6-1-sol", "databricks-gpt-5-4"} {
		if !supportsHighEffort(cat, id) {
			t.Errorf("supportsHighEffort(%q) = false, want true", id)
		}
	}
	for _, id := range []route.ModelID{"claude-sonnet-5", "gpt-oss-20b", "gemma-3-12b", "llama-4-maverick", "gemini-3-image"} {
		if supportsHighEffort(cat, id) {
			t.Errorf("supportsHighEffort(%q) = true, want false", id)
		}
	}
	ctx := context.Background()
	if got := defaultLaunchEffort(ctx, launchFlags{effort: route.EffortLow}, "claude-opus-5-5"); got != route.EffortLow {
		t.Fatalf("explicit --effort low got %q, want low", got)
	}
	if got := defaultOwnLoginEffort(ctx, route.AgentCodex, launchFlags{}); got != route.EffortHigh {
		t.Fatalf("own-login codex effort = %q, want high", got)
	}
	if got := defaultOwnLoginEffort(ctx, route.AgentOpencode, launchFlags{}); got != "" {
		t.Fatalf("own-login opencode effort = %q, want empty", got)
	}
	if got := defaultOwnLoginEffort(ctx, route.AgentCopilot, launchFlags{model: "gpt-oss-20b"}); got != "" {
		t.Fatalf("own-login non-reasoning effort = %q, want empty", got)
	}
}
