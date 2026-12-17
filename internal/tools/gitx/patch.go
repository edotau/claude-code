package gitx

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/proc"
)

// DiffSince stages every change first so new, deleted, renamed and binary files reach the patch.
func DiffSince(ctx context.Context, worktree, base string) (string, error) {
	tip, err := RevParse(ctx, worktree, base+"^{commit}")
	if err != nil {
		return "", err
	}
	if _, err := run(ctx, worktree, false, "add", "-A"); err != nil {
		return "", err
	}
	result, err := run(ctx, worktree, false, "diff", "--cached", "--binary", "--full-index", "-M", "--no-color",
		"--no-ext-diff", "--no-textconv", "--no-relative", "--src-prefix=a/", "--dst-prefix=b/", tip, "--")
	return string(result.Stdout), err
}

// ApplyResult keeps git's report; a patch that does not apply is data, not an execution error.
type ApplyResult struct {
	Applied bool   `json:"applied"`
	Output  string `json:"output,omitempty"`
}

// ApplyCheck reports whether patch applies cleanly to the index and checkout, changing neither.
func ApplyCheck(ctx context.Context, worktree, patch string) (ApplyResult, error) {
	return apply(ctx, worktree, patch, true, "--check", "--index")
}

// Apply3Way applies patch to the index and checkout; on conflict it leaves markers and unmerged entries behind.
func Apply3Way(ctx context.Context, worktree, patch string) (ApplyResult, error) {
	return apply(ctx, worktree, patch, false, "--3way", "--index")
}

// ApplyWorktree applies patch to the checkout's files alone, all or nothing, leaving the index as it was.
func ApplyWorktree(ctx context.Context, worktree, patch string) (ApplyResult, error) {
	return apply(ctx, worktree, patch, false)
}

func apply(ctx context.Context, worktree, patch string, readOnly bool, flags ...string) (ApplyResult, error) {
	args := append(append([]string{"apply"}, flags...), "-")
	result, err := runInput(ctx, worktree, readOnly, strings.NewReader(patch), args...)
	out := ApplyResult{Applied: err == nil, Output: string(result.Stdout) + string(result.Stderr)}
	if ctx.Err() != nil {
		return out, ctx.Err()
	}
	if err != nil && result.ExitCode > 0 {
		return out, nil
	}
	return out, err
}

// Commit records the staged index; hooks are skipped because the consolidator runs its own gate.
func Commit(ctx context.Context, worktree, message string) (string, error) {
	if _, err := run(ctx, worktree, false, "commit", "-q", "--no-verify", "-m", message); err != nil {
		return "", err
	}
	return RevParse(ctx, worktree, "HEAD^{commit}")
}

// TrailerCommit is one commit whose message carries a matching trailer.
type TrailerCommit struct {
	SHA     string    `json:"sha"`
	At      time.Time `json:"at"`
	Subject string    `json:"subject"`
}

// TrailerCommits lists commits on any ref whose key trailer equals value exactly, newest first as git prints them.
func TrailerCommits(ctx context.Context, repo, key, value string) ([]TrailerCommit, error) {
	format := "--format=%H%x1f%cI%x1f%s%x1f%(trailers:key=" + key + ",valueonly,separator=%x1e)"
	out, err := proc.Git(ctx, repo, "--no-optional-locks", "log", "--all", "--fixed-strings",
		"--grep="+key+": "+value, format)
	if err != nil {
		return nil, err
	}
	var found []TrailerCommit
	for line := range strings.SplitSeq(out, "\n") {
		fields := strings.Split(line, "\x1f")
		if len(fields) != 4 || !hasTrailerValue(fields[3], value) {
			continue
		}
		at, err := time.Parse(time.RFC3339, fields[1])
		if err != nil {
			return nil, fmt.Errorf("parse commit time %q: %w", fields[1], err)
		}
		found = append(found, TrailerCommit{SHA: fields[0], At: at, Subject: fields[2]})
	}
	return found, nil
}

func hasTrailerValue(joined, value string) bool {
	for v := range strings.SplitSeq(joined, "\x1e") {
		if strings.TrimSpace(v) == value {
			return true
		}
	}
	return false
}

// Restore resets index and checkout to commit, which also drops files a failed apply added to the index.
func Restore(ctx context.Context, worktree, commit string) error {
	tip, err := RevParse(ctx, worktree, commit+"^{commit}")
	if err != nil {
		return err
	}
	_, err = run(ctx, worktree, false, "reset", "-q", "--hard", tip)
	return err
}

// Unmerged lists each path with unmerged index entries once, in git's path order.
func Unmerged(ctx context.Context, worktree string) ([]string, error) {
	records, err := proc.GitNUL(ctx, worktree, "--no-optional-locks", "ls-files", "-u", "-z")
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, record := range records {
		_, name, ok := strings.Cut(record, "\t")
		if ok && (len(paths) == 0 || paths[len(paths)-1] != name) {
			paths = append(paths, name)
		}
	}
	return paths, nil
}

// ReadPatch reads base..head with diff drivers and textconv off, so the bytes match git patch-id and reviewers.
func ReadPatch(ctx context.Context, repo, base, head string) (string, error) {
	for _, rev := range []string{base, head} {
		if rev == "" || strings.HasPrefix(rev, "-") || strings.ContainsAny(rev, "\x00 \t\n") {
			return "", fmt.Errorf("invalid revision %q", rev)
		}
	}
	args := []string{"-C", repo, "-c", "diff.external=", "diff", "--no-ext-diff", "--no-textconv",
		"--src-prefix=a/", "--dst-prefix=b/", "--no-color", "-U3", "--no-relative", base + ".." + head, "--"}
	result, err := proc.Run(ctx, proc.Spec{Name: "git", Args: args})
	if err != nil {
		return "", fmt.Errorf("read diff in %q: %w; %s", repo, err, strings.TrimSpace(string(result.Stderr)))
	}
	return string(result.Stdout), nil
}

// PatchID is git's stable patch-id for base..head, or the raw patch's SHA-256 when git emits none; never empty.
func PatchID(ctx context.Context, repo, base, head string) (string, error) {
	raw, err := ReadPatch(ctx, repo, base, head)
	if err != nil {
		return "", err
	}
	return PatchIDOf(ctx, repo, raw)
}

// PatchIDOf is PatchID for text ReadPatch already returned, so a caller that also parses it reads the diff once.
func PatchIDOf(ctx context.Context, repo, raw string) (string, error) {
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
