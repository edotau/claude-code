package analyze

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	goformat "go/format"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textx"
)

const maxFindingsPerFile = 10

var goFormatBufPool = sync.Pool{New: func() any { return new(bytes.Buffer) }}

// PolishResult combines auto-formatting and post-format lint findings for one edit pass.
type PolishResult struct {
	Format   FormatResult
	Findings []Finding
}

// PolishFiles formats files first, then runs fast per-file repo lint checks (single-pass AST for Go files).
func PolishFiles(ctx context.Context, files []string) PolishResult {
	return PolishFilesFor(ctx, files, false)
}

// PolishFilesFor formats and lints files, optionally skipping external formatters OpenCode already ran natively.
func PolishFilesFor(ctx context.Context, files []string, skipOpencodeBuiltins bool) PolishResult {
	var goFiles, other []string
	seen := make(map[string]bool, len(files))
	for _, raw := range files {
		f := filepath.Clean(raw)
		if f == "" || seen[f] {
			continue
		}
		seen[f] = true
		if strings.EqualFold(filepath.Ext(f), ".go") {
			goFiles = append(goFiles, f)
		} else {
			other = append(other, f)
		}
	}
	var out PolishResult
	polishGoFiles(ctx, goFiles, &out)
	if len(other) > 0 && ctx.Err() == nil {
		out.Format = mergeFormatResults(out.Format, FormatFilesFor(ctx, other, skipOpencodeBuiltins))
		if ctx.Err() == nil {
			out.Findings = append(out.Findings, LintFiles(ctx, other)...)
		}
	}
	return out
}

func polishGoFiles(ctx context.Context, files []string, out *PolishResult) {
	if len(files) == 0 {
		return
	}
	if len(files) < 4 {
		for _, f := range files {
			mergePolish(out, polishOneGoFile(ctx, f))
		}
		return
	}
	parts, _ := parallel.Map(ctx, min(len(files), 8), files, func(pctx context.Context, f string) (PolishResult, error) {
		return polishOneGoFile(pctx, f), nil
	})
	for _, p := range parts {
		mergePolish(out, p)
	}
}

// polishOneGoFile reads and parses a Go file once for both formatting and quality linting.
func polishOneGoFile(ctx context.Context, file string) PolishResult {
	var res PolishResult
	if ctx.Err() != nil {
		res.Format.Pending = append(res.Format.Pending, file)
		return res
	}
	f, free, err := fsx.OpenLocked(file)
	if !free {
		res.Format.Pending = append(res.Format.Pending, file)
		return res
	}
	if err != nil {
		return res
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		return res
	}
	src, err := readOpenedFile(f, info.Size())
	if err != nil {
		return res
	}
	fset := token.NewFileSet()
	parsed, parseErr := parser.ParseFile(fset, file, src, parser.ParseComments|parser.SkipObjectResolution)
	if parseErr != nil {
		res.Format.Failures = append(res.Format.Failures, fmt.Sprintf("gofmt %s: %v", file, parseErr))
		res.Findings = []Finding{{File: file, Rule: "go-syntax", Severity: status.SeverityHigh, Message: parseErr.Error()}}
		return res
	}
	fset, parsed, src = formatParsedGo(file, info.Mode().Perm(), src, fset, parsed, &res)
	if parsed != nil {
		res.Findings = capFindings(checkGoQuality(file, fset, parsed, countLines(src), strings.HasSuffix(file, "_test.go")))
	}
	return res
}

func readOpenedFile(f *os.File, size int64) ([]byte, error) {
	if size <= 0 || size > 64<<20 {
		return io.ReadAll(f)
	}
	buf := make([]byte, int(size)+1)
	n, err := io.ReadFull(f, buf)
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		return buf[:n], nil
	}
	if err != nil {
		return nil, err
	}
	rest, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	return append(buf, rest...), nil
}

