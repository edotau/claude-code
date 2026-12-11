package statusline

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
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
	_, _, root := resolveCheckout(cwd)
	return root
}

func resolveCheckout(cwd string) (repo, commonDir, root string) {
	probe := cwd
	if probe == "" {
		probe = "."
	}
	repo, err := paths.RepoRoot(probe)
	if err != nil {
		return "", "", cwd
	}
	commonDir, _ = paths.GitCommonDir(repo)
	if commonDir != "" && filepath.Base(commonDir) == ".git" {
		return repo, commonDir, filepath.Dir(commonDir)
	}
	return repo, commonDir, repo
}

// treeDiffStat counts the branch's lines against its base (committed, uncommitted and untracked) and names the
// base's kind ("pin", "fork" or ""); ok=false means no repository or git ran out of time.
func treeDiffStat(cwd string) (adds, dels int, kind string, ok bool) {
	if cwd == "" {
		cwd = "."
	}
	repo, commonDir, _ := resolveCheckout(cwd)
	return treeDiffStatRepo(cwd, repo, commonDir)
}

func treeDiffStatRepo(cwd, repo, commonDir string) (adds, dels int, kind string, ok bool) {
	if cwd == "" {
		cwd = "."
	}
	if repo == "" {
		return 0, 0, "", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), gitDiffTimeout)
	defer cancel()
	untracked := make(chan int, 1)
	go func() { untracked <- untrackedLines(ctx, cwd) }()
	base, kind := branchBaseWithCommon(ctx, cwd, repo, commonDir)
	if base == "" {
		base = "HEAD"
	}
	out, err := gitRaw(ctx, cwd, "diff", "--numstat", "--no-ext-diff", "--no-textconv", base)
	if err != nil && ctx.Err() == nil {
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
func branchBase(ctx context.Context, cwd, repo string) (base, kind string) {
	commonDir, _ := paths.GitCommonDir(repo)
	return branchBaseWithCommon(ctx, cwd, repo, commonDir)
}

func branchBaseWithCommon(ctx context.Context, cwd, repo, commonDir string) (base, kind string) {
	gitDir := repoGitDir(repo, commonDir)
	branch := readHeadBranch(gitDir)
	var up string
	if branch != "" && commonDir != "" {
		cfg := readBranchConfig(commonDir, branch)
		for _, c := range [...]struct{ ref, kind string }{{cfg.pin, "pin"}, {cfg.fork, "fork"}} {
			if sha := resolveCommit(ctx, cwd, c.ref); sha != "" {
				return sha, c.kind
			}
		}
		up = cfg.upstream()
	}
	def := readDefaultBranch(commonDir)
	if def == "" {
		return "", ""
	}
	if strings.TrimPrefix(def, "origin/") == branch {
		if sha := readLooseRef(commonDir, "refs/remotes/"+def); sha != "" {
			return sha, ""
		}
		if up != "" {
			if sha := resolveRefOrCommit(ctx, cwd, commonDir, up); sha != "" {
				return sha, ""
			}
		}
		return "", ""
	}
	if up != "" && strings.TrimPrefix(up, "origin/") != strings.TrimPrefix(def, "origin/") {
		if sha := resolveRefOrCommit(ctx, cwd, commonDir, up); sha != "" {
			return sha, ""
		}
	}
	if headSHA, defSHA := readBranchSHA(commonDir, branch), resolveDefaultSHA(commonDir, def); headSHA != "" && headSHA == defSHA {
		return headSHA, ""
	}
	return gitLine(ctx, cwd, "merge-base", "HEAD", def), ""
}

func repoGitDir(repo, commonDir string) string {
	marker := filepath.Join(repo, ".git")
	fi, err := os.Stat(marker)
	if err != nil {
		return commonDir
	}
	if fi.IsDir() {
		return marker
	}
	data, err := os.ReadFile(marker)
	if err != nil {
		return commonDir
	}
	if val, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir:"); ok {
		dir := strings.TrimSpace(val)
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(repo, dir)
		}
		return filepath.Clean(dir)
	}
	return commonDir
}

