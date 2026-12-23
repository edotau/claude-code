package gateway

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/dispatch/launch"
	"github.com/edotau/claude-code/internal/tools/vendorcfg"
	"github.com/edotau/claude-code/internal/tools/vendorcfg/desktop"
	"github.com/edotau/claude-code/internal/verb"
)

func claudeDesktopBinPath() (string, error) {
	if runtime.GOOS == "darwin" {
		dirs := []string{"/Applications/Claude.app"}
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			dirs = append(dirs, filepath.Join(home, "Applications", "Claude.app"))
		}
		for _, app := range dirs {
			if info, err := os.Stat(app); err == nil && info.IsDir() {
				return app, nil
			}
		}
		return "Claude", &exec.Error{Name: "Claude.app", Err: exec.ErrNotFound}
	}
	return "Claude", &exec.Error{Name: "Claude", Err: exec.ErrNotFound}
}

// runClaudeDesktopSession opens Claude Desktop on native 1P login or a reversible 3P proxy profile session.
func runClaudeDesktopSession(ctx context.Context, verbName string, target launch.Target, streams verb.IO) int {
	sigCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	native1P := !target.Routed() || (target.Route.Provider == route.ProviderAnthropic && !target.Route.ViaProxy)
	if native1P {
		return openClaudeNativeDesktop(sigCtx, verbName, target, streams)
	}
	deskProfile := string(target.Route.Profile)
	if deskProfile == "" || (len(target.Cells) > 0 && !slices.Contains(cellProfiles(target.Cells), target.Route.Profile)) {
		return verb.FailRuntime(streams, verbName, fmt.Errorf("desktop profile %q is outside the launch scope", deskProfile))
	}
	opts, err := buildDesktopGatewayOptions(ctx, target.Route.Provider, deskProfile, "", false)
	if err != nil {
		return verb.FailRuntime(streams, verbName, err)
	}
	fmt.Fprintf(streams.Out, "%s — one-time session; close Claude Desktop to return to default sign-in\n", launch.Label(target))
	if err := desktop.RunSession(sigCtx, opts, streams.Out); err != nil {
		return verb.FailRuntime(streams, verbName, err)
	}
	return verb.ExitOK
}

func openClaudeNativeDesktop(ctx context.Context, verbName string, target launch.Target, streams verb.IO) int {
	if runtime.GOOS != "darwin" {
		return verb.FailRuntime(streams, verbName, fmt.Errorf("launching Claude Desktop is unsupported on %s", runtime.GOOS))
	}
	root, err := desktop.GatewayRoot()
	if err != nil {
		return verb.FailRuntime(streams, verbName, fmt.Errorf("locate Claude Desktop sign-in: %w", err))
	}
	if active, _, _ := desktop.ThirdPartyStatus(root); active {
		if err := desktop.ConfigureGateway(desktop.GatewayOptions{Root: root, Revert: true}, io.Discard); err != nil {
			return verb.FailRuntime(streams, verbName, fmt.Errorf("restore Claude Desktop native sign-in: %w", err))
		}
	}
	cmd := exec.CommandContext(ctx, "open", "-a", target.Bin)
	cmd.Stderr = streams.Err
	if err := cmd.Run(); err != nil {
		return verb.FailRuntime(streams, verbName, fmt.Errorf("open Claude Desktop: %w", err))
	}
	fmt.Fprintf(streams.Out, "%s — one-time session; opened Claude Desktop on native sign-in\n", launch.Label(target))
	return verb.ExitOK
}

