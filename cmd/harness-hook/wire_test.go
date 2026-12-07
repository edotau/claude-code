package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
)

func TestTelemetryPathAndFailOpenRun(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("HARNESS_HOOK_AGENT", "")

	est := time.FixedZone("EST", -5*3600)
	ts := time.Date(2026, 12, 4, 22, 0, 0, 0, est)
	wantPath := filepath.Join(dir, "telemetry", "telemetry-20261205.jsonl")
	if got := telemetryPath(dir, ts); got != wantPath {
		t.Errorf("telemetryPath() = %q, want %q", got, wantPath)
	}

	var out, errBuf bytes.Buffer
	run([]string{string(event.Notification)}, strings.NewReader("{bad json"), &out, &errBuf)
	if errBuf.Len() == 0 {
		t.Error("malformed JSON produced no stderr warning")
	}
	if !json.Valid(out.Bytes()) {
		t.Errorf("fail-open stdout is not valid JSON: %q", out.String())
	}
}
