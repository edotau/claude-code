package manager

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/edotau/claude-code/internal/flow/lane/gitx"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// ErrNothingToCommit means staging every change, including untracked files, left the index equal to HEAD.
var ErrNothingToCommit = errors.New("lane has nothing to commit")

// assistants names the AI tools whose authorship trailers are rejected.
const assistants = `(claude|anthropic|openai|chatgpt|gpt|codex|copilot|gemini|opencode)`

// attribution matches AI co-author trailers and "generated with" footers that commits must never carry.
var attribution = []*regexp.Regexp{
	regexp.MustCompile(`(?im)^\s*co-authored-by:.*\b` + assistants + `\b`),
	regexp.MustCompile(`(?im)^\s*co-authored-by:.*@(anthropic|openai)\.com\b`),
	regexp.MustCompile(`(?im)^.*\bgenerated\s+(with|by)\b.*\b` + assistants + `\b`),
	regexp.MustCompile(`🤖`),
}

// Commit stages every change in workdir, untracked files included, and commits msg; it returns the new HEAD.
func Commit(ctx context.Context, workdir, msg string) (string, error) {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return "", errors.New("commit: message is empty")
	}
	if footer := Attribution(msg); footer != "" {
		return "", fmt.Errorf("commit: message carries an AI-attribution footer: %q", footer)
	}
	if _, err := proc.Git(ctx, workdir, "add", "--all"); err != nil {
		return "", err
	}
	staged, err := hasStaged(ctx, workdir)
	if err != nil {
		return "", err
	}
	if !staged {
		return "", ErrNothingToCommit
	}
	result, err := proc.Run(ctx, proc.Spec{Dir: workdir, Name: "git", Stdin: strings.NewReader(msg + "\n"),
		Args: []string{"commit", "--quiet", "--cleanup=whitespace", "--file=-"}})
	if err != nil {
		return "", fmt.Errorf("commit in %q: %w: %s", workdir, err, strings.TrimSpace(string(result.Stderr)))
	}
	return gitx.RevParse(ctx, workdir, "HEAD^{commit}")
}

// Attribution returns the first line of msg that names an AI author or generator, or "" when there is none.
func Attribution(msg string) string {
	for _, pattern := range attribution {
		if match := pattern.FindString(msg); match != "" {
			return strings.TrimSpace(match)
		}
	}
	return ""
}

// hasStaged distinguishes "git diff --cached --quiet" exit 1 (changes) from a failed invocation.
func hasStaged(ctx context.Context, workdir string) (bool, error) {
	result, err := proc.Run(ctx, proc.Spec{Dir: workdir, Name: "git",
		Args: []string{"--no-optional-locks", "diff", "--cached", "--quiet", "--no-ext-diff"}})
	if err == nil {
		return false, nil
	}
	if result.ExitCode == 1 && ctx.Err() == nil {
		return true, nil
	}
	return false, fmt.Errorf("inspect staged changes in %q: %w: %s", workdir, err,
		strings.TrimSpace(string(result.Stderr)))
}
