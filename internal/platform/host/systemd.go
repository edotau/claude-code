package host

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// SystemdUnit describes one Linux systemd --user service unit file.
type SystemdUnit struct {
	Name             string
	Description      string
	WorkingDirectory string
	ExecStart        []string
	Environment      map[string]string
	LogPath          string
	Restart          bool
}

// UnitFileName validates name as a single filename component and ensures the .service suffix.
func UnitFileName(name string) string {
	trimmed := strings.TrimSuffix(name, ".service")
	if trimmed == "" || strings.ContainsAny(trimmed, "/\\\x00") || filepath.Base(trimmed) != trimmed {
		return ""
	}
	return trimmed + ".service"
}

// UnitPath returns ~/.config/systemd/user/<name>.service, or empty when home or name is invalid.
func UnitPath(home, name string) string {
	file := UnitFileName(name)
	if home == "" || file == "" {
		return ""
	}
	return filepath.Join(home, ".config", "systemd", "user", file)
}

// RenderUnit formats a systemd --user service INI file.
func RenderUnit(u SystemdUnit) ([]byte, error) {
	if UnitFileName(u.Name) == "" {
		return nil, errors.New("systemd unit name must be a nonempty filename component")
	}
	if len(u.ExecStart) == 0 || u.ExecStart[0] == "" {
		return nil, errors.New("systemd unit requires an ExecStart command")
	}
	var b strings.Builder
	b.WriteString("[Unit]\n")
	if u.Description != "" {
		b.WriteString("Description=" + strings.ReplaceAll(u.Description, "\n", " ") + "\n")
	}
	b.WriteString("\n[Service]\nType=simple\n")
	if u.WorkingDirectory != "" {
		b.WriteString("WorkingDirectory=" + u.WorkingDirectory + "\n")
	}
	writeSystemdEnv(&b, u.Environment)
	b.WriteString("ExecStart=" + formatSystemdExec(u.ExecStart) + "\n")
	if u.Restart {
		b.WriteString("Restart=on-failure\nRestartSec=2s\n")
	}
	if u.LogPath != "" {
		b.WriteString("StandardOutput=append:" + u.LogPath + "\n")
		b.WriteString("StandardError=append:" + u.LogPath + "\n")
	}
	b.WriteString("\n[Install]\nWantedBy=default.target\n")
	return []byte(b.String()), nil
}

func writeSystemdEnv(b *strings.Builder, env map[string]string) {
	if len(env) == 0 {
		return
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		b.WriteString("Environment=" + systemdQuote(k+"="+env[k]) + "\n")
	}
}

func formatSystemdExec(args []string) string {
	quoted := make([]string, len(args))
	for i, arg := range args {
		quoted[i] = systemdQuote(arg)
	}
	return strings.Join(quoted, " ")
}

func systemdQuote(s string) string {
	esc := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", " ", "%", "%%").Replace(s)
	return `"` + esc + `"`
}

// SystemdAvailable reports whether Linux systemd --user is reachable in this session.
func SystemdAvailable(ctx context.Context) bool {
	if runtime.GOOS != "linux" {
		return false
	}
	probe, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(probe, "systemctl", "--user", "is-system-running")
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	state := strings.TrimSpace(string(out))
	// `is-system-running` exits non-zero on "degraded" even though user units run normally.
	return (err == nil && state == "running") || state == "running" || state == "degraded"
}

// UnitLoaded reports whether the user unit is enabled or currently active.
func UnitLoaded(ctx context.Context, name string) bool {
	file := UnitFileName(name)
	if file == "" {
		return false
	}
	return systemctlUser(ctx, "is-enabled", file) == nil || systemctlUser(ctx, "is-active", file) == nil
}

// UnitActive reports whether the user unit is currently active.
func UnitActive(ctx context.Context, name string) bool {
	file := UnitFileName(name)
	return file != "" && systemctlUser(ctx, "is-active", file) == nil
}

// EnableUnit reloads systemd --user unit definitions and enables and starts the unit.
func EnableUnit(ctx context.Context, name string) error {
	file := UnitFileName(name)
	if file == "" {
		return errors.New("invalid systemd unit name")
	}
	if err := systemctlUser(ctx, "daemon-reload"); err != nil {
		return err
	}
	return systemctlUser(ctx, "enable", "--now", file)
}

// DisableUnit stops and disables the user unit and reloads systemd --user.
func DisableUnit(ctx context.Context, name string) error {
	file := UnitFileName(name)
	if file == "" {
		return errors.New("invalid systemd unit name")
	}
	err := systemctlUser(ctx, "disable", "--now", file)
	_ = systemctlUser(ctx, "daemon-reload")
	return err
}

// RestartUnit reloads unit files and restarts the user unit.
func RestartUnit(ctx context.Context, name string) error {
	file := UnitFileName(name)
	if file == "" {
		return errors.New("invalid systemd unit name")
	}
	if err := systemctlUser(ctx, "daemon-reload"); err != nil {
		return err
	}
	return systemctlUser(ctx, "restart", file)
}

func systemctlUser(ctx context.Context, args ...string) error {
	if runtime.GOOS != "linux" {
		return fmt.Errorf("systemctl --user on %s: %w", runtime.GOOS, ErrUnsupported)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	full := append([]string{"--user"}, args...)
	cmd := exec.CommandContext(ctx, "systemctl", full...)
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("systemctl --user %s: %w", args[0], err)
	}
	return nil
}
