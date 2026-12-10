package gateway

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/edotau/claude-code/internal/platform/host"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// proxyAgentLabel names the macOS LaunchAgent that runs the proxy in the login session, where the keychain is open.
const proxyAgentLabel = "com.claude-code.proxy"

func proxyAgentTarget() string { return fmt.Sprintf("gui/%d/%s", os.Getuid(), proxyAgentLabel) }

// proxyAgentPath gives the launchd daemon standard Homebrew and user bin directories so auth helpers like gh resolve.
func proxyAgentPath(home string) string {
	return strings.Join([]string{
		filepath.Join(home, ".claude", "bin"),
		filepath.Join(home, ".local", "bin"),
		"/opt/homebrew/bin",
		"/opt/homebrew/sbin",
		"/usr/local/bin",
		"/usr/bin",
		"/bin",
		"/usr/sbin",
		"/sbin",
	}, string(os.PathListSeparator))
}

// Autostart writes and loads the proxy LaunchAgent; it prints nothing when the agent is already current.
func (proxyController) Autostart(ctx context.Context) (string, error) {
	if runtime.GOOS != "darwin" {
		return "", nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	path := host.PlistPath(home, proxyAgentLabel)
	log := filepath.Join(paths.StateDir(), "proxy.log")
	data, err := host.RenderPlist(host.AgentPlist{
		Label:                proxyAgentLabel,
		ProgramArguments:     []string{filepath.Join(paths.ConfigDir(), "bin", "claude-code"), "gateway", "proxy", "--serve"},
		EnvironmentVariables: map[string]string{"PATH": proxyAgentPath(home)},
		WorkingDirectory:     paths.ConfigDir(), RunAtLoad: true, StandardOutPath: log, StandardErrorPath: log,
	})
	if err != nil {
		return "", err
	}
	have, _ := os.ReadFile(path)
	changed := !bytes.Equal(have, data)
	if changed {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return "", err
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			return "", err
		}
	}
	loaded := host.Loaded(ctx, proxyAgentTarget())
	if loaded && !changed {
		return "", nil
	}
	// Loading runs RunAtLoad; a proxy already up would push that one onto a fallback port, so hand over first.
	if note, err := stopIdleProxyForAgent(ctx); note != "" || err != nil {
		return note, err
	}
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	if loaded {
		_ = host.Bootout(ctx, domain, path) // a changed plist only takes effect after a reload
	}
	if err := host.Bootstrap(ctx, domain, path); err != nil {
		return fmt.Sprintf("autostart: wrote %s; launchd loads it at next login (%v)", path, err), nil
	}
	return "autostart: loaded " + proxyAgentLabel, nil
}

// stopIdleProxyForAgent stops a running idle proxy so launchd's copy takes the default port; a busy one is left
// running and the note says the agent loads on the next install.
func stopIdleProxyForAgent(ctx context.Context) (string, error) {
	life := proxyController{}.lifecycle()
	st, err := life.Status(ctx)
	if err != nil || !st.Recorded || !st.Alive {
		return "", nil
	}
	if busy := busyNote(st.Health); busy != "" {
		return "autostart: plist written; proxy " + busy + "; the agent loads on the next install", nil
	}
	return "", life.Stop(ctx)
}

// kickstartProxyAgent starts the proxy through its LaunchAgent when one is loaded, so the daemon runs in the login
// session even when the caller is an ssh session whose keychain is locked; false means start it directly.
func kickstartProxyAgent(ctx context.Context) bool {
	if runtime.GOOS != "darwin" || !host.Loaded(ctx, proxyAgentTarget()) {
		return false
	}
	return host.Kickstart(ctx, proxyAgentTarget(), true) == nil
}
