package gateway

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/edotau/claude-code/internal/platform/host"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// proxyAgentLabel names the macOS LaunchAgent that runs the proxy in the login session, where the keychain is open.
const proxyAgentLabel = "com.claude-code.proxy"

// proxySystemdUnit names the Linux systemd --user unit that runs the proxy in the login session.
const proxySystemdUnit = "claude-code-proxy"

func proxyAgentTarget() string { return fmt.Sprintf("gui/%d/%s", os.Getuid(), proxyAgentLabel) }

// Autostart writes and loads the proxy login service; it prints nothing when the service is already current.
func (proxyController) Autostart(ctx context.Context) (string, error) {
	switch runtime.GOOS {
	case "darwin":
		return autostartProxyDarwin(ctx)
	case "linux":
		return autostartProxySystemd(ctx)
	default:
		return "", nil
	}
}

func autostartProxyDarwin(ctx context.Context) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	path := host.PlistPath(home, proxyAgentLabel)
	log := filepath.Join(paths.StateDir(), "proxy.log")
	data, err := host.RenderPlist(host.AgentPlist{
		Label:                proxyAgentLabel,
		ProgramArguments:     []string{filepath.Join(paths.ConfigDir(), "bin", "claude-code"), "gateway", "proxy", "--serve"},
		EnvironmentVariables: map[string]string{"PATH": host.ServicePath(home)},
		WorkingDirectory:     paths.ConfigDir(), RunAtLoad: true, StandardOutPath: log, StandardErrorPath: log,
	})
	if err != nil {
		return "", err
	}
	changed, err := writeFileIfChanged(path, data)
	if err != nil {
		return "", err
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

func autostartProxySystemd(ctx context.Context) (string, error) {
	if !host.SystemdAvailable(ctx) {
		return "", nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	path := host.UnitPath(home, proxySystemdUnit)
	data, err := host.RenderUnit(host.SystemdUnit{
		Name:             proxySystemdUnit,
		Description:      "claude-code loopback model gateway proxy",
		ExecStart:        []string{filepath.Join(paths.ConfigDir(), "bin", "claude-code"), "gateway", "proxy", "--serve"},
		Environment:      map[string]string{"PATH": host.ServicePath(home)},
		WorkingDirectory: paths.ConfigDir(),
		LogPath:          filepath.Join(paths.StateDir(), "proxy.log"),
		Restart:          true,
	})
	if err != nil {
		return "", err
	}
	changed, err := writeFileIfChanged(path, data)
	if err != nil {
		return "", err
	}
	loaded := host.UnitLoaded(ctx, proxySystemdUnit)
	if loaded && !changed {
		return "", nil
	}
	if note, err := stopIdleProxyForAgent(ctx); note != "" || err != nil {
		return note, err
	}
	if loaded {
		err = host.RestartUnit(ctx, proxySystemdUnit)
	} else {
		err = host.EnableUnit(ctx, proxySystemdUnit)
	}
	if err != nil {
		return fmt.Sprintf("autostart: wrote %s; systemd loads it at next login (%v)", path, err), nil
	}
	return "autostart: enabled " + proxySystemdUnit + ".service", nil
}

func writeFileIfChanged(path string, data []byte) (bool, error) {
	have, _ := os.ReadFile(path)
	if bytes.Equal(have, data) {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	return true, os.WriteFile(path, data, 0o644)
}

// stopIdleProxyForAgent stops a running idle proxy so the login service takes the default port; a busy one is left
// running and the note says the agent loads on the next install.
func stopIdleProxyForAgent(ctx context.Context) (string, error) {
	life := proxyController{}.lifecycle()
	st, err := life.Status(ctx)
	if err != nil || !st.Recorded || !st.Alive {
		return "", nil
	}
	if busy := busyNote(st.Health); busy != "" {
		return "autostart: service written; proxy " + busy + "; the agent loads on the next install", nil
	}
	return "", life.Stop(ctx)
}

// kickstartProxyAgent starts the proxy through its login service when one is loaded, so the daemon runs in the login
// session even when the caller is an ssh session; false means start it directly.
func kickstartProxyAgent(ctx context.Context) bool {
	switch runtime.GOOS {
	case "darwin":
		return host.Loaded(ctx, proxyAgentTarget()) && host.Kickstart(ctx, proxyAgentTarget(), true) == nil
	case "linux":
		return host.SystemdAvailable(ctx) && host.UnitLoaded(ctx, proxySystemdUnit) && host.RestartUnit(ctx, proxySystemdUnit) == nil
	default:
		return false
	}
}
