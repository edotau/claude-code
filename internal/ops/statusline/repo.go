package statusline

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/proc"
)

// A slow git (network FS, huge index) must degrade to no diff counts, not stall the statusline.
const gitDiffTimeout = 700 * time.Millisecond

// Bound the untracked sweep so a stray build dir cannot charge thousands of reads to one render.
const (
	untrackedFileCap = 300
	untrackedByteCap = 2 << 20
)

// emptyTree is git's well-known empty tree, the diff base for a repository with no commits yet.
const emptyTree = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

// checkoutRoot is the main checkout holding cwd, so the path stays the same across linked worktrees; else cwd.
func checkoutRoot(cwd string) string {
	ctx, cancel := context.WithTimeout(context.Background(), gitDiffTimeout)
	defer cancel()
	common := gitLine(ctx, cwd, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if common == "" {
		return cwd
	}
	if filepath.Base(common) == ".git" {
		return filepath.Dir(common)
	}
	if top := gitLine(ctx, cwd, "rev-parse", "--show-toplevel"); top != "" {
		return top
	}
	return cwd
}

// treeDiffStat counts the branch's lines against its base (committed, uncommitted and untracked) and names the
// base's kind ("pin", "fork" or ""); ok=false means no repository or git ran out of time.
func treeDiffStat(cwd string) (adds, dels int, kind string, ok bool) {
	if cwd == "" {
		cwd = "."
	}
	ctx, cancel := context.WithTimeout(context.Background(), gitDiffTimeout)
	defer cancel()
	untracked := make(chan int, 1)
	go func() { untracked <- untrackedLines(ctx, cwd) }()
	base, kind := branchBase(ctx, cwd)
	if base == "" {
		base = "HEAD"
	}
	out, err := gitRaw(ctx, cwd, "diff", "--numstat", "--no-ext-diff", "--no-textconv", base)
	if err != nil && ctx.Err() == nil && gitLine(ctx, cwd, "rev-parse", "--is-inside-work-tree") == "true" {
		out, err = gitRaw(ctx, cwd, "diff", "--numstat", "--no-ext-diff", "--no-textconv", emptyTree)
	}
	if err != nil {
		cancel()
	}
	extra := <-untracked
	if err != nil || ctx.Err() != nil {
		return 0, 0, "", false
	}
	adds, dels = sumNumstat(out)
	return adds + extra, dels, kind, true
}

// branchBase is the diff base: a claudeBase pin, the claudeForkPoint, a non-default upstream, else the merge-base
// with the default branch (the upstream when on the default branch); "" when unknown.
func branchBase(ctx context.Context, cwd string) (base, kind string) {
	branch := gitLine(ctx, cwd, "rev-parse", "--abbrev-ref", "HEAD")
	if branch != "" && branch != "HEAD" {
		pin, fork := branchClaudeRefs(ctx, cwd, branch)
		for _, c := range [...]struct{ ref, kind string }{{pin, "pin"}, {fork, "fork"}} {
			if sha := resolveCommit(ctx, cwd, c.ref); sha != "" {
				return sha, c.kind
			}
		}
	}
	def := defaultBranch(ctx, cwd)
	if def == "" {
		return "", ""
	}
	if strings.TrimPrefix(def, "origin/") == branch {
		return gitLine(ctx, cwd, "rev-parse", "--verify", "--quiet", "@{upstream}"), ""
	}
	up := gitLine(ctx, cwd, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}")
	if up != "" && strings.TrimPrefix(up, "origin/") != strings.TrimPrefix(def, "origin/") {
		if sha := resolveCommit(ctx, cwd, up); sha != "" {
			return sha, ""
		}
	}
	return gitLine(ctx, cwd, "merge-base", "HEAD", def), ""
}

// branchClaudeRefs reads the branch's claudeBase and claudeForkPoint config in one git call; "" when unset.
func branchClaudeRefs(ctx context.Context, cwd, branch string) (pin, fork string) {
	pattern := `^branch\.` + regexp.QuoteMeta(branch) + `\.claude(base|forkpoint)$`
	for line := range strings.SplitSeq(gitLine(ctx, cwd, "config", "--get-regexp", pattern), "\n") {
		key, val, _ := strings.Cut(line, " ")
		switch {
		case strings.HasSuffix(key, ".claudebase"):
			pin = val
		case strings.HasSuffix(key, ".claudeforkpoint"):
			fork = val
		}
	}
	return pin, fork
}

func resolveCommit(ctx context.Context, cwd, ref string) string {
	if ref == "" || strings.HasPrefix(ref, "-") {
		return ""
	}
	return gitLine(ctx, cwd, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
}

// defaultBranch is origin/HEAD's target (e.g. "origin/main"), else a local main or master; "" if none.
func defaultBranch(ctx context.Context, cwd string) string {
	if ref := gitLine(ctx, cwd, "symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD"); ref != "" {
		return ref
	}
	for _, name := range []string{"main", "master"} {
		if gitLine(ctx, cwd, "rev-parse", "--verify", "--quiet", "refs/heads/"+name) != "" {
			return name
		}
	}
	return ""
}

// gitLine is the trimmed stdout of a read-only git call; "" on any failure.
func gitLine(ctx context.Context, cwd string, args ...string) string {
	out, err := gitRaw(ctx, cwd, args...)
	if err != nil {
		return ""
	}
	return out
}

func gitRaw(ctx context.Context, cwd string, args ...string) (string, error) {
	return proc.Git(ctx, cwd, append([]string{"--no-optional-locks"}, args...)...)
}

// sumNumstat totals `git diff --numstat` output, skipping binary files (reported as "-").
func sumNumstat(out string) (adds, dels int) {
	for line := range strings.SplitSeq(out, "\n") {
		f := strings.SplitN(line, "\t", 3)
		if len(f) < 3 {
			continue
		}
		a, aerr := strconv.Atoi(f[0])
		d, derr := strconv.Atoi(f[1])
		if aerr != nil || derr != nil {
			continue
		}
		adds += a
		dels += d
	}
	return adds, dels
}

// untrackedLines counts lines in untracked files, stopping early once ctx expires.
func untrackedLines(ctx context.Context, cwd string) int {
	files, err := proc.GitNUL(ctx, cwd, "--no-optional-locks", "ls-files", "--others", "--exclude-standard", "-z", "--", ":/")
	if err != nil {
		return 0
	}
	total := 0
	for i, rel := range files {
		if i >= untrackedFileCap || ctx.Err() != nil {
			break
		}
		total += fileLines(filepath.Join(cwd, rel)) // ls-files prints paths relative to the dir it ran in
	}
	return total
}

// fileLines counts lines of a small text file; binary (NUL in the head) or oversized counts zero.
func fileLines(path string) int {
	fi, err := os.Lstat(path) // Lstat: a symlink to a file elsewhere is not untracked lines
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > untrackedByteCap || fi.Size() == 0 {
		return 0
	}
	b, err := os.ReadFile(path)
	if err != nil || bytes.IndexByte(b[:min(len(b), 8192)], 0) >= 0 {
		return 0
	}
	return bytes.Count(bytes.TrimSuffix(b, []byte("\n")), []byte("\n")) + 1
}
