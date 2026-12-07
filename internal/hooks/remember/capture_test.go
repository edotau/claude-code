package remember

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/platform/redact"
)

func TestCaptureScrubsBeforeTruncationAndHashing(t *testing.T) {
	secrets := []string{"opaque-hook-fixture-445566", "opaque-hook-fixture-778899"}
	prefix := strings.Repeat("a", maxLearning-12) // The raw secret straddles the truncation boundary.
	wantText := prefix + "[REDACTED]-…"
	sum := sha256.Sum256([]byte("NOTE\x00" + wantText))
	wantHash := hex.EncodeToString(sum[:])[:16]
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, existing := range []bool{false, true} {
		name := "new file"
		if existing {
			name = "tighten existing file"
		}
		t.Run(name, func(t *testing.T) {
			h := &handler{opts: Options{StateDir: t.TempDir(), Scrubber: redact.NewScrubber(secrets...), Now: func() time.Time { return now }}}
			path := h.memState(candidatesFile)
			if existing {
				seedPublicCandidateFile(t, path)
			}
			input := captureInput(t, prefix+secrets[0]+"-after-boundary")
			if n, err := h.capture(input); err != nil || n != 1 {
				t.Fatalf("capture = %d, %v; want one candidate", n, err)
			}
			raw := readCandidate(t, path)
			assertPrivateCandidate(t, path, raw, wantText, wantHash, now)
			for _, secret := range secrets {
				if bytes.Contains(raw, []byte(secret)) {
					t.Fatal("registered secret persisted")
				}
			}
			// Different raw secrets yield the same scrubbed text and therefore the same deduplication hash.
			input = captureInput(t, prefix+secrets[1]+"-after-boundary")
			if n, err := h.capture(input); err != nil || n != 0 {
				t.Fatalf("scrubbed duplicate capture = %d, %v; want zero", n, err)
			}
			if !bytes.Equal(readCandidate(t, path), raw) {
				t.Fatal("duplicate capture changed candidates.jsonl")
			}
		})
	}
}

func captureInput(t *testing.T, text string) event.HookInput {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"last_assistant_message": "NOTE: " + text})
	if err != nil {
		t.Fatal(err)
	}
	var in event.HookInput
	if err := json.Unmarshal(raw, &in); err != nil {
		t.Fatal(err)
	}
	in.Event, in.SessionID = event.PreCompact, "fixture-session"
	return in
}

func seedPublicCandidateFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
}

func readCandidate(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func assertPrivateCandidate(t *testing.T, path string, raw []byte, text, hash string, now time.Time) {
	t.Helper()
	var row learning
	if err := json.Unmarshal(raw, &row); err != nil {
		t.Fatal(err)
	}
	if bytes.Count(raw, []byte("\n")) != 1 || row.Text != text || row.Hash != hash || row.Tag != "NOTE" {
		t.Fatalf("candidate was not scrubbed before truncation and hashing: %+v", row)
	}
	if row.Event != string(event.PreCompact) || row.Session != "fixture-session" || row.At != now.Format(time.RFC3339) {
		t.Fatalf("capture metadata lost: %+v", row)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	wantMode := os.FileMode(0o600)
	if runtime.GOOS == "windows" {
		wantMode = 0o666 // Windows exposes the writable bit, not POSIX owner/group permissions.
	}
	if info.Mode().Perm() != wantMode {
		t.Fatalf("candidates mode = %04o; want %04o", info.Mode().Perm(), wantMode)
	}
}
