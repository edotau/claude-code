package usage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/driver/gemini"
	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/tokenledger"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
	"github.com/edotau/claude-code/internal/routing/router"
)

// TestMain keeps every Run in this package offline: the live quota fetch is stubbed out.
func TestMain(m *testing.M) {
	cleanup := hosttest.Setup()
	fetchQuotas = func() []quota { return nil }
	googleLimits = func(context.Context) ([]gemini.QuotaRow, error) { return nil, nil }
	recordQuotaState = func([]quota) {}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

func TestParseCopilot(t *testing.T) {
	body := `{"copilot_plan":"business","quota_reset_date":"2026-11-01","quota_snapshots":{"premium_interactions":
		{"entitlement":30000,"credits_used":41,"percent_remaining":99.9,"unlimited":false}}}`
	got := parseCopilot("bi-user", []byte(body))
	want := quota{Provider: "github", Account: "bi-user", Plan: "Business", Window: "monthly",
		UsedPct: 0.1, Used: 41, Limit: 30000, Resets: "2026-11-01"}
	if got != want {
		t.Errorf("parseCopilot = %+v, want %+v", got, want)
	}
	if u := parseCopilot("x", []byte(`{"quota_snapshots":{"premium_interactions":{"unlimited":true}}}`)); u.Note != "unlimited" {
		t.Errorf("unlimited seat note = %q", u.Note)
	}
	if bad := parseCopilot("x", []byte(`not json`)); !strings.HasPrefix(bad.Note, "unavailable") {
		t.Errorf("bad body note = %q", bad.Note)
	}
}

// TestParseCopilotNoPremiumIsNotExhausted: a body without premium_interactions yields a Note row, never 100% used.
func TestParseCopilotNoPremiumIsNotExhausted(t *testing.T) {
	got := parseCopilot("seat", []byte(`{"copilot_plan":"business","quota_snapshots":{}}`))
	if got.Note != "no premium quota reported" || got.Limit != 0 || got.UsedPct != 0 {
		t.Errorf("absent premium = %+v, want Note and no numbers", got)
	}
}

// A Free seat (entitlement 0, has_quota false) says it has no premium credits, still as a note, never 100% used.
func TestParseCopilotFreeSeatHasNoPremiumCredits(t *testing.T) {
	body := `{"copilot_plan":"individual","access_type_sku":"free_limited_copilot","quota_snapshots":{"premium_interactions":
		{"entitlement":0,"credits_used":0,"percent_remaining":0.0,"has_quota":false,"unlimited":false}}}`
	got := parseCopilot("edotau", []byte(body))
	if got.Note != NoPremiumCredits+" (Free plan)" || got.UsedPct != 0 || got.Limit != 0 {
		t.Errorf("free seat = %+v, want the no-premium-credits note and no numbers", got)
	}
}

func TestParseWham(t *testing.T) {
	body := `{"email":"a@b.c","plan_type":"plus","rate_limit":{
		"primary_window":{"used_percent":13,"limit_window_seconds":18000,"reset_at":1792462523},
		"secondary_window":{"used_percent":23,"limit_window_seconds":604800,"reset_at":1792942448}}}`
	got := parseWham([]byte(body))
	if len(got) != 2 {
		t.Fatalf("rows = %d, want 2: %+v", len(got), got)
	}
	if got[0].Window != "5h" || got[0].UsedPct != 13 || got[0].Plan != "Plus" || got[0].Account != "a@b.c" {
		t.Errorf("primary = %+v", got[0])
	}
	if got[1].Window != "weekly" || got[1].UsedPct != 23 {
		t.Errorf("secondary = %+v", got[1])
	}
	if none := parseWham([]byte(`{"plan_type":"plus","rate_limit":{}}`)); len(none) != 1 || none[0].Note == "" {
		t.Errorf("no-window body = %+v", none)
	}
}

// zeroRowUsageFixture stubs two quota rows and writes a transcript with one real model and a zero-token "<synthetic>".
func zeroRowUsageFixture(t *testing.T) string {
	t.Helper()
	isolateAgentStores(t)
	stub := []quota{
		{Provider: "github", Account: "me", Plan: "Pro+", Window: "monthly", UsedPct: 11, Used: 750, Limit: 7000, Resets: "2026-11-01"},
		{Provider: "google", Plan: "Antigravity", Note: "agy not logged in (run agy login)"},
	}
	orig := fetchQuotas
	fetchQuotas = func() []quota { return stub }
	t.Cleanup(func() { fetchQuotas = orig })

	claudeDir := t.TempDir()
	ts := time.Now().UTC().Format(time.RFC3339)
	writeUsageFixture(t, claudeDir, "proj", "sess", time.Minute,
		usageRecordLine("claude-opus-5", 10, 5, ts), usageRecordLine("<synthetic>", 0, 0, ts))
	return claudeDir
}

// TestUsageDropsZeroRowsAndPrintsQuotas: a zero-token model ("<synthetic>") is dropped; quota rows follow the table.
func TestUsageDropsZeroRowsAndPrintsQuotas(t *testing.T) {
	claudeDir := zeroRowUsageFixture(t)
	var out, errw bytes.Buffer
	if code := runUsage([]string{"--days", "1"}, claudeDir, &out, &errw); code != 0 {
		t.Fatalf("exit %d: %s", code, errw.String())
	}
	s := out.String()
	if strings.Contains(s, "<synthetic>") {
		t.Errorf("zero-token row printed:\n%s", s)
	}
	// default --show is "used": USAGE column + "N / M credits" detail.
	for _, want := range []string{"claude-opus-5", "PROVIDER QUOTAS", "USAGE", "750 / 7000 credits", "agy not logged in (run agy login)", "API KEYS"} {
		if !strings.Contains(s, want) {
			t.Errorf("output missing %q:\n%s", want, s)
		}
	}

}

// TestUsageZeroRowsJSON: the JSON form drops the zero-token model too and carries both quota rows.
func TestUsageZeroRowsJSON(t *testing.T) {
	claudeDir := zeroRowUsageFixture(t)
	var out, errw bytes.Buffer
	if code := runUsage([]string{"--days", "1", "--format", "json"}, claudeDir, &out, &errw); code != 0 {
		t.Fatalf("json exit %d", code)
	}
	var doc struct {
		Models    map[string]json.RawMessage `json:"models"`
		Providers []quota                    `json:"providers"`
	}
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if _, ok := doc.Models["<synthetic>"]; ok || len(doc.Providers) != 2 {
		t.Errorf("json models=%v providers=%d", doc.Models, len(doc.Providers))
	}

}

// TestUsageZeroRowsOffline: --providers=false prints no quota section.
func TestUsageZeroRowsOffline(t *testing.T) {
	claudeDir := zeroRowUsageFixture(t)
	var out, errw bytes.Buffer
	if code := runUsage([]string{"--days", "1", "--providers=false"}, claudeDir, &out, &errw); code != 0 {
		t.Fatalf("offline exit %d", code)
	}
	if strings.Contains(out.String(), "PROVIDER QUOTAS") {
		t.Error("--providers=false still printed quotas")
	}
}

// TestSetStatesBoundaries
func TestSetStatesBoundaries(t *testing.T) {
	cases := []struct {
		pct  float64
		want string
	}{
		{79.9, "ok"},
		{80.0, "warn"},
		{99.9, "warn"},
		{100.0, "exceeded"},
		{150.0, "exceeded"},
	}
	for _, c := range cases {
		qs := []quota{{Provider: "github", UsedPct: c.pct}}
		setStates(qs, 80)
		if qs[0].State != c.want {
			t.Errorf("setStates(pct=%.1f, threshold=80) = %q, want %q", c.pct, qs[0].State, c.want)
		}
	}
}

// TestSetStatesSkipsNoteRows
func TestSetStatesSkipsNoteRows(t *testing.T) {
	qs := []quota{{Provider: "google", Note: "quota not exposed"}}
	setStates(qs, 80)
	if qs[0].State != "" {
		t.Errorf("Note row State = %q, want empty", qs[0].State)
	}
}

// HARNESS_USAGE_WARN_PCT sets the warn threshold; anything outside (0,100) or unparsable falls back to 80.
func TestWarnThreshold(t *testing.T) {
	for _, tc := range []struct {
		env  string
		want float64
	}{{"50", 50}, {"not-a-number", 80}, {"-5", 80}, {"0", 80}, {"150", 80}, {"NaN", 80}} {
		t.Run(tc.env, func(t *testing.T) {
			t.Setenv("HARNESS_USAGE_WARN_PCT", tc.env)
			if got := warnThreshold(); got != tc.want {
				t.Fatalf("warnThreshold() with env %q = %v, want %v", tc.env, got, tc.want)
			}
			qs := []quota{{Provider: "github", UsedPct: tc.want + 10}}
			setStates(qs, warnThreshold())
			if qs[0].State != "warn" {
				t.Errorf("State at %v%% with threshold %v = %q, want warn", tc.want+10, tc.want, qs[0].State)
			}
		})
	}
}

// TestBarRendering
func TestBarRendering(t *testing.T) {
	cases := []struct {
		pct  float64
		want string
	}{
		{0, "░░░░░░░░░░"},
		{1, "█░░░░░░░░░"}, // minimum one filled cell when >0, even below one cell's worth
		{50, "█████░░░░░"},
		{100, "██████████"},
		{150, "██████████"}, // capped, never more than 10 cells
	}
	for _, c := range cases {
		if got := bar(c.pct); got != c.want {
			t.Errorf("bar(%v) = %q, want %q", c.pct, got, c.want)
		}
	}
}

// TestPrintQuotasStateColumn: the STATE column renders the row's state, or "-" for a Note row.
func TestPrintQuotasStateColumn(t *testing.T) {
	qs := []quota{
		{Provider: "github", Account: "me", UsedPct: 85, State: "warn"},
		{Provider: "google", Note: "quota not exposed"},
	}
	var out bytes.Buffer
	printSubscriptionQuotas(&out, qs, "used")
	s := out.String()
	if !strings.Contains(s, "STATE") {
		t.Errorf("missing STATE header:\n%s", s)
	}
	if !strings.Contains(s, "warn") {
		t.Errorf("missing warn state value:\n%s", s)
	}
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	last := lines[len(lines)-1]
	if !strings.Contains(last, "   -  ") && !strings.Contains(last, " -  ") {
		t.Errorf("Note row STATE column should render \"-\", got line:\n%q", last)
	}
}

// TestUsageRunWarnsOnExceededState
func TestUsageRunWarnsOnExceededState(t *testing.T) {
	isolateAgentStores(t)
	stub := []quota{{Provider: "github", Account: "me", Plan: "Pro", Window: "monthly", UsedPct: 100, Used: 7000, Limit: 7000}}
	orig := fetchQuotas
	fetchQuotas = func() []quota { return stub }
	t.Cleanup(func() { fetchQuotas = orig })

	var out, errw bytes.Buffer
	if code := runUsage(nil, filepath.Join(t.TempDir(), "empty"), &out, &errw); code != 0 {
		t.Fatalf("exit %d: %s", code, errw.String())
	}
	if !strings.Contains(out.String(), "exceeded") {
		t.Errorf("stdout missing exceeded state:\n%s", out.String())
	}
	if !strings.Contains(errw.String(), "usage: github me at 100% (exceeded)") {
		t.Errorf("stderr missing warn line:\n%s", errw.String())
	}

	out.Reset()
	errw.Reset()
	if code := runUsage([]string{"--format", "json"}, filepath.Join(t.TempDir(), "empty"), &out, &errw); code != 0 {
		t.Fatalf("json exit %d", code)
	}
	var doc struct {
		Providers []quota `json:"providers"`
	}
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Providers) != 1 || doc.Providers[0].State != "exceeded" {
		t.Errorf("json providers = %+v, want one exceeded row", doc.Providers)
	}
}

