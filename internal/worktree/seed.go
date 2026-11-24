package worktree

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/paths"
)

func seedWorktree(main, dest string, log io.Writer) {
	links, err := envLinks(main)
	if err != nil {
		fmt.Fprintf(log, "worktree-create: warning: seed %s: %v\n", includeFile, err)
	}
	for _, name := range append(links, ".env") {
		if err := seedPath(main, dest, name); err != nil {
			fmt.Fprintf(log, "worktree-create: warning: seed %s: %v\n", name, err)
		}
	}
}

// includeFile lists repo-relative paths or path.Match globs whose ignored entries a lane links from the primary.
const includeFile = ".worktreeinclude"

// envLinks is main's venv dirs plus its present gitignored paths matching includeFile, repo-relative, to link.
func envLinks(main string) ([]string, error) {
	var links []string
	for _, v := range []string{".venv", "venv"} {
		if info, err := os.Stat(filepath.Join(main, v)); err == nil && info.IsDir() {
			links = append(links, v)
		}
	}
	included, err := includedPaths(main)
	for _, p := range included {
		if !slices.Contains(links, p) {
			links = append(links, p)
		}
	}
	return links, err
}

// includedPaths is main's gitignored entries at or under an includeFile line; plain-untracked work never matches.
func includedPaths(main string) ([]string, error) {
	patterns, err := includePatterns(main)
	if err != nil || len(patterns) == 0 {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), seedProbeTimeout)
	defer cancel()
	ignored, err := gitCmd(ctx, "-C", main, "ls-files", "-z", "--others", "--ignored", "--exclude-standard",
		"--directory").Output()
	if err != nil {
		return nil, fmt.Errorf("git ls-files --ignored: %w", err)
	}
	var out []string
	for e := range strings.SplitSeq(string(ignored), "\x00") {
		e = strings.TrimSuffix(e, "/")
		for _, m := range includedUnder(main, e, patterns) {
			// a shared __pycache__ mixes two trees' bytecode; a listed parent already covers its children
			if !strings.Contains("/"+m+"/", "/__pycache__/") &&
				!slices.ContainsFunc(out, func(o string) bool { return m == o || strings.HasPrefix(m, o+"/") }) {
				out = append(out, m)
			}
		}
	}
	return out, nil
}

// includedUnder is e when a pattern covers it, else each present literal pattern inside e (git collapses ignored dirs).
func includedUnder(main, e string, patterns []string) []string {
	if e == "" {
		return nil
	}
	if slices.ContainsFunc(patterns, func(p string) bool { return includes(p, e) }) {
		return []string{e}
	}
	var out []string
	for _, p := range patterns {
		if strings.HasPrefix(p, e+"/") && !strings.ContainsAny(p, `*?[\`) && paths.FileExists(filepath.Join(main, p)) {
			out = append(out, p)
		}
	}
	return out
}

// includePatterns is main's includeFile lines, slash-trimmed, minus blanks and # comments; no file is none.
func includePatterns(main string) ([]string, error) {
	data, err := os.ReadFile(filepath.Join(main, includeFile))
	if os.IsNotExist(err) {
		return nil, nil
	}
	var patterns []string
	for line := range strings.SplitSeq(string(data), "\n") {
		if p := strings.Trim(strings.TrimSpace(line), "/"); p != "" && !strings.HasPrefix(p, "#") {
			patterns = append(patterns, p)
		}
	}
	return patterns, err
}

// includes reports whether entry is p, lies under p, or matches p as a path.Match glob.
func includes(p, entry string) bool {
	ok, _ := path.Match(p, entry)
	return ok || entry == p || strings.HasPrefix(entry, p+"/")
}

func seedPath(main, dest, name string) error {
	source, err := filepath.Abs(filepath.Join(main, name))
	if err != nil {
		return err
	}
	info, err := os.Stat(source)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	target := filepath.Join(dest, name)
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		return err
	}
	if ignored, err := seedIgnored(dest, name, info.IsDir()); err != nil || !ignored {
		return err
	}
	if name == ".env" {
		return copyEnvFile(source, target, info.Mode().Perm())
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	if err := os.Symlink(source, target); err != nil {
		return err
	}
	return excludeSymlink(dest, name)
}

// seedProbeTimeout bounds the git check-ignore that gates seeding a path into a new worktree.
const seedProbeTimeout = 10 * time.Second

// seedIgnored reports whether name is git-ignored in dest; the dest branch's rules govern what may be seeded.
func seedIgnored(dest, name string, dir bool) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), seedProbeTimeout)
	defer cancel()
	probe := name
	if dir {
		// a `.venv/` rule only matches paths git treats as directories
		probe += "/"
	}
	return checkIgnored(ctx, dest, probe)
}

// checkIgnored runs git check-ignore for probe in dest: exit 0 is ignored, the clean answer exit 1 is not.
func checkIgnored(ctx context.Context, dest, probe string) (bool, error) {
	if err := gitCmd(ctx, "-C", dest, "check-ignore", "-q", probe).Run(); err != nil {
		if code, isExit := asExitErr(err); isExit && code == 1 {
			return false, nil
		}
		return false, fmt.Errorf("git check-ignore %s: %w", probe, err)
	}
	return true, nil
}

// excludeSymlink adds /name to the repo's info/exclude when a directory-only rule leaves the seeded symlink untracked.
func excludeSymlink(dest, name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), seedProbeTimeout)
	defer cancel()
	if ignored, err := checkIgnored(ctx, dest, name); err != nil || ignored {
		return err
	}
	out, err := gitCmd(ctx, "-C", dest, "rev-parse", "--path-format=absolute", "--git-path", "info/exclude").Output()
	if err != nil {
		return fmt.Errorf("git rev-parse --git-path info/exclude: %w", err)
	}
	file, line := strings.TrimSpace(string(out)), "/"+name+"\n"
	data, _ := os.ReadFile(file)
	if strings.Contains("\n"+string(data), "\n"+line) {
		return nil
	}
	// starts on its own row when the file lacks a final newline
	return paths.AppendLineRepair(file, []byte(line))
}

// copyEnvFile copies source to a new target with perm, removing a partial target on failure.
func copyEnvFile(source, target string, perm os.FileMode) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	if copyErr == nil {
		copyErr = out.Chmod(perm)
	}
	err = cmp.Or(copyErr, out.Close())
	if err != nil {
		_ = os.Remove(target)
	}
	return err
}
