package doctor

import (
	"context"
	"embed"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/proc"
)

// SmokeTimeout is the limit of the smoke check when --timeout is not given.
const SmokeTimeout = 45 * time.Minute

// smokeFiles are programs with one wrong line each, of a kind this harness once had; line one is the right output.
//
//go:embed smoke/*.txt
var smokeFiles embed.FS

// SmokeProgram is a program with one planted defect and what it prints once the defect is fixed.
type SmokeProgram struct {
	Name, Source, Want string
}

// SmokePrograms returns every planted program in name order.
func SmokePrograms() ([]SmokeProgram, error) {
	entries, err := smokeFiles.ReadDir("smoke")
	if err != nil {
		return nil, err
	}
	out := make([]SmokeProgram, 0, len(entries))
	for _, e := range entries {
		raw, err := smokeFiles.ReadFile("smoke/" + e.Name())
		if err != nil {
			return nil, err
		}
		want, source, ok := strings.Cut(string(raw), "\n")
		if !ok {
			return nil, fmt.Errorf("smoke program %s has no source", e.Name())
		}
		out = append(out, SmokeProgram{Name: strings.TrimSuffix(e.Name(), ".txt"), Source: source, Want: strings.TrimPrefix(want, "want: ")})
	}
	return out, nil
}

// SmokeRepo commits files into a new Go module repository at dir.
func SmokeRepo(ctx context.Context, dir string, files map[string]string) error {
	all := map[string]string{"go.mod": "module example.com/smoke\n\ngo 1.24\n"}
	for name, text := range files {
		all[name] = text
	}
	for name, text := range all {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			return err
		}
	}
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "-A"}, {"commit", "-q", "-m", "feat: add the programs"}} {
		if _, err := proc.Git(ctx, dir, args...); err != nil {
			return err
		}
	}
	return nil
}

// Verify runs the program in dir and reports any output other than the promised one.
func (p SmokeProgram) Verify(ctx context.Context, dir string) error {
	res, err := proc.Run(ctx, proc.Spec{Dir: dir, Name: "go", Args: []string{"run", "./" + p.Name}})
	if got := strings.TrimSpace(string(res.Stdout)); err != nil || got != p.Want {
		return fmt.Errorf("%s prints %q, want %q %s", p.Name, got, p.Want, strings.TrimSpace(string(res.Stderr)))
	}
	return nil
}
