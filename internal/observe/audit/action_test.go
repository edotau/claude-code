package audit_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/observe/audit"
)

func TestLoggerRecordTailAndCounts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	log := audit.NewLogger(path)

	if got, err := log.Tail(time.Time{}, 10); err != nil || len(got) != 0 {
		t.Fatalf("empty Tail = (%v, %v), want empty nil", got, err)
	}
	if got, err := log.Counts(time.Time{}); err != nil || len(got) != 0 {
		t.Fatalf("empty Counts = (%v, %v), want empty nil", got, err)
	}

	base := time.Date(2026, 12, 4, 12, 0, 0, 0, time.FixedZone("EST", -5*3600))
	entries := []audit.Entry{
		{Timestamp: base, Action: audit.ActionVaultSet, Actor: "cli", Subject: "api_key_ref", Detail: map[string]string{"secret_name": "primary"}},
		{Timestamp: base.Add(time.Minute), Action: audit.ActionModelPin, Actor: "cli", Subject: "default", Trace: ids.DispatchID("20261204T120000.000-claude")},
		{Timestamp: base.Add(2 * time.Minute), Action: audit.ActionVaultSet, Actor: "cli", Subject: "backup_ref"},
	}
	for _, e := range entries {
		if err := log.Record(e); err != nil {
			t.Fatalf("Record(%q): %v", e.Action, err)
		}
	}

	tail, err := log.Tail(base.UTC(), 2)
	if err != nil || len(tail) != 2 {
		t.Fatalf("Tail(limit=2) = (%d, %v), want 2", len(tail), err)
	}
	if tail[0].Action != audit.ActionModelPin || tail[1].Subject != "backup_ref" || tail[0].Schema != 1 {
		t.Fatalf("unexpected tail order or schema: %+v", tail)
	}
	if tail[0].Timestamp.Location() != time.UTC {
		t.Fatalf("tail timestamp location = %v, want UTC", tail[0].Timestamp.Location())
	}

	counts, err := log.Counts(base.UTC())
	if err != nil {
		t.Fatalf("Counts: %v", err)
	}
	if counts[audit.ActionVaultSet] != 2 || counts[audit.ActionModelPin] != 1 {
		t.Fatalf("Counts = %v, want vault_set=2 model_pin=1", counts)
	}
}

func TestLoggerRejectsInvalidAndCredentials(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	log := audit.NewLogger(path)

	if audit.Action("unknown").Valid() {
		t.Fatal("unknown action should not be valid")
	}
	bad := []audit.Entry{
		{Action: audit.Action("unknown"), Actor: "cli", Subject: "x"},
		{Action: audit.ActionVaultSet, Actor: "Bearer abc", Subject: "ref"},
		{Action: audit.ActionVaultSet, Actor: "cli", Subject: "sk-secretvalue"},
		{Action: audit.ActionVaultSet, Actor: "cli", Subject: "ref", Detail: map[string]string{"api_key": "ref"}},
		{Action: audit.ActionVaultSet, Actor: "cli", Subject: "ref", Detail: map[string]string{"note": "-----BEGIN PRIVATE KEY-----"}},
	}
	for i, e := range bad {
		if err := log.Record(e); err == nil {
			t.Fatalf("bad entry %d unexpectedly succeeded: %+v", i, e)
		}
	}

	if err := os.WriteFile(path, []byte("not-json\n"), 0o600); err != nil {
		t.Fatalf("write malformed log: %v", err)
	}
	if _, err := log.Tail(time.Time{}, 10); err == nil {
		t.Fatal("expected error reading malformed audit log")
	}
}
