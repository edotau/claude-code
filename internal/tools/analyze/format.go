package analyze

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	goformat "go/format"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// FormatResult summarizes one multi-language formatting pass across a set of files.
type FormatResult struct {
	Formatted []string
	Pending   []string
	Failures  []string
}

var (
	biomeConfigs    = []string{"biome.json", "biome.jsonc"}
	prettierConfigs = []string{
		".prettierrc", ".prettierrc.json", ".prettierrc.yml", ".prettierrc.yaml",
		".prettierrc.js", ".prettierrc.cjs", ".prettierrc.mjs",
		"prettier.config.js", "prettier.config.cjs", "prettier.config.mjs",
	}
	taploConfigs = []string{"taplo.toml", ".taplo.toml"}
	clangConfigs = []string{".clang-format", "_clang-format"}
	ocamlConfigs = []string{".ocamlformat"}
	mixConfigs   = []string{"mix.exs"}
)

var formattableExts = map[string]bool{
	".go": true, ".md": true, ".mdx": true,
	".js": true, ".jsx": true, ".mjs": true, ".cjs": true,
	".ts": true, ".tsx": true, ".mts": true, ".cts": true,
	".html": true, ".htm": true, ".css": true, ".scss": true, ".sass": true, ".less": true,
	".vue": true, ".svelte": true, ".json": true, ".jsonc": true, ".yaml": true, ".yml": true,
	".toml": true, ".xml": true, ".graphql": true, ".gql": true,
	".py": true, ".pyi": true, ".sh": true, ".bash": true,
	".rs": true, ".zig": true, ".zon": true, ".d": true,
	".c": true, ".cc": true, ".cpp": true, ".cxx": true, ".c++": true,
	".h": true, ".hh": true, ".hpp": true, ".hxx": true, ".h++": true, ".ino": true,
	".kt": true, ".kts": true, ".dart": true,
	".ex": true, ".exs": true, ".eex": true, ".heex": true, ".leex": true, ".neex": true, ".sface": true,
	".ml": true, ".mli": true, ".gleam": true, ".hs": true,
	".clj": true, ".cljs": true, ".cljc": true, ".edn": true,
	".r": true, ".rb": true, ".rake": true, ".gemspec": true, ".ru": true, ".erb": true,
	".php": true, ".tf": true, ".tfvars": true, ".nix": true, ".tex": true,
}

// Formattable reports whether the harness has a built-in or opportunistic formatter for file's extension.
func Formattable(file string) bool {
	return formattableExts[strings.ToLower(filepath.Ext(file))]
}

// OpencodeNativeFormat reports whether OpenCode's built-in formatters own external formatting for file.
func OpencodeNativeFormat(file string) bool {
	ext := strings.ToLower(filepath.Ext(file))
	if ext == ".go" {
		return false
	}
	if ext == ".md" && (inMemoryDir(file) || findMarkdownRoot(file) != "") {
		return false
	}
	if ext == ".toml" && findAncestorFile(filepath.Dir(file), taploConfigs) != "" {
		return false
	}
	return formattableExts[ext]
}

type extSpec struct {
	dir        string
	bin        string
	args       []string
	label      string
	singleFile bool
}

type extBatch struct {
	dir   string
	bin   string
	args  []string
	label string
	files []string
}

var (
	lookPathCache  sync.Map
	uvFormatCache  sync.Map
	airRCheckCache sync.Map
	jsonDepCache   sync.Map
)

// FormatFiles formats each existing, formattable file using built-in or installed project/PATH formatters.
func FormatFiles(ctx context.Context, files []string) FormatResult {
	return FormatFilesFor(ctx, files, false)
}

// FormatFilesFor formats files, optionally skipping external formatters OpenCode's native formatter already ran.
func FormatFilesFor(ctx context.Context, files []string, skipOpencodeBuiltins bool) FormatResult {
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
		if f == "" || seen[f] || !Formattable(f) || (skipOpencodeBuiltins && OpencodeNativeFormat(f)) {
			continue
		}
		seen[f] = true
		if unlock := stageFormatFile(ctx, f, mdByRoot, extByKey, &extOrder, before, &res); unlock != nil {
			defer unlock()
		}
	}
	formatExternalBatches(ctx, extOrder, extByKey, before, &res)
	formatMarkdownGroups(ctx, mdByRoot, before, &res)
	return res
}

func stageFormatFile(
	ctx context.Context, f string, mdByRoot map[string][]string,
	extByKey map[string]*extBatch, extOrder *[]string, before map[string][]byte, res *FormatResult,
) func() {
	if ctx.Err() != nil {
		res.Pending = append(res.Pending, f)
		return nil
	}
	ext := strings.ToLower(filepath.Ext(f))
	if ext == ".go" {
		formatGoInProcess(f, res)
		return nil
	}
	unlock, free := fsx.TryLock(f)
	if !free {
		res.Pending = append(res.Pending, f)
		return nil
	}
	if ext == ".md" && queueMarkdown(f, mdByRoot, before) {
		return unlock
	}
	if ext == ".md" && inMemoryDir(f) {
		unlock()
		return nil
	}
	if queueExternal(ext, f, extByKey, extOrder, before) {
		return unlock
	}
	unlock()
	return nil
}