// runClaudeEditorSession opens an isolated VS Code or Antigravity IDE window with Claude Code wired to target's route.
func runClaudeEditorSession(ctx context.Context, verbName string, target launch.Target, plan launch.Plan, streams verb.IO) int {
	nativeClaude, err := lookVendor("claude")
	if err != nil {
		return verb.FailRuntime(streams, verbName, fmt.Errorf("native claude binary not found: %w", err))
	}
	tmpDir, err := prepareIsolatedEditorDir("claude", target.GUI)
	if err != nil {
		return verb.FailRuntime(streams, verbName, err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	wrapperPath, err := writeClaudeProcessWrapper(tmpDir, nativeClaude)
	if err != nil {
		return verb.FailRuntime(streams, verbName, err)
	}
	overrides := editorBashProfileOverrides()
	overrides["claudeCode.claudeProcessWrapper"] = wrapperPath
	if target.Routed() {
		overrides["claudeCode.disableLoginPrompt"] = true
	}
	if err := writeIsolatedEditorSettings(defaultEditorDataDir(target.GUI), tmpDir, overrides); err != nil {
		return verb.FailRuntime(streams, verbName, err)
	}
	extDir := defaultEditorExtDir(target.GUI)
	return runIsolatedEditorProcess(ctx, verbName, plan.Bin, tmpDir, extDir, target.Args, plan.Env, plan.Label, streams)
}

func writeClaudeProcessWrapper(dir, nativeClaude string) (string, error) {
	path := filepath.Join(dir, "claude-wrapper.sh")
	script := fmt.Sprintf("#!/bin/sh\n"+
		"case \"${1:-}\" in\n"+
		"  /*/claude|/*/claude.exe) shift ;;\n"+
		"esac\n"+
		"exec %s \"$@\"\n", shellSingleQuote(nativeClaude))
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		return "", fmt.Errorf("write claude wrapper: %w", err)
	}
	return path, nil
}

func defaultEditorDataDir(gui string) string {
	if gui == "ide" {
		return defaultGeminiGUIDataDir("ide")
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support", "Code")
	}
	return filepath.Join(home, ".config", "Code")
}

func defaultEditorExtDir(gui string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	rel := filepath.Join(".vscode", "extensions")
	if gui == "ide" {
		rel = filepath.Join(".antigravity-ide", "extensions")
	}
	dir := filepath.Join(home, rel)
	if info, err := os.Stat(dir); err == nil && info.IsDir() {
		return dir
	}
	return ""
}

func prepareIsolatedEditorDir(agent, gui string) (string, error) {
	defaultDir := defaultEditorDataDir(gui)
	tmpDir, err := os.MkdirTemp("", "claude-code-"+agent+"-"+gui+"-*")
	if err != nil {
		return "", fmt.Errorf("create isolated %s dir: %w", gui, err)
	}
	userDir := filepath.Join(tmpDir, "User")
	if err := os.MkdirAll(userDir, 0o700); err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", err
	}
	if defaultDir != "" {
		srcUser := filepath.Join(defaultDir, "User")
		for _, item := range []string{"keybindings.json", "snippets"} {
			src := filepath.Join(srcUser, item)
			if _, err := os.Stat(src); err == nil {
				_ = os.Symlink(src, filepath.Join(userDir, item))
			}
		}
		_ = copySignIn("ide", defaultDir, tmpDir)
	}
	return tmpDir, nil
}

func writeIsolatedEditorSettings(defaultDir, tmpDir string, overrides map[string]any) error {
	raw := []byte("{}\n")
	if defaultDir != "" {
		if existing, err := os.ReadFile(filepath.Join(defaultDir, "User", "settings.json")); err == nil && len(existing) > 0 {
			raw = existing
		}
	}
	for k, v := range overrides {
		next, err := vendorcfg.SpliceJSON(raw, []string{k}, v)
		if err != nil {
			return fmt.Errorf("splice editor setting %s: %w", k, err)
		}
		raw = next
	}
	return os.WriteFile(filepath.Join(tmpDir, "User", "settings.json"), raw, 0o600)
}

func runIsolatedEditorProcess(
	ctx context.Context, verbName, bin, tmpDir, extDir string, rest, env []string, label string, streams verb.IO,
) int {
	flags, folders, err := splitVSCodeArgs(rest)
	if err != nil {
		return verb.FailRuntime(streams, verbName, err)
	}
	args := []string{"--user-data-dir=" + tmpDir}
	if extDir != "" {
		args = append(args, "--extensions-dir="+extDir)
	}
	if !launch.HasFlag(flags, "--new-window") && !launch.HasFlag(flags, "-n") {
		args = append(args, "--new-window")
	}
	base := strings.ToLower(filepath.Base(bin))
	if (base == "code" || base == "antigravity-ide") && !launch.HasFlag(flags, "--wait") && !launch.HasFlag(flags, "-w") {
		args = append(args, "--wait")
	}
	args = append(args, flags...)
	args = append(args, folders...)
	return superviseGUIProcess(ctx, verbName, bin, args, env, label, "session", streams)
}