func formatParsedGo(
	file string, perm os.FileMode, src []byte, fset *token.FileSet, parsed *ast.File, res *PolishResult,
) (*token.FileSet, *ast.File, []byte) {
	buf := goFormatBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	if buf.Cap() < len(src)+64 {
		buf.Grow(len(src) + 64)
	}
	defer func() {
		if buf.Cap() <= 1<<20 { // avoid retaining giant buffers in the pool
			goFormatBufPool.Put(buf)
		}
	}()
	if err := goformat.Node(buf, fset, parsed); err != nil {
		res.Format.Failures = append(res.Format.Failures, fmt.Sprintf("gofmt %s: %v", file, err))
		return fset, nil, src
	}
	formatted := buf.Bytes()
	if bytes.Equal(src, formatted) {
		return fset, parsed, src
	}
	if perm == 0 {
		perm = 0o644
	}
	if err := fsx.WriteAtomicNoSync(file, formatted, perm); err != nil {
		res.Format.Failures = append(res.Format.Failures, fmt.Sprintf("gofmt %s: %v", file, err))
		return fset, nil, src
	}
	res.Format.Formatted = append(res.Format.Formatted, file)
	// Re-parse only when bytes changed so reported line numbers match the formatted file on disk.
	nextSet := token.NewFileSet()
	if reparsed, err := parser.ParseFile(nextSet, file, formatted, parser.ParseComments|parser.SkipObjectResolution); err == nil {
		return nextSet, reparsed, append([]byte(nil), formatted...)
	}
	return fset, parsed, src
}

func countLines(src []byte) int {
	lines := bytes.Count(src, []byte{'\n'})
	if len(src) > 0 && src[len(src)-1] != '\n' {
		lines++
	}
	return lines
}

func capFindings(in []Finding) []Finding {
	if len(in) > maxFindingsPerFile {
		return in[:maxFindingsPerFile]
	}
	return in
}

func mergeFormatResults(a, b FormatResult) FormatResult {
	return FormatResult{
		Formatted: append(a.Formatted, b.Formatted...),
		Pending:   append(a.Pending, b.Pending...),
		Failures:  append(a.Failures, b.Failures...),
	}
}

func mergePolish(dst *PolishResult, src PolishResult) {
	dst.Format = mergeFormatResults(dst.Format, src.Format)
	dst.Findings = append(dst.Findings, src.Findings...)
}

// FormatFindingLine renders one Finding as a compact single-line diagnostic.
func FormatFindingLine(f Finding) string {
	if f.Line > 0 {
		return fmt.Sprintf("%s:%d %s %s", f.File, f.Line, f.Rule, f.Message)
	}
	return fmt.Sprintf("%s %s %s", f.File, f.Rule, f.Message)
}

// RelPath returns path relative to root when possible, else path unchanged.
func RelPath(root, path string) string {
	if root == "" {
		return path
	}
	if rel, err := filepath.Rel(root, path); err == nil {
		return rel
	}
	return path
}

// LintFiles runs fast report-only per-file repo checks (Go caps, bash -n, JSON, mdsmith, ruff).
func LintFiles(ctx context.Context, files []string) []Finding {
	unique := uniqueExistingFiles(ctx, files)
	if len(unique) == 0 {
		return nil
	}
	if len(unique) < 4 {
		var all []Finding
		for _, f := range unique {
			if ctx.Err() != nil {
				break
			}
			all = append(all, capFindings(lintOneFile(ctx, f))...)
		}
		return all
	}
	parts := make([][]Finding, len(unique))
	indices := make([]int, len(unique))
	for i := range unique {
		indices[i] = i
	}
	_ = parallel.ForEach(ctx, min(len(unique), 8), indices, func(pctx context.Context, i int) error {
		parts[i] = capFindings(lintOneFile(pctx, unique[i]))
		return nil
	})
	var all []Finding
	for _, got := range parts {
		all = append(all, got...)
	}
	return all
}

func uniqueExistingFiles(ctx context.Context, files []string) []string {
	seen := make(map[string]bool, len(files))
	out := make([]string, 0, len(files))
	for _, raw := range files {
		f := filepath.Clean(raw)
		if f == "" || seen[f] || ctx.Err() != nil {
			continue
		}
		seen[f] = true
		if info, err := os.Stat(f); err == nil && !info.IsDir() {
			out = append(out, f)
		}
	}
	return out
}

// LintGoFileRel checks Go AST quality caps for abs and reports findings under its repo-relative slash path.
func LintGoFileRel(repo, abs string) ([]Finding, error) {
	src, err := os.ReadFile(abs)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rel := abs
	if repo != "" {
		if r, relErr := filepath.Rel(repo, abs); relErr == nil {
			rel = r
		}
	}
	return LintGoSource(rel, src), nil
}

