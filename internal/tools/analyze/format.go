package analyze

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	goformat "go/format"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// FormatResult summarizes one multi-language formatting pass across a set of files.
type FormatResult struct {
	Formatted []string // files whose on-disk bytes changed
	Pending   []string // files skipped due to lock contention or context deadline
	Failures  []string // formatter error lines ("<tool> <file>: <reason>")
}

var (
	biomeConfigs    = []string{"biome.json", "biome.jsonc"}
	prettierConfigs = []string{
		".prettierrc", ".prettierrc.json", ".prettierrc.yml", ".prettierrc.yaml",
		".prettierrc.js", ".prettierrc.cjs", ".prettierrc.mjs",
		"prettier.config.js", "prettier.config.cjs", "prettier.config.mjs",
	}
	taploConfigs = []string{"taplo.toml", ".taplo.toml"}
)

// Formattable reports whether the harness has a built-in or opportunistic formatter for file's extension.
func Formattable(file string) bool {
	switch strings.ToLower(filepath.Ext(file)) {
	case ".go", ".md", ".py", ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs", ".css", ".html", ".sh", ".bash", ".rs", ".toml":
		return true
	}
	return false
}

// FormatFiles formats each existing, formattable file using built-in or installed project/PATH formatters.
// Missing formatters and unmanaged projects are silent no-ops; file locks prevent concurrent format races.
func FormatFiles(ctx context.Context, files []string) FormatResult {
	var res FormatResult
	seen := make(map[string]bool, len(files))
	mdByRoot := map[string][]string{}
	mdBefore := map[string][sha256.Size]byte{}
	for _, raw := range files {
		f := filepath.Clean(raw)
		if f == "" || seen[f] || !Formattable(f) {
			continue
		}
		seen[f] = true
		if ctx.Err() != nil {
			res.Pending = append(res.Pending, f)
			continue
		}
		unlock, free := fsx.TryLock(f)
		if !free {
			res.Pending = append(res.Pending, f)
			continue
		}
		if strings.EqualFold(filepath.Ext(f), ".md") {
			queueMarkdown(f, mdByRoot, mdBefore)
			defer unlock()
			continue
		}
		formatSingle(ctx, f, &res)
		unlock()
	}
	formatMarkdownGroups(ctx, mdByRoot, mdBefore, &res)
	return res
}

func queueMarkdown(file string, byRoot map[string][]string, before map[string][sha256.Size]byte) {
	root := findMarkdownRoot(file)
	if root == "" {
		return
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return
	}
	before[file] = sha256.Sum256(data)
	byRoot[root] = append(byRoot[root], file)
}

func formatMarkdownGroups(
	ctx context.Context, byRoot map[string][]string, before map[string][sha256.Size]byte, res *FormatResult,
) {
	for _, root := range slices.Sorted(maps.Keys(byRoot)) {
		group := byRoot[root]
		if ctx.Err() != nil {
			res.Pending = append(res.Pending, group...)
			continue
		}
		if err := FixMarkdown(ctx, root, group, ""); err != nil {
			recordFormatErr(ctx, group, "mdsmith", err, nil, res)
			continue
		}
		for _, f := range group {
			if after, err := os.ReadFile(f); err == nil && sha256.Sum256(after) != before[f] {
				res.Formatted = append(res.Formatted, f)
			}
		}
	}
}

func formatSingle(ctx context.Context, file string, res *FormatResult) {
	ext := strings.ToLower(filepath.Ext(file))
	if ext == ".go" {
		formatGoInProcess(file, res)
		return
	}
	bin, args, label := pickExternalFormatter(ext, file)
	if bin == "" {
		return
	}
	before, err := os.ReadFile(file)
	if err != nil {
		return // missing or unreadable; leave untouched
	}
	sumBefore := sha256.Sum256(before)
	runRes, err := proc.Run(ctx, proc.Spec{Dir: filepath.Dir(file), Name: bin, Args: append(args, file)})
	if err != nil {
		recordFormatErr(ctx, []string{file}, label, err, runRes.Stderr, res)
		return
	}
	if after, err := os.ReadFile(file); err == nil && sha256.Sum256(after) != sumBefore {
		res.Formatted = append(res.Formatted, file)
	}
}

