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
	"github.com/edotau/claude-code/internal/provider/registry"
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
	for _, lf := range []launchFlags{{desktop: true}, {ide: true}, {vscode: true}} {
		for _, ag := range []route.AgentID{route.AgentClaude, route.AgentGemini, route.AgentCodex} {
			if err := checkLaunchGUI(ag, lf); err != nil {
				t.Fatalf("checkLaunchGUI(%s, %+v) = %v, want nil", ag, lf, err)
			}
		}
		for _, ag := range []route.AgentID{route.AgentCopilot, route.AgentOpencode} {
			if err := checkLaunchGUI(ag, lf); err == nil {
				t.Fatalf("checkLaunchGUI(%s, %+v) succeeded, want error", ag, lf)
			}
		}
	}
	if err := checkLaunchGUI(route.AgentClaude, launchFlags{ghostty: true}); err == nil {
		t.Fatalf("checkLaunchGUI(claude, ghostty) succeeded, want error")
	}
	if err := checkLaunchGUI(route.AgentGemini, launchFlags{ghostty: true}); err != nil {
		t.Fatalf("checkLaunchGUI(gemini, ghostty) = %v, want nil", err)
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
	if lookupEnvValue(ct.CapEnv, "SHELL") != bashBin ||
		lookupEnvValue(ct.CapEnv, "CLAUDE_CODE_SHELL") != bashBin ||
		lookupEnvValue(ct.CapEnv, "BASH_ENV") == "" {
		t.Fatalf("geminiLaunchSetup(claude) CapEnv = %v, want SHELL, CLAUDE_CODE_SHELL, and BASH_ENV", ct.CapEnv)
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

func TestCodexGUIFlagsAndDatabricksShorthand(t *testing.T) {
	for _, lf := range []launchFlags{{desktop: true}, {ide: true}, {vscode: true}, {ghostty: true}} {
		if err := checkLaunchGUI(route.AgentCodex, lf); err != nil {
			t.Fatalf("checkLaunchGUI(codex, %+v) = %v, want nil", lf, err)
		}
		if err := checkLaunchGUI(route.AgentOpencode, lf); err == nil {
			t.Fatalf("checkLaunchGUI(opencode, %+v) succeeded, want error", lf)
		}
	}
	lf, _, err := parseLaunchArgs([]string{"--databricks", "dev", "--desktop"})
	if err != nil || lf.provider != route.ProviderDatabricks || lf.profile != "dev" || !lf.desktop || len(lf.rest) != 0 {
		t.Fatalf("parse --databricks dev --desktop = (%+v, err=%v)", lf, err)
	}
	lfEq, _, err := parseLaunchArgs([]string{"--databricks=qa", "--vscode"})
	if err != nil || lfEq.provider != route.ProviderDatabricks || lfEq.profile != "qa" || !lfEq.vscode {
		t.Fatalf("parse --databricks=qa --vscode = (%+v, err=%v)", lfEq, err)
	}
	lfP, _, err := parseLaunchArgs([]string{"--databricks", "-p", "dev", "--ide"})
	if err != nil || lfP.provider != route.ProviderDatabricks || lfP.profile != "dev" || !lfP.ide {
		t.Fatalf("parse --databricks -p dev --ide = (%+v, err=%v)", lfP, err)
	}
	known := func(p route.ProviderID, prof route.ProfileID) bool {
		return p == route.ProviderDatabricks && prof == "dev"
	}
	lfBare, _, err := parseLaunchArgsWith([]string{"--databricks", "dev"}, known)
	if err != nil || lfBare.provider != route.ProviderDatabricks || lfBare.profile != "dev" || len(lfBare.rest) != 0 {
		t.Fatalf("parse --databricks dev (known) = (%+v, err=%v)", lfBare, err)
	}
	lfPath, _, err := parseLaunchArgsWith([]string{"--databricks", "/tmp/work"}, known)
	if err != nil || lfPath.profile != "" || !slices.Equal(lfPath.rest, []string{"/tmp/work"}) {
		t.Fatalf("parse --databricks /tmp/work = (%+v, err=%v)", lfPath, err)
	}
	lfPrompt, _, err := parseLaunchArgsWith([]string{"--databricks", "fix bug"}, known)
	if err != nil || lfPrompt.profile != "" || !slices.Equal(lfPrompt.rest, []string{"fix bug"}) {
		t.Fatalf("parse --databricks prompt = (%+v, err=%v)", lfPrompt, err)
	}
}

func TestCodexDesktopBundle(t *testing.T) {
	root := t.TempDir()
	codexApp := filepath.Join(root, "CodexChatGPT.app")
	otherApp := filepath.Join(root, "ConsumerChatGPT.app")
	for _, d := range []string{filepath.Join(codexApp, "Contents"), filepath.Join(otherApp, "Contents")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(codexApp, "Contents", "Info.plist"), []byte("<string>com.openai.codex</string>"), 0o600)
	_ = os.WriteFile(filepath.Join(otherApp, "Contents", "Info.plist"), []byte("<string>com.openai.chat</string>"), 0o600)
	if !isCodexDesktopBundle(codexApp) || isCodexDesktopBundle(otherApp) {
		t.Fatalf("isCodexDesktopBundle mismatch: codex=%v other=%v", isCodexDesktopBundle(codexApp), isCodexDesktopBundle(otherApp))
	}
}

func TestCodexGUIHome(t *testing.T) {
	srcHome := filepath.Join(t.TempDir(), "src-codex")
	_ = os.MkdirAll(filepath.Join(srcHome, "skills"), 0o755)
	_ = os.WriteFile(filepath.Join(srcHome, "AGENTS.md"), []byte("# agents\n"), 0o600)
	_ = os.WriteFile(filepath.Join(srcHome, ".codex-global-state.json"), []byte(`{"desktop-first-seen-at-ms":1}`), 0o600)
	origCfg := "profile = \"old\"\n# keep\n[tui]\nanimations = false\n"
	_ = os.WriteFile(filepath.Join(srcHome, "config.toml"), []byte(origCfg), 0o600)
	t.Setenv("CODEX_HOME", srcHome)

	target := launch.Target{
		Agent: route.AgentCodex, GUI: "desktop", CodexCatalog: "/tmp/cat.json",
		Route: route.Resolved{
			Agent: route.AgentCodex, Provider: route.ProviderDatabricks, Profile: "dev",
			Model: "gpt-6-1-sol", Wire: route.WireResponses, Effort: route.EffortHigh, ViaProxy: true,
		},
	}
	tmpHome, cleanup, err := prepareCodexGUIHome(target, launch.Access{BaseURL: "http://127.0.0.1:18765/p/dev", Token: "cct_x"}, []string{"SCAN_GATE=auto"})
	if err != nil {
		t.Fatalf("prepareCodexGUIHome: %v", err)
	}
	defer cleanup()
	raw, err := os.ReadFile(filepath.Join(tmpHome, "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, want := range []string{
		`model_provider = "claude-code"`, `model = "gpt-6-1-sol"`, `model_reasoning_effort = "high"`,
		`model_catalog_json = "/tmp/cat.json"`, `base_url = "http://127.0.0.1:18765/p/dev/v1"`,
		`stream_idle_timeout_ms = 240000`, `OPENAI_API_KEY = "exclude"`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("isolated config.toml missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, `profile = "old"`) {
		t.Fatalf("stale profile key not stripped:\n%s", text)
	}
	if srcAfter, _ := os.ReadFile(filepath.Join(srcHome, "config.toml")); string(srcAfter) != origCfg {
		t.Fatalf("source config.toml was mutated")
	}
	if _, err := os.Lstat(filepath.Join(tmpHome, "AGENTS.md")); err != nil {
		t.Fatalf("AGENTS.md not linked: %v", err)
	}
	if _, err := os.Stat(filepath.Join(tmpHome, ".codex-global-state.json")); err != nil {
		t.Fatalf(".codex-global-state.json not copied: %v", err)
	}
}

func TestCodexIDEExtensionsAndUserDir(t *testing.T) {
	root := t.TempDir()
	primaryExt := filepath.Join(root, "agy-ext")
	donorExt := filepath.Join(root, "vscode-ext")
	_ = os.MkdirAll(filepath.Join(primaryExt, "golang.go-1.0.0"), 0o755)
	_ = os.MkdirAll(filepath.Join(donorExt, "openai.chatgpt-26.1209.0-darwin-arm64"), 0o755)
	_ = os.WriteFile(filepath.Join(primaryExt, "extensions.json"), []byte(`[{"identifier":{"id":"golang.go"}}]`), 0o600)
	_ = os.WriteFile(filepath.Join(donorExt, "extensions.json"),
		[]byte(`[{"identifier":{"id":"openai.chatgpt"},"relativeLocation":"openai.chatgpt-26.1209.0-darwin-arm64"}]`), 0o600)

	// Direct reuse when primary already contains openai.chatgpt.
	gotDirect, err := ensureCodexIDEExtensions(t.TempDir(), donorExt, []string{primaryExt})
	if err != nil || gotDirect != donorExt {
		t.Fatalf("direct ensureCodexIDEExtensions = (%q, %v), want %q", gotDirect, err, donorExt)
	}
	// Merged directory when bridging from donor into primary IDE.
	merged, err := ensureCodexIDEExtensions(t.TempDir(), primaryExt, []string{donorExt})
	if err != nil {
		t.Fatalf("merged ensureCodexIDEExtensions: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(merged, "openai.chatgpt-26.1209.0-darwin-arm64")); err != nil {
		t.Fatalf("merged dir missing codex extension link: %v", err)
	}
	manifest, err := os.ReadFile(filepath.Join(merged, "extensions.json"))
	if err != nil || !strings.Contains(string(manifest), `"openai.chatgpt"`) || !strings.Contains(string(manifest), `"golang.go"`) {
		t.Fatalf("merged extensions.json mismatch: err=%v body=%s", err, manifest)
	}
	// User dir splices chatgpt.openOnStartup while keeping existing settings.
	srcData := filepath.Join(root, "Code")
	_ = os.MkdirAll(filepath.Join(srcData, "User"), 0o755)
	_ = os.WriteFile(filepath.Join(srcData, "User", "settings.json"), []byte("{\n  // keep\n  \"editor.fontSize\": 13\n}\n"), 0o600)
	outData, err := prepareCodexIDEUserDir(t.TempDir(), srcData)
	if err != nil {
		t.Fatalf("prepareCodexIDEUserDir: %v", err)
	}
	settingsRaw, err := os.ReadFile(filepath.Join(outData, "User", "settings.json"))
	if err != nil || !strings.Contains(string(settingsRaw), `"chatgpt.openOnStartup": true`) || !strings.Contains(string(settingsRaw), `"editor.fontSize": 13`) {
		t.Fatalf("prepared settings.json mismatch: err=%v body=%s", err, settingsRaw)
	}
}

func TestDatabricksConsolidatedServingAndGatewayModelLists(t *testing.T) {
	cArgon := testReachCheck("qa", reach.GroupServing, "gemini-4-argon", "databricks-gemini-4-argon")
	cArgon.Wire = route.WireGemini
	cFlashGW := testReachCheck("dev", reach.GroupGateway, "gemini-3-7-flash", "system.ai.gemini-3-7-flash")
	cFlashGW.Wire = route.WireGemini
	cSol := testReachCheck("prod", reach.GroupServing, "gpt-6-1-sol", "databricks-gpt-6-1-sol")
	cSol.Wire = route.WireResponses
	cMiniGW := testReachCheck("dev", reach.GroupGateway, "gpt-5-mini", "system.ai.gpt-5-mini")
	cMiniGW.Wire = route.WireResponses
	cOpus := testReachCheck("qa", reach.GroupServing, "claude-opus-5-5", "databricks-claude-opus-5-5")
	cFableGW := testReachCheck("dev", reach.GroupGateway, "claude-fable-5-2-pre-efs-zdr", "system.ai.claude-fable-5-2-pre-efs-zdr")
	seedTestReachDB(t, cArgon, cFlashGW, cSol, cMiniGW, cOpus, cFableGW)

	profiles := []route.ProfileID{"dev", "qa", "prod"}
	gemList := launchModelList(context.Background(), route.Resolved{
		Agent: route.AgentGemini, Provider: route.ProviderDatabricks, Profile: "qa",
		Model: "gemini-4-argon", Wire: route.WireGemini, ViaProxy: true,
	}, profiles)
	if !slices.Contains(gemList, "gemini-3-7-flash") {
		t.Fatalf("launchModelList(databricks) = %v, want gateway gemini-3-7-flash included", gemList)
	}
	rows, err := verifiedRows(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	codexModels, err := verifiedFamilyModels(rows.checks, route.ProviderDatabricks, "", route.AgentCodex, profiles, route.WireResponses)
	if err != nil || !slices.ContainsFunc(codexModels, func(m verifiedModel) bool { return m.id == "gpt-5-mini" }) ||
		!slices.ContainsFunc(codexModels, func(m verifiedModel) bool { return m.id == "gpt-6-1-sol" }) {
		t.Fatalf("verifiedFamilyModels(databricks) = (%+v, err=%v), want both serving and gateway GPT models", codexModels, err)
	}
	cat, _ := LoadModelCatalog(nil)
	prov := registry.ProviderSpec{ID: route.ProviderDatabricks}
	deskModels, err := desktopClaudeModelsForProfiles(prov, []registry.ProfileSpec{
		{ID: "dev", Provider: route.ProviderDatabricks},
		{ID: "qa", Provider: route.ProviderDatabricks},
		{ID: "prod", Provider: route.ProviderDatabricks},
	}, cat)
	if err != nil || len(deskModels) < 2 {
		t.Fatalf("desktopClaudeModelsForProfiles = (%+v, err=%v), want serving + gateway Claude union", deskModels, err)
	}
}

func TestDesktopTokenScope(t *testing.T) {
	for _, id := range []string{"dev", "qa", "prod", "databricks"} {
		ids, err := clientTokenProfiles(nil, id)
		if err != nil || !slices.Equal(ids, []route.ProfileID{route.ProfileID(id)}) {
			t.Fatalf("profile %q resolved to %v, %v", id, ids, err)
		}
	}
}

func TestClaudeDesktopWorkspaceSelection(t *testing.T) {
	for _, id := range []route.ProfileID{"", "dev", "qa", "prod"} {
		want := id
		if id == "" {
			want = "default"
		}
		flags := launchFlags{provider: route.ProviderDatabricks, desktop: true, profile: id}
		got, routed, err := launchSelects(t.Context(), route.AgentClaude, flags)
		if err != nil || !routed || got.profile != want {
			t.Fatalf("profile %q resolved to %q, routed=%v, err=%v", id, got.profile, routed, err)
		}
	}
}
