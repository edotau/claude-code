package analyze

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/platform/proc"
)

const (
	cliBenchTarget = "cli"
	cliBenchPkg    = "./cmd/claude-code"
	dispatchArg    = "{dispatch}"
)

// cliBenchCase is one read-only claude-code command timed as a fresh process; names hold no slash.
type cliBenchCase struct {
	name string
	args []string
}

// cliBenchCases covers launch and each command group that reads state; none reaches the network or starts a model.
var cliBenchCases = []cliBenchCase{
	{"version", []string{"--version"}},
	{"paths plans", []string{"paths", "plans"}},
	{"plan lint", []string{"plan", "lint"}},
	{"workflow inspect", []string{"workflow", "inspect"}},
	{"gateway resolve", []string{"gateway", "resolve", "claude"}},
	{"gateway models", []string{"gateway", "models"}},
	{"graph check", []string{"graph", "check"}},
	{"graph stats", []string{"graph", "stats"}},
	{"graph callers", []string{"graph", "callers", "cli.Main"}},
	{"graph impact", []string{"graph", "impact", "internal/cli/root.go"}},
	{"graph split", []string{"graph", "split", "internal/workflow", "internal/dispatch"}},
	{"graph slice", []string{"graph", "slice", "internal/cli/root.go#Main"}},
	{"memory recall", []string{"memory", "recall", "proxy cooldown"}},
	{"memory stale", []string{"memory", "stale"}},
	{"agents result", []string{"agents", "result", dispatchArg}},
	{"agents contracts", []string{"agents", "contracts"}},
	{"review simplify", []string{"review", "simplify"}},
	{"usage", []string{"usage", "--no-refresh", "--by", "day"}},
}

// cliBenchDriver times whole claude-code commands; BytesPerOp is the process's peak resident memory.
type cliBenchDriver struct{}

func (cliBenchDriver) Lang() BenchLang                  { return LangCLI }
func (cliBenchDriver) Detect(_ string, _ []string) bool { return false }

func (cliBenchDriver) RunBench(ctx context.Context, root string, opts BenchOptions) (BenchRun, error) {
	cases, err := selectCLICases(opts)
	if err != nil {
		return BenchRun{}, err
	}
	run := BenchRun{Targets: []string{cliBenchTarget}}
	dir := benchBinDir(opts)
	baseDir := filepath.Join(dir, "base")
	if opts.buildsBase() {
		bin, err := buildCLI(ctx, root, baseDir)
		if err != nil {
			return BenchRun{}, err
		}
		run.BaseBinDir = baseDir
		one := opts
		one.Count = 1
		err = timeCLI(ctx, root, one, cases, "", bin, &run)
		return run, err
	}
	base := ""
	if len(opts.BaselineMetrics) == 0 {
		if err := os.RemoveAll(baseDir); err != nil {
			return BenchRun{}, err
		}
	} else if bin := filepath.Join(baseDir, "claude-code"); fileExists(bin) {
		base, run.BaseBinDir, run.Interleaved = bin, baseDir, true
	}
	head, err := buildCLI(ctx, root, filepath.Join(dir, "head"))
	if err != nil {
		return BenchRun{}, err
	}
	err = timeCLI(ctx, root, opts, cases, base, head, &run)
	return run, err
}

// RunVerify checks the whole module, since a command can reach any package.
func (cliBenchDriver) RunVerify(ctx context.Context, root string, opts VerifyOptions) (VerifyReport, error) {
	opts.Targets = nil
	rep, err := goBenchDriver{}.RunVerify(ctx, root, opts)
	rep.Lang = string(LangCLI)
	return rep, err
}

func selectCLICases(opts BenchOptions) ([]cliBenchCase, error) {
	if len(opts.Targets) != 1 || opts.Targets[0] != cliBenchTarget {
		return nil, errors.New("analyze.bench: lang=cli takes no targets; pick commands with a filter")
	}
	filter, err := regexp.Compile(strings.TrimSpace(opts.Filter))
	if err != nil {
		return nil, fmt.Errorf("analyze.bench: filter: %w", err)
	}
	dispatch := okDispatch(opts.StateDir)
	var out []cliBenchCase
	for _, c := range cliBenchCases {
		if !filter.MatchString(c.name) {
			continue
		}
		c.args = slices.Clone(c.args)
		if i := slices.Index(c.args, dispatchArg); i >= 0 {
			c.args[i] = dispatch
		}
		out = append(out, c)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("analyze.bench: no cli command matches %q", opts.Filter)
	}
	return out, nil
}

