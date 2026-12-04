package diff

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/edotau/claude-code/internal/platform/proc"
)

// PatchID is git's stable patch-id for base..head, or the raw patch's SHA-256 when git emits none; never empty.
func PatchID(ctx context.Context, repo, base, head string) (string, error) {
	raw, err := readPatch(ctx, repo, base, head)
	if err != nil {
		return "", err
	}
	id, err := gitPatchID(ctx, repo, raw)
	if err != nil {
		return "", err
	}
	if id == "" {
		sum := sha256.Sum256([]byte(raw))
		id = hex.EncodeToString(sum[:])
	}
	return id, nil
}

func gitPatchID(ctx context.Context, repo, raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	result, err := proc.Run(ctx, proc.Spec{Name: "git", Args: []string{"-C", repo, "patch-id", "--stable"},
		Stdin: strings.NewReader(raw)})
	if err != nil {
		return "", fmt.Errorf("compute patch ID: %w; %s", err, strings.TrimSpace(string(result.Stderr)))
	}
	fields := strings.Fields(string(result.Stdout))
	if len(fields) == 0 {
		return "", nil
	}
	if len(fields) != 2 || len(fields[0]) != 40 && len(fields[0]) != 64 {
		return "", fmt.Errorf("unexpected git patch-id output %q", result.Stdout)
	}
	if _, err := hex.DecodeString(fields[0]); err != nil {
		return "", fmt.Errorf("invalid git patch ID: %w", err)
	}
	return fields[0], nil
}
