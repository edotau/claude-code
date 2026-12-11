package analyze

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textx"
)

// CheckMarkdown always runs built-in link and frontmatter checks under root; missing mdsmith adds a note, not an error.
func CheckMarkdown(ctx context.Context, root string, paths []string, mdsmithBin string) ([]Finding, error) {
	inputs := markdownInputs(root, paths)
	findings, err := checkLocalMarkdown(ctx, inputs)
	if err != nil {
		return findings, err
	}
	bin, err := markdownBinary(root, mdsmithBin)
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		return append(findings, diagnostic("", 0, "mdsmith-unavailable",
			"mdsmith is not installed; only built-in link and frontmatter checks ran")), nil
	}
	if err != nil {
		return findings, fmt.Errorf("locate mdsmith: %w", err)
	}
	report, err := runMarkdown(ctx, root, bin, "check", inputs)
	return append(findings, report...), err
}

// FixMarkdown leaves files unchanged when mdsmith is absent; the warning explains the skipped formatting.
func FixMarkdown(ctx context.Context, root string, paths []string, mdsmithBin string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	bin, err := markdownBinary(root, mdsmithBin)
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		slog.WarnContext(ctx, "mdsmith is not installed; Markdown fixes skipped")
		return nil
	}
	if err != nil {
		return fmt.Errorf("locate mdsmith: %w", err)
	}
	_, err = runMarkdown(ctx, root, bin, "fix", markdownInputs(root, paths))
	return err
}

func markdownInputs(root string, paths []string) []string {
	if root == "" {
		root = "."
	}
	if len(paths) == 0 {
		return []string{root}
	}
	inputs := make([]string, 0, len(paths))
	for _, path := range paths {
		if !filepath.IsAbs(path) {
			path = filepath.Join(root, path)
		}
		inputs = append(inputs, filepath.Clean(path))
	}
	return inputs
}

// markdownBinary tries the explicit name on PATH, then mdsmith on PATH, then the repository's bin/mdsmith.
func markdownBinary(root, name string) (string, error) {
	candidates := []string{name, "mdsmith", filepath.Join(root, "bin", "mdsmith")}
	var firstErr error
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		bin, err := exec.LookPath(candidate)
		if err == nil {
			return bin, nil
		}
		if firstErr == nil || !errors.Is(err, exec.ErrNotFound) && !errors.Is(err, os.ErrNotExist) {
			firstErr = err
		}
	}
	return "", firstErr
}

func runMarkdown(ctx context.Context, root, bin, verb string, paths []string) ([]Finding, error) {
	args := []string{verb, "--format=json", "--output=-", "--no-color"}
	if verb == "fix" {
		args = append(args, "--no-build")
	}
	args = append(args, "--")
	// mdsmith matches its per-path overrides and ignores against relative paths, so name files from root.
	for _, path := range paths {
		if rel, err := filepath.Rel(root, path); err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
			path = rel
		}
		args = append(args, path)
	}
	result, runErr := proc.Run(ctx, proc.Spec{Dir: root, Name: bin, Args: args})
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if runErr != nil && result.ExitCode != 1 {
		return nil, fmt.Errorf("mdsmith %s: %w; %s", verb, runErr, strings.TrimSpace(string(result.Stderr)))
	}
	if runErr == nil && len(strings.TrimSpace(string(result.Stdout))) == 0 {
		return nil, nil
	}
	findings, err := decodeMarkdown(result.Stdout)
	if err != nil {
		return nil, fmt.Errorf("mdsmith %s output: %w; %s", verb, err, strings.TrimSpace(string(result.Stderr)))
	}
	if runErr != nil && len(findings) == 0 {
		return nil, fmt.Errorf("mdsmith %s failed without diagnostics: %w; %s", verb, runErr, result.Stderr)
	}
	for i := range findings { // callers work with the absolute paths they passed in
		if f := findings[i].File; f != "" && !filepath.IsAbs(f) {
			findings[i].File = filepath.Join(root, f)
		}
	}
	return findings, nil
}

func decodeMarkdown(data []byte) ([]Finding, error) {
	var rows []struct {
		File     string `json:"file"`
		Line     int    `json:"line"`
		EndLine  int    `json:"end_line"`
		Rule     string `json:"rule"`
		Severity string `json:"severity"`
		Message  string `json:"message"`
		Fixable  bool   `json:"fixable"`
	}
	if err := json.Unmarshal(data, &rows); err != nil {
		return nil, err
	}
	var findings []Finding
	for _, row := range rows {
		if row.Rule == "" || row.Message == "" {
			return nil, errors.New("diagnostic has no rule or message")
		}
		f := diagnostic(row.File, row.Line, row.Rule, row.Message)
		f.EndLine, f.Fixable = row.EndLine, row.Fixable
		severity := status.Severity(strings.ToUpper(row.Severity))
		if severity.IsValid() {
			f.Severity = severity
		} else if row.Severity == "error" {
			f.Severity = status.SeverityMedium
		}
		findings = append(findings, f)
	}
	return findings, nil
}

func checkLocalMarkdown(ctx context.Context, paths []string) ([]Finding, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	files, err := markdownFiles(ctx, paths)
	if err != nil {
		return nil, err
	}
	var findings []Finding
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return findings, err
		}
		data, err := os.ReadFile(file)
		if err != nil {
			return findings, fmt.Errorf("read Markdown %q: %w", file, err)
		}
		local, err := checkMarkdownText(file, string(data))
		findings = append(findings, local...)
		if err != nil {
			return findings, err
		}
	}
	return findings, nil
}

