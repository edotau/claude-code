// Package doctor runs composable read-only health checks; it returns typed findings and never prints or fixes.
package doctor

import (
	"context"

	"github.com/edotau/claude-code/internal/core/status"
)

// Status is how one finding turned out.
type Status string

// Finding statuses; skip means the check could not run, never a pass.
const (
	StatusOK   Status = "ok"
	StatusWarn Status = "warn"
	StatusFail Status = "fail"
	StatusSkip Status = "skip"
)

// Finding is one observation by one check; FixCommand is advice text, never run by this package.
type Finding struct {
	Check      string          `json:"check"`
	Severity   status.Severity `json:"severity"`
	Status     Status          `json:"status"`
	Summary    string          `json:"summary"`
	Detail     string          `json:"detail,omitempty"`
	FixCommand string          `json:"fix_command,omitempty"`
}

// Check is one read-only inspection; Run must honor ctx and must not write anything.
type Check interface {
	Name() string
	Group() string
	Run(ctx context.Context) []Finding
}

type funcCheck struct {
	name, group string
	fn          func(context.Context) []Finding
}

func (c funcCheck) Name() string                      { return c.name }
func (c funcCheck) Group() string                     { return c.group }
func (c funcCheck) Run(ctx context.Context) []Finding { return c.fn(ctx) }

// NewCheck wraps fn so callers can add checks that live in packages this one may not import.
func NewCheck(name, group string, fn func(context.Context) []Finding) Check {
	return funcCheck{name: name, group: group, fn: fn}
}

// defaultSeverity is the severity a finding gets when its check left it empty.
func defaultSeverity(s Status) status.Severity {
	switch s {
	case StatusFail:
		return status.SeverityHigh
	case StatusWarn:
		return status.SeverityMedium
	}
	return status.SeverityLow
}

func finding(st Status, summary, detail, fix string) Finding {
	return Finding{Status: st, Summary: summary, Detail: detail, FixCommand: fix}
}
