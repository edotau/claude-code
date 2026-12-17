package quota

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
)

func TestGatewayBudgetHoldKeepsServingAndOtherPrincipalLive(t *testing.T) {
	tr, err := NewTracker("")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	login := route.ProviderDatabricks.Login("dev")
	if err := tr.RecordSurfaceQuotaExhausted(login, reach.AuthM2M, route.SurfaceGateway, "", time.Time{}, now); err != nil {
		t.Fatal(err)
	}
	for _, cell := range []struct {
		auth    reach.AuthKind
		surface route.Surface
		want    bool
	}{{reach.AuthM2M, route.SurfaceGateway, false}, {reach.AuthM2M, route.SurfaceServing, true},
		{reach.AuthOAuth, route.SurfaceGateway, true}, {reach.AuthOAuth, route.SurfaceServing, true}} {
		if got, _ := tr.AvailableSurface(login, cell.auth, cell.surface, "claude-haiku-5-5", now); got != cell.want {
			t.Fatalf("%s/%s availability = %v, want %v", cell.auth, cell.surface, got, cell.want)
		}
	}
	if err := tr.RecordSurfaceSuccess(login, reach.AuthM2M, route.SurfaceServing, "claude-haiku-5-5", now); err != nil {
		t.Fatal(err)
	}
	if got, _ := tr.AvailableSurface(login, reach.AuthM2M, route.SurfaceGateway, "claude-haiku-5-5", now); got {
		t.Fatal("serving success cleared the gateway spend limit")
	}
}

func TestRecordAndExpiration(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	tr, err := NewTracker("")
	if err != nil {
		t.Fatal(err)
	}
	login := route.ProviderOpenAI.Login("acct")
	if ok, _ := tr.Available(login, "gpt-5", now); !ok {
		t.Fatal("initial Available = false; want true")
	}
	hdr := make(http.Header)
	hdr.Set("Retry-After", "30")
	if err := tr.Record429(login, "gpt-5", hdr, now); err != nil {
		t.Fatalf("Record429() error = %v", err)
	}
	if ok, until := tr.Available(login, "gpt-5", now.Add(29*time.Second)); ok || !until.Equal(now.Add(30*time.Second)) {
		t.Fatalf("Available(+29s) = %v, %v; want false, +30s", ok, until)
	}
	if ok, _ := tr.Available(login, "gpt-5", now.Add(30*time.Second)); !ok {
		t.Fatal("Available(at exact expiry) = false; want true")
	}
	reset := now.Add(10 * time.Minute)
	if err := tr.RecordQuotaExhausted(login, "", reset, now); err != nil {
		t.Fatalf("RecordQuotaExhausted() error = %v", err)
	}
	if err := tr.Record429(login, "", hdr, now); err != nil {
		t.Fatalf("shorter Record429() error = %v", err)
	}
	if ok, until := tr.Available(login, "o3", now.Add(5*time.Minute)); ok || !until.Equal(reset) {
		t.Fatalf("Available(login-wide hold) = %v, %v; want false, %v", ok, until, reset)
	}
}

func TestRecordHeadersAndPersistence(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "quota.json")
	tr, err := NewTracker(path)
	if err != nil {
		t.Fatal(err)
	}
	login := route.ProviderAnthropic.Login("work")
	okHdr := make(http.Header)
	okHdr.Set("X-Ratelimit-Remaining-Requests", "5")
	if err := tr.RecordHeaders(login, "claude-sonnet-4", okHdr, now); err != nil {
		t.Fatalf("RecordHeaders(positive) error = %v", err)
	}
	if ok, _ := tr.Available(login, "claude-sonnet-4", now); !ok {
		t.Fatal("positive remaining header created a hold")
	}
	zeroHdr := make(http.Header)
	zeroHdr.Set("X-Ratelimit-Remaining-Tokens", "0")
	zeroHdr.Set("X-Ratelimit-Reset-Tokens", "2m")
	if err := tr.RecordHeaders(login, "claude-sonnet-4", zeroHdr, now); err != nil {
		t.Fatalf("RecordHeaders(zero) error = %v", err)
	}
	reloaded, err := NewTracker(path)
	if err != nil {
		t.Fatalf("NewTracker(reload) error = %v", err)
	}
	if ok, until := reloaded.Available(login, "claude-sonnet-4", now.Add(time.Minute)); ok || !until.Equal(now.Add(2*time.Minute)) {
		t.Fatalf("reloaded Available = %v, %v; want false, +2m", ok, until)
	}
	snap := reloaded.Snapshot()
	delete(snap.Holds, login)
	if ok, _ := reloaded.Available(login, "claude-sonnet-4", now.Add(time.Minute)); ok {
		t.Fatal("mutating Snapshot affected Tracker state")
	}
}