// LintGoSource checks Go AST quality caps directly on in-memory source bytes for rel.
func LintGoSource(rel string, src []byte) []Finding {
	rel = filepath.ToSlash(rel)
	fset := token.NewFileSet()
	parsed, _ := parser.ParseFile(fset, rel, src, parser.ParseComments|parser.SkipObjectResolution)
	return checkGoQuality(rel, fset, parsed, countLines(src), strings.HasSuffix(rel, "_test.go"))
}

func lintOneFile(ctx context.Context, file string) []Finding {
	switch strings.ToLower(filepath.Ext(file)) {
	case ".go":
		return lintGoFile(file)
	case ".sh", ".bash":
		return lintShellFile(ctx, file)
	case ".json":
		return lintJSONFile(file)
	case ".md":
		return lintMarkdownFile(ctx, file)
	case ".py", ".pyi":
		return lintPythonFile(ctx, file)
	default:
		return nil
	}
}

func lintGoFile(file string) []Finding {
	src, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	fset := token.NewFileSet()
	parsed, parseErr := parser.ParseFile(fset, file, src, parser.ParseComments|parser.SkipObjectResolution)
	if parseErr != nil {
		return []Finding{{File: file, Rule: "go-syntax", Severity: status.SeverityHigh, Message: parseErr.Error()}}
	}
	return checkGoQuality(file, fset, parsed, countLines(src), strings.HasSuffix(file, "_test.go"))
}

func checkGoQuality(file string, fset *token.FileSet, f *ast.File, lines int, isTest bool) []Finding {
	hits := textx.CheckGoQuality(file, fset, f, lines, isTest)
	if len(hits) == 0 {
		return nil
	}
	out := make([]Finding, len(hits))
	for i, h := range hits {
		out[i] = Finding{
			File: h.File, Line: h.Line, EndLine: h.EndLine,
			Rule: h.Rule, Severity: status.Severity(h.Severity), Message: h.Message,
		}
	}
	return out
}

func lintShellFile(ctx context.Context, file string) []Finding {
	if _, err := exec.LookPath("bash"); err != nil {
		return nil
	}
	res, err := proc.Run(ctx, proc.Spec{Dir: filepath.Dir(file), Name: "bash", Args: []string{"-n", file}})
	if err == nil || ctx.Err() != nil {
		return nil
	}
	msg := strings.TrimSpace(string(res.Stderr))
	if msg == "" {
		msg = err.Error()
	}
	first, _, _ := strings.Cut(msg, "\n")
	return []Finding{{File: file, Rule: "shell-syntax", Severity: status.SeverityHigh, Message: first}}
}

func lintJSONFile(file string) []Finding {
	data, err := os.ReadFile(file)
	if err != nil || json.Valid(data) {
		return nil
	}
	return []Finding{{File: file, Rule: "json-syntax", Severity: status.SeverityHigh, Message: "invalid JSON"}}
}

func lintMarkdownFile(ctx context.Context, file string) []Finding {
	root := findMarkdownRoot(file)
	if root == "" {
		return nil
	}
	findings, err := CheckMarkdown(ctx, root, []string{file}, "")
	if err != nil {
		return []Finding{diagnostic(file, 0, "mdsmith", err.Error())}
	}
	return findings
}

func lintPythonFile(ctx context.Context, file string) []Finding {
	bin := findBin(filepath.Dir(file), ".venv/bin/ruff", "ruff")
	if bin == "" {
		return nil
	}
	res, err := proc.Run(ctx, proc.Spec{
		Dir: filepath.Dir(file), Name: bin, Args: []string{"check", "--output-format", "concise", "--no-fix", file},
	})
	if err == nil || ctx.Err() != nil {
		return nil
	}
	var out []Finding
	for line := range strings.SplitSeq(strings.TrimSpace(string(res.Stdout)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "Found ") || strings.HasPrefix(line, "[*]") {
			continue
		}
		out = append(out, Finding{File: file, Rule: "ruff", Severity: status.SeverityMedium, Message: line})
		if len(out) >= maxFindingsPerFile {
			break
		}
	}
	return out
}
