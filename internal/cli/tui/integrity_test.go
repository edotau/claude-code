package tui

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/ansi"
)

func TestPanelRenderAndScreenNoColor(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	plain := ansi.Theme{Enabled: false, Palette: ansi.DefaultPalette()}

	empty := (Panel{}).Render(40, plain)
	if !strings.Contains(empty, "Panel") || !strings.Contains(empty, "(none)") {
		t.Fatalf("empty panel render = %q", empty)
	}
	p := Panel{
		Title:  "Status",
		Status: "ok",
		Rows:   []string{"   ", "row1\nline2\t" + strings.Repeat("a", 80)},
	}
	rendered := p.Render(40, plain)
	for _, line := range strings.Split(strings.TrimRight(rendered, "\n"), "\n") {
		if n := utf8.RuneCountInString(line); n > 40 {
			t.Errorf("panel line width %d > 40: %q", n, line)
		}
	}
	if n, err := p.WriteTo(nil); n != 0 || err != nil {
		t.Errorf("WriteTo(nil) = (%d, %v), want (0, nil)", n, err)
	}
	var buf bytes.Buffer
	if _, err := p.WriteTo(&buf); err != nil || buf.String() != p.String() {
		t.Errorf("WriteTo mismatch: err=%v", err)
	}

	buf.Reset()
	scr := NewScreen(&buf)
	if scr.ColorEnabled() {
		t.Error("Screen.ColorEnabled() = true with NO_COLOR=1")
	}
	_ = scr.EnterAltScreen()
	_ = scr.Clear()
	_ = scr.MoveCursor(2, 3)
	_ = scr.HideCursor()
	if buf.Len() != 0 {
		t.Errorf("no-color control escapes wrote %q, want empty", buf.String())
	}
}

func TestDashboardFormatAndPanels(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	if FromDispatches(nil) != nil || FromLanes(nil) != nil {
		t.Fatal("FromDispatches/FromLanes(nil) should return nil")
	}
	dRows := FromDispatches([]subagents.Dispatch{{ID: "d1", Status: "running"}, {ID: "d2", Status: "ok"}})
	lRows := FromLanes([]subagents.Lane{{Name: "lane-a", Branch: "feat/a", Status: "active"}})
	if dp := DispatchesPanel(dRows); dp.Status != "1 running · 1 recent" {
		t.Errorf("DispatchesPanel status = %q", dp.Status)
	}
	if lp := LanesPanel(lRows); lp.Status != "1 open" {
		t.Errorf("LanesPanel status = %q", lp.Status)
	}
	if hp := HealthPanel(HealthState{ProxyStatus: "ok", VaultStatus: "error"}); hp.Status != "fail" {
		t.Errorf("HealthPanel status = %q, want fail", hp.Status)
	}
	if up := UsagePanel(UsageState{Usage: meter.Usage{InputTokens: 10, OutputTokens: 5}, QuotaPercent: 92}); up.Status != "warn" {
		t.Errorf("UsagePanel status = %q, want warn", up.Status)
	}

	var buf bytes.Buffer
	snap := Snapshot{
		Title:      "Test Dash",
		UpdatedAt:  time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC),
		Dispatches: dRows,
		Lanes:      lRows,
		Health:     HealthState{ProxyStatus: "ok", VaultStatus: "ok"},
	}
	if err := NewDashboard(&buf).RenderOnce(snap); err != nil {
		t.Fatalf("RenderOnce error = %v", err)
	}
	out := buf.String()
	for _, want := range []string{"Test Dash", "10:00:00 UTC", "Dispatches", "Lanes", "Proxy & Vault Health"} {
		if !strings.Contains(out, want) {
			t.Errorf("dashboard output missing %q", want)
		}
	}
}

func TestDashboardRunLifecycleAndErrors(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	var buf bytes.Buffer
	d := NewDashboard(&buf)

	if err := d.Run(context.Background(), time.Millisecond, nil); !errors.Is(err, ErrNilFetch) {
		t.Errorf("Run(nil fetch) = %v, want ErrNilFetch", err)
	}
	if err := d.RunInteractive(context.Background(), nil, time.Millisecond, nil, nil); !errors.Is(err, ErrNilFetch) {
		t.Errorf("RunInteractive(nil fetch) = %v, want ErrNilFetch", err)
	}
	boom := errors.New("fetch failed")
	if err := d.Run(context.Background(), time.Millisecond, func(context.Context) (Snapshot, error) {
		return Snapshot{}, boom
	}); !errors.Is(err, boom) {
		t.Errorf("Run(error fetch) = %v, want %v", err, boom)
	}

	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	err := d.Run(ctx, time.Second, func(context.Context) (Snapshot, error) {
		calls++
		cancel()
		return Snapshot{Title: "Once"}, nil
	})
	if err != nil || calls != 1 || !strings.Contains(buf.String(), "Once") {
		t.Errorf("Run(cancel) err=%v calls=%d out=%q", err, calls, buf.String())
	}
	verifyEscapeNavKeyParsing(t)
}

func verifyEscapeNavKeyParsing(t *testing.T) {
	t.Helper()
	// Non-quit terminal sequences (SS3 arrows, OSC color report, CSI focus-in) must never trigger keyQuit.
	input := "\x1bOA\x1bOB\x1b]11;rgb:0000/0000/0000\x07\x1b[I\x1b[A\x1b[B\x1b"
	ch := make(chan navKey, 8)
	readNavKeys(strings.NewReader(input), ch)
	var got []navKey
	for k := range ch {
		got = append(got, k)
	}
	want := []navKey{keyUp, keyDown, keyUp, keyDown, keyQuit}
	if len(got) != len(want) {
		t.Fatalf("readNavKeys = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("readNavKeys[%d] = %v, want %v (all=%v)", i, got[i], want[i], got)
		}
	}
}
