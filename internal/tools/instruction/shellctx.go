package instruction

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"text/template"
	"time"
	"unicode/utf8"

	"go.yaml.in/yaml/v4"

	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/redact"
)

// Tunable defaults for YAML shell-context packs; pack files may override per-pack limits.
var (
	DefaultShellContextTimeout = 250 * time.Millisecond
	MaxShellContextVarBytes    = 1024
	MaxShellContextTotalBytes  = 4096
)

const (
	defaultTimedOutValue = "<timed out>"
	defaultErrorValue    = "<error>"
	shellContextWorkers  = 6
)

var safePackName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// ShellContextPack defines a YAML-authored runtime context pack rendered from bounded shell probes.
type ShellContextPack struct {
	Name          string            `yaml:"-"`
	Shell         string            `yaml:"shell,omitempty"`
	TimeoutMS     int               `yaml:"timeout_ms,omitempty"`
	MaxVarBytes   int               `yaml:"max_var_bytes,omitempty"`
	MaxTotalBytes int               `yaml:"max_total_bytes,omitempty"`
	TimedOutValue string            `yaml:"timed_out_value,omitempty"`
	ErrorValue    string            `yaml:"error_value,omitempty"`
	Template      string            `yaml:"template"`
	Vars          map[string]string `yaml:"vars"`
}

// ShellRunner executes one shell probe command and returns its stdout; tests inject a deterministic fake.
type ShellRunner func(ctx context.Context, shell, workdir, command string) (string, error)

// ShellContextResult holds the scrubbed rendered text and any non-blocking timeout/error notices.
type ShellContextResult struct {
	Name     string
	Text     string
	Warnings []string
}

var builtinShellContexts = map[string]ShellContextPack{
	"minimal": {
		Name: "minimal",
		Vars: map[string]string{
			"cwd":        "pwd",
			"git_branch": "git branch --show-current 2>/dev/null",
		},
		Template: "cwd: {{.cwd}}{{if .git_branch}}\nbranch: {{.git_branch}}{{end}}",
	},
	"git": {
		Name: "git",
		Vars: map[string]string{
			"branch":    "git branch --show-current 2>/dev/null",
			"head":      "git log -1 --oneline 2>/dev/null",
			"status":    "git status --short 2>/dev/null | head -n 20",
			"diff_stat": "git diff --stat 2>/dev/null | tail -n 10",
		},
		Template: "{{if .branch}}branch: {{.branch}}\n{{end}}{{if .head}}head: {{.head}}\n{{end}}" +
			"{{if .status}}status:\n{{.status}}\n{{end}}{{if .diff_stat}}diff:\n{{.diff_stat}}{{end}}",
	},
	"go": {
		Name: "go",
		Vars: map[string]string{
			"go_version": "go version 2>/dev/null",
			"module":     "go list -m 2>/dev/null",
			"branch":     "git branch --show-current 2>/dev/null",
		},
		Template: "{{if .go_version}}go: {{.go_version}}\n{{end}}{{if .module}}module: {{.module}}\n{{end}}" +
			"{{if .branch}}branch: {{.branch}}{{end}}",
	},
}

