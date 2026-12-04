package browser

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"unicode"

	"github.com/edotau/claude-code/internal/platform/proc"
)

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
	spec := buildOpenSpec(detectPlatform(), cleanURL, trimmedBrowser)
	_, err = proc.Run(ctx, spec)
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
		return proc.Spec{Name: "cmd.exe", Args: []string{"/c", "start", "", escapeCmdStartURL(targetURL)}}
	default:
		if browserPath != "" {
			return proc.Spec{Name: browserPath, Args: []string{targetURL}}
		}
		return proc.Spec{Name: "xdg-open", Args: []string{targetURL}}
	}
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