// TestUsageQuotasWithoutTranscripts: no transcripts still prints the provider block.
func TestUsageQuotasWithoutTranscripts(t *testing.T) {
	orig := fetchQuotas
	fetchQuotas = func() []quota {
		return []quota{{Provider: "google", Plan: "Antigravity", Note: "agy not logged in (run agy login)"}}
	}
	t.Cleanup(func() { fetchQuotas = orig })
	var out, errw bytes.Buffer
	if code := runUsage(nil, filepath.Join(t.TempDir(), "empty"), &out, &errw); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(out.String(), "PROVIDER QUOTAS") {
		t.Errorf("no quota block:\n%s", out.String())
	}
}

func quotaRows(t *testing.T, show string, qs []quota) []string {
	t.Helper()
	var buf bytes.Buffer
	printSubscriptionQuotas(&buf, qs, show)
	return strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
}

func TestQuotaDefaultShowIsUsageHeader(t *testing.T) {
	claudeDir := t.TempDir()
	orig := fetchQuotas
	fetchQuotas = func() []quota {
		return []quota{{Provider: "github", Window: "monthly", UsedPct: 11, Used: 750, Limit: 7000}}
	}
	t.Cleanup(func() { fetchQuotas = orig })
	var out, errw bytes.Buffer
	if code := runUsage(nil, claudeDir, &out, &errw); code != 0 {
		t.Fatalf("exit %d: %s", code, errw.String())
	}
	s := out.String()
	if !strings.Contains(s, " USAGE ") || strings.Contains(s, " LEFT ") {
		t.Errorf("default header must be USAGE, not LEFT:\n%s", s)
	}
}

