package gateway

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/host"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/tools/remote"
	"github.com/edotau/claude-code/internal/verb"
)

// localLaunchFlags print something or open a window, so an ssh login runs them where it is.
var localLaunchFlags = []string{
	"--dry-run", "--version", "-v", "-V", "--help", "-h", "--desktop", "--ide", "--vscode", "--ghostty", "--foreground",
}

// keychainAgents keep their own sign-in in the login keychain, which macOS leaves locked in an ssh login.
var keychainAgents = []string{"codex", "copilot"}

// launchInDesktop runs a launch from a macOS ssh login in the desktop session; ok is false when it must run here.
func launchInDesktop(ctx context.Context, name string, args []string, streams verb.IO) (code int, ok bool) {
	if !remote.InSSHLogin() || launchStaysLocal(args) {
		return 0, false
	}
	tty := stdinTTY() && textx.IsTerminal(os.Stdout.Fd()) && launchFillsTerminal(ctx, name, args)
	if !tty && !slices.Contains(keychainAgents, name) {
		return 0, false
	}
	return relaySelf(ctx, append([]string{name}, args...), tty, streams)
}

// agentWork are the commands that start agents, whose own sign-ins may be in the login keychain.
var agentWork = []string{"agents dispatch", "agents review", "plan run", "review run", "workflow run"}

// WorkInDesktop runs a command that starts agents in the desktop session when it comes from a macOS ssh login.
func WorkInDesktop(ctx context.Context, args []string, streams verb.IO) (code int, ok bool) {
	if !remote.InSSHLogin() || len(args) < 2 || !slices.Contains(agentWork, args[0]+" "+args[1]) || launchStaysLocal(args) {
		return 0, false
	}
	if !slices.ContainsFunc(args, func(a string) bool { return a == "-" || strings.HasSuffix(a, "=-") }) {
		streams.In = nil
	}
	return relaySelf(ctx, args, false, streams)
}

// relaySelf runs this binary with args in the desktop session; ok is false when no desktop session can take it.
func relaySelf(ctx context.Context, args []string, tty bool, streams verb.IO) (code int, ok bool) {
	exe, err := os.Executable()
	if err != nil {
		return 0, false
	}
	code, err = RunDesktopCommand(ctx, append([]string{exe}, args...), tty, streams)
	if errors.Is(err, remote.ErrNoDesktop) {
		fmt.Fprintf(streams.Err, "claude-code %s: %v; the login keychain stays locked over ssh\n", args[0], err)
		return 0, false
	}
	if err != nil {
		return verb.FailRuntime(streams, args[0], err), true
	}
	return code, true
}

// launchFillsTerminal reports a full-screen session; a one-shot prompt or subcommand prints and must keep its output.
func launchFillsTerminal(ctx context.Context, name string, args []string) bool {
	shim := len(args) > 0 && args[0] == "--launcher"
	if shim {
		args = args[1:]
	}
	lf, help, err := launchFlags{shim: shim}.parse(args, knownProviderProfile(ctx))
	if err != nil || help {
		return false
	}
	if name == "claude" || name == "anthropic" {
		return !isNativeClaudeSubcommand(lf.rest) && !slices.Contains(args, "science") && !hasPrintFlag(lf.rest)
	}
	v := vendorLaunchers[cmp.Or(map[string]string{"gemini": "agy"}[name], name)]
	if isNativeSubcommand(v, lf.rest) {
		return false
	}
	if name != "codex" {
		return !hasPrintFlag(lf.rest)
	}
	i := subcommandAt(v, lf.rest)
	return i < 0 || !slices.Contains([]string{"exec", "e", "review"}, lf.rest[i])
}

func hasPrintFlag(args []string) bool {
	return slices.ContainsFunc(args, func(a string) bool {
		name, _, _ := strings.Cut(a, "=")
		return name == "-p" || name == "--print" || name == "--prompt"
	})
}

func launchStaysLocal(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if slices.Contains(localLaunchFlags, a) {
			return true
		}
	}
	return false
}

// RunDesktopCommand runs argv in the desktop session; a terminal stdin beside a piped stdout is not relayed.
func RunDesktopCommand(ctx context.Context, argv []string, tty bool, streams verb.IO) (int, error) {
	s := remote.Streams{Stdin: streams.In, Stdout: streams.Out, Stderr: streams.Err}
	if !tty && stdinTTY() {
		s.Stdin = nil
	}
	return remote.RunInDesktop(ctx, argv, tty, s)
}

// autostartDesktop writes and loads the LaunchAgent of the desktop tmux server; live sessions are never ended.
func autostartDesktop(ctx context.Context) (string, error) {
	argv := remote.DesktopServerArgv()
	if argv == nil {
		return "", nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(remote.DesktopSocket())
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path, log := host.PlistPath(home, remote.DesktopAgentLabel), filepath.Join(paths.StateDir(), "desktop.log")
	data, err := host.RenderPlist(host.AgentPlist{
		Label: remote.DesktopAgentLabel, ProgramArguments: argv,
		EnvironmentVariables: map[string]string{"PATH": host.ServicePath(home)},
		WorkingDirectory:     home, RunAtLoad: true, KeepAlive: true, StandardOutPath: log, StandardErrorPath: log,
	})
	if err != nil {
		return "", err
	}
	changed, err := fsx.WriteIfChanged(path, data, 0o644)
	if err != nil {
		return "", err
	}
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	loaded := host.Loaded(ctx, domain+"/"+remote.DesktopAgentLabel)
	if loaded && !changed {
		return "", nil
	}
	if n, _ := remote.DesktopSessions(ctx); n > 0 {
		return fmt.Sprintf("desktop session: %d live; the new service loads at next login", n), nil
	}
	if loaded {
		_ = host.Bootout(ctx, domain, path)
	}
	if err := host.Bootstrap(ctx, domain, path); err != nil {
		return fmt.Sprintf("desktop session: wrote %s; launchd loads it at next login (%v)", path, err), nil
	}
	return "desktop session: loaded " + remote.DesktopAgentLabel, nil
}

func joinNotes(notes ...string) string {
	return strings.Join(slices.DeleteFunc(notes, func(n string) bool { return n == "" }), "\n")
}
