package quality

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/tools/analyze"
)

const (
	maxLines    = 10
	mdsmithConf = ".mdsmith.yml"
)

// lint reports at most maxLines findings for one edited file; it never changes the file.
func (h *handler) lint(ctx context.Context, session, file string) []string {
	if _, err := os.Stat(file); err != nil {
		return nil // nothing on disk to lint: the write did not land or the file is already gone
	}
	var lines []string
	switch strings.ToLower(filepath.Ext(file)) {
	case ".go":
		lines = h.lintGo(ctx, session, file)
	case ".md":
		lines = h.lintMarkdown(ctx, session, file)
	}
	if len(lines) > maxLines {
		lines = lines[:maxLines]
	}
	return lines
}

func (h *handler) lintGo(ctx context.Context, session, file string) []string {
	if _, err := exec.LookPath("gofmt"); err != nil {
		return noteLines(h.missing(session, "gofmt"))
	}
	res, err := proc.Run(ctx, proc.Spec{Dir: filepath.Dir(file), Name: "gofmt", Args: []string{"-l", file}})
	if err != nil && res.ExitCode < 0 {
		if ctx.Err() != nil {
			return nil // the hook deadline ended the run, not gofmt
		}
		return []string{"gofmt: could not run: " + err.Error()}
	}
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(string(res.Stdout)), "\n") {
		if l != "" {
			lines = append(lines, "gofmt: needs formatting: "+l)
		}
	}
	for _, l := range strings.Split(strings.TrimSpace(string(res.Stderr)), "\n") {
		if l != "" {
			lines = append(lines, "gofmt: "+l)
		}
	}
	return lines
}

func (h *handler) lintMarkdown(ctx context.Context, session, file string) []string {
	root := mdsmithRoot(file)
	if root == "" {
		return nil
	}
	findings, err := analyze.CheckMarkdown(ctx, root, []string{file}, "")
	if err != nil {
		return []string{"mdsmith: " + err.Error()}
	}
	var lines []string
	for _, f := range findings {
		if f.Rule == "mdsmith-unavailable" {
			lines = append(lines, noteLines(h.missing(session, "mdsmith"))...)
			continue
		}
		lines = append(lines, fmt.Sprintf("%s:%d %s %s", f.File, f.Line, f.Rule, f.Message))
	}
	return lines
}

func noteLines(note string) []string {
	if note == "" {
		return nil
	}
	return []string{note}
}

// mdsmithRoot returns the nearest directory at or above file that holds .mdsmith.yml, or "".
func mdsmithRoot(file string) string {
	bankDir, _ := bank.DefaultPaths()
	if inBank, err := fsx.Within(bankDir, file); err == nil && inBank {
		return "" // memory notes use wikilinks and their own layout; the remember module keeps them
	}
	for dir := filepath.Dir(file); ; dir = filepath.Dir(dir) {
		if _, err := os.Stat(filepath.Join(dir, mdsmithConf)); err == nil {
			return dir
		}
		if filepath.Dir(dir) == dir {
			return ""
		}
	}
}