func TestQuotaBarPrecedesPercent(t *testing.T) {
	rows := quotaRows(t, "used", []quota{{Provider: "github", Window: "monthly", UsedPct: 50, Limit: 10, Used: 5}})
	row := rows[len(rows)-1]
	b, p := strings.Index(row, "█"), strings.Index(row, "50%")
	if b < 0 || p < 0 || b > p {
		t.Errorf("bar must precede percent (bar@%d pct@%d): %q", b, p, row)
	}
}

func TestQuotaPercentsRightAligned(t *testing.T) {
	for _, show := range []string{"used", "left"} {
		qs := []quota{
			{Provider: "a", UsedPct: 2, LeftPct: 2, Limit: 1},
			{Provider: "b", UsedPct: 16, LeftPct: 16, Limit: 1},
			{Provider: "c", UsedPct: 100, LeftPct: 100, Limit: 1},
		}
		rows := quotaRows(t, show, qs)[3:]
		ends := map[int]bool{}
		for i, pct := range []string{"2%", "16%", "100%"} {
			if !strings.Contains(rows[i], pct) {
				t.Fatalf("%s: row %d lacks %s: %q", show, i, pct, rows[i])
			}
			ends[len([]rune(rows[i][:strings.Index(rows[i], pct)+len(pct)]))] = true
		}
		if len(ends) != 1 {
			t.Errorf("%s: percents end at different columns: %q", show, rows)
		}
	}
}

