package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/dispatch/launch"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/verb"
)

// lookVendor skips <config dir>/bin on PATH and prefers the auto-managed ~/.gemini/bin/agy hub binary for agy.
func lookVendor(name string) (string, error) {
	pathFound := lookVendorOnPath(name)
	if name == "agy" {
		if hub := agyManagedHubBin(); hub != "" && (pathFound == "" || isUnderUserHome(pathFound)) {
			return hub, nil
		}
	}
	if pathFound != "" {
		return pathFound, nil
	}
	return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
}

func lookVendorOnPath(name string) string {
	shimDir := filepath.Join(paths.ConfigDir(), "bin")
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if !filepath.IsAbs(dir) || filepath.Clean(dir) == shimDir {
			continue
		}
		path, err := exec.LookPath(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		if real, err := filepath.EvalSymlinks(path); err == nil && filepath.Dir(real) == shimDir {
			continue
		}
		return path
	}
	return ""
}

func agyManagedHubBin() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	p := filepath.Join(home, ".gemini", "bin", "agy")
	if isExecutableFile(p) {
		return p
	}
	return ""
}

func isUnderUserHome(path string) bool {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(home), filepath.Clean(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (lf launchFlags) guiKind() string {
	switch {
	case lf.vscode:
		return "vscode"
	case lf.desktop:
		return "desktop"
	case lf.ghostty:
		return "ghostty"
	case lf.ide:
		// On Linux/WSL without Antigravity IDE installed, --ide launches VS Code with the Antigravity extension.
		if runtime.GOOS == "linux" {
			if _, err := lookVendor("antigravity-ide"); err != nil {
				if _, _, cerr := resolveVSCodeCLI(); cerr == nil {
					return "vscode"
				}
			}
		}
		return "ide"
	}
	return ""
}

func (lf *launchFlags) validateGUIAndProvider() error {
	if countTrue(lf.ide, lf.vscode, lf.desktop, lf.ghostty) > 1 {
		return errors.New("--ide, --vscode, --desktop and --ghostty exclude each other")
	}
	if lf.aiGateway && lf.databricks {
		return errors.New("--ai-gateway and --databricks exclude each other")
	}
	if lf.aiGateway {
		if lf.provider != "" && lf.provider != route.ProviderAIGateway {
			return fmt.Errorf("--ai-gateway conflicts with --provider %s", lf.provider)
		}
		lf.provider = route.ProviderAIGateway
	}
	if lf.databricks {
		if lf.provider != "" && lf.provider != route.ProviderDatabricks {
			return fmt.Errorf("--databricks conflicts with --provider %s", lf.provider)
		}
		lf.provider = route.ProviderDatabricks
	}
	return nil
}

func guiAgentSupported(agent route.AgentID) bool {
	return agent == route.AgentClaude || agent == route.AgentGemini || agent == route.AgentCodex
}

func checkLaunchGUI(agent route.AgentID, lf launchFlags) error {
	if lf.ghostty && agent != route.AgentGemini && agent != route.AgentCodex {
		return errors.New("--ghostty is supported only on claude-code codex or claude-code gemini / agy")
	}
	if gui := lf.guiKind(); (lf.ide || lf.vscode || lf.desktop) && !guiAgentSupported(agent) {
		return fmt.Errorf("--%s is supported only on claude, agy/gemini, and codex", gui)
	}
	return nil
}

func launchBinPath(agent route.AgentID, lf launchFlags) (string, error) {
	gui := lf.guiKind()
	if gui == "" || !guiAgentSupported(agent) {
		return vendorBinPath(agent, lf.nativeBin)
	}
	switch agent {
	case route.AgentCodex:
		return codexGUIBinPath(gui)
	case route.AgentClaude:
		switch gui {
		case "desktop":
			return claudeDesktopBinPath()
		case "vscode":
			return vscodeGUIBinPath()
		case "ide":
			return geminiGUIBinPath("ide")
		}
	case route.AgentGemini:
		switch gui {
		case "vscode":
			return vscodeGUIBinPath()
		case "ghostty":
			return ghosttyGUIBinPath()
		default:
			return geminiGUIBinPath(gui)
		}
	}
	return vendorBinPath(agent, lf.nativeBin)
}

func execLaunchPlan(ctx context.Context, name string, target launch.Target, access launch.Access, plan launch.Plan, streams verb.IO) int {
	if target.Agent == route.AgentCodex && target.GUI != "" {
		return execCodexGUIPlan(ctx, name, target, access, plan, streams)
	}
	switch target.Agent {
	case route.AgentGemini:
		switch target.GUI {
		case "vscode":
			return runGeminiVSCodeSession(ctx, name, target.Routed(), plan, streams)
		case "ide", "desktop":
			return runGeminiGUISession(ctx, name, target.GUI, plan, streams)
		}
	case route.AgentClaude:
		switch target.GUI {
		case "desktop":
			return runClaudeDesktopSession(ctx, name, target, streams)
		case "ide", "vscode":
			return runClaudeEditorSession(ctx, name, target, plan, streams)
		}
	}
	return verb.FailRuntime(streams, name, syscall.Exec(plan.Bin, plan.Argv, plan.Env))
}

// geminiGUIBinPath locates Antigravity IDE (--ide) or Antigravity Desktop (--desktop); a miss keeps the fallback name.
func geminiGUIBinPath(gui string) (string, error) {
	fallback := "antigravity-ide"
	var macCandidates []string
	if gui == "desktop" {
		fallback = "antigravity"
		macCandidates = macAppBinCandidates("Antigravity.app", "Contents/MacOS/Antigravity")
	} else {
		macCandidates = macAppBinCandidates("Antigravity IDE.app", "Contents/MacOS/Electron")
	}
	if runtime.GOOS == "darwin" {
		for _, p := range macCandidates {
			if info, err := os.Stat(p); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
				return p, nil
			}
		}
	}
	path, err := lookVendor(fallback)
	if err != nil {
		return fallback, err
	}
	return path, nil
}

func macAppBinCandidates(appName, relBin string) []string {
	out := []string{filepath.Join("/Applications", appName, relBin)}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		out = append(out, filepath.Join(home, "Applications", appName, relBin))
	}
	return out
}

