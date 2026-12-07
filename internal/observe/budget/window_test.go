package budget_test

import (
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/observe/budget"
)

func TestWindowForCalendarBounds(t *testing.T) {
	// Sunday 2026-12-06 15:30 UTC belongs to the Monday-anchored week starting 2026-11-30.
	now := time.Date(2026, 12, 6, 10, 30, 0, 0, time.FixedZone("EST", -5*3600))

	dStart, dEnd := budget.WindowFor(meter.ScopeDay, now)
	if !dStart.Equal(time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)) || !dEnd.Equal(dStart.AddDate(0, 0, 1)) {
		t.Fatalf("ScopeDay = [%v, %v)", dStart, dEnd)
	}
	wStart, wEnd := budget.WindowFor(meter.ScopeWeek, now)
	if !wStart.Equal(time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)) || !wEnd.Equal(wStart.AddDate(0, 0, 7)) {
		t.Fatalf("ScopeWeek = [%v, %v)", wStart, wEnd)
	}
	mStart, mEnd := budget.WindowFor(meter.ScopeMonth, now)
	if !mStart.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) || !mEnd.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("ScopeMonth = [%v, %v)", mStart, mEnd)
	}
	zStart, zEnd := budget.WindowFor(meter.ScopeSession, now)
	if !zStart.IsZero() || !zEnd.IsZero() {
		t.Fatalf("unsupported scope = [%v, %v), want zero bounds", zStart, zEnd)
	}
}
