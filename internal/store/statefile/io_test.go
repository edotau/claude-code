package statefile_test

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/edotau/claude-code/internal/store/statefile"
)

func TestJSONAndJSONLFileIO(t *testing.T) {
	reg := statefile.NewRegistry()
	if err := reg.Register(statefile.Format{Name: "doc", Version: 1}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	jsonPath := filepath.Join(dir, "doc.json")
	want := sampleDoc{Schema: 1, Value: "persisted"}
	if err := statefile.WriteJSON(reg, "doc", jsonPath, want, 0o600); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
	got, err := statefile.ReadJSON[sampleDoc](reg, "doc", jsonPath)
	if err != nil || got != want {
		t.Fatalf("ReadJSON = (%+v, %v), want %+v", got, err, want)
	}

	logPath := filepath.Join(dir, "events.jsonl")
	for _, item := range []string{"a", "b"} {
		if err := statefile.AppendJSONL(logPath, sampleDoc{Schema: 1, Value: item}, 0o600); err != nil {
			t.Fatalf("AppendJSONL(%s): %v", item, err)
		}
	}
	var seen []string
	if err := statefile.ScanJSONL(logPath, func(d sampleDoc) error {
		seen = append(seen, d.Value)
		return nil
	}); err != nil || !slices.Equal(seen, []string{"a", "b"}) {
		t.Fatalf("ScanJSONL = (%v, %v), want [a b]", seen, err)
	}
	stop := errors.New("stop early")
	if err := statefile.ScanJSONL(logPath, func(sampleDoc) error { return stop }); !errors.Is(err, stop) {
		t.Fatalf("ScanJSONL(stop) = %v, want stop", err)
	}
}