func ghosttyGUIBinPath() (string, error) {
	if runtime.GOOS == "darwin" {
		apps := []string{"/Applications/Ghostty.app"}
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			apps = append(apps, filepath.Join(home, "Applications", "Ghostty.app"))
		}
		for _, app := range apps {
			if info, err := os.Stat(app); err == nil && info.IsDir() &&
				isExecutableFile(filepath.Join(app, "Contents", "MacOS", "ghostty")) {
				return app, nil
			}
		}
	}
	path, err := lookVendor("ghostty")
	if err != nil {
		return "ghostty", err
	}
	return path, nil
}

func defaultGeminiGUIDataDir(gui string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	name := "Antigravity IDE"
	if gui == "desktop" {
		name = "Antigravity"
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support", name)
	}
	return filepath.Join(home, ".config", name)
}

// electronLocked reports whether an Electron or VS Code instance holds a live lock in dataDir.
func electronLocked(dataDir string) bool {
	if dataDir == "" {
		return false
	}
	if target, err := os.Readlink(filepath.Join(dataDir, "SingletonLock")); err == nil {
		if idx := strings.LastIndexByte(target, '-'); idx >= 0 && idx+1 < len(target) {
			if pid, err := strconv.Atoi(target[idx+1:]); err == nil && pidAlive(pid) {
				return true
			}
		}
	}
	if raw, err := os.ReadFile(filepath.Join(dataDir, "code.lock")); err == nil {
		if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pidAlive(pid) {
			return true
		}
	}
	return false
}

func pidAlive(pid int) bool {
	return proc.PIDAlive(pid)
}