func TestQuotaShowLeftHeaderAndComplement(t *testing.T) {
	q := quota{Provider: "github", Window: "monthly", UsedPct: 25, LeftPct: 75, Used: 1750, Limit: 7000}
	rows := quotaRows(t, "left", []quota{q})
	if !strings.Contains(rows[2], "LEFT") || strings.Contains(rows[2], "USAGE") {
		t.Errorf("left header: %q", rows[2])
	}
	if r := rows[3]; !strings.Contains(r, "75%") || !strings.Contains(r, "5250 of 7000 credits left") {
		t.Errorf("left row: %q", r)
	}
	u := quotaRows(t, "used", []quota{q})
	if r := u[3]; !strings.Contains(r, "25%") || !strings.Contains(r, "1750 / 7000 credits") {
		t.Errorf("used row: %q", r)
	}
}

// isolateAgentStores points every on-disk agent store at empty temp dirs so Run never scans the real home.
func isolateAgentStores(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
}

// readAgyFixture loads testdata/agy-usage.json: a noise line before the real agy JSON payload.
func readAgyFixture(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "agy-usage.json"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func stubAgy(t *testing.T, fn func(context.Context) ([]byte, error)) {
	t.Helper()
	orig := agyUsageCmd
	agyUsageCmd = fn
	t.Cleanup(func() { agyUsageCmd = orig })
}

// TestAntigravityQuotasParsesFixture
func TestAntigravityQuotasParsesFixture(t *testing.T) {
	stubAgy(t, func(context.Context) ([]byte, error) { return readAgyFixture(t), nil })

	got := antigravityQuotas(context.Background())
	if len(got) != 3 {
		t.Fatalf("rows = %d, want 3 (disabled bucket skipped): %+v", len(got), got)
	}

	weeklyReset, _ := time.Parse(time.RFC3339, "2026-10-25T19:55:08Z")
	fiveHReset, _ := time.Parse(time.RFC3339, "2026-10-23T06:22:33Z")
	argonReset, _ := time.Parse(time.RFC3339, "2026-10-25T19:54:45Z")

	cases := []struct {
		window, group, resets string
		usedPct               float64
	}{
		{"weekly", "Gemini Models", weeklyReset.Local().Format("2006-01-02 15:04"), 5},
		{"5h", "Gemini Models", fiveHReset.Local().Format("2006-01-02 15:04"), 0},
		{"weekly", "Gemini 4 Argon", argonReset.Local().Format("2006-01-02 15:04"), 15},
	}
	for i, c := range cases {
		q := got[i]
		if q.Provider != "google" || q.Plan != "Antigravity" {
			t.Errorf("row %d: provider/plan = %q/%q", i, q.Provider, q.Plan)
		}
		if q.Window != c.window {
			t.Errorf("row %d: window = %q, want %q", i, q.Window, c.window)
		}
		if q.Group != c.group {
			t.Errorf("row %d: group = %q, want %q", i, q.Group, c.group)
		}
		if q.UsedPct != c.usedPct {
			t.Errorf("row %d: usedPct = %v, want %v", i, q.UsedPct, c.usedPct)
		}
		if q.Resets != c.resets {
			t.Errorf("row %d: resets = %q, want %q", i, q.Resets, c.resets)
		}
		if q.Note != "" {
			t.Errorf("row %d: unexpected note %q on a successful row", i, q.Note)
		}
	}
}

// TestAntigravityQuotasPrettyPrintedJSON: multiline JSON carrying a usage command parses through ParseUsageReply.
func TestAntigravityQuotasPrettyPrintedJSON(t *testing.T) {
	stubAgy(t, func(context.Context) ([]byte, error) {
		return []byte("{\n  \"status\": \"SUCCESS\",\n  \"command\": {\n    \"name\": \"usage\",\n    \"data\": {\n      \"groups\": [\n        {\"name\": \"G\", \"buckets\": [{\"window\": \"weekly\", \"remaining_fraction\": 0.75}]}\n      ]\n    }\n  }\n}\n"), nil
	})
	got := antigravityQuotas(context.Background())
	if len(got) != 1 || got[0].Group != "G" || got[0].Window != "weekly" || got[0].UsedPct != 25 || got[0].Note != "" {
		t.Errorf("rows = %+v, want one G/weekly row at 25%%", got)
	}
}

// TestAntigravityQuotasDisabledBucketOmitted: the fixture's disabled "Legacy Limit" bucket produces no row.
func TestAntigravityQuotasDisabledBucketOmitted(t *testing.T) {
	stubAgy(t, func(context.Context) ([]byte, error) { return readAgyFixture(t), nil })
	got := antigravityQuotas(context.Background())
	n := 0
	for _, q := range got {
		if q.Group == "Gemini Models" {
			n++
		}
	}
	if n != 2 {
		t.Errorf("enabled Gemini Models rows = %d, want 2 (disabled bucket must not appear)", n)
	}
}

// TestAntigravityQuotasEmptyGroups: a SUCCESS payload with no buckets at all reports one note row, not zero rows.
func TestAntigravityQuotasEmptyGroups(t *testing.T) {
	stubAgy(t, func(context.Context) ([]byte, error) {
		return []byte(`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[]}}}`), nil
	})
	got := antigravityQuotas(context.Background())
	if len(got) != 1 || got[0].Note != "agy usage reported no buckets" {
		t.Errorf("empty groups = %+v", got)
	}
}

// TestAntigravityQuotasBareSuccessReply: a SUCCESS reply without a command block carries no buckets, so it is a note.
func TestAntigravityQuotasBareSuccessReply(t *testing.T) {
	stubAgy(t, func(context.Context) ([]byte, error) {
		return []byte(`{"status":"SUCCESS","response":"Gemini Models\tWeekly\t9%\t2026-11-21T00:05:28Z"}`), nil
	})
	got := antigravityQuotas(context.Background())
	if len(got) != 1 || !strings.Contains(got[0].Note, "no successful usage result") {
		t.Errorf("bare SUCCESS reply = %+v, want the no-successful-usage-result note", got)
	}
}

// TestAntigravityQuotasGarbageOutput: output with no JSON object at all (and no error) is a parse failure, not a crash.
func TestAntigravityQuotasGarbageOutput(t *testing.T) {
	stubAgy(t, func(context.Context) ([]byte, error) { return []byte("Antigravity: nothing to see here\n"), nil })
	got := antigravityQuotas(context.Background())
	if len(got) != 1 || !strings.HasPrefix(got[0].Note, "agy usage failed:") {
		t.Errorf("garbage output = %+v", got)
	}
}

// TestAntigravityQuotasNonSuccessStatus: a well-formed but non-SUCCESS status is a parse failure (no numbers).
func TestAntigravityQuotasNonSuccessStatus(t *testing.T) {
	stubAgy(t, func(context.Context) ([]byte, error) {
		return []byte(`{"status":"ERROR","command":{"name":"usage","data":{"groups":[]}}}`), nil
	})
	got := antigravityQuotas(context.Background())
	if len(got) != 1 || !strings.HasPrefix(got[0].Note, "agy usage failed:") {
		t.Errorf("non-SUCCESS status = %+v", got)
	}
}

// TestAntigravityQuotasNotLoggedIn: agy's own "not logged in" text (either phrasing) short-circuits to one note row.
func TestAntigravityQuotasNotLoggedIn(t *testing.T) {
	for _, out := range []string{"error: not logged in\n", "please run agy login first\n"} {
		stubAgy(t, func(context.Context) ([]byte, error) { return []byte(out), errors.New("exit status 1") })
		got := antigravityQuotas(context.Background())
		if len(got) != 1 || got[0].Note != "agy not logged in (run agy login)" {
			t.Errorf("not-logged-in output %q = %+v", out, got)
		}
	}
}

// TestAntigravityQuotasAgyErrorLine: an AGY_ERROR: line in otherwise-SUCCESS-shaped output is still a failure.
func TestAntigravityQuotasAgyErrorLine(t *testing.T) {
	stubAgy(t, func(context.Context) ([]byte, error) {
		return []byte("AGY_ERROR: quota backend unreachable\n"), nil
	})
	got := antigravityQuotas(context.Background())
	if len(got) != 1 || !strings.Contains(got[0].Note, "AGY_ERROR: quota backend unreachable") {
		t.Errorf("AGY_ERROR line = %+v", got)
	}
}

// TestAntigravityQuotasMissingBinary
func TestAntigravityQuotasMissingBinary(t *testing.T) {
	if _, err := paths.AgentBin("agy"); err == nil {
		t.Skip("agy is installed in this checkout; the not-installed branch can't be exercised here")
	}
	stubAgy(t, func(context.Context) ([]byte, error) {
		return nil, errors.New("exec: \"agy\": executable file not found in $PATH")
	})
	got := antigravityQuotas(context.Background())
	if len(got) != 1 || got[0].Note != "agy not installed" {
		t.Errorf("missing binary = %+v", got)
	}
}

// TestPrintSubscriptionQuotasAntigravityLeftPercent
func TestPrintSubscriptionQuotasAntigravityLeftPercent(t *testing.T) {
	q := quota{Provider: "google", Plan: "Antigravity", Window: "weekly", UsedPct: 5, LeftPct: 95, Group: "Gemini Models"}
	var buf bytes.Buffer
	printSubscriptionQuotas(&buf, []quota{q}, "left")
	s := buf.String()
	if !strings.Contains(s, "95%") {
		t.Errorf("left mode must show 95%%, got:\n%s", s)
	}
	if !strings.Contains(s, "Gemini Models") {
		t.Errorf("detail must carry the group label, got:\n%s", s)
	}
}

// An entry with no provider labels as the profile alone, never "·profile".
func TestRowLabelEmptyProvider(t *testing.T) {
	if got := rowLabel("", "prod"); got != "prod" {
		t.Errorf("rowLabel(\"\", prod) = %q, want prod", got)
	}
}

// A "cached; ..." row is data, not a placeholder: it gets LeftPct and a state while keeping its note.
func TestFetchedCachedRowGetsLeftAndState(t *testing.T) {
	orig, origRec := fetchQuotas, recordQuotaState
	fetchQuotas = func() []quota {
		return []quota{{Provider: "anthropic", Window: "5h", UsedPct: 85, Note: "cached; HTTP 500"}}
	}
	recordQuotaState = func([]quota) {}
	t.Cleanup(func() { fetchQuotas, recordQuotaState = orig, origRec })
	qs := <-startQuotaFetch(true)
	if len(qs) != 1 || qs[0].LeftPct != 15 || qs[0].State != "warn" || qs[0].Note == "" {
		t.Fatalf("cached row = %+v, want LeftPct 15, warn, note kept", qs)
	}
	var b strings.Builder
	printSubscriptionQuotas(&b, qs, "left")
	if !strings.Contains(b.String(), "cached; HTTP 500") || !strings.Contains(b.String(), "15%") {
		t.Errorf("table lacks the value or note:\n%s", b.String())
	}
}

// TestRecordQuotas: each account keeps its tightest window; a 100% Copilot seat is exhausted until its reset day.
func TestRecordQuotas(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	now := time.Date(2026, 10, 25, 2, 0, 0, 0, time.Local)
	qs := []quota{
		{Provider: "anthropic", Window: "5h", UsedPct: 40, ResetsAt: "2026-10-25T08:00:00Z"},
		{Provider: "anthropic", Window: "weekly", UsedPct: 92, ResetsAt: "2026-10-30T08:00:00Z"},
		{Provider: "anthropic", Window: "weekly", Group: "Fable", UsedPct: 100},
		{Provider: "github", Account: "work-user", Window: "monthly", UsedPct: 100, Resets: "2026-11-01"},
		{Provider: "openai", Note: "unavailable: codex not signed in to ChatGPT"},
	}
	if n := recordQuotas(qs, now); n != 2 {
		t.Fatalf("recorded %d accounts, want 2", n)
	}
	st := router.LoadState()
	if e := st["anthropic·ultra"]; e.UsedPct != 92 || e.Window != "weekly" || e.Status(now) != router.StateLow {
		t.Errorf("anthropic·ultra = %+v, want the weekly 92%% window, low", e)
	}
	if e := st["github·work-user"]; e.Status(now) != router.StateExhausted || e.Until(now).Day() != 1 {
		t.Errorf("copilot = %+v, want exhausted until the 1st", e)
	}
	if _, ok := st["openai·chatgpt"]; ok {
		t.Error("a failure row must not record")
	}
}

func personalVault(t *testing.T) {
	t.Helper()
	vaulttest.Use(t)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	vaulttest.Put(t, vault.Overlay, "providers", `{"providers":{"github":{"personal":{"protocol":"openai",`+
		`"base_url":"https://api.githubcopilot.com","auth":{"type":"cli","login":"copilot"},"login":"tester",`+
		`"models":{"opus":"gpt-6.1-sol","sonnet":"claude-sonnet-5.5","haiku":"auto"}}}}}`)
}

func TestAccountKeyMapsLoginToProfile(t *testing.T) {
	personalVault(t)
	for login, want := range map[string]string{"tester": "github·tester", "octocat": "github·octocat", "": ""} {
		if got := accountKey(quota{Provider: "github", Account: login}); got != want {
			t.Errorf("accountKey(%q) = %q, want %q", login, got, want)
		}
	}
}

// RefreshAccount maps github·<profile> back to the login before gh sees it: the round trip login -> profile -> login.
func TestRefreshAccountPassesLoginToGh(t *testing.T) {
	hosttest.SkipOnWindows(t, "sh script")
	personalVault(t)
	bin, log := t.TempDir(), filepath.Join(t.TempDir(), "args")
	script := "#!/bin/sh\necho \"$@\" >> " + log + "\nexit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	for key, want := range map[string]string{"github·tester": "-u tester", "github·octocat": "-u octocat"} {
		_ = os.Remove(log)
		RefreshAccount(context.Background(), key)
		raw, _ := os.ReadFile(log)
		if !strings.Contains(string(raw), want) || strings.Contains(string(raw), "-u personal") {
			t.Errorf("RefreshAccount(%q): gh argv %q, want %q", key, raw, want)
		}
	}
}

