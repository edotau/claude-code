package doctor_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/ops/doctor"
)

func TestRunOrderTotalsPanicAndTimeout(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	checks := []doctor.Check{
		doctor.NewCheck("ok", "core", func(context.Context) []doctor.Finding {
			return []doctor.Finding{{Status: doctor.StatusOK, Summary: "healthy"}}
		}),
		doctor.NewCheck("panic", "core", func(context.Context) []doctor.Finding {
			panic("boom")
		}),
		doctor.NewCheck("slow", "core", func(context.Context) []doctor.Finding {
			<-release
			return []doctor.Finding{{Status: doctor.StatusOK, Summary: "late"}}
		}),
	}
	rep := doctor.Run(t.Context(), checks, 20*time.Millisecond)
	if len(rep.Runs) != 3 || rep.Runs[0].Name != "ok" || rep.Runs[1].Name != "panic" || rep.Runs[2].Name != "slow" {
		t.Fatalf("Runs = %+v, want [ok panic slow]", rep.Runs)
	}
	if rep.Totals[doctor.StatusOK] != 1 || rep.Totals[doctor.StatusFail] != 2 {
		t.Fatalf("Totals = %+v, want ok=1 fail=2", rep.Totals)
	}
	if rep.Findings[0].Check != "ok" || rep.Findings[0].Severity != status.SeverityLow {
		t.Fatalf("Findings[0] = %+v, want normalized ok/low", rep.Findings[0])
	}
	if rep.Findings[1].Severity != status.SeverityHigh || rep.Findings[2].Status != doctor.StatusFail {
		t.Fatalf("panic/timeout findings = %+v, want fail/high", rep.Findings[1:])
	}
}

func TestProxyCheck(t *testing.T) {
	if got := doctor.Proxy("", time.Second).Run(t.Context()); len(got) != 1 || got[0].Status != doctor.StatusSkip {
		t.Fatalf("Proxy(empty) = %+v, want skip", got)
	}
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer okSrv.Close()
	if got := doctor.Proxy(okSrv.URL, time.Second).Run(t.Context()); len(got) != 1 || got[0].Status != doctor.StatusOK {
		t.Fatalf("Proxy(200) = %+v, want ok", got)
	}
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer errSrv.Close()
	if got := doctor.Proxy(errSrv.URL, time.Second).Run(t.Context()); len(got) != 1 || got[0].Status != doctor.StatusWarn {
		t.Fatalf("Proxy(503) = %+v, want warn", got)
	}
}

func TestBinariesDocumentsAndMCPChecks(t *testing.T) {
	dir := t.TempDir()
	binPath := filepath.Join(dir, "tool")
	if err := os.WriteFile(binPath, []byte("1234"), 0o600); err != nil {
		t.Fatalf("write binary: %v", err)
	}
	binRes := doctor.Binaries([]doctor.Binary{
		{Path: filepath.Join(dir, "absent")},
		{Path: binPath, MaxBytes: 10},
		{Path: binPath, MaxBytes: 2},
	}).Run(t.Context())
	gotBin := []doctor.Status{binRes[0].Status, binRes[1].Status, binRes[2].Status}
	if !slices.Equal(gotBin, []doctor.Status{doctor.StatusSkip, doctor.StatusOK, doctor.StatusFail}) {
		t.Fatalf("Binaries statuses = %v, want [skip ok fail]", gotBin)
	}
	rulesDir := filepath.Join(dir, "rules")
	if err := os.MkdirAll(rulesDir, 0o700); err != nil {
		t.Fatalf("mkdir rules: %v", err)
	}
	_ = os.WriteFile(filepath.Join(rulesDir, "good.md"), []byte("---\ntitle: ok\n---\nbody\n"), 0o600)
	_ = os.WriteFile(filepath.Join(rulesDir, "bad.md"), []byte("---\nunclosed: [\n"), 0o600)
	docRep := doctor.Run(t.Context(), []doctor.Check{doctor.Documents(dir)}, time.Second)
	if docRep.Totals[doctor.StatusFail] != 1 || docRep.Totals[doctor.StatusSkip] != 3 {
		t.Fatalf("Documents totals = %+v, want fail=1 skip=3", docRep.Totals)
	}
	mcpPath := filepath.Join(dir, "mcp.json")
	_ = os.WriteFile(mcpPath, []byte(`{"mcpServers":{"good":{"command":"echo"},"bad":{}}}`), 0o600)
	mcpRep := doctor.Run(t.Context(), []doctor.Check{doctor.MCP([]doctor.MCPSource{
		{Name: "cfg", Path: mcpPath},
		{Name: "missing", Path: filepath.Join(dir, "none.json")},
	}, dir)}, time.Second)
	if mcpRep.Totals[doctor.StatusOK] != 1 || mcpRep.Totals[doctor.StatusWarn] != 1 || mcpRep.Totals[doctor.StatusSkip] != 1 {
		t.Fatalf("MCP totals = %+v, want ok=1 warn=1 skip=1", mcpRep.Totals)
	}
}