// prepareIsolatedGUIDir creates a temp user-data-dir linking UI prefs so a live window stays untouched.
func prepareIsolatedGUIDir(gui, defaultDir string) (string, []string, error) {
	tmpDir, err := os.MkdirTemp("", "claude-code-agy-"+gui+"-*")
	if err != nil {
		return "", nil, err
	}
	userDir := filepath.Join(tmpDir, "User")
	if err := os.MkdirAll(userDir, 0o700); err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", nil, err
	}
	if defaultDir != "" {
		srcUser := filepath.Join(defaultDir, "User")
		for _, item := range []string{"settings.json", "keybindings.json", "snippets"} {
			src := filepath.Join(srcUser, item)
			if _, err := os.Stat(src); err == nil {
				_ = os.Symlink(src, filepath.Join(userDir, item))
			}
		}
	}
	flags := []string{"--user-data-dir=" + tmpDir}
	if gui == "ide" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			extDir := filepath.Join(home, ".antigravity-ide", "extensions")
			if info, err := os.Stat(extDir); err == nil && info.IsDir() {
				flags = append(flags, "--extensions-dir="+extDir)
			}
		}
		flags = append(flags, "--new-window")
	}
	return tmpDir, flags, nil
}

// signInItems lists the data-dir entries that hold the Google sign-in, so the isolated window starts signed in.
func signInItems(gui string) []string {
	items := []string{"Cookies", "Local Storage"}
	if gui == "desktop" {
		return append(items, "app_storage.json", "credential-user-scope")
	}
	return append(items, filepath.Join("User", "globalStorage", "state.vscdb"), filepath.Join("User", "globalStorage", "storage.json"))
}

// copySignIn snapshots the sign-in into tmpDir; copies, not links, since two live instances sharing one cookie or
// state database can corrupt it. Missing items are skipped; the first copy error is returned.
func copySignIn(gui, defaultDir, tmpDir string) error {
	if defaultDir == "" {
		return nil
	}
	var first error
	for _, item := range signInItems(gui) {
		src, dst := filepath.Join(defaultDir, item), filepath.Join(tmpDir, item)
		info, err := os.Stat(src)
		if err != nil {
			continue
		}
		if err = os.MkdirAll(filepath.Dir(dst), 0o700); err == nil {
			err = copySignInItem(src, dst, info.IsDir())
		}
		if err != nil && first == nil {
			first = fmt.Errorf("%s: %w", item, err)
		}
	}
	return first
}

func copySignInItem(src, dst string, dir bool) error {
	if dir {
		return os.CopyFS(dst, os.DirFS(src))
	}
	raw, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, raw, 0o600)
}

func hasArgPrefix(args []string, prefix string) bool {
	for _, a := range args {
		if a == prefix || strings.HasPrefix(a, prefix+"=") {
			return true
		}
	}
	return false
}

// prepareGeminiGUIDataDir isolates user-data-dir when Electron is locked and seeds Desktop project selection to sot.
func prepareGeminiGUIDataDir(gui string, args []string, streams verb.IO) (func(), []string, error) {
	noop := func() {}
	if hasArgPrefix(args, "--user-data-dir") {
		return noop, args, nil
	}
	defaultDir := defaultGeminiGUIDataDir(gui)
	targetDir := ""
	if gui == "desktop" {
		targetDir = desktopTargetFolder(args)
	}
	if electronLocked(defaultDir) {
		tmpDir, extra, err := prepareIsolatedGUIDir(gui, defaultDir)
		if err != nil {
			return noop, args, fmt.Errorf("prepare isolated GUI dir: %w", err)
		}
		fmt.Fprintln(streams.Err, "note: Antigravity is already running; opening an isolated one-time gateway window alongside it")
		if err := copySignIn(gui, defaultDir, tmpDir); err != nil {
			fmt.Fprintf(streams.Err, "note: sign-in not copied (%v); sign in once in the new window\n", err)
		}
		if gui == "desktop" {
			if err := seedDesktopAppStorage(tmpDir, geminiProjectsDir(), targetDir); err != nil {
				fmt.Fprintf(streams.Err, "note: desktop project state not seeded (%v)\n", err)
			}
		}
		return func() { _ = os.RemoveAll(tmpDir) }, append(extra, args...), nil
	}
	if gui == "desktop" && defaultDir != "" {
		if err := seedDesktopAppStorage(defaultDir, geminiProjectsDir(), targetDir); err != nil {
			fmt.Fprintf(streams.Err, "note: desktop project state not seeded (%v)\n", err)
		}
	}
	return noop, args, nil
}

func geminiProjectsDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".gemini", "config", "projects")
}

func desktopTargetFolder(args []string) string {
	positional := false
	for _, a := range args {
		if !positional && a == "--" {
			positional = true
			continue
		}
		if !positional && strings.HasPrefix(a, "-") {
			continue
		}
		if info, err := os.Stat(a); err == nil && info.IsDir() {
			return canonicalDesktopPath(a)
		}
	}
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}
	return canonicalDesktopPath(cwd)
}

func canonicalDesktopPath(p string) string {
	if p == "" {
		return ""
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return ""
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(real)
	}
	return filepath.Clean(abs)
}

func fileURIToPath(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "file" {
		return ""
	}
	p := u.Path
	if runtime.GOOS == "windows" && len(p) >= 3 && p[0] == '/' && p[2] == ':' {
		p = p[1:]
	}
	return canonicalDesktopPath(filepath.FromSlash(p))
}

type agyProjectDoc struct {
	ID               string              `json:"id"`
	ProjectResources agyResourceList     `json:"projectResources"`
	Environments     agyEnvironmentBlock `json:"environments"`
	Sidecar          json.RawMessage     `json:"sidecar"`
}

type agyResourceList struct {
	Resources []agyResourceEntry `json:"resources"`
}

type agyResourceEntry struct {
	FolderURI string `json:"folderUri"`
	GitFolder *struct {
		FolderURI string `json:"folderUri"`
	} `json:"gitFolder"`
}

type agyEnvironmentBlock struct {
	Environments []agyEnvironmentDoc `json:"environments"`
}

type agyEnvironmentDoc struct {
	ID        string          `json:"id"`
	Resources agyResourceList `json:"resources"`
}

func (r agyResourceEntry) uri() string {
	if r.GitFolder != nil && r.GitFolder.FolderURI != "" {
		return r.GitFolder.FolderURI
	}
	return r.FolderURI
}

func scanGeminiProjects(projectsDir, targetDir string) (string, map[string]bool) {
	live := map[string]bool{}
	if projectsDir == "" {
		return "", live
	}
	entries, err := os.ReadDir(projectsDir)
	if err != nil {
		return "", live
	}
	var bestID string
	bestRank := 0
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(projectsDir, entry.Name()))
		if err != nil {
			continue
		}
		var doc agyProjectDoc
		if json.Unmarshal(raw, &doc) != nil || doc.ID == "" {
			continue
		}
		collectLiveEnvs(doc, live)
		rank := projectMatchRank(doc, targetDir)
		if rank > bestRank || (rank > 0 && rank == bestRank && doc.ID < bestID) {
			bestID, bestRank = doc.ID, rank
		}
	}
	return bestID, live
}

func collectLiveEnvs(doc agyProjectDoc, live map[string]bool) {
	requireGit := projectHasGitFolder(doc.ProjectResources.Resources)
	for _, env := range doc.Environments.Environments {
		if env.ID != "" && envResourcesLive(env.Resources.Resources, requireGit) {
			live[env.ID] = true
		}
	}
}

func projectHasGitFolder(resources []agyResourceEntry) bool {
	for _, r := range resources {
		if r.GitFolder != nil && r.GitFolder.FolderURI != "" {
			return true
		}
	}
	return false
}

// envResourcesLive rejects missing dirs and empty git worktree shells lacking a .git file or directory.
func envResourcesLive(resources []agyResourceEntry, requireGit bool) bool {
	if len(resources) == 0 {
		return false
	}
	for _, r := range resources {
		dir := fileURIToPath(r.uri())
		if dir == "" {
			return false
		}
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			return false
		}
		if requireGit {
			if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
				return false
			}
		}
	}
	return true
}