func markdownFiles(ctx context.Context, paths []string) ([]string, error) {
	if len(paths) == 0 {
		paths = []string{"."}
	}
	var files []string
	for _, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			return nil, fmt.Errorf("inspect Markdown input %q: %w", path, err)
		}
		if !info.IsDir() {
			files = append(files, filepath.Clean(path))
			continue
		}
		err = fsx.Walk(path, nil, func(rel string, entry fs.DirEntry) error {
			if !entry.IsDir() && isMarkdown(entry.Name()) {
				files = append(files, filepath.Join(path, rel))
			}
			return ctx.Err()
		})
		if err != nil {
			return nil, fmt.Errorf("walk Markdown input %q: %w", path, err)
		}
	}
	slices.Sort(files)
	return slices.Compact(files), nil
}

func isMarkdown(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	return ext == ".md" || ext == ".markdown"
}

func checkMarkdownText(file, text string) ([]Finding, error) {
	_, body, hasFM, unclosed := textx.InspectFrontmatter(text)
	var findings []Finding
	if unclosed {
		return []Finding{diagnostic(file, 1, "markdown-frontmatter", "YAML frontmatter is not closed")}, nil
	}
	src := strings.TrimPrefix(text, "\ufeff")
	startLine := 1
	if hasFM {
		startLine = strings.Count(src[:len(src)-len(body)], "\n") + 1
	}
	var fence textx.FenceTracker
	for i, line := range strings.Split(body, "\n") {
		if fence.Consume(line) {
			continue
		}
		for _, target := range markdownLinks(withoutInlineCode(line)) {
			finding, err := checkRelativeLink(file, startLine+i, target)
			if err != nil {
				return findings, err
			}
			if finding != nil {
				findings = append(findings, *finding)
			}
		}
	}
	return findings, nil
}

func withoutInlineCode(line string) string {
	for start := 0; start < len(line); {
		i := strings.IndexByte(line[start:], '`')
		if i < 0 {
			break
		}
		i += start
		end := i
		for end < len(line) && line[end] == '`' {
			end++
		}
		close := strings.Index(line[end:], line[i:end])
		if close < 0 {
			start = end
			continue
		}
		end += close + end - i
		line = line[:i] + strings.Repeat(" ", end-i) + line[end:]
		start = end
	}
	return line
}

// markdownLinks covers inline destinations, including angle brackets, escaped characters and balanced parentheses.
func markdownLinks(line string) []string {
	var links []string
	for pos := 0; pos < len(line); {
		i := strings.Index(line[pos:], "](")
		if i < 0 {
			break
		}
		i += pos
		prefix := line[pos:i]
		pos = i + 2
		if !strings.Contains(prefix, "[") {
			continue
		}
		target, n := linkDestination(line[pos:])
		pos += n
		if target != "" {
			links = append(links, target)
		}
	}
	return links
}

func linkDestination(text string) (string, int) {
	start := len(text) - len(strings.TrimLeft(text, " \t"))
	if start >= len(text) {
		return "", len(text)
	}
	if text[start] == '<' {
		return angleDestination(text, start)
	}
	target, n := bareDestination(text[start:])
	return target, start + n
}

func bareDestination(text string) (string, int) {
	var target strings.Builder
	depth := 0
	for i := 0; i < len(text); i++ {
		c := text[i]
		if c == '\\' && i+1 < len(text) {
			i++
			target.WriteByte(text[i])
			continue
		}
		if c == ')' && depth == 0 || c == ' ' || c == '\t' {
			return target.String(), i + 1
		}
		switch c {
		case '(':
			depth++
		case ')':
			depth--
		}
		target.WriteByte(c)
	}
	return "", len(text)
}

func angleDestination(text string, start int) (string, int) {
	end := strings.IndexByte(text[start+1:], '>')
	if end >= 0 {
		return text[start+1 : start+1+end], start + end + 2
	}
	return "", start + 1
}

func checkRelativeLink(file string, line int, target string) (*Finding, error) {
	path, local, err := relativeLinkPath(target)
	if err != nil {
		f := diagnostic(file, line, "markdown-link", fmt.Sprintf("invalid link %q: %v", target, err))
		return &f, nil
	}
	if !local {
		return nil, nil
	}
	_, err = os.Stat(filepath.Join(filepath.Dir(file), path))
	if errors.Is(err, os.ErrNotExist) {
		f := diagnostic(file, line, "markdown-link", fmt.Sprintf("relative link target %q does not exist", target))
		return &f, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect link %q in %s:%d: %w", target, file, line, err)
	}
	return nil, nil
}

func relativeLinkPath(target string) (string, bool, error) {
	u, err := url.Parse(target)
	if err != nil {
		return "", false, err
	}
	if u.Scheme != "" || u.Host != "" || u.Path == "" || strings.HasPrefix(u.Path, "/") {
		return "", false, nil
	}
	return filepath.FromSlash(u.Path), true, nil
}

// CheckMarkdownText runs built-in frontmatter and relative-link checks on one Markdown document.
func CheckMarkdownText(file, text string) ([]Finding, error) { return checkMarkdownText(file, text) }

// MarkdownLinks returns link destinations in line outside inline code spans.
func MarkdownLinks(line string) []string { return markdownLinks(withoutInlineCode(line)) }

// RelativeLinkPath parses target and reports whether it is a repo-relative filesystem path.
func RelativeLinkPath(target string) (string, bool, error) { return relativeLinkPath(target) }

// Diagnostic constructs a report-only medium-severity Finding at file:line.
func Diagnostic(file string, line int, rule, message string) Finding {
	return diagnostic(file, line, rule, message)
}
