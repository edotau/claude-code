package eval

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

func responsePatch(text string, allowed []string) (string, error) {
	text = strings.TrimSpace(text)
	if strings.HasPrefix(text, "```diff\n") && strings.HasSuffix(text, "\n```") {
		text = strings.TrimSuffix(strings.TrimPrefix(text, "```diff\n"), "\n```")
	}
	if len(text) > 256<<10 || !strings.HasPrefix(text, "diff --git ") || strings.ContainsRune(text, 0) {
		return "", errors.New("expected a git unified diff of at most 256 KiB")
	}
	blocks := strings.Split("\n"+text, "\ndiff --git ")[1:]
	seen := map[string]bool{}
	for _, block := range blocks {
		if err := validatePatchBlock(block, allowed, seen); err != nil {
			return "", err
		}
	}
	return text + "\n", nil
}

func validatePatchBlock(block string, allowed []string, seen map[string]bool) error {
	lines := strings.Split(block, "\n")
	fields := strings.Split(lines[0], " ")
	if len(fields) != 2 || !strings.HasPrefix(fields[0], "a/") || fields[1] != "b/"+fields[0][2:] {
		return errors.New("patch must modify an existing path without renames")
	}
	path := fields[0][2:]
	if !slices.Contains(allowed, path) || seen[path] {
		return errors.New("patch contains a duplicate or disallowed path")
	}
	seen[path] = true
	i := 1
	if i < len(lines) && strings.HasPrefix(lines[i], "index ") {
		i++
	}
	if len(lines) <= i+2 || lines[i] != "--- a/"+path || lines[i+1] != "+++ b/"+path {
		return errors.New("patch file headers must match the allowed path; mode changes are not allowed")
	}
	if !strings.HasPrefix(lines[i+2], "@@ ") {
		return errors.New("patch is missing a unified hunk")
	}
	for _, line := range lines[i+2:] {
		if line != "" && !strings.ContainsRune(" +-\\", rune(line[0])) && !strings.HasPrefix(line, "@@ ") {
			return errors.New("patch contains unsupported metadata")
		}
	}
	return nil
}

func applyCandidate(ctx context.Context, dir string, s codingSpecimen, patch string) (string, error) {
	for _, path := range s.Allowed {
		if err := regularCandidatePath(dir, path); err != nil {
			return "", err
		}
	}
	file := filepath.Join(dir, "candidate.patch")
	if err := os.WriteFile(file, []byte(patch), 0600); err != nil {
		return "", err
	}
	if _, err := specimenGit(ctx, dir, "apply", "--check", "--index", "--", file); err != nil {
		return "", classifyApplyError(err)
	}
	if _, err := specimenGit(ctx, dir, "apply", "--index", "--", file); err != nil {
		return "", classifyApplyError(err)
	}
	changed, err := specimenGit(ctx, dir, "diff", "--cached", "--name-status")
	if err != nil {
		return "", err
	}
	for row := range strings.SplitSeq(strings.TrimSpace(changed), "\n") {
		status, path, ok := strings.Cut(row, "\t")
		if !ok || status != "M" || !slices.Contains(s.Allowed, path) {
			return "", patchRejection("patch must only modify allowed source files")
		}
	}
	if _, err := specimenGit(ctx, dir, "commit", "-qm", "Candidate"); err != nil {
		return "", err
	}
	sha, err := specimenGit(ctx, dir, "rev-parse", "HEAD")
	return strings.TrimSpace(sha), err
}

func repairPrompt(s codingSpecimen, a collectedAttempt, tools bool) string {
	if tools {
		return fmt.Sprintf("%s\nPrevious diff:\n%s\nBehavioral/apply feedback:\n%s\nEdit the allowed files directly in the workspace to resolve every issue above. This is the only repair.\n",
			s.Prompt, a.Text, a.Detail)
	}
	return fmt.Sprintf("%s\nPrevious submission:\n%s\nBehavioral/apply feedback:\n%s\nReturn one corrected complete patch against the ORIGINAL source above, not an incremental patch. This is the only repair.\n",
		s.Prompt, a.Text, a.Detail)
}

type patchRejection string

func (e patchRejection) Error() string { return string(e) }

func classifyApplyError(err error) error {
	var gitErr *specimenGitError
	if errors.As(err, &gitErr) && gitErr.exit == 128 && gitErr.malformed {
		return patchRejection("patch has malformed unified hunks")
	}
	if errors.As(err, &gitErr) && gitErr.exit == 1 {
		return patchRejection("patch does not apply to the original source")
	}
	return err
}

func regularCandidatePath(dir, path string) error {
	if filepath.IsAbs(path) || filepath.Clean(path) != path || strings.HasPrefix(path, "../") {
		return patchRejection("candidate path escapes its repository")
	}
	parts := strings.Split(filepath.ToSlash(path), "/")
	for i, part := range parts {
		dir = filepath.Join(dir, part)
		info, err := os.Lstat(dir)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || i == len(parts)-1 && !info.Mode().IsRegular() {
			return patchRejection("candidate path is not a regular source file")
		}
	}
	return nil
}
