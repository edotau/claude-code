package analyze

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/platform/proc"
)

const maxFindingsPerFile = 10

// PolishResult combines auto-formatting and post-format lint findings for one edit pass.
type PolishResult struct {
	Format   FormatResult
	Findings []Finding
}

// PolishFiles formats files first, then runs fast per-file repo lint checks on the formatted result.
func PolishFiles(ctx context.Context, files []string) PolishResult {
	fres := FormatFiles(ctx, files)
	if ctx.Err() != nil {
		return PolishResult{Format: fres}
	}
	return PolishResult{Format: fres, Findings: LintFiles(ctx, files)}
}

// FormatFindingLine renders one Finding as a compact single-line diagnostic.
func FormatFindingLine(f Finding) string {
	if f.Line > 0 {
		return fmt.Sprintf("%s:%d %s %s", f.File, f.Line, f.Rule, f.Message)
	}
	return fmt.Sprintf("%s %s %s", f.File, f.Rule, f.Message)
}

// LintFiles runs fast report-only per-file repo checks (Go caps, bash -n, JSON, mdsmith, ruff).
func LintFiles(ctx context.Context, files []string) []Finding {
	var all []Finding
	seen := make(map[string]bool, len(files))
	for _, raw := range files {
		f := filepath.Clean(raw)
		if f == "" || seen[f] || ctx.Err() != nil {
			continue
		}
		seen[f] = true
		info, err := os.Stat(f)
		if err != nil || info.IsDir() {
			continue
		}
		got := lintOneFile(ctx, f)
		if len(got) > maxFindingsPerFile {
			got = got[:maxFindingsPerFile]
		}
		all = append(all, got...)
	}
	return all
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
	case ".py":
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
	parsed, parseErr := parser.ParseFile(fset, file, src, parser.ParseComments)
	if parseErr != nil {
		return []Finding{{File: file, Rule: "go-syntax", Severity: status.SeverityHigh, Message: parseErr.Error()}}
	}
	lines := bytes.Count(src, []byte{'\n'})
	if len(src) > 0 && src[len(src)-1] != '\n' {
		lines++
	}
	isTest := strings.HasSuffix(file, "_test.go")
	return checkGoQuality(file, fset, parsed, lines, isTest)
}

func checkGoQuality(file string, fset *token.FileSet, f *ast.File, lines int, isTest bool) []Finding {
	var out []Finding
	lineCap := 1200
	if isTest {
		lineCap = 1500
	}
	if lines > lineCap {
		out = append(out, capFinding(file, 1, lines, "file_length", lines, lineCap, status.SeverityMedium))
	}
	if len(f.Imports) > 25 {
		ln := fset.PositionFor(f.Imports[0].Pos(), false).Line
		out = append(out, capFinding(file, ln, ln, "import_count", len(f.Imports), 25, status.SeverityMedium))
	}
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		start := fset.PositionFor(fn.Pos(), false).Line
		end := fset.PositionFor(fn.End()-1, false).Line
		if end-start+1 > 50 {
			out = append(out, capFinding(file, start, end, "func_length", end-start+1, 50, status.SeverityMedium))
		}
		if depth := goControlDepth(fn); depth > 4 {
			out = append(out, capFinding(file, start, end, "nesting_depth", depth, 4, status.SeverityMedium))
		}
	}
	return append(out, goCommentFindings(file, fset, f)...)
}

func capFinding(file string, start, end int, rule string, val, capVal int, sev status.Severity) Finding {
	return Finding{
		File: file, Line: start, EndLine: end, Rule: rule, Severity: sev,
		Message: fmt.Sprintf("%s: %d exceeds %d", rule, val, capVal),
	}
}

func goControlDepth(root ast.Node) int {
	depth, maxDepth := 0, 0
	var stack []bool
	chained := map[ast.Node]bool{}
	ast.Inspect(root, func(n ast.Node) bool {
		if n == nil {
			if stack[len(stack)-1] {
				depth--
			}
			stack = stack[:len(stack)-1]
			return true
		}
		control := false
		if stmt, ok := n.(*ast.IfStmt); ok && stmt.Else != nil {
			chained[stmt.Else] = true
		}
		switch n.(type) {
		case *ast.IfStmt, *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
			if !chained[n] {
				control = true
				depth++
				maxDepth = max(maxDepth, depth)
			}
		}
		stack = append(stack, control)
		return true
	})
	return maxDepth
}

func goCommentFindings(file string, fset *token.FileSet, f *ast.File) []Finding {
	var out []Finding
	for _, group := range f.Comments {
		for _, c := range group.List {
			text := c.Text
			if !strings.HasPrefix(text, "//") || utf8.RuneCountInString(text) <= 120 ||
				strings.HasPrefix(text, "//go:") || strings.HasPrefix(text, "// Code generated") ||
				strings.Contains(text, "://") {
				continue
			}
			ln := fset.PositionFor(c.Pos(), false).Line
			out = append(out, capFinding(file, ln, ln, "comment_length", utf8.RuneCountInString(text), 120, status.SeverityLow))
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
