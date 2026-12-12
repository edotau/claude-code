package browser

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"unicode"

	"github.com/edotau/claude-code/internal/platform/httpx"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// vscodeBrowserURI is the claude-code-agents URI handler that opens a URL in the VS Code integrated browser.
const vscodeBrowserURI = "vscode://edotau.claude-code-agents/openBrowser?url="

// OpenURL validates an http/https URL and launches it in the specified or system default browser.
func OpenURL(ctx context.Context, rawURL string, browserPath string) error {
	cleanURL, err := validateOpenURL(rawURL)
	if err != nil {
		return err
	}
	trimmedBrowser := strings.TrimSpace(browserPath)
	if strings.HasPrefix(trimmedBrowser, "-") {
		return errors.New("browser path cannot start with a flag prefix")
	}
	plat := detectPlatform()
	if spec, ok := vscodeRemoteSpec(plat, cleanURL, trimmedBrowser); ok {
		if _, err := proc.Run(ctx, spec); err == nil {
			return nil
		}
	}
	_, err = proc.Run(ctx, buildOpenSpec(plat, cleanURL, trimmedBrowser))
	if err != nil {
		return fmt.Errorf("open browser url: %w", err)
	}
	return nil
}

func validateOpenURL(rawURL string) (string, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", errors.New("browser url cannot be empty")
	}
	if strings.HasPrefix(trimmed, "-") {
		return "", errors.New("browser url cannot start with '-'")
	}
	for _, r := range trimmed {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return "", errors.New("browser url cannot contain whitespace or control characters")
		}
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("parse browser url %q: %w", rawURL, err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if (scheme != "http" && scheme != "https") || parsed.Host == "" {
		return "", fmt.Errorf("unsupported browser url %q: requires http or https host", rawURL)
	}
	return parsed.String(), nil
}

// A VS Code remote terminal sends loopback URLs to the integrated browser; other URLs (SSO logins) stay on this host.
func vscodeRemoteSpec(plat, targetURL, browserPath string) (proc.Spec, bool) {
	if plat == "darwin" || browserPath != "" || os.Getenv("VSCODE_IPC_HOOK_CLI") == "" {
		return proc.Spec{}, false
	}
	parsed, err := url.Parse(targetURL)
	if err != nil || !isLocalPageHost(parsed.Hostname()) {
		return proc.Spec{}, false
	}
	return proc.Spec{Name: "code", Args: []string{"--openExternal", vscodeBrowserURI + url.QueryEscape(targetURL)}}, true
}

// isLocalPageHost matches the hosts VS Code's openLocalhostLinks treats as local, all-interfaces addresses included.
func isLocalPageHost(host string) bool {
	if httpx.IsLoopbackHost(host) || strings.HasSuffix(strings.ToLower(host), ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsUnspecified()
}

func buildOpenSpec(plat, targetURL, browserPath string) proc.Spec {
	switch plat {
	case "darwin":
		if browserPath != "" {
			return proc.Spec{Name: "open", Args: []string{"-a", browserPath, targetURL}}
		}
		return proc.Spec{Name: "open", Args: []string{targetURL}}
	case "wsl":
		if browserPath != "" {
			return proc.Spec{Name: browserPath, Args: []string{targetURL}}
		}
		return proc.Spec{Name: wslCmdExe(), Args: []string{"/c", "start", "", escapeCmdStartURL(targetURL)}}
	default:
		if browserPath != "" {
			return proc.Spec{Name: browserPath, Args: []string{targetURL}}
		}
		return proc.Spec{Name: "xdg-open", Args: []string{targetURL}}
	}
}

// wslSystem32CmdExe is cmd.exe's interop path; non-login shells (ssh -c, Tailscale SSH) lack System32 on PATH.
const wslSystem32CmdExe = "/mnt/c/Windows/System32/cmd.exe"

func wslCmdExe() string {
	if _, err := exec.LookPath("cmd.exe"); err != nil {
		if _, statErr := os.Stat(wslSystem32CmdExe); statErr == nil {
			return wslSystem32CmdExe
		}
	}
	return "cmd.exe"
}

func escapeCmdStartURL(u string) string {
	replacer := strings.NewReplacer(
		"^", "^^",
		"&", "^&",
		"|", "^|",
		"<", "^<",
		">", "^>",
	)
	return replacer.Replace(u)
}
