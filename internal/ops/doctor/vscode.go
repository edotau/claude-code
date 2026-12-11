package doctor

import (
	"context"
	"fmt"
	"strings"

	"github.com/edotau/claude-code/internal/tools/vendorcfg/vscode"
)

// VSCode inspects linked harness extensions across VS Code editions for broken symlinks, .obsolete flags, or drops.
func VSCode(configDir, stateDir, home string) Check {
	return NewCheck("vscode", "config", func(_ context.Context) []Finding {
		if strings.TrimSpace(home) == "" {
			home = UserHome()
		}
		if home == "" {
			return []Finding{finding(StatusSkip, "home directory unknown", "", "")}
		}
		expected, err := vscode.ExpectedExtensions(configDir, stateDir)
		if err != nil {
			return []Finding{finding(StatusWarn, "expected VS Code extensions unreadable", err.Error(), "")}
		}
		if len(expected) == 0 {
			return []Finding{finding(StatusSkip, "no harness VS Code extensions found", "", "")}
		}
		health, err := vscode.InspectExtensions(home, expected)
		if err != nil {
			return []Finding{finding(StatusWarn, "VS Code extensions inspection failed", err.Error(), "")}
		}
		if len(health) == 0 {
			return []Finding{finding(StatusSkip, "no VS Code extensions directory found", "", "")}
		}
		return vscodeHealthFindings(health)
	})
}

func vscodeHealthFindings(health []vscode.ExtensionHealth) []Finding {
	var warns []Finding
	for _, h := range health {
		if h.Healthy() {
			continue
		}
		warns = append(warns, finding(
			StatusWarn,
			fmt.Sprintf("%s: %s", h.ID, strings.Join(vscodeHealthProblems(h), ", ")),
			h.LinkPath,
			"claude-code configure vscode --apply",
		))
	}
	if len(warns) > 0 {
		return warns
	}
	return []Finding{finding(StatusOK, fmt.Sprintf("%d linked VS Code extension registrations healthy", len(health)), "", "")}
}

func vscodeHealthProblems(h vscode.ExtensionHealth) []string {
	var probs []string
	if !h.Linked {
		probs = append(probs, "unlinked")
	}
	if h.Obsolete {
		probs = append(probs, "in .obsolete")
	}
	if !h.InExtensionsJSON {
		probs = append(probs, "not in extensions.json")
	}
	return probs
}
