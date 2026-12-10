package analyze

import (
	"bytes"
	"context"
	"fmt"
	goformat "go/format"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"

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

type extBatch struct {
	dir   string
	bin   string
	args  []string
	label string
	files []string
}

var lookPathCache sync.Map // key: PATH+"\x00"+name -> resolved string ("" if missing)

// FormatFiles formats each existing, formattable file using built-in or installed project/PATH formatters.
// Missing formatters and unmanaged projects are silent no-ops; file locks prevent concurrent format races.
func FormatFiles(ctx context.Context, files []string) FormatResult {
	var res FormatResult
	if len(files) == 0 {
		return res
	}
	seen := make(map[string]bool, len(files))
	mdByRoot := map[string][]string{}
	extByKey := map[string]*extBatch{}
	var extOrder []string
	before := map[string][]byte{}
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
		ext := strings.ToLower(filepath.Ext(f))
		if ext == ".go" {
			formatGoInProcess(f, &res)
			continue
		}
		unlock, free := fsx.TryLock(f)
		if !free {
			res.Pending = append(res.Pending, f)
			continue
		}
		if ext == ".md" {
			queueMarkdown(f, mdByRoot, before)
			defer unlock()
			continue
		}
		if queueExternal(ext, f, extByKey, &extOrder, before) {
			defer unlock()
			continue
		}
		unlock()
	}
	formatExternalBatches(ctx, extOrder, extByKey, before, &res)
	formatMarkdownGroups(ctx, mdByRoot, before, &res)
	return res
}

func queueMarkdown(file string, byRoot map[string][]string, before map[string][]byte) {
	root := findMarkdownRoot(file)
	if root == "" {
		return
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return
	}
	before[file] = data
	byRoot[root] = append(byRoot[root], file)
}

func queueExternal(
	ext, file string, byKey map[string]*extBatch, order *[]string, before map[string][]byte,
) bool {
	bin, args, label := pickExternalFormatter(ext, file)
	if bin == "" {
		return false
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	before[file] = data
	dir := filepath.Dir(file)
	key := dir + "\x00" + bin + "\x00" + strings.Join(args, "\x00")
	b := byKey[key]
	if b == nil {
		b = &extBatch{dir: dir, bin: bin, args: args, label: label}
		byKey[key] = b
		*order = append(*order, key)
	}
	b.files = append(b.files, file)
	return true
}

func formatExternalBatches(
	ctx context.Context, order []string, byKey map[string]*extBatch, before map[string][]byte, res *FormatResult,
) {
	for _, key := range order {
		b := byKey[key]
		if ctx.Err() != nil {
			res.Pending = append(res.Pending, b.files...)
			continue
		}
		argv := make([]string, 0, len(b.args)+len(b.files))
		argv = append(argv, b.args...)
		argv = append(argv, b.files...)
		runRes, err := proc.Run(ctx, proc.Spec{Dir: b.dir, Name: b.bin, Args: argv})
		if err != nil {
			recordFormatErr(ctx, b.files, b.label, err, runRes.Stderr, res)
			continue
		}
		for _, f := range b.files {
			if after, err := os.ReadFile(f); err == nil && !bytes.Equal(after, before[f]) {
				res.Formatted = append(res.Formatted, f)
			}
		}
	}
}

func formatMarkdownGroups(
	ctx context.Context, byRoot map[string][]string, before map[string][]byte, res *FormatResult,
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
			if after, err := os.ReadFile(f); err == nil && !bytes.Equal(after, before[f]) {
				res.Formatted = append(res.Formatted, f)
			}
		}
	}
}

// formatGoInProcess formats Go source via stdlib go/format with zero subprocesses and preserves permissions.
func formatGoInProcess(file string, res *FormatResult) {
	f, free, err := fsx.OpenLocked(file)
	if !free {
		res.Pending = append(res.Pending, file)
		return
	}
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		return
	}
	src, err := readOpenedFile(f, info.Size())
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
	if err := fsx.WriteAtomicNoSync(file, formatted, mode); err != nil {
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
		if p := cachedLookPath("shfmt"); p != "" {
			return p, []string{"-w"}, "shfmt"
		}
	case ".rs":
		if p := cachedLookPath("rustfmt"); p != "" {
			return p, nil, "rustfmt"
		}
	case ".toml":
		if findAncestorFile(dir, taploConfigs) != "" {
			if p := cachedLookPath("taplo"); p != "" {
				return p, []string{"fmt"}, "taplo"
			}
		}
	}
	return "", nil, ""
}

func cachedLookPath(name string) string {
	key := os.Getenv("PATH") + "\x00" + name
	if v, ok := lookPathCache.Load(key); ok {
		return v.(string)
	}
	p, err := exec.LookPath(name)
	if err != nil {
		p = ""
	}
	lookPathCache.Store(key, p)
	return p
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
	return cachedLookPath(globalName)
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