func TestValidationAndBadFiles(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	tr, err := NewTracker("")
	if err != nil {
		t.Fatal(err)
	}
	if err := tr.Record429("bad", "gpt-5", nil, now); err == nil {
		t.Fatal("Record429(invalid login) = nil; want error")
	}
	if err := tr.Record429(route.ProviderOpenAI.Login("acct"), "gpt-5", nil, time.Time{}); err == nil {
		t.Fatal("Record429(zero time) = nil; want error")
	}
	dir := t.TempDir()
	for i, body := range []string{`{bad`, `{"schema":99,"holds":{}}`, `{"schema":1,"holds":{"bad":{"":{"until":"2026-06-01T13:00:00Z"}}}}`} {
		p := filepath.Join(dir, string(rune('a'+i))+".json")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewTracker(p); err == nil {
			t.Errorf("case %d: NewTracker(%s) = nil; want error", i, body)
		}
	}
}

// A failing key is held a little longer each time, a burst inside one hold counts once, and a success clears it.
func TestRecordFailureBacksOffAndSuccessClears(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	tr, err := NewTracker("")
	if err != nil {
		t.Fatal(err)
	}
	login := route.ProviderOpenAI.Login("acct")
	hold := func(at time.Time) time.Duration {
		t.Helper()
		if err := tr.RecordFailure(login, "gpt-5", 0, at); err != nil {
			t.Fatal(err)
		}
		ok, until := tr.Available(login, "gpt-5", at)
		if ok {
			t.Fatalf("no hold after a failure at %s", at)
		}
		return until.Sub(at)
	}
	first := hold(now)
	if burst := hold(now.Add(time.Millisecond)); burst > 2*time.Second {
		t.Fatalf("a second failure inside the hold counted as a new strike: %s then %s", first, burst)
	}
	second := hold(now.Add(3 * time.Second))
	if first <= 0 || first > 2*time.Second || second <= 2*time.Second || second > 4*time.Second {
		t.Fatalf("holds = %s then %s, want up to 2s then up to 4s", first, second)
	}
	if ok, _ := tr.Available(login, "other-model", now); !ok {
		t.Fatal("a failing model must not hold the login's other models")
	}
	if err := tr.RecordFailure(login, "gpt-5", 90*time.Second, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if ok, until := tr.Available(login, "gpt-5", now.Add(time.Minute)); ok || until.Sub(now.Add(time.Minute)) != 90*time.Second {
		t.Fatalf("an upstream Retry-After longer than the backoff wins: until=%s", until)
	}
	if err := tr.RecordSuccess(login, "gpt-5", now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if ok, _ := tr.Available(login, "gpt-5", now.Add(2*time.Minute)); !ok {
		t.Fatal("a success must clear the failure hold")
	}
}

// The harness's own backoff and the provider's hold share a key without replacing each other, across processes.
func TestOwnBackoffAndProviderHoldStayApart(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "quota.json")
	login := route.ProviderOpenAI.Login("acct")
	writer, err := NewTracker(path)
	if err != nil {
		t.Fatal(err)
	}
	hdr := make(http.Header)
	hdr.Set("Retry-After", "30")
	if err := writer.Record429(login, "gpt-5", hdr, now); err != nil {
		t.Fatal(err)
	}
	if err := writer.RecordFailure(login, "gpt-5", 60*time.Second, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := writer.RecordAuthFailure(login, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	reader, err := NewTracker(path)
	if err != nil {
		t.Fatalf("a second tracker cannot read the state: %v", err)
	}
	if ok, until := reader.Available(login, "gpt-5", now.Add(2*time.Second)); ok || until.Before(now.Add(5*time.Minute)) {
		t.Fatalf("before the success: available=%v until=%s, want held by the auth backoff", ok, until)
	}
	if err := reader.RecordSuccess(login, "gpt-5", now.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	if ok, until := reader.Available(login, "gpt-5", now.Add(3*time.Second)); ok || !until.Equal(now.Add(30*time.Second)) {
		t.Fatalf("after the success: available=%v until=%s, want the provider's 30 s hold alone", ok, until)
	}
	if ok, _ := reader.Available(login, "gpt-5", now.Add(31*time.Second)); !ok {
		t.Fatal("the provider's hold must end by itself")
	}
}