// ListShellContexts returns sorted pack names available from built-ins and dir/*.yaml.
func ListShellContexts(dir string) []string {
	seen := make(map[string]bool, len(builtinShellContexts))
	for name := range builtinShellContexts {
		seen[name] = true
	}
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			ext := filepath.Ext(e.Name())
			if ext == ".yaml" || ext == ".yml" {
				name := strings.TrimSuffix(e.Name(), ext)
				if safePackName.MatchString(name) {
					seen[name] = true
				}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

// LoadShellContext reads <dir>/<name>.yaml (or .yml), falling back to built-in packs; rejects unknown YAML fields.
func LoadShellContext(dir, name string) (ShellContextPack, error) {
	name = strings.TrimSpace(name)
	if !safePackName.MatchString(name) {
		return ShellContextPack{}, fmt.Errorf("shell-context: invalid pack name %q", name)
	}
	if dir != "" {
		for _, ext := range []string{".yaml", ".yml"} {
			raw, err := os.ReadFile(filepath.Join(dir, name+ext))
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return ShellContextPack{}, fmt.Errorf("shell-context %q: %w", name, err)
			}
			return ParseShellContext(name, raw)
		}
	}
	if p, ok := builtinShellContexts[name]; ok {
		return p, nil
	}
	return ShellContextPack{}, fmt.Errorf("shell-context: unknown pack %q", name)
}

// ParseShellContext strictly decodes a YAML shell-context pack and compiles its template.
func ParseShellContext(name string, raw []byte) (ShellContextPack, error) {
	var p ShellContextPack
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&p); err != nil {
		return p, fmt.Errorf("shell-context %q: %w", name, err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return p, fmt.Errorf("shell-context %q: want one YAML document", name)
	}
	p.Name = name
	if strings.TrimSpace(p.Template) == "" {
		return p, fmt.Errorf("shell-context %q: template is required", name)
	}
	if _, err := template.New(name).Parse(p.Template); err != nil {
		return p, fmt.Errorf("shell-context %q: invalid template: %w", name, err)
	}
	return p, nil
}

// Render executes the pack's shell probes concurrently, scrubs secrets, bounds sizes, and renders Template.
func (p ShellContextPack) Render(ctx context.Context, workdir string, run ShellRunner) (ShellContextResult, error) {
	if run == nil {
		run = execShellProbe
	}
	tmpl, err := template.New(p.Name).Parse(p.Template)
	if err != nil {
		return ShellContextResult{Name: p.Name}, fmt.Errorf("shell-context %q: %w", p.Name, err)
	}
	values, warnings := p.evalVars(ctx, workdir, run)
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, values); err != nil {
		return ShellContextResult{Name: p.Name, Warnings: warnings}, fmt.Errorf("shell-context %q: render: %w", p.Name, err)
	}
	text := strings.TrimSpace(redact.NewScrubber().String(buf.String()))
	text = clipUTF8(text, p.totalLimit())
	return ShellContextResult{Name: p.Name, Text: text, Warnings: warnings}, nil
}

type varProbe struct {
	name string
	val  string
	warn string
}

func (p ShellContextPack) evalVars(ctx context.Context, workdir string, run ShellRunner) (map[string]string, []string) {
	keys := make([]string, 0, len(p.Vars))
	for k := range p.Vars {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	shell := resolvePackShell(p.Shell)
	timeout := p.timeout()
	varCap := p.varLimit()
	scrubber := redact.NewScrubber()
	probes, _ := parallel.Map(ctx, shellContextWorkers, keys, func(pctx context.Context, key string) (varProbe, error) {
		vctx, cancel := context.WithTimeout(pctx, timeout)
		defer cancel()
		out, err := run(vctx, shell, workdir, p.Vars[key])
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(vctx.Err(), context.DeadlineExceeded) {
				tv := p.timedOutValue()
				return varProbe{
					name: key, val: tv,
					warn: fmt.Sprintf("shell-context %q: var %q timed out after %s", p.Name, key, timeout),
				}, nil
			}
			return varProbe{name: key, val: p.errorValue()}, nil
		}
		clean := clipUTF8(strings.TrimSpace(scrubber.String(out)), varCap)
		return varProbe{name: key, val: clean}, nil
	})
	values := make(map[string]string, len(probes))
	var warnings []string
	for _, pr := range probes {
		values[pr.name] = pr.val
		if pr.warn != "" {
			warnings = append(warnings, pr.warn)
		}
	}
	return values, warnings
}

func execShellProbe(ctx context.Context, shell, workdir, command string) (string, error) {
	cmd := exec.CommandContext(ctx, shell, "-c", command)
	if workdir != "" {
		cmd.Dir = workdir
	}
	out, err := cmd.Output()
	return string(out), err
}

func resolvePackShell(configured string) string {
	if s := strings.TrimSpace(configured); s != "" {
		return s
	}
	if s := strings.TrimSpace(os.Getenv("SHELL")); s != "" {
		return s
	}
	return "/bin/sh"
}

func (p ShellContextPack) timeout() time.Duration {
	if p.TimeoutMS > 0 {
		return time.Duration(p.TimeoutMS) * time.Millisecond
	}
	return DefaultShellContextTimeout
}

func (p ShellContextPack) varLimit() int {
	if p.MaxVarBytes > 0 {
		return p.MaxVarBytes
	}
	return MaxShellContextVarBytes
}

func (p ShellContextPack) totalLimit() int {
	if p.MaxTotalBytes > 0 {
		return p.MaxTotalBytes
	}
	return MaxShellContextTotalBytes
}

func (p ShellContextPack) timedOutValue() string {
	if p.TimedOutValue != "" {
		return p.TimedOutValue
	}
	return defaultTimedOutValue
}

func (p ShellContextPack) errorValue() string {
	if p.ErrorValue != "" {
		return p.ErrorValue
	}
	return defaultErrorValue
}

func clipUTF8(s string, limit int) string {
	if limit <= 0 || len(s) <= limit {
		return s
	}
	i := limit
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return s[:i]
}