func projectMatchRank(doc agyProjectDoc, targetDir string) int {
	if targetDir == "" {
		return 0
	}
	if sc := bytes.TrimSpace(doc.Sidecar); len(sc) > 0 && !bytes.Equal(sc, []byte("null")) {
		return 0
	}
	base := 0
	for _, r := range doc.ProjectResources.Resources {
		dir := fileURIToPath(r.uri())
		if dir == "" {
			continue
		}
		if dir == targetDir {
			base = 200
			break
		}
		if base < 100 && isWithinDir(targetDir, dir) {
			base = 100
		}
	}
	if base == 0 {
		return 0
	}
	if len(doc.ProjectResources.Resources) == 1 {
		base += 20
	}
	if doc.ID != "default-cli-project" {
		base += 10
	}
	return base
}

func isWithinDir(target, base string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil || rel == "." || rel == ".." {
		return false
	}
	return !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// seedDesktopAppStorage selects the cwd project's sot checkout and resets stale worktree ids in app_storage.json.
func seedDesktopAppStorage(dataDir, projectsDir, targetDir string) error {
	storagePath := filepath.Join(dataDir, "app_storage.json")
	info, err := os.Stat(storagePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(storagePath)
	if err != nil {
		return err
	}
	var store map[string]json.RawMessage
	if err := json.Unmarshal(raw, &store); err != nil {
		return err
	}
	matchedID, liveEnvs := scanGeminiProjects(projectsDir, targetDir)
	changed, err := updateSelectedEnvs(store, matchedID, liveEnvs)
	if err != nil {
		return err
	}
	if matchedID != "" {
		c1, err := setJSONString(store, "new-convo-last-selected-project", matchedID)
		if err != nil {
			return err
		}
		c2, err := setJSONString(store, "new-convo-magic-workspace-selected", "false")
		if err != nil {
			return err
		}
		changed = changed || c1 || c2
	}
	if !changed {
		return nil
	}
	out, err := json.MarshalIndent(store, "", "  ")
	if err != nil {
		return err
	}
	mode := info.Mode().Perm()
	if mode == 0 {
		mode = 0o600
	}
	return fsx.WriteAtomicNoSync(storagePath, append(out, '\n'), mode)
}

func updateSelectedEnvs(store map[string]json.RawMessage, matchedID string, liveEnvs map[string]bool) (bool, error) {
	sel := map[string]map[string]string{}
	if raw, ok := store["new-convo-selected-environments"]; ok {
		var encoded string
		if json.Unmarshal(raw, &encoded) == nil {
			_ = json.Unmarshal([]byte(encoded), &sel)
		}
	}
	changed := false
	for projID, entry := range sel {
		if entry["type"] == "environment" && !liveEnvs[entry["id"]] {
			sel[projID] = map[string]string{"type": "sot"}
			changed = true
		}
	}
	if matchedID != "" {
		cur := sel[matchedID]
		if len(cur) != 1 || cur["type"] != "sot" {
			sel[matchedID] = map[string]string{"type": "sot"}
			changed = true
		}
	}
	if !changed {
		return false, nil
	}
	selBytes, err := json.Marshal(sel)
	if err != nil {
		return false, err
	}
	return setJSONString(store, "new-convo-selected-environments", string(selBytes))
}

func setJSONString(store map[string]json.RawMessage, key, val string) (bool, error) {
	encoded, err := json.Marshal(val)
	if err != nil {
		return false, err
	}
	if cur, ok := store[key]; ok && bytes.Equal(bytes.TrimSpace(cur), encoded) {
		return false, nil
	}
	store[key] = json.RawMessage(encoded)
	return true, nil
}

// runGeminiGUISession supervises a one-time Antigravity IDE/Desktop launch so the PID-bound proxy token stays live
// until the window closes and no persistent settings or existing running windows are touched.
func runGeminiGUISession(ctx context.Context, verbName, gui string, plan launch.Plan, streams verb.IO) int {
	args := append([]string(nil), plan.Argv[1:]...)
	cleanup, args, err := prepareGeminiGUIDataDir(gui, args, streams)
	if err != nil {
		return verb.FailRuntime(streams, verbName, err)
	}
	defer cleanup()
	if filepath.Base(plan.Bin) == "antigravity-ide" {
		if !hasArgPrefix(args, "--wait") && !hasArgPrefix(args, "-w") {
			args = append([]string{"--wait"}, args...)
		}
		if !hasArgPrefix(args, "--new-window") && !hasArgPrefix(args, "-n") {
			args = append([]string{"--new-window"}, args...)
		}
	}
	sigCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	fmt.Fprintf(streams.Out, "%s — one-time session; close window to return to default sign-in\n", plan.Label)
	cmd := exec.CommandContext(sigCtx, plan.Bin, args...)
	cmd.Env = plan.Env
	cmd.Stderr = streams.Err
	err = cmd.Run()
	fmt.Fprintln(streams.Out, "Session closed; default sign-in restored.")
	if err != nil && sigCtx.Err() == nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		return verb.FailRuntime(streams, verbName, err)
	}
	return verb.ExitOK
}

// guiDetachWait bounds how long the terminal waits for a detached GUI launch to print its route or fail.
const guiDetachWait = 20 * time.Second

func shouldDetachGUI(agent route.AgentID, gui string) bool {
	if !guiAgentSupported(agent) {
		return false
	}
	if gui == "ide" || gui == "desktop" {
		return true
	}
	return gui == "vscode" && agent != route.AgentGemini
}

// runLaunchOrDetach hands GUI sessions to a detached `<verb> --foreground` child so the terminal comes back;
// the child mints its own PID-bound token and supervises the window, so the session outlives this process.
func runLaunchOrDetach(ctx context.Context, name string, agent route.AgentID, lf launchFlags, args []string,
	streams verb.IO) int {
	gui := lf.guiKind()
	if (agent == route.AgentGemini || agent == route.AgentCodex) && gui == "ghostty" && !lf.dryRun {
		return runGhosttyLaunch(ctx, name, agent, lf, args, streams)
	}
	if lf.foreground || lf.dryRun || !shouldDetachGUI(agent, gui) {
		return runLaunch(ctx, name, agent, lf, streams)
	}
	exe, err := os.Executable()
	if err != nil {
		return verb.FailRuntime(streams, name, fmt.Errorf("resolve executable: %w", err))
	}
	logPath := filepath.Join(paths.StateDir(), "launch", name+"-"+gui+".log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		return verb.FailRuntime(streams, name, err)
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return verb.FailRuntime(streams, name, err)
	}
	var offset int64
	if info, err := logFile.Stat(); err == nil {
		offset = info.Size()
	}
	cmd := exec.Command(exe, append([]string{name, "--foreground"}, args...)...)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	proc.PrepareDetached(cmd)
	err = cmd.Start()
	_ = logFile.Close()
	if err != nil {
		return verb.FailRuntime(streams, name, fmt.Errorf("start detached %s launch: %w", gui, err))
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	return reportDetachedGUI(cmd.Process.Pid, logPath, offset, exited, streams)
}

// reportDetachedGUI echoes the child's first output and returns once the session line appears or the child exits.
func reportDetachedGUI(pid int, logPath string, offset int64, exited <-chan error, streams verb.IO) int {
	deadline := time.After(guiDetachWait)
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-exited:
			fmt.Fprint(streams.Err, detachedLogTail(logPath, offset))
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				return exitErr.ExitCode()
			}
			return verb.ExitOK
		case <-deadline:
			fmt.Fprint(streams.Out, detachedLogTail(logPath, offset))
			fmt.Fprintf(streams.Out, "still starting in the background (pid %d); log: %s\n", pid, logPath)
			return verb.ExitOK
		case <-tick.C:
			if out := detachedLogTail(logPath, offset); strings.Contains(out, "one-time") {
				fmt.Fprint(streams.Out, out)
				fmt.Fprintf(streams.Out, "running in the background (pid %d); quit that window to end it; log: %s\n", pid, logPath)
				return verb.ExitOK
			}
		}
	}
}

