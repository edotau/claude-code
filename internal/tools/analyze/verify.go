package analyze

import (
	"context"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
)

// VerifyOptions configures correctness and regression verification for a benchmark round.
type VerifyOptions struct {
	Root            string
	Lang            BenchLang
	Targets         []string
	VerifyCmd       string
	Race            bool
	Short           bool
	BenchRegressed  bool
	AllowRegression bool
	Timeout         time.Duration
}

// VerifyReport summarizes language build/vet/test correctness and benchmark regression gating.
type VerifyReport struct {
	Lang       string   `json:"lang"`
	Targets    []string `json:"targets"`
	Passed     bool     `json:"passed"`
	BuildOK    bool     `json:"build_ok"`
	VetOK      bool     `json:"vet_ok"`
	TestOK     bool     `json:"test_ok"`
	Regressed  bool     `json:"regressed"`
	DurationMS float64  `json:"duration_ms"`
	Summary    string   `json:"summary"`
}

// RunVerify dispatches correctness checks through the resolved BenchDriver and folds in benchmark regressions.
func RunVerify(ctx context.Context, opts VerifyOptions) (VerifyReport, error) {
	opts.Root = paths.RepoRootOrDir(opts.Root)
	opts.Targets = splitTargetList(opts.Targets)
	driver, _, err := ResolveBenchDriver(opts.Lang, opts.Root, opts.Targets, opts.VerifyCmd)
	if err != nil {
		return VerifyReport{}, err
	}
	rep, err := driver.RunVerify(ctx, opts.Root, opts)
	if err != nil {
		return rep, err
	}
	if rep.Targets == nil {
		rep.Targets = []string{}
	}
	rep.Regressed = opts.BenchRegressed && !opts.AllowRegression
	if rep.Regressed {
		rep.Passed = false
		rep.Summary = "benchmark regression exceeded threshold"
	} else {
		rep.Passed = rep.BuildOK && rep.VetOK && rep.TestOK
	}
	return rep, nil
}