// okDispatch names a successful dispatch from the middle of the history on; agents result exits non-zero for others.
func okDispatch(stateDir string) string {
	names, _ := filepath.Glob(filepath.Join(stateDir, "dispatch", "[0-9]*.json"))
	for _, name := range names[len(names)/2:] {
		var record struct {
			Status status.DispatchStatus `json:"status"`
		}
		raw, err := os.ReadFile(name)
		if err == nil && json.Unmarshal(raw, &record) == nil && record.Status == status.DispatchOK {
			return strings.TrimSuffix(filepath.Base(name), ".json")
		}
	}
	return "none"
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func buildCLI(ctx context.Context, root, dir string) (string, error) {
	bin := filepath.Join(dir, "claude-code")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	args := []string{"build", "-trimpath", "-ldflags=-s -w", "-o", bin, cliBenchPkg}
	if res, err := proc.Run(ctx, proc.Spec{Dir: root, Name: "go", Args: args}); err != nil {
		return "", fmt.Errorf("go build %s failed: %s", cliBenchPkg, tailProcOutput(res, err))
	}
	return bin, nil
}

// timeCLI samples in ABBA order when base is set; a case is skipped if both builds fail it, an error if only head does.
func timeCLI(ctx context.Context, root string, opts BenchOptions, cases []cliBenchCase, base, head string, run *BenchRun) error {
	var baseRaw, headRaw []BenchMetric
	for _, c := range cases {
		_, headErr := sampleCLI(ctx, root, opts, head, c)
		var baseErr error
		baseOK := slices.ContainsFunc(opts.BaselineMetrics, func(m BenchMetric) bool {
			return m.Target == cliBenchTarget && m.Name == c.name
		})
		if base != "" {
			_, baseErr = sampleCLI(ctx, root, opts, base, c)
			baseOK = baseErr == nil
		}
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case headErr != nil && baseOK:
			return fmt.Errorf("works on the base build only: %w", headErr)
		case headErr != nil || baseErr != nil:
			run.Skipped = append(run.Skipped, c.name)
			continue
		}
		for i := range opts.Count {
			order := []string{base, head}
			if i%4 == 1 || i%4 == 2 {
				order = []string{head, base}
			}
			for _, bin := range order {
				if bin == "" {
					continue
				}
				m, err := sampleCLI(ctx, root, opts, bin, c)
				if err != nil {
					return err
				}
				if bin == head {
					headRaw = append(headRaw, m)
				} else {
					baseRaw = append(baseRaw, m)
				}
			}
		}
	}
	if len(headRaw) == 0 {
		return fmt.Errorf("analyze.bench: every cli command failed: %s", strings.Join(run.Skipped, ", "))
	}
	run.Head, run.Base = averageBenchMetrics(headRaw), averageBenchMetrics(baseRaw)
	return nil
}

func sampleCLI(ctx context.Context, root string, opts BenchOptions, bin string, c cliBenchCase) (BenchMetric, error) {
	ctx, cancel := context.WithTimeout(ctx, invocationTimeout(ctx, opts.Timeout, minCallTimeout))
	defer cancel()
	started := time.Now()
	res, err := proc.Run(ctx, proc.Spec{Dir: root, Name: bin, Args: c.args})
	elapsed := time.Since(started)
	if err != nil {
		return BenchMetric{}, fmt.Errorf("claude-code %s failed: %s", strings.Join(c.args, " "), tailProcOutput(res, err))
	}
	return BenchMetric{
		Target: cliBenchTarget, Name: c.name, Iterations: 1,
		NsPerOp: float64(elapsed.Nanoseconds()), BytesPerOp: res.MaxRSS,
	}, nil
}