func detachedLogTail(logPath string, offset int64) string {
	raw, err := os.ReadFile(logPath)
	if err != nil || int64(len(raw)) < offset {
		return ""
	}
	return string(raw[offset:])
}

// runGhosttyLaunch opens a Ghostty window that re-execs claude-code so tokens stay PID-bound and off argv.
func runGhosttyLaunch(ctx context.Context, name string, agent route.AgentID, lf launchFlags, args []string, streams verb.IO) int {
	target := newLaunchTarget(ctx, agent, lf)
	lf = directForVault(lf, streams.Err)
	if err := populateLaunchRoute(ctx, agent, lf, &target); err != nil {
		return verb.FailRuntime(streams, name, err)
	}
	binPath, err := ghosttyGUIBinPath()
	if err != nil {
		return verb.FailRuntime(streams, name, fmt.Errorf("vendor binary %q not found", binPath))
	}
	exe, err := os.Executable()
	if err != nil {
		return verb.FailRuntime(streams, name, fmt.Errorf("resolve executable: %w", err))
	}
	workDir := desktopTargetFolder(lf.rest)
	innerCmd := buildExecShellCmd(exe, name, stripGhosttyFlag(args))
	directArgs, err := ghosttyLaunchArgs(agent, workDir, innerCmd)
	if err != nil {
		return verb.FailRuntime(streams, name, err)
	}
	if runtime.GOOS == "darwin" && strings.HasSuffix(binPath, ".app") {
		cmd := exec.CommandContext(ctx, "open", append([]string{"-na", binPath, "--args"}, directArgs...)...)
		cmd.Stderr = streams.Err
		if err := cmd.Run(); err != nil {
			return verb.FailRuntime(streams, name, fmt.Errorf("open Ghostty: %w", err))
		}
	} else {
		cmd := exec.Command(binPath, directArgs...)
		proc.PrepareDetached(cmd)
		if err := cmd.Start(); err != nil {
			return verb.FailRuntime(streams, name, fmt.Errorf("start Ghostty: %w", err))
		}
	}
	fmt.Fprintf(streams.Out, "%s — opened in Ghostty\n", launch.Label(target))
	return verb.ExitOK
}