// A cached row has no fetch time of its own, so recording it would stamp an hours-old reading as fresh.
func TestRecordQuotasSkipsCachedRows(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	qs := []quota{{Provider: "anthropic", Window: "5h", UsedPct: 90, Note: "cached; HTTP 500"}}
	if n := recordQuotas(qs, time.Now()); n != 0 {
		t.Fatalf("recorded %d accounts from a cached row, want 0", n)
	}
	if _, ok := router.LoadState()["anthropic·ultra"]; ok {
		t.Error("cached row reached quota.json")
	}
}

// A seat answering with a note (unlimited) records no window
func TestRefreshAccountStampsNotedSeat(t *testing.T) {
	hosttest.SkipOnWindows(t, "sh script")
	personalVault(t)
	bin := t.TempDir()
	script := "#!/bin/sh\n[ \"$1\" = auth ] && { echo tok; exit 0; }\n" +
		`echo '{"quota_snapshots":{"premium_interactions":{"unlimited":true}}}'` + "\n"
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if RefreshAccount(canceled, "github·octocat") {
		t.Fatal("canceled refresh reported data")
	}
	if e, ok := router.LoadState()["github·octocat"]; ok {
		t.Errorf("canceled refresh stamped %+v, want nothing", e)
	}
	if RefreshAccount(context.Background(), "github·personal") {
		t.Fatal("an unlimited seat has no window to record")
	}
	now := time.Now()
	e := router.LoadState()["github·personal"]
	if e.CheckNote != "unlimited" || e.Stale(now) || e.Status(now) != router.StateUnknown {
		t.Errorf("github·personal = %+v, want a fresh unlimited check that reads unknown", e)
	}
}