func readHeadBranch(gitDir string) string {
	if gitDir == "" {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(string(data))
	if ref, ok := strings.CutPrefix(line, "ref: refs/heads/"); ok {
		return strings.TrimSpace(ref)
	}
	return ""
}

type gitBranchConfig struct {
	pin, fork, remote, merge string
}

func (c gitBranchConfig) upstream() string {
	short, ok := strings.CutPrefix(c.merge, "refs/heads/")
	if !ok || short == "" || c.remote == "" {
		return ""
	}
	if c.remote == "." {
		return short
	}
	return c.remote + "/" + short
}

func readBranchConfig(commonDir, branch string) gitBranchConfig {
	var cfg gitBranchConfig
	data, err := os.ReadFile(filepath.Join(commonDir, "config"))
	if err != nil {
		return cfg
	}
	header := `[branch "` + branch + `"]`
	inSection := false
	for line := range strings.SplitSeq(string(data), "\n") {
		s := strings.TrimSpace(line)
		if strings.HasPrefix(s, "[") {
			inSection = s == header
			continue
		}
		if !inSection {
			continue
		}
		k, v, ok := strings.Cut(s, "=")
		if !ok {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "claudebase":
			cfg.pin = strings.TrimSpace(v)
		case "claudeforkpoint":
			cfg.fork = strings.TrimSpace(v)
		case "remote":
			cfg.remote = strings.TrimSpace(v)
		case "merge":
			cfg.merge = strings.TrimSpace(v)
		}
	}
	return cfg
}

func readBranchSHA(commonDir, branch string) string {
	if branch == "" {
		return ""
	}
	return readLooseRef(commonDir, "refs/heads/"+branch)
}

func resolveDefaultSHA(commonDir, def string) string {
	if strings.Contains(def, "/") {
		return readLooseRef(commonDir, "refs/remotes/"+def)
	}
	return readLooseRef(commonDir, "refs/heads/"+def)
}

func resolveRefOrCommit(ctx context.Context, cwd, commonDir, ref string) string {
	if strings.Contains(ref, "/") {
		if sha := readLooseRef(commonDir, "refs/remotes/"+ref); sha != "" {
			return sha
		}
	} else if sha := readLooseRef(commonDir, "refs/heads/"+ref); sha != "" {
		return sha
	}
	return resolveCommit(ctx, cwd, ref)
}

func readDefaultBranch(commonDir string) string {
	if commonDir == "" {
		return ""
	}
	if data, err := os.ReadFile(filepath.Join(commonDir, "refs/remotes/origin/HEAD")); err == nil {
		if ref, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "ref: refs/remotes/"); ok {
			return strings.TrimSpace(ref)
		}
	}
	for _, name := range []string{"main", "master"} {
		if readLooseRef(commonDir, "refs/heads/"+name) != "" {
			return name
		}
	}
	return ""
}

func readLooseRef(commonDir, ref string) string {
	if commonDir == "" {
		return ""
	}
	if data, err := os.ReadFile(filepath.Join(commonDir, filepath.FromSlash(ref))); err == nil {
		if sha := strings.TrimSpace(string(data)); len(sha) >= 40 && !strings.HasPrefix(sha, "ref:") {
			return sha
		}
	}
	data, err := os.ReadFile(filepath.Join(commonDir, "packed-refs"))
	if err != nil {
		return ""
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if line == "" || line[0] == '#' || line[0] == '^' {
			continue
		}
		sha, name, ok := strings.Cut(line, " ")
		if ok && strings.TrimSpace(name) == ref {
			return sha
		}
	}
	return ""
}

func resolveCommit(ctx context.Context, cwd, ref string) string {
	if ref == "" || strings.HasPrefix(ref, "-") {
		return ""
	}
	return gitLine(ctx, cwd, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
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
