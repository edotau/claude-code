// Package budget measures limit use; it never admits, refuses, or stops work.
package budget

import (
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
)

// WindowFor returns a UTC half-open window (Monday weeks); unsupported scopes return zero bounds.
func WindowFor(scope meter.LimitScope, now time.Time) (start, end time.Time) {
	now = now.UTC()
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	switch scope {
	case meter.ScopeDay:
		return day, day.AddDate(0, 0, 1)
	case meter.ScopeWeek:
		days := (int(day.Weekday()) + 6) % 7
		start = day.AddDate(0, 0, -days)
		return start, start.AddDate(0, 0, 7)
	case meter.ScopeMonth:
		start = time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
		return start, start.AddDate(0, 1, 0)
	default:
		return time.Time{}, time.Time{}
	}
}