func ghosttyLaunchArgs(agent route.AgentID, workDir, innerCmd string) ([]string, error) {
	if agent == route.AgentGemini {
		_, rcPath, err := ensureAgyBashScripts(paths.StateDir())
		if err != nil {
			return nil, fmt.Errorf("prepare antigravity bash loader: %w", err)
		}
		bashBin := resolveAgyBash()
		if bashBin == "" {
			bashBin = "bash"
		}
		return ghosttyDirectArgs(workDir, bashBin, rcPath, innerCmd), nil
	}
	shell, _ := resolveHarnessShell()
	if shell == "" {
		shell = "/bin/sh"
	}
	args := []string{"--window-save-state=never"}
	if workDir != "" {
		args = append(args, "--working-directory="+workDir)
	}
	return append(args, "-e", shell, "-lc", innerCmd), nil
}

func stripGhosttyFlag(args []string) []string {
	out := make([]string, 0, len(args))
	passthrough := false
	for _, a := range args {
		if !passthrough && a == "--" {
			passthrough = true
			out = append(out, a)
			continue
		}
		if !passthrough {
			flagName, _, _ := strings.Cut(a, "=")
			if flagName == "--ghostty" {
				continue
			}
		}
		out = append(out, a)
	}
	return out
}

func buildExecShellCmd(exe, verbName string, args []string) string {
	parts := make([]string, 0, len(args)+3)
	parts = append(parts, "exec", shellSingleQuote(exe), shellSingleQuote(verbName))
	for _, a := range args {
		parts = append(parts, shellSingleQuote(a))
	}
	return strings.Join(parts, " ")
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func ghosttyDirectArgs(workDir, bashBin, rcPath, innerCmd string) []string {
	args := []string{"--window-save-state=never"}
	if workDir != "" {
		args = append(args, "--working-directory="+workDir)
	}
	return append(args, "-e", bashBin, "--rcfile", rcPath, "-ic", innerCmd)
}

func ghosttyOpenArgs(appPath, workDir, bashBin, rcPath, innerCmd string) []string {
	return append([]string{"-na", appPath, "--args"}, ghosttyDirectArgs(workDir, bashBin, rcPath, innerCmd)...)
}
