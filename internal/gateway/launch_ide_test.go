package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/dispatch/launch"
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
	lf4, _, err := parseLaunchArgs([]string{"--ghostty", "--ai-gateway"})
	if err != nil || !lf4.ghostty || lf4.guiKind() != "ghostty" || lf4.provider != route.ProviderAIGateway {
		t.Fatalf("parse --ghostty --ai-gateway = (%+v, err=%v)", lf4, err)
	}
	for _, bad := range [][]string{
		{"--ide", "--desktop"}, {"--vscode", "--ide"}, {"--vscode", "--desktop"},
		{"--ghostty", "--ide"}, {"--ghostty", "--desktop"}, {"--ghostty", "--vscode"},
		{"--ai-gateway", "--databricks"}, {"--ai-gateway", "--provider", "anthropic"}, {"--databricks", "--provider", "ai-gateway"},
	} {
		if _, _, err := parseLaunchArgs(bad); err == nil {
			t.Errorf("parseLaunchArgs(%v) succeeded, want conflict error", bad)
		}
	}
	for _, lf := range []launchFlags{{ide: true}, {vscode: true}, {ghostty: true}} {
		if err := checkLaunchGUI(route.AgentClaude, lf); err == nil {
			t.Fatalf("checkLaunchGUI(claude, %+v) succeeded, want error", lf)
		}
		if err := checkLaunchGUI(route.AgentGemini, lf); err != nil {
			t.Fatalf("checkLaunchGUI(gemini, %+v) = %v, want nil", lf, err)
		}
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
		Settings map[string]any `json:"settings"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc.Folders) != 1 || doc.Folders[0].Path != "/tmp/myrepo" ||
		doc.Settings["antigravity.serverUrl"] != "http://127.0.0.1:43210" {
		t.Fatalf("workspace JSON = %s, err=%v", raw, err)
	}
	colors, _ := doc.Settings["workbench.colorCustomizations"].(map[string]any)
	if doc.Settings["terminal.external.osxExec"] != "Ghostty.app" ||
		doc.Settings["terminal.integrated.defaultProfile.osx"] != "bash" ||
		doc.Settings["terminal.integrated.shellIntegration.enabled"] != false ||
		colors["terminal.background"] != "#300a24" {
		t.Fatalf("workspace terminal settings mismatch: %s", raw)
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
		Agent: route.AgentGemini, Provider: route.ProviderAIGateway, Profile: "dev",
		Model: "gemini-4-carbon", Served: "system.ai.gemini-4-carbon", Wire: route.WireGemini, ViaProxy: true,
	}
	got := launchModelList(context.Background(), r, []route.ProfileID{"dev"})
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

type desktopTestFixture struct {
	projectsDir string
	repoDir     string
	subDir      string
}

func writeTestProjectJSON(t *testing.T, dir, name string, doc map[string]any) {
	t.Helper()
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func setupDesktopProjectsFixture(t *testing.T) desktopTestFixture {
	t.Helper()
	root := t.TempDir()
	projectsDir := filepath.Join(root, "projects")
	repoDir, subDir := filepath.Join(root, "repo"), filepath.Join(root, "repo", "internal", "gateway")
	otherDir, emptyEnvDir, liveEnvDir := filepath.Join(root, "other"), filepath.Join(root, "wt-empty"), filepath.Join(root, "wt-live")
	for _, d := range []string{projectsDir, subDir, filepath.Join(repoDir, ".git"), filepath.Join(otherDir, ".git"), emptyEnvDir, liveEnvDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(liveEnvDir, ".git"), []byte("gitdir: ../other/.git\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	toURI := func(p string) string { return (&url.URL{Scheme: "file", Path: filepath.ToSlash(p)}).String() }
	envDoc := func(id, dir string) map[string]any {
		return map[string]any{"id": id, "resources": map[string]any{"resources": []any{map[string]any{"folderUri": toURI(dir)}}}}
	}
	writeTestProjectJSON(t, projectsDir, "proj-claude.json", map[string]any{
		"id":               "proj-claude",
		"projectResources": map[string]any{"resources": []any{map[string]any{"gitFolder": map[string]any{"folderUri": toURI(repoDir)}}}},
		"environments":     map[string]any{"environments": []any{envDoc("env-dead-missing", filepath.Join(root, "missing")), envDoc("env-dead-empty", emptyEnvDir)}},
	})
	writeTestProjectJSON(t, projectsDir, "proj-other.json", map[string]any{
		"id":               "proj-other",
		"projectResources": map[string]any{"resources": []any{map[string]any{"gitFolder": map[string]any{"folderUri": toURI(otherDir)}}}},
		"environments":     map[string]any{"environments": []any{envDoc("env-live", liveEnvDir)}},
	})
	writeTestProjectJSON(t, projectsDir, "default-cli-project.json", map[string]any{
		"id": "default-cli-project",
		"projectResources": map[string]any{"resources": []any{
			map[string]any{"gitFolder": map[string]any{"folderUri": toURI(repoDir)}},
			map[string]any{"folderUri": toURI(otherDir)},
		}},
	})
	writeTestProjectJSON(t, projectsDir, "sidecar.json", map[string]any{
		"id":               "proj-sidecar",
		"sidecar":          map[string]any{"sidecarId": "swarm/swarm_board"},
		"projectResources": map[string]any{"resources": []any{map[string]any{"folderUri": toURI(repoDir)}}},
	})
	return desktopTestFixture{projectsDir: projectsDir, repoDir: canonicalDesktopPath(repoDir), subDir: canonicalDesktopPath(subDir)}
}

func TestScanGeminiProjects(t *testing.T) {
	fx := setupDesktopProjectsFixture(t)
	id, live := scanGeminiProjects(fx.projectsDir, fx.repoDir)
	if id != "proj-claude" {
		t.Fatalf("scanGeminiProjects(repoDir) id = %q, want proj-claude", id)
	}
	if !live["env-live"] || live["env-dead-missing"] || live["env-dead-empty"] {
		t.Fatalf("liveEnvs = %+v, want only env-live", live)
	}
	subID, _ := scanGeminiProjects(fx.projectsDir, fx.subDir)
	if subID != "proj-claude" {
		t.Fatalf("scanGeminiProjects(subDir) id = %q, want proj-claude", subID)
	}
	if got := desktopTargetFolder([]string{"--flag=1", fx.repoDir}); got != fx.repoDir {
		t.Fatalf("desktopTargetFolder = %q, want %q", got, fx.repoDir)
	}
}

func TestSeedDesktopAppStorage(t *testing.T) {
	fx := setupDesktopProjectsFixture(t)
	emptyDataDir := t.TempDir()
	if err := seedDesktopAppStorage(emptyDataDir, fx.projectsDir, fx.repoDir); err != nil {
		t.Fatalf("seedDesktopAppStorage(missing file) = %v, want nil", err)
	}
	dataDir := t.TempDir()
	storagePath := filepath.Join(dataDir, "app_storage.json")
	initial := map[string]string{
		"theme-preset-dark":                  "Monokai",
		"new-convo-last-selected-project":    "default-cli-project",
		"new-convo-magic-workspace-selected": "true",
		"new-convo-selected-environments":    `{"proj-claude":{"type":"environment","id":"env-dead-empty"},"proj-dead":{"type":"environment","id":"env-dead-missing"},"proj-other":{"type":"environment","id":"env-live"}}`,
	}
	raw, _ := json.MarshalIndent(initial, "", "  ")
	if err := os.WriteFile(storagePath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := seedDesktopAppStorage(dataDir, fx.projectsDir, fx.subDir); err != nil {
		t.Fatalf("seedDesktopAppStorage: %v", err)
	}
	var got map[string]string
	out, err := os.ReadFile(storagePath)
	if err != nil || json.Unmarshal(out, &got) != nil {
		t.Fatalf("read seeded app_storage.json: err=%v raw=%s", err, out)
	}
	if got["new-convo-last-selected-project"] != "proj-claude" || got["new-convo-magic-workspace-selected"] != "false" || got["theme-preset-dark"] != "Monokai" {
		t.Fatalf("seeded top-level fields = %+v", got)
	}
	var sel map[string]map[string]string
	if err := json.Unmarshal([]byte(got["new-convo-selected-environments"]), &sel); err != nil {
		t.Fatalf("unmarshal selected environments: %v", err)
	}
	if sel["proj-claude"]["type"] != "sot" || sel["proj-dead"]["type"] != "sot" || sel["proj-other"]["id"] != "env-live" {
		t.Fatalf("selected environments = %+v", sel)
	}
	if err := seedDesktopAppStorage(dataDir, fx.projectsDir, fx.subDir); err != nil {
		t.Fatalf("second seedDesktopAppStorage: %v", err)
	}
}

func TestGeminiShellSetupAndGhosttyArgs(t *testing.T) {
	bashBin := resolveAgyBash()
	if bashBin == "" {
		t.Skip("no bash binary on this platform")
	}
	envPath, rcPath, err := ensureAgyBashScripts(t.TempDir())
	if err != nil {
		t.Fatalf("ensureAgyBashScripts: %v", err)
	}
	cmd := exec.Command(bashBin, "-c", `echo "$AGY_BASH_ENV_LOADED"`)
	cmd.Env = []string{"HOME=" + t.TempDir(), "PATH=/usr/bin:/bin", "BASH_ENV=" + envPath}
	out, err := cmd.Output()
	if err != nil || strings.TrimSpace(string(out)) != "1" {
		t.Fatalf("BASH_ENV check = (%q, err=%v), want 1", out, err)
	}
	gt := launch.Target{Agent: route.AgentGemini}
	geminiLaunchSetup(&gt, []string{"SHELL=/bin/zsh"}, true)
	if lookupEnvValue(gt.CapEnv, "SHELL") != bashBin || lookupEnvValue(gt.CapEnv, "BASH_ENV") == "" {
		t.Fatalf("geminiLaunchSetup(gemini) CapEnv = %v", gt.CapEnv)
	}
	gtCustom := launch.Target{Agent: route.AgentGemini}
	geminiLaunchSetup(&gtCustom, []string{"SHELL=/bin/zsh", "BASH_ENV=/custom.sh"}, true)
	if lookupEnvValue(gtCustom.CapEnv, "BASH_ENV") != "" {
		t.Fatalf("geminiLaunchSetup overrode caller BASH_ENV: %v", gtCustom.CapEnv)
	}
	ct := launch.Target{Agent: route.AgentClaude}
	geminiLaunchSetup(&ct, []string{"SHELL=/bin/zsh"}, true)
	if len(ct.CapEnv) != 0 {
		t.Fatalf("geminiLaunchSetup touched non-gemini agent: %v", ct.CapEnv)
	}
	stripped := stripGhosttyFlag([]string{"--ghostty", "--databricks", "--ghostty=true", "--", "--ghostty"})
	if !slices.Equal(stripped, []string{"--databricks", "--", "--ghostty"}) {
		t.Fatalf("stripGhosttyFlag = %v", stripped)
	}
	openArgs := ghosttyOpenArgs("/Applications/Ghostty.app", "/tmp/work", bashBin, rcPath, "exec 'claude-code' 'gemini'")
	if !slices.Contains(openArgs, "--window-save-state=never") || !slices.Contains(openArgs, "--working-directory=/tmp/work") {
		t.Fatalf("ghosttyOpenArgs = %v", openArgs)
	}
}