// formatGoInProcess formats Go source via stdlib go/format with zero subprocesses and preserves permissions.
func formatGoInProcess(file string, res *FormatResult) {
	info, err := os.Stat(file)
	if err != nil || info.IsDir() {
		return
	}
	src, err := os.ReadFile(file)
	if err != nil {
		return
	}
	formatted, err := goformat.Source(src)
	if err != nil {
		res.Failures = append(res.Failures, fmt.Sprintf("gofmt %s: %v", file, err))
		return
	}
	if bytes.Equal(src, formatted) {
		return
	}
	mode := info.Mode().Perm()
	if mode == 0 {
		mode = 0o644
	}
	if err := fsx.WriteAtomic(file, formatted, mode); err != nil {
		res.Failures = append(res.Failures, fmt.Sprintf("gofmt %s: %v", file, err))
		return
	}
	res.Formatted = append(res.Formatted, file)
}

func pickExternalFormatter(ext, file string) (bin string, args []string, label string) {
	dir := filepath.Dir(file)
	switch ext {
	case ".py":
		if p := findBin(dir, ".venv/bin/ruff", "ruff"); p != "" {
			return p, []string{"format", "--quiet"}, "ruff"
		}
		if p := findBin(dir, ".venv/bin/black", "black"); p != "" {
			return p, []string{"-q"}, "black"
		}
	case ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs", ".css", ".html":
		if findAncestorFile(dir, biomeConfigs) != "" {
			if p := findBin(dir, "node_modules/.bin/biome", "biome"); p != "" {
				return p, []string{"format", "--write"}, "biome"
			}
		}
		if findAncestorFile(dir, prettierConfigs) != "" {
			if p := findBin(dir, "node_modules/.bin/prettier", "prettier"); p != "" {
				return p, []string{"--write", "--log-level", "error"}, "prettier"
			}
		}
	case ".sh", ".bash":
		if p, err := exec.LookPath("shfmt"); err == nil {
			return p, []string{"-w"}, "shfmt"
		}
	case ".rs":
		if p, err := exec.LookPath("rustfmt"); err == nil {
			return p, nil, "rustfmt"
		}
	case ".toml":
		if findAncestorFile(dir, taploConfigs) != "" {
			if p, err := exec.LookPath("taplo"); err == nil {
				return p, []string{"fmt"}, "taplo"
			}
		}
	}
	return "", nil, ""
}

func findBin(startDir, relLocal, globalName string) string {
	for dir := startDir; ; dir = filepath.Dir(dir) {
		cand := filepath.Join(dir, relLocal)
		if info, err := os.Stat(cand); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return cand
		}
		if filepath.Dir(dir) == dir {
			break
		}
	}
	if p, err := exec.LookPath(globalName); err == nil {
		return p
	}
	return ""
}

func findAncestorFile(startDir string, names []string) string {
	for dir := startDir; ; dir = filepath.Dir(dir) {
		for _, name := range names {
			if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
				return dir
			}
		}
		if filepath.Dir(dir) == dir {
			return ""
		}
	}
}

// findMarkdownRoot returns the nearest ancestor with .mdsmith.yml, excluding the memory bank directory.
func findMarkdownRoot(file string) string {
	memDir := filepath.Join(paths.ConfigDir(), "memory")
	if inMem, err := fsx.Within(memDir, file); err == nil && inMem {
		return ""
	}
	return findAncestorFile(filepath.Dir(file), []string{".mdsmith.yml"})
}

func recordFormatErr(ctx context.Context, files []string, tool string, err error, stderr []byte, res *FormatResult) {
	if ctx.Err() != nil {
		res.Pending = append(res.Pending, files...)
		return
	}
	reason, _, _ := strings.Cut(strings.TrimSpace(string(stderr)), "\n")
	if reason == "" {
		reason = err.Error()
	}
	res.Failures = append(res.Failures, tool+" "+strings.Join(files, ", ")+": "+reason)
}