func queueMarkdown(file string, byRoot map[string][]string, before map[string][]byte) bool {
	root := findMarkdownRoot(file)
	if root == "" {
		return false
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	before[file] = data
	byRoot[root] = append(byRoot[root], file)
	return true
}

func queueExternal(
	ext, file string, byKey map[string]*extBatch, order *[]string, before map[string][]byte,
) bool {
	spec := pickExternalFormatter(ext, file)
	if spec.bin == "" {
		return false
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	before[file] = data
	dir := cmp.Or(spec.dir, filepath.Dir(file))
	key := dir + "\x00" + spec.bin + "\x00" + strings.Join(spec.args, "\x00")
	if spec.singleFile {
		key += "\x00" + file
	}
	b := byKey[key]
	if b == nil {
		b = &extBatch{dir: dir, bin: spec.bin, args: spec.args, label: spec.label}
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

func pickExternalFormatter(ext, file string) extSpec {
	dir := filepath.Dir(file)
	switch ext {
	case ".py", ".pyi":
		return pickPythonFormatter(dir)
	case ".js", ".jsx", ".mjs", ".cjs", ".ts", ".tsx", ".mts", ".cts":
		if ancestorJSONHasDep(dir, "package.json", "oxfmt") {
			if p := findBin(dir, "node_modules/.bin/oxfmt", "oxfmt"); p != "" {
				return extSpec{bin: p, args: []string{"--write"}, label: "oxfmt"}
			}
		}
		return pickWebFormatter(dir)
	case ".toml":
		if findAncestorFile(dir, taploConfigs) != "" {
			if p := cachedLookPath("taplo"); p != "" {
				return extSpec{bin: p, args: []string{"fmt"}, label: "taplo"}
			}
		}
		return pickWebFormatter(dir)
	case ".html", ".htm", ".css", ".scss", ".sass", ".less", ".vue", ".svelte",
		".json", ".jsonc", ".yaml", ".yml", ".xml", ".md", ".mdx", ".graphql", ".gql":
		return pickWebFormatter(dir)
	default:
		if spec := pickSystemsFormatter(ext, dir); spec.bin != "" {
			return spec
		}
		return pickEcosystemFormatter(ext, dir)
	}
}

func pickPythonFormatter(dir string) extSpec {
	if p := findBin(dir, ".venv/bin/ruff", "ruff"); p != "" {
		return extSpec{bin: p, args: []string{"format", "--quiet"}, label: "ruff"}
	}
	if p := cachedLookPath("uv"); p != "" && uvSupportsFormat(p) {
		return extSpec{bin: p, args: []string{"format", "--no-project", "--", "--quiet"}, label: "uv"}
	}
	if p := findBin(dir, ".venv/bin/black", "black"); p != "" {
		return extSpec{bin: p, args: []string{"-q"}, label: "black"}
	}
	return extSpec{}
}

func pickWebFormatter(dir string) extSpec {
	if findAncestorFile(dir, biomeConfigs) != "" {
		if p := findBin(dir, "node_modules/.bin/biome", "biome"); p != "" {
			return extSpec{bin: p, args: []string{"format", "--write", "--files-ignore-unknown=true"}, label: "biome"}
		}
	}
	if findAncestorFile(dir, prettierConfigs) != "" || ancestorJSONHasDep(dir, "package.json", "prettier") {
		if p := findBin(dir, "node_modules/.bin/prettier", "prettier"); p != "" {
			return extSpec{bin: p, args: []string{"--write", "--log-level", "error", "--ignore-unknown"}, label: "prettier"}
		}
	}
	return extSpec{}
}

func pickSystemsFormatter(ext, dir string) extSpec {
	switch ext {
	case ".sh", ".bash":
		return lookSpec("shfmt", []string{"-w"}, false)
	case ".rs":
		return lookSpec("rustfmt", nil, false)
	case ".zig", ".zon":
		return lookSpec("zig", []string{"fmt"}, false)
	case ".c", ".cc", ".cpp", ".cxx", ".c++", ".h", ".hh", ".hpp", ".hxx", ".h++", ".ino":
		if findAncestorFile(dir, clangConfigs) != "" {
			return lookSpec("clang-format", []string{"-i"}, false)
		}
	case ".d":
		return lookSpec("dfmt", []string{"-i"}, false)
	case ".nix":
		return lookSpec("nixfmt", nil, false)
	case ".tf", ".tfvars":
		return lookSpec("terraform", []string{"fmt"}, true)
	case ".tex":
		return lookSpec("latexindent", []string{"-w", "-s"}, true)
	}
	return extSpec{}
}

func pickEcosystemFormatter(ext, dir string) extSpec {
	switch ext {
	case ".ex", ".exs", ".eex", ".heex", ".leex", ".neex", ".sface":
		if p := cachedLookPath("mix"); p != "" {
			return extSpec{dir: cmp.Or(findAncestorFile(dir, mixConfigs), dir), bin: p, args: []string{"format"}, label: "mix"}
		}
	case ".kt", ".kts":
		return lookSpec("ktlint", []string{"-F"}, false)
	case ".dart":
		return lookSpec("dart", []string{"format"}, false)
	case ".gleam":
		return lookSpec("gleam", []string{"format"}, false)
	case ".hs":
		return lookSpec("ormolu", []string{"--mode", "inplace"}, false)
	case ".clj", ".cljs", ".cljc", ".edn":
		return lookSpec("cljfmt", []string{"fix"}, false)
	case ".ml", ".mli":
		if findAncestorFile(dir, ocamlConfigs) != "" {
			return lookSpec("ocamlformat", []string{"--inplace"}, false)
		}
	case ".r":
		if p := cachedLookPath("air"); p != "" && isAirRFormatter(p) {
			return extSpec{bin: p, args: []string{"format"}, label: "air"}
		}
	case ".rb", ".rake", ".gemspec", ".ru":
		if p := findBin(dir, "bin/rubocop", "rubocop"); p != "" {
			return extSpec{bin: p, args: []string{"-a", "--fail-level", "E", "--format", "quiet"}, label: "rubocop"}
		}
		if p := findBin(dir, "bin/standardrb", "standardrb"); p != "" {
			return extSpec{bin: p, args: []string{"--fix"}, label: "standardrb"}
		}
	case ".erb":
		return lookSpec("htmlbeautifier", nil, false)
	case ".php":
		if ancestorJSONHasDep(dir, "composer.json", "laravel/pint") {
			if p := findBin(dir, "vendor/bin/pint", "pint"); p != "" {
				return extSpec{bin: p, args: []string{"--quiet"}, label: "pint"}
			}
		}
	}
	return extSpec{}
}

func lookSpec(name string, args []string, singleFile bool) extSpec {
	if p := cachedLookPath(name); p != "" {
		return extSpec{bin: p, args: args, label: name, singleFile: singleFile}
	}
	return extSpec{}
}

func uvSupportsFormat(bin string) bool {
	if v, ok := uvFormatCache.Load(bin); ok {
		return v.(bool)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := proc.Run(ctx, proc.Spec{Name: bin, Args: []string{"format", "--help"}})
	ok := err == nil
	uvFormatCache.Store(bin, ok)
	return ok
}

func isAirRFormatter(bin string) bool {
	if v, ok := airRCheckCache.Load(bin); ok {
		return v.(bool)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	res, err := proc.Run(ctx, proc.Spec{Name: bin, Args: []string{"--version"}})
	text := strings.ToLower(string(res.Stdout) + "\n" + string(res.Stderr))
	ok := err == nil && strings.Contains(text, "air") &&
		!strings.Contains(text, "cosmtrek") && !strings.Contains(text, "air-verse") && !strings.Contains(text, "live reload")
	airRCheckCache.Store(bin, ok)
	return ok
}

func ancestorJSONHasDep(startDir, fileName, dep string) bool {
	for dir := startDir; ; dir = filepath.Dir(dir) {
		p := filepath.Join(dir, fileName)
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			if cachedJSONDeps(p, info)[dep] {
				return true
			}
		}
		if filepath.Dir(dir) == dir {
			return false
		}
	}
}

func cachedJSONDeps(path string, info os.FileInfo) map[string]bool {
	key := path + "\x00" + strconv.FormatInt(info.ModTime().UnixNano(), 10) + "\x00" + strconv.FormatInt(info.Size(), 10)
	if v, ok := jsonDepCache.Load(key); ok {
		return v.(map[string]bool)
	}
	deps := parseJSONDeps(path)
	jsonDepCache.Store(key, deps)
	return deps
}

func parseJSONDeps(path string) map[string]bool {
	deps := map[string]bool{}
	raw, err := os.ReadFile(path)
	if err != nil {
		return deps
	}
	var doc map[string]any
	if json.Unmarshal(raw, &doc) != nil {
		return deps
	}
	for _, section := range []string{"dependencies", "devDependencies", "require", "require-dev"} {
		m, ok := doc[section].(map[string]any)
		if !ok {
			continue
		}
		for k := range m {
			deps[k] = true
		}
	}
	if _, hasPrettier := doc["prettier"]; hasPrettier {
		deps["prettier"] = true
	}
	return deps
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

func inMemoryDir(file string) bool {
	memDir := filepath.Join(paths.ConfigDir(), "memory")
	inMem, err := fsx.Within(memDir, file)
	return err == nil && inMem
}

// findMarkdownRoot returns the nearest ancestor with .mdsmith.yml, excluding the memory bank directory.
func findMarkdownRoot(file string) string {
	if inMemoryDir(file) {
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
