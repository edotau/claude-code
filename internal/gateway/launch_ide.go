package gateway

import (
	"context"
	"errors"
	"fmt"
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
	if countTrue(lf.ide, lf.vscode, lf.desktop) > 1 {
		return errors.New("--ide, --vscode and --desktop exclude each other")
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

func checkLaunchGUI(agent route.AgentID, lf launchFlags) error {
	if lf.ide && agent != route.AgentGemini {
		return errors.New("--ide is supported only on claude-code gemini / agy")
	}
	if lf.vscode && agent != route.AgentGemini {
		return errors.New("--vscode is supported only on claude-code gemini / agy")
	}
	if lf.desktop && agent != route.AgentGemini {
		return errors.New("--desktop is supported only on claude-code databricks or claude-code gemini / agy")
	}
	return nil
}

func launchBinPath(agent route.AgentID, lf launchFlags) (string, error) {
	if gui := lf.guiKind(); gui != "" && agent == route.AgentGemini {
		if gui == "vscode" {
			return vscodeGUIBinPath()
		}
		return geminiGUIBinPath(gui)
	}
	return vendorBinPath(agent, lf.nativeBin)
}

func execLaunchPlan(ctx context.Context, name string, target launch.Target, plan launch.Plan, streams verb.IO) int {
	switch target.GUI {
	case "vscode":
		return runGeminiVSCodeSession(ctx, name, target.Routed(), plan, streams)
	case "ide", "desktop":
		return runGeminiGUISession(ctx, name, target.GUI, plan, streams)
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

// runGeminiGUISession supervises a one-time Antigravity IDE/Desktop launch so the PID-bound proxy token stays live
// until the window closes and no persistent settings or existing running windows are touched.
func runGeminiGUISession(ctx context.Context, verbName, gui string, plan launch.Plan, streams verb.IO) int {
	args := append([]string(nil), plan.Argv[1:]...)
	if !hasArgPrefix(args, "--user-data-dir") && electronLocked(defaultGeminiGUIDataDir(gui)) {
		tmpDir, extra, err := prepareIsolatedGUIDir(gui, defaultGeminiGUIDataDir(gui))
		if err != nil {
			return verb.FailRuntime(streams, verbName, fmt.Errorf("prepare isolated GUI dir: %w", err))
		}
		defer func() { _ = os.RemoveAll(tmpDir) }()
		args = append(extra, args...)
		fmt.Fprintln(streams.Err, "note: Antigravity is already running; opening an isolated one-time gateway window alongside it")
		if err := copySignIn(gui, defaultGeminiGUIDataDir(gui), tmpDir); err != nil {
			fmt.Fprintf(streams.Err, "note: sign-in not copied (%v); sign in once in the new window\n", err)
		}
	}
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
	err := cmd.Run()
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

// runLaunchOrDetach hands --ide/--desktop to a detached `<verb> --foreground` child so the terminal comes back;
// the child mints its own PID-bound token and supervises the window, so the session outlives this process.
func runLaunchOrDetach(ctx context.Context, name string, agent route.AgentID, lf launchFlags, args []string,
	streams verb.IO) int {
	gui := lf.guiKind()
	if agent != route.AgentGemini || lf.foreground || lf.dryRun || (gui != "ide" && gui != "desktop") {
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
			if out := detachedLogTail(logPath, offset); strings.Contains(out, "one-time session") {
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
