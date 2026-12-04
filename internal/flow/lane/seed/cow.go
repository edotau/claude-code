// Package seed opportunistically copies untracked caches into an already-created lane worktree.
package seed

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// Seed uses common dependency and build caches; failure to copy an asset leaves a normal unseeded worktree.
func Seed(ctx context.Context, baseDir, dstDir string) error {
	return SeedPaths(ctx, baseDir, dstDir, []string{
		"node_modules", ".venv", "venv", ".cache", "target", "dist", "build", ".next", ".turbo",
	})
}

// SeedPaths accepts top-level asset names only. Tracked, existing and symlink-root assets are never replaced.
func SeedPaths(ctx context.Context, baseDir, dstDir string, assets []string) error {
	base, err := fsx.Canonical(baseDir)
	if err != nil {
		return err
	}
	dst, err := fsx.Canonical(dstDir)
	if err != nil {
		return err
	}
	if base == dst {
		return nil
	}
	tracked, err := trackedRoots(ctx, base, dst)
	if err != nil {
		return err
	}
	for _, name := range assets {
		if !assetName(name) {
			return fmt.Errorf("seed asset must be a top-level name: %q", name)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !tracked[name] {
			if err := copyAsset(ctx, base, dst, name); err != nil {
				return err
			}
		}
	}
	return nil
}

func assetName(name string) bool {
	return name != "" && name != "." && name != ".." && name != ".git" &&
		!strings.ContainsAny(name, "/\\\x00") && !strings.HasPrefix(name, ".lane-seed-")
}

func trackedRoots(ctx context.Context, dirs ...string) (map[string]bool, error) {
	roots := make(map[string]bool)
	for _, dir := range dirs {
		files, err := proc.GitNUL(ctx, dir, "--no-optional-locks", "ls-files", "--cached", "-z")
		if err != nil {
			return nil, err
		}
		for _, file := range files {
			root, _, _ := strings.Cut(file, "/")
			roots[root] = true
		}
	}
	return roots, nil
}

func copyAsset(ctx context.Context, base, dst, name string) error {
	source, target := filepath.Join(base, name), filepath.Join(dst, name)
	info, err := os.Lstat(source)
	if err != nil || (!info.IsDir() && !info.Mode().IsRegular()) {
		return nil
	}
	if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		return nil
	}
	inside, err := fsx.Within(source, dst)
	if err != nil || inside {
		return nil
	}
	return stageAsset(ctx, source, target, dst, name)
}

func stageAsset(ctx context.Context, source, target, dst, name string) error {
	staging, err := os.MkdirTemp(dst, ".lane-seed-")
	if err != nil {
		return nil
	}
	defer func() { _ = os.RemoveAll(staging) }()
	staged := filepath.Join(staging, name)
	if !copyCoW(ctx, source, staged) {
		if err := os.RemoveAll(staged); err != nil {
			return nil
		}
		if _, err := proc.Run(ctx, proc.Spec{Name: "cp", Args: []string{"-R", "-P", "-p", source, staged}}); err != nil {
			return ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Never merge partial cache contents into an asset created while the copy was in progress.
	if _, err := os.Lstat(target); errors.Is(err, os.ErrNotExist) {
		_ = os.Rename(staged, target)
	}
	return nil
}

func copyCoW(ctx context.Context, source, target string) bool {
	args := []string{"-R", "-P", "-p"}
	switch runtime.GOOS {
	case "darwin":
		args = append(args, "-c")
	case "linux":
		args = append(args, "--reflink=auto")
	default:
		return false
	}
	_, err := proc.Run(ctx, proc.Spec{Name: "cp", Args: append(args, source, target)})
	return err == nil
}
