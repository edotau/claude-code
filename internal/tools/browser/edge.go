package browser

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/edotau/claude-code/internal/platform/proc"
)

// wslEdgePaths are Microsoft Edge's install paths as WSL sees them.
var wslEdgePaths = []string{
	"/mnt/c/Program Files (x86)/Microsoft/Edge/Application/msedge.exe",
	"/mnt/c/Program Files/Microsoft/Edge/Application/msedge.exe",
}

var profileName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 _-]{0,63}$`)

// ValidProfile reports a browser profile directory name that is safe on a command line.
func ValidProfile(name string) bool { return profileName.MatchString(name) }

// OpenURLProfile opens rawURL in Edge's named profile on WSL; with no profile, no Edge or elsewhere it is OpenURL.
func OpenURLProfile(ctx context.Context, rawURL, profile string) error {
	profile = strings.TrimSpace(profile)
	if profile == "" || detectPlatform() != "wsl" {
		return OpenURL(ctx, rawURL, "")
	}
	if !ValidProfile(profile) {
		return fmt.Errorf("browser profile %q: use letters, digits, spaces, _ and - only", profile)
	}
	cleanURL, err := validateOpenURL(rawURL)
	if err != nil {
		return err
	}
	for _, edge := range wslEdgePaths {
		if _, statErr := os.Stat(edge); statErr != nil {
			continue
		}
		if _, err := proc.Run(ctx, proc.Spec{Name: edge, Args: []string{"--profile-directory=" + profile, cleanURL}}); err == nil {
			return nil
		}
	}
	return OpenURL(ctx, rawURL, "")
}
