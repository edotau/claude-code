package doctor

import (
	"context"
	"fmt"
	"time"

	"github.com/edotau/claude-code/internal/platform/parallel"
)

// CheckRun is how long one check took and how many findings it produced.
type CheckRun struct {
	Name     string        `json:"name"`
	Group    string        `json:"group"`
	Duration time.Duration `json:"duration"`
	Findings int           `json:"findings"`
}

// Report holds findings in check order, one run record per check and totals by status.
type Report struct {
	Findings []Finding      `json:"findings"`
	Runs     []CheckRun     `json:"runs"`
	Totals   map[Status]int `json:"totals"`
	Elapsed  time.Duration  `json:"elapsed"`
}

// Run executes every check in parallel, each under its own timeout; a check that times out or panics yields one fail
// finding and never delays the others.
func Run(ctx context.Context, checks []Check, timeout time.Duration) Report {
	start := time.Now()
	type outcome struct {
		findings []Finding
		run      CheckRun
	}
	// The mapper never returns an error, so no check cancels its siblings.
	outs, _ := parallel.Map(ctx, len(checks), checks, func(ctx context.Context, c Check) (outcome, error) {
		began := time.Now()
		found := runOne(ctx, c, timeout)
		return outcome{found, CheckRun{Name: c.Name(), Group: c.Group(), Duration: time.Since(began), Findings: len(found)}}, nil
	})
	report := Report{Totals: map[Status]int{StatusOK: 0, StatusWarn: 0, StatusFail: 0, StatusSkip: 0}}
	for _, out := range outs {
		report.Findings = append(report.Findings, out.findings...)
		report.Runs = append(report.Runs, out.run)
	}
	for _, f := range report.Findings {
		report.Totals[f.Status]++
	}
	report.Elapsed = time.Since(start)
	return report
}

// runOne returns when the check does or when its deadline passes, whichever is first; an abandoned check keeps
// running in its goroutine until it notices the canceled context.
func runOne(parent context.Context, c Check, timeout time.Duration) []Finding {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	done := make(chan []Finding, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				done <- []Finding{finding(StatusFail, fmt.Sprintf("check panicked: %v", r), "", "")}
			}
		}()
		done <- c.Run(ctx)
	}()
	var found []Finding
	select {
	case found = <-done:
	case <-ctx.Done():
		reason := fmt.Sprintf("check timed out after %s", timeout)
		if parent.Err() != nil {
			reason = "check canceled: " + parent.Err().Error()
		}
		found = []Finding{finding(StatusFail, reason, "", "")}
	}
	return normalize(c.Name(), found)
}

func normalize(name string, found []Finding) []Finding {
	out := make([]Finding, len(found))
	for i, f := range found {
		if f.Check == "" {
			f.Check = name
		}
		if f.Severity == "" {
			f.Severity = defaultSeverity(f.Status)
		}
		out[i] = f
	}
	return out
}
