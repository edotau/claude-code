package diff

import (
	"context"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/edotau/claude-code/internal/platform/proc"
)

// PatchID returns git's whitespace-insensitive stable identity; an empty patch has the empty identity.
func PatchID(ctx context.Context, repoRoot, revRange string) (string, error) {
	raw, err := readPatch(ctx, repoRoot, revRange)
	if err != nil {
		return "", err
	}
	if raw == "" {
		return "", nil
	}
	result, err := proc.Run(ctx, proc.Spec{Name: "git", Args: []string{"-C", repoRoot, "patch-id", "--stable"},
		Stdin: strings.NewReader(raw)})
	if err != nil {
		return "", fmt.Errorf("compute patch ID: %w; %s", err, strings.TrimSpace(string(result.Stderr)))
	}
	fields := strings.Fields(string(result.Stdout))
	if len(fields) != 2 || len(fields[0]) != 40 && len(fields[0]) != 64 {
		return "", fmt.Errorf("unexpected git patch-id output %q", result.Stdout)
	}
	if _, err := hex.DecodeString(fields[0]); err != nil {
		return "", fmt.Errorf("invalid git patch ID: %w", err)
	}
	return fields[0], nil
}
