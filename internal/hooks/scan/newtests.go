package scan

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
)

var (
	goTestDecl = regexp.MustCompile(`(?m)^func\s+((?:Test|Benchmark|Fuzz|Example)[A-Za-z0-9_]*)\s*\(`)
	pyTestDecl = regexp.MustCompile(`(?m)^\s*(?:async\s+)?def\s+(test_[A-Za-z0-9_]*)\s*\(`)
	jsTestDecl = regexp.MustCompile(`(?m)^\s*(?:test|it)(?:\.(?:only|skip|todo|each))?\s*\(`)
)

// newTestsCheck denies new test files or functions while code is uncommitted, and asks once committed.
func (s *source) newTestsCheck(in event.HookInput, c call) (event.PermissionVerdict, string) {
	if c.kind != kindWrite {
		return "", ""
	}
	for _, p := range c.paths {
		if !isTestFilePath(p) || underTmp(p) || underSystemTemp(p) {
			continue
		}
		if !isNewTestWrite(p, in) {
			continue
		}
		if repoHasUncommittedCode(filepath.Dir(p)) {
			return event.VerdictDeny, "finish, verify and commit the code before writing new tests (" + filepath.Base(p) + ")"
		}
		return event.VerdictAsk, "adding new tests (" + filepath.Base(p) + ") waits for the owner"
	}
	return "", ""
}

func isTestFilePath(p string) bool {
	base := strings.ToLower(filepath.Base(p))
	switch {
	case strings.HasSuffix(base, "_test.go"):
		return true
	case strings.HasSuffix(base, "_test.py"), strings.HasPrefix(base, "test_") && strings.HasSuffix(base, ".py"):
		return true
	case strings.HasSuffix(base, ".test.ts"), strings.HasSuffix(base, ".test.tsx"),
		strings.HasSuffix(base, ".test.js"), strings.HasSuffix(base, ".test.mjs"),
		strings.HasSuffix(base, ".spec.ts"), strings.HasSuffix(base, ".spec.tsx"),
		strings.HasSuffix(base, ".spec.js"):
		return true
	}
	return false
}

func underSystemTemp(p string) bool {
	root := strings.TrimSpace(os.TempDir())
	if root == "" {
		return false
	}
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	real := resolveExisting(p)
	return real == root || strings.HasPrefix(real, root+string(filepath.Separator))
}

func isNewTestWrite(p string, in event.HookInput) bool {
	raw, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	if err != nil {
		return false
	}
	write, ok := in.ToolWrite()
	if !ok {
		return false
	}
	after, ok := applyWrite(string(raw), write)
	if !ok {
		return false
	}
	return addsTestDecl(p, string(raw), after)
}

func addsTestDecl(p, before, after string) bool {
	lower := strings.ToLower(filepath.Base(p))
	switch {
	case strings.HasSuffix(lower, ".go"):
		return hasNewMatchName(goTestDecl, before, after)
	case strings.HasSuffix(lower, ".py"):
		return hasNewMatchName(pyTestDecl, before, after)
	default:
		return len(jsTestDecl.FindAllStringIndex(after, -1)) > len(jsTestDecl.FindAllStringIndex(before, -1))
	}
}

func hasNewMatchName(re *regexp.Regexp, before, after string) bool {
	seen := map[string]bool{}
	for _, m := range re.FindAllStringSubmatch(before, -1) {
		if len(m) > 1 {
			seen[m[1]] = true
		}
	}
	for _, m := range re.FindAllStringSubmatch(after, -1) {
		if len(m) > 1 && !seen[m[1]] {
			return true
		}
	}
	return false
}

func repoHasUncommittedCode(dir string) bool {
	existing := resolveExisting(dir)
	for {
		if info, err := os.Stat(existing); err == nil && info.IsDir() {
			break
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return false
		}
		existing = parent
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", existing, "--no-optional-locks", "status", "--porcelain", "--untracked-files=normal")
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0")
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		if len(line) < 4 {
			continue
		}
		rel := strings.TrimSpace(line[3:])
		if _, renamed, ok := strings.Cut(rel, " -> "); ok {
			rel = renamed
		}
		rel = strings.Trim(rel, `"`)
		if rel == "" || isTestFilePath(rel) || isProseDocPath(rel) {
			continue
		}
		return true
	}
	return false
}

func isProseDocPath(p string) bool {
	ext := strings.ToLower(filepath.Ext(p))
	return ext == ".md" || ext == ".txt"
}
