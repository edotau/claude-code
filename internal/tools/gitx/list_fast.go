package gitx

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/platform/paths"
)

// ListRefsAny returns literal prefix matches for any of prefixes in one pass over git refs.
func ListRefsAny(ctx context.Context, repo string, prefixes ...string) (map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if values, ok, err := listRefsFiles(repo, prefixes); ok {
		return values, err
	}
	return listRefsGit(ctx, repo, prefixes)
}

func listRefsGit(ctx context.Context, repo string, prefixes []string) (map[string]string, error) {
	result, err := command(ctx, repo, true, "", "for-each-ref", "--format=%(refname)%00%(objectname)", "refs/")
	if err != nil {
		return nil, err
	}
	values := make(map[string]string)
	for line := range strings.SplitSeq(strings.TrimSuffix(string(result.Stdout), "\n"), "\n") {
		name, oid, ok := strings.Cut(line, "\x00")
		if ok && hasAnyPrefix(name, prefixes) {
			values[name] = oid
		}
	}
	return values, nil
}

// listRefsFiles reads packed-refs and targeted loose ref files directly; reftable or symrefs fall back to git.
func listRefsFiles(repo string, prefixes []string) (map[string]string, bool, error) {
	commonDir, err := paths.GitCommonDir(repo)
	if err != nil {
		return nil, false, nil
	}
	if _, err := os.Stat(filepath.Join(commonDir, "reftable")); err == nil {
		return nil, false, nil
	}
	values := make(map[string]string)
	if err := readPackedRefs(filepath.Join(commonDir, "packed-refs"), prefixes, values); err != nil {
		return nil, false, nil
	}
	for _, dir := range looseRoots(commonDir, prefixes) {
		if ok := walkLooseRefs(commonDir, dir, prefixes, values); !ok {
			return nil, false, nil
		}
	}
	return values, true, nil
}

func readPackedRefs(path string, prefixes []string, dst map[string]string) error {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !containsAnyPrefix(raw, prefixes) {
		return nil
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		if line == "" || line[0] == '#' || line[0] == '^' {
			continue
		}
		oid, name, ok := strings.Cut(line, " ")
		if ok && hasAnyPrefix(name, prefixes) && validOID(oid) {
			dst[name] = oid
		}
	}
	return nil
}

func containsAnyPrefix(raw []byte, prefixes []string) bool {
	for _, p := range prefixes {
		if bytes.Contains(raw, []byte(p)) {
			return true
		}
	}
	return false
}

// looseRoots narrows loose-ref traversal to each prefix's deepest directory under commonDir/refs.
func looseRoots(commonDir string, prefixes []string) []string {
	seen := make(map[string]bool, len(prefixes))
	out := make([]string, 0, len(prefixes))
	for _, p := range prefixes {
		rel := looseDirForPrefix(p)
		full := filepath.Join(commonDir, filepath.FromSlash(rel))
		if !seen[full] {
			seen[full] = true
			out = append(out, full)
		}
	}
	return out
}

func looseDirForPrefix(prefix string) string {
	if !strings.HasPrefix(prefix, "refs/") {
		return "refs"
	}
	trimmed := strings.TrimSuffix(prefix, "/")
	if strings.HasSuffix(prefix, "/") {
		return trimmed
	}
	if slash := strings.LastIndexByte(trimmed, '/'); slash > 0 {
		return trimmed[:slash]
	}
	return "refs"
}

func walkLooseRefs(commonDir, root string, prefixes []string, dst map[string]string) bool {
	info, err := os.Stat(root)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if err != nil || !info.IsDir() {
		return false
	}
	ok := true
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || strings.HasSuffix(d.Name(), ".lock") {
			return nil
		}
		rel, err := filepath.Rel(commonDir, p)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(rel)
		if !hasAnyPrefix(name, prefixes) {
			return nil
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		val := strings.TrimSpace(string(raw))
		if !validOID(val) {
			ok = false
			return fs.SkipAll
		}
		dst[name] = val
		return nil
	})
	return ok && err == nil
}

func hasAnyPrefix(name string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}
