package workflow

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/redact"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/tools/codegraph"
)

const (
	maxOwnedContextFiles = 8
	maxOwnedContextLines = 80
	maxOwnedContextBytes = 6144
	maxOwnedLineRunes    = 160
	maxOwnedFileSize     = 256 << 10
)

var ownedContextScrubber = redact.NewScrubber()

// AppendOwnedContext appends bounded, masked symbol outlines for literal owned files to skip cold-start turns.
func AppendOwnedContext(ctx context.Context, stateDir, root, prompt string, owns []string) string {
	if root == "" || len(owns) == 0 || len(owns) > maxOwnedContextFiles || strings.Contains(prompt, "<owned-context>") {
		return prompt
	}
	canonRoot, err := fsx.Canonical(root)
	if err != nil || canonRoot == "" {
		return prompt
	}
	targets := safeOwnedTargets(canonRoot, owns)
	if len(targets) == 0 {
		return prompt
	}
	res, err := codegraph.NewService(cmp.Or(strings.TrimSpace(stateDir), paths.StateDir())).Query(ctx, graph.Query{
		Op: graph.OpSlice, Root: canonRoot, Targets: targets, NoCallers: true, MaxLines: 30, ReadOnlySync: true,
	})
	if err != nil || len(res.Slices) == 0 {
		return prompt
	}
	block := formatOwnedOutlines(res.Slices)
	if block == "" {
		return prompt
	}
	block = goVersionNote(canonRoot) + block
	return prompt + "\n\n<owned-context>\n" + ownedContextScrubber.String(block) + "\n</owned-context>"
}

var goDirective = regexp.MustCompile(`(?m)^go (\d+\.\d+(?:\.\d+)?)\s*$`)

// goVersionNote names the module's Go version, so a model does not call a newer standard library symbol missing.
func goVersionNote(root string) string {
	raw, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return ""
	}
	m := goDirective.FindSubmatch(raw)
	if m == nil {
		return ""
	}
	return fmt.Sprintf("Go version: %s (go.mod). A standard library symbol you do not know is newer than your training "+
		"data: check it with `go doc <pkg>.<Symbol>` before calling it missing.\n", m[1])
}

func safeOwnedTargets(canonRoot string, owns []string) []string {
	var targets []string
	seen := make(map[string]bool, len(owns))
	for _, raw := range owns {
		t := strings.TrimSpace(raw)
		if t == "" || strings.ContainsAny(t, ":#*?[") || !filepath.IsLocal(t) {
			continue
		}
		clean := filepath.ToSlash(filepath.Clean(t))
		if seen[clean] {
			continue
		}
		abs := filepath.Join(canonRoot, filepath.FromSlash(clean))
		if ok, err := fsx.Within(canonRoot, abs); err != nil || !ok || !isReadableTextSource(abs) {
			continue
		}
		seen[clean] = true
		targets = append(targets, clean)
	}
	return targets
}

func isReadableTextSource(abs string) bool {
	info, err := os.Lstat(abs)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxOwnedFileSize {
		return false
	}
	f, err := os.Open(abs)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	var sample [512]byte
	n, _ := io.ReadFull(f, sample[:])
	return n > 0 && bytes.IndexByte(sample[:n], 0) < 0
}

func formatOwnedOutlines(slices []graph.CodeSlice) string {
	var b strings.Builder
	lines := 0
	for _, sl := range slices {
		if sl.Name != "outline" {
			continue
		}
		body := strings.TrimSpace(sl.Body)
		if body == "" {
			continue
		}
		header := fmt.Sprintf("=== %s:%d-%d (outline) ===", sl.Path, sl.SliceSpan.StartLine, sl.SliceSpan.EndLine)
		if !appendOwnedSection(&b, header, body, &lines) {
			break
		}
	}
	return b.String()
}

func appendOwnedSection(b *strings.Builder, header, body string, lines *int) bool {
	if *lines+2 > maxOwnedContextLines || b.Len()+len(header)+2 > maxOwnedContextBytes {
		return false
	}
	if b.Len() > 0 {
		b.WriteByte('\n')
	}
	b.WriteString(header)
	*lines++
	for rawLine := range strings.SplitSeq(body, "\n") {
		if *lines >= maxOwnedContextLines {
			return false
		}
		clipped := textx.Truncate(strings.TrimRight(rawLine, "\r"), maxOwnedLineRunes)
		if b.Len()+1+len(clipped) > maxOwnedContextBytes {
			return false
		}
		b.WriteByte('\n')
		b.WriteString(clipped)
		*lines++
	}
	return true
}