func TestRecordQuotasRejectsCachedWeeklyWindow(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	rows := []quota{
		{Provider: "anthropic", Window: "5h", UsedPct: 100, Note: "cached; HTTP 429", cached: true},
		{Provider: "anthropic", Window: "weekly", UsedPct: 40, cached: true},
	}
	if n := recordQuotas(rows, time.Now()); n != 0 {
		t.Fatalf("recorded %d accounts from stale weekly quota with no note", n)
	}
	if state := router.LoadState(); len(state) != 0 {
		t.Fatalf("cached weekly quota became a fresh router observation: %+v", state)
	}
}

func swapFixture(now time.Time) []tokenledger.Entry {
	e := func(profile, req, served string, age time.Duration) tokenledger.Entry {
		return tokenledger.Entry{Ts: now.Add(-age), Provider: "databricks", Profile: profile, Model: served, Requested: req, Input: 1}
	}
	var out []tokenledger.Entry
	for range 3 {
		out = append(out, e("dev", "claude-fable-5-2", "databricks-claude-opus-5-5", time.Hour))
	}
	out = append(out, e("dev", "claude-fable-5-2", "databricks-claude-opus-5-5", 40*24*time.Hour)) // outside 30d
	out = append(out, e("dev", "", "databricks-claude-opus-5-5", time.Hour))                       // not swapped
	for i := range 6 {
		out = append(out, e(fmt.Sprintf("p%d", i), "a", "b", time.Hour))
	}
	return out
}

