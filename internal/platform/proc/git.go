package proc

import (
	"context"
	"fmt"
	"strings"
)

// GitNUL leaves placement of git's command-specific -z option to the caller.
func GitNUL(ctx context.Context, dir string, args ...string) ([]string, error) {
	output, err := gitOutput(ctx, dir, args...)
	if err != nil {
		return nil, err
	}
	entries := strings.Split(string(output), "\x00")
	result := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry != "" {
			result = append(result, entry)
		}
	}
	return result, nil
}

func Git(ctx context.Context, dir string, args ...string) (string, error) {
	output, err := gitOutput(ctx, dir, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(output)), nil
}

func gitOutput(ctx context.Context, dir string, args ...string) ([]byte, error) {
	commandArgs := append([]string{"-C", dir}, args...)
	result, err := Run(ctx, Spec{Name: "git", Args: commandArgs})
	if err != nil {
		return nil, fmt.Errorf("git in %q: %w; stderr: %s", dir, err, strings.TrimSpace(string(result.Stderr)))
	}
	return result.Stdout, nil
}
