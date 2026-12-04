package cli

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/edotau/claude-code/internal/agent/ask"
	"github.com/edotau/claude-code/internal/agent/waves"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/driver/claude"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// registerDispatchWaves registers the plan runner's options on the waves flag set.
func registerDispatchWaves(fs *flag.FlagSet) *waves.Options {
	o := &waves.Options{Out: os.Stdout, Err: os.Stderr}
	fs.Func("wave", "with --waves, wave N or inclusive range N-M", func(s string) error { return parseWaveRange(s, o) })
	fs.BoolVar(&o.Status, "status", false, "with --waves, print saved state without launching")
	fs.BoolVar(&o.Fresh, "fresh", false, "with --waves, discard saved state and use current HEAD")
	fs.StringVar(&o.Gate, "gate", "", "with --waves, override the wave gate command")
	fs.StringVar(&o.Collapse, "collapse", "", "with --waves, pick passing lanes into this collector")
	for _, name := range []string{"profile", "profiles"} {
		helptext.ListVar(fs, &o.Profiles, name, "PROFILE", "with --waves, leaf profiles (repeatable or comma-separated)", true)
	}
	ask.RegisterWavesFlags(fs, &o.Plan)
	fs.BoolVar(&o.DryRun, "dry-run", false, "with --waves, list packages without launching")
	fs.StringVar(&o.Provider, "provider", "", "with --waves, provider for every leaf")
	return o
}

// parseWaveRange reads N or inclusive N-M into o; ask's help names the same grammar.
func parseWaveRange(s string, o *waves.Options) error {
	bounds := strings.Split(s, "-")
	if len(bounds) > 2 {
		return fmt.Errorf("invalid wave range %q", s)
	}
	var err error
	o.From, err = dispatchWaveNumber(bounds[0])
	if err != nil || o.From < 1 {
		return fmt.Errorf("invalid wave range %q", s)
	}
	o.To = o.From
	if len(bounds) == 2 {
		o.To, err = dispatchWaveNumber(bounds[1])
	}
	if err != nil || o.To < o.From {
		return fmt.Errorf("invalid wave range %q", s)
	}
	return nil
}

// dispatchWaveNumber parses a decimal wave number without accepting trailing text.
func dispatchWaveNumber(s string) (int, error) {
	if s == "" || strings.Trim(s, "0123456789") != "" {
		return 0, fmt.Errorf("invalid wave number %q", s)
	}
	var n int
	_, err := fmt.Sscan(s, &n)
	return n, err
}

// wavesDir is the repo top enclosing cwd, so owned paths and fingerprints resolve from any subdirectory.
func wavesDir(ctx context.Context) (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	if top := paths.GitTop(ctx, cwd); top != "" {
		return top, nil
	}
	return cwd, nil // outside git: the runner's own git checks report it
}

type waveJob struct {
	background bool
	id         string
	args       []string
}

// dispatchWaves preserves the runner's exit codes and forwards shared route flags to every leaf.
func dispatchWaves(pos []string, route *ask.RouteFlags, o *waves.Options, job waveJob) int {
	if job.background && (o.DryRun || o.Status || job.id != "") {
		return helptext.FailUsage("agents dispatch --waves: --background cannot combine with --dry-run, --status or --job")
	}
	if len(pos) != 0 {
		return helptext.FailUsage("agents dispatch --waves: --waves accepts no role or task argument")
	}
	var err error
	o.Route, err = route.Args()
	if err != nil {
		return helptext.FailUsage("agents dispatch --waves: %v", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	o.Dir, err = wavesDir(ctx)
	if err != nil {
		return helptext.Fail("agents dispatch --waves: %v", err)
	}
	o.Lanes = claude.LaneMode(ctx)
	if job.background {
		return waves.Background(ctx, *o, job.args)
	}
	if job.id != "" {
		return waves.RunJob(ctx, *o, job.id)
	}
	return waves.Run(ctx, *o)
}