func TestSwapFootnote(t *testing.T) {
	now := time.Now()
	swaps := aggregateSwaps(swapFixture(now), now)
	if len(swaps) != 7 || swaps[0].Requests != 3 || swaps[0].Profile != "dev" {
		t.Fatalf("swaps = %+v, want 7 triples, dev first with 3", swaps)
	}
	var out bytes.Buffer
	printSwaps(&out, swaps)
	lines := strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
	if len(lines) != 6 || lines[0] != "swapped: 3 requests asked for claude-fable-5-2 and were served by databricks-claude-opus-5-5 on dev" ||
		lines[5] != "and 2 more" {
		t.Errorf("footnote =\n%s", out.String())
	}
}

func TestNoSwapsLeavesOutputUnchanged(t *testing.T) {
	now := time.Now()
	plain := swapFixture(now)[4:5] // the one unswapped entry
	var out bytes.Buffer
	printSwaps(&out, aggregateSwaps(plain, now))
	if out.Len() != 0 {
		t.Errorf("printSwaps wrote %q with no swaps", out.String())
	}
	b, err := json.Marshal(document{Swaps: aggregateSwaps(plain, now)})
	if err != nil || strings.Contains(string(b), "swaps") {
		t.Errorf("document JSON carries swaps with none: %s %v", b, err)
	}
	b, _ = json.Marshal(document{Swaps: aggregateSwaps(swapFixture(now), now)[:1]})
	if !strings.Contains(string(b), `"swaps":[{"profile":"dev","requested":"claude-fable-5-2","served":"databricks-claude-opus-5-5","requests":3}]`) {
		t.Errorf("document JSON = %s", b)
	}
}
