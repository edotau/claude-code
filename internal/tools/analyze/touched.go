package analyze

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/platform/proc"
)

// worktreeChangedFiles lists repo-relative files changed against HEAD plus untracked ones; nil on any git error.
func worktreeChangedFiles(ctx context.Context, root string) []string {
	seen := map[string]bool{}
	for _, args := range [][]string{{"diff", "--name-only", "HEAD"}, {"ls-files", "--others", "--exclude-standard"}} {
		res, err := proc.Run(ctx, proc.Spec{Dir: root, Name: "git", Args: args})
		if err != nil {
			return nil
		}
		for line := range strings.SplitSeq(string(res.Stdout), "\n") {
			if f := strings.TrimSpace(line); f != "" {
				seen[filepath.ToSlash(f)] = true
			}
		}
	}
	out := make([]string, 0, len(seen))
	for f := range seen {
		out = append(out, f)
	}
	slices.Sort(out)
	return out
}

// benchPackage is one benchmark package with its directory and full dependency closure.
type benchPackage struct {
	arg, importPath, dir string
	deps                 []string
}

// touchedBenchPackages marks bench packages whose directory or dependency closure holds a changed file.
func touchedBenchPackages(ctx context.Context, root string, pkgs, changed []string) (map[string]bool, []string, error) {
	if len(changed) == 0 {
		return nil, nil, nil
	}
	listed, err := listBenchPackages(ctx, root, pkgs)
	if err != nil {
		return nil, nil, err
	}
	dirs, err := closureDirs(ctx, root, pkgs)
	if err != nil {
		return nil, nil, err
	}
	changedPkgs := map[string]bool{}
	for _, f := range changed {
		if ip, ok := owningPackage(filepath.Join(root, filepath.FromSlash(f)), root, dirs); ok {
			changedPkgs[ip] = true
		}
	}
	touched := make(map[string]bool, len(listed))
	var args []string
	for _, p := range listed {
		hit := changedPkgs[p.importPath] || slices.ContainsFunc(p.deps, func(d string) bool { return changedPkgs[d] })
		touched[p.importPath] = hit
		if hit {
			args = append(args, p.arg)
		}
	}
	return touched, args, nil
}

func listBenchPackages(ctx context.Context, root string, pkgs []string) ([]benchPackage, error) {
	format := "{{.ImportPath}}\t{{.Dir}}\t{{join .Deps \" \"}}"
	res, err := proc.Run(ctx, proc.Spec{Dir: root, Name: "go", Args: append([]string{"list", "-test", "-f", format}, pkgs...)})
	if err != nil {
		return nil, fmt.Errorf("go list failed: %s", tailProcOutput(res, err))
	}
	byDir := map[string]string{}
	for _, p := range pkgs {
		byDir[realDir(filepath.Join(root, p))] = p
	}
	var out []benchPackage
	testDeps := map[string][]string{}
	for line := range strings.SplitSeq(string(res.Stdout), "\n") {
		f := strings.SplitN(strings.TrimRight(line, "\r"), "\t", 3)
		if len(f) != 3 || strings.Contains(f[0], " [") {
			continue
		}
		if base, ok := strings.CutSuffix(f[0], ".test"); ok {
			testDeps[base] = normalizeTestDeps(strings.Fields(f[2]))
			continue
		}
		arg, ok := byDir[realDir(f[1])]
		if !ok {
			arg = f[0]
		}
		out = append(out, benchPackage{arg: arg, importPath: f[0], dir: f[1], deps: strings.Fields(f[2])})
	}
	for i := range out {
		out[i].deps = append(out[i].deps, testDeps[out[i].importPath]...)
	}
	return out, nil
}

func normalizeTestDeps(deps []string) []string {
	out := make([]string, 0, len(deps))
	for _, d := range deps {
		base, _, _ := strings.Cut(d, " [")
		out = append(out, base)
	}
	return out
}

func closureDirs(ctx context.Context, root string, pkgs []string) (map[string]string, error) {
	args := append([]string{"list", "-deps", "-test", "-f", "{{if not .Standard}}{{.Dir}}\t{{.ImportPath}}{{end}}"}, pkgs...)
	res, err := proc.Run(ctx, proc.Spec{Dir: root, Name: "go", Args: args})
	if err != nil {
		return nil, fmt.Errorf("go list -deps failed: %s", tailProcOutput(res, err))
	}
	dirs := map[string]string{}
	for line := range strings.SplitSeq(string(res.Stdout), "\n") {
		dir, ip, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if ok && !strings.Contains(ip, " [") && !strings.HasSuffix(ip, ".test") && !strings.HasSuffix(ip, "_test") {
			dirs[realDir(dir)] = ip
		}
	}
	return dirs, nil
}

func owningPackage(file, root string, dirs map[string]string) (string, bool) {
	root = realDir(root)
	for dir := realDir(filepath.Dir(file)); dir == root || strings.HasPrefix(dir, root+string(filepath.Separator)); dir = filepath.Dir(dir) {
		if ip, ok := dirs[dir]; ok {
			return ip, true
		}
		if dir == root {
			break
		}
	}
	return "", false
}

// realDir resolves symlinks so go list directories and the git root compare equal; it falls back to a clean path.
func realDir(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}
