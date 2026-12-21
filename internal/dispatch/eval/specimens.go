package eval

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/platform/proc"
)

type codingSpecimen struct {
	Name       string   `json:"name"`
	Base       string   `json:"base"`
	Allowed    []string `json:"allowed"`
	Context    []string `json:"context"`
	Task       string   `json:"task"`
	Prompt     string   `json:"prompt"`
	PromptHash string   `json:"prompt_sha256"`
}

func codingSpecimens() []codingSpecimen {
	return []codingSpecimen{
		{Name: "script", Base: scriptBase,
			Allowed: []string{"internal/platform/proc/interp.go", "internal/dispatch/codemode/codemode.go", "internal/tools/ctxstore/exec.go"},
			Task:    "Repeated code-mode Python scripts must honor changes to .python-version, explicit PYENV_VERSION selection, and shim delegation when PYENV_DIR is set. Fix stale interpreter resolution while preserving unrelated behavior."},
		{Name: "cursor", Base: cursorBase,
			Allowed: []string{"internal/dispatch/coord/messages.go"},
			Context: []string{"internal/dispatch/coord/store.go"},
			Task:    "Message replay must preserve fresh messages before an expired 8 KiB tail, exclude stale rows, isolate sessions, and deliver a new row exactly once across concurrent readers sharing a cursor. Fix UnreadFor and its helpers."},
		{Name: "index", Base: cursorFix,
			Allowed: []string{"internal/bank/memory_md.go"},
			Task:    "Folded memory indexes must fit 12,000 bytes and 200 lines, including many repository sections. Preserve manual text; if it alone exceeds either budget, return an error and leave the file unchanged. Fix RenderHostIndex and WriteIndex and their helpers."},
	}
}

func freezeSpecimens(ctx context.Context, dir string, names []string, tools bool) ([]codingSpecimen, error) {
	byName := map[string]codingSpecimen{}
	for _, s := range codingSpecimens() {
		byName[s.Name] = s
	}
	out := make([]codingSpecimen, 0, len(names))
	for _, name := range names {
		s := byName[name]
		prompt, err := specimenPrompt(ctx, dir, s, tools)
		if err != nil {
			return nil, fmt.Errorf("load historical source for %s: %w", name, err)
		}
		s.Prompt, s.PromptHash = prompt, digest(prompt)
		out = append(out, s)
	}
	return out, nil
}

func specimenPrompt(ctx context.Context, dir string, s codingSpecimen, tools bool) (string, error) {
	if tools {
		return specimenToolsPrompt(s), nil
	}
	var b strings.Builder
	b.WriteString("Fix the Go regression described below using only the supplied source. Tools are disabled.\n")
	b.WriteString("Return only one git unified diff (diff --git, --- a/path, +++ b/path, @@ hunks). No prose or fences.\n")
	b.WriteString("Modify existing allowed files only; no renames, file creation, deletion, mode changes, or test/probe changes.\n")
	b.WriteString("Keep public signatures and unrelated behavior. The patch will be applied to the supplied original source and graded by behavioral probes.\n")
	fmt.Fprintf(&b, "Allowed paths: %s\nTask: %s\n", strings.Join(s.Allowed, ", "), s.Task)
	files := append(append([]string{}, s.Allowed...), s.Context...)
	for _, path := range files {
		body, err := command(ctx, dir, "git", "show", s.Base+":"+path)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "\nFILE %s\n```go\n%s\n```\n", path, body)
	}
	return b.String(), nil
}

func specimenToolsPrompt(s codingSpecimen) string {
	var b strings.Builder
	b.WriteString("Fix the Go regression described below directly in the workspace repository using your file, edit, and shell tools.\n")
	b.WriteString("Modify existing allowed files only; do not create, delete, or rename files, and do not leave untracked files.\n")
	b.WriteString("Keep public signatures and unrelated behavior. Your workspace git diff will be graded by hidden behavioral probes.\n")
	fmt.Fprintf(&b, "Allowed paths: %s\n", strings.Join(s.Allowed, ", "))
	if len(s.Context) > 0 {
		fmt.Fprintf(&b, "Context paths: %s\n", strings.Join(s.Context, ", "))
	}
	fmt.Fprintf(&b, "Task: %s\n", s.Task)
	return b.String()
}

func digest(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func specimenRepo(ctx context.Context, source, dir string, s codingSpecimen) error {
	archive := filepath.Join(dir, "source.tar")
	if _, err := command(ctx, source, "git", "archive", "--output="+archive, s.Base, "go.mod", "go.sum", "internal"); err != nil {
		return err
	}
	if _, err := command(ctx, dir, "tar", "-xf", archive); err != nil {
		return err
	}
	if err := os.Remove(archive); err != nil {
		return err
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "--", "go.mod", "go.sum", "internal"}, {"commit", "-qm", "Baseline"}} {
		if _, err := specimenGit(ctx, dir, args...); err != nil {
			return err
		}
	}
	return nil
}

func specimenGit(ctx context.Context, dir string, args ...string) (string, error) {
	env := make([]string, 0, len(os.Environ())+5)
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "GIT_") {
			env = append(env, e)
		}
	}
	env = append(env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_AUTHOR_DATE=2000-01-01T00:00:00Z", "GIT_COMMITTER_DATE=2000-01-01T00:00:00Z", "LC_ALL=C")
	prefix := []string{"-c", "core.hooksPath=" + os.DevNull, "-c", "commit.gpgsign=false", "-c", "user.name=Evaluation",
		"-c", "user.email=evaluation@example.invalid", "-c", "core.autocrlf=false"}
	res, err := proc.Run(ctx, proc.Spec{Dir: dir, Name: "git", Args: append(prefix, args...), Env: env})
	if err != nil {
		malformed := len(args) > 0 && args[0] == "apply" && malformedPatchDiagnostic(string(res.Stderr))
		return "", &specimenGitError{exit: res.ExitCode, cause: err, malformed: malformed}
	}
	return string(res.Stdout), nil
}

type specimenGitError struct {
	exit      int
	cause     error
	malformed bool
}

func malformedPatchDiagnostic(text string) bool {
	return strings.Contains(text, "error: corrupt patch at ") ||
		strings.Contains(text, "error: patch fragment without header at ") ||
		strings.Contains(text, "error: patch with only garbage at ") ||
		strings.Contains(text, "error: No valid patches in input")
}

func (e *specimenGitError) Error() string { return "isolated git operation failed" }

func (e *specimenGitError) Unwrap() error { return e.cause }
