package quota

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
)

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
