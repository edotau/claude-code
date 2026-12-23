package eval

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/platform/parallel"
)

func TestCollectionResumeIsolatesPublishedAttempts(t *testing.T) {
	c := fixtureCollector(t, func(context.Context, CodingRequest) CodingResponse {
		t.Error("resumed call repeated inference")
		return CodingResponse{}
	})
	c.opts.Resume, c.opts.Repair = true, false
	indices := make([]int, len(c.report.Cells))
	for i, expected := range c.report.Cells {
		indices[i] = i
		saved := expected
		saved.Attempts = []collectedAttempt{{Phase: "first", State: "received", Text: "partial", PromptHash: digest("source only")}}
		if err := writeCheckpoint(filepath.Join(c.opts.Out, saved.ID+".json"), saved); err != nil {
			t.Fatal(err)
		}
		if err := c.restoreCell(i, expected); err != nil {
			t.Fatal(err)
		}
	}
	published := slices.Clone(c.report.Cells)
	if err := parallel.ForEach(t.Context(), 2, indices, c.collectCell); err != nil {
		t.Fatal(err)
	}
	for i, before := range published {
		if before.Attempts[0].State != "received" || c.report.Cells[i].Attempts[0].State != "invalid_patch" {
			t.Fatal("resumed grading mutated a published attempt instead of replacing its snapshot")
		}
	}
}

func fixtureCollector(t *testing.T, run CodingDispatch) *codingCollector {
	t.Helper()
	m := codingManifest{Schema: 1, Protocol: codingProtocol, Collector: "fixture", ProbeHash: "probe",
		Models: []string{"model-a", "model-b"}, Runners: []string{"pi", "serve"},
		Specimens: []codingSpecimen{{Name: "script", Base: scriptBase, Prompt: "source only", Allowed: []string{"a.go"}}},
		TimeoutMS: 1000, Concurrency: 2, Repair: true}
	out := t.TempDir()
	return &codingCollector{opts: CodingOptions{Out: out, Dir: out, Collector: "fixture", Run: run,
		Timeout: time.Second, Concurrency: 2, Repair: true}, manifest: m,
		report: CodingCollection{Schema: 1, Protocol: codingProtocol, Cells: expectedCells(m)}}
}

func TestCollectionOneRepairIdenticalSourceAndCheckpoint(t *testing.T) {
	var prompts []string
	c := fixtureCollector(t, func(_ context.Context, req CodingRequest) CodingResponse {
		files, err := os.ReadDir(req.Workdir)
		if err != nil || len(files) != 0 {
			t.Errorf("dispatch directory exposes source/history: %v %v", files, err)
		}
		prompts = append(prompts, req.Prompt)
		return CodingResponse{Text: "not a patch"}
	})
	if err := c.collectCell(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	cell := c.report.Cells[0]
	if len(prompts) != 2 || len(cell.Attempts) != 2 || !strings.HasPrefix(prompts[1], prompts[0]) ||
		!strings.Contains(prompts[1], "expected a git unified diff") {
		t.Fatalf("repair protocol: %+v %v", cell, prompts)
	}
	if err := c.collectCell(t.Context(), 0); err != nil || len(prompts) != 2 {
		t.Fatalf("terminal checkpoint repeated dispatch: %v calls=%d", err, len(prompts))
	}
	var saved codingCell
	if err := readCheckpoint(filepath.Join(c.opts.Out, cell.ID+".json"), &saved); err != nil || !reflect.DeepEqual(saved, cell) {
		t.Fatalf("checkpoint: %v", err)
	}
}

func TestCollectionTransportDoesNotRepairOrGrade(t *testing.T) {
	calls := 0
	c := fixtureCollector(t, func(context.Context, CodingRequest) CodingResponse {
		calls++
		return CodingResponse{Text: "partial diff", Outcome: "transport_error", Reason: "dispatch_failed"}
	})
	if err := c.collectCell(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	s := scoreCollection(c.report.Cells)[0]
	if calls != 1 || s.FirstGraded != 0 || s.Transport != 1 || s.Tokens != nil || s.UnknownUsage != 1 {
		t.Fatalf("transport counted as wrong code or known usage: %+v calls=%d", s, calls)
	}
}

func TestCollectionTimeoutAndConcurrency(t *testing.T) {
	var active, peak atomic.Int32
	c := fixtureCollector(t, func(ctx context.Context, _ CodingRequest) CodingResponse {
		n := active.Add(1)
		defer active.Add(-1)
		for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
		}
		<-ctx.Done()
		return CodingResponse{}
	})
	c.opts.Timeout = 150 * time.Millisecond
	err := parallel.ForEach(t.Context(), 2, []int{0, 1, 2, 3}, c.collectCell)
	if err != nil || peak.Load() != 2 || active.Load() != 0 {
		t.Fatalf("bounded calls: %v peak=%d active=%d", err, peak.Load(), active.Load())
	}
	for _, cell := range c.report.Cells {
		if len(cell.Attempts) != 1 || cell.Attempts[0].State != "transport_error" || cell.Attempts[0].ElapsedMS < 1 {
			t.Fatalf("timeout not preserved: %+v", cell)
		}
	}
	parent, cancel := context.WithCancel(t.Context())
	c = fixtureCollector(t, func(ctx context.Context, _ CodingRequest) CodingResponse {
		cancel()
		<-ctx.Done()
		return CodingResponse{}
	})
	if err := c.collectCell(parent, 0); err != nil {
		t.Fatal(err)
	}
	if a := c.report.Cells[0].Attempts[0]; a.State != "not_run" || a.Reason != "interrupted_call_unknown" {
		t.Fatalf("operator interrupt measured as model timeout: %+v", a)
	}
}

func TestCollectionResumeReceivedAndInterrupted(t *testing.T) {
	for _, state := range []string{"received", "running"} {
		t.Run(state, func(t *testing.T) {
			c := fixtureCollector(t, func(context.Context, CodingRequest) CodingResponse {
				t.Error("resumed call repeated inference")
				return CodingResponse{}
			})
			c.opts.Resume, c.opts.Repair = true, false
			expected := c.report.Cells[0]
			saved := expected
			saved.Attempts = []collectedAttempt{{Phase: "first", State: state, Text: "partial", PromptHash: digest("source only")}}
			if err := writeCheckpoint(filepath.Join(c.opts.Out, saved.ID+".json"), saved); err != nil {
				t.Fatal(err)
			}
			if err := c.restoreCell(0, expected); err != nil {
				t.Fatal(err)
			}
			if err := c.collectCell(t.Context(), 0); err != nil {
				t.Fatal(err)
			}
			got := c.report.Cells[0].Attempts[0].State
			if state == "received" && got != "invalid_patch" || state == "running" && got != "not_run" {
				t.Fatalf("resume state=%s got=%s", state, got)
			}
		})
	}
}

func TestCollectionManifestFreezesProtocolAndSelection(t *testing.T) {
	c := fixtureCollector(t, nil)
	if err := freezeManifest(c.opts.Out, false, &c.manifest); err != nil {
		t.Fatal(err)
	}
	if err := freezeManifest(c.opts.Out, true, &c.manifest); err != nil {
		t.Fatal(err)
	}
	for _, alter := range []func(*codingManifest){
		func(m *codingManifest) { m.Collector = "changed" }, func(m *codingManifest) { m.ProbeHash = "changed" },
		func(m *codingManifest) { m.Models = []string{"substitute"} }, func(m *codingManifest) { m.TimeoutMS++ },
		func(m *codingManifest) { m.Repair = false }, func(m *codingManifest) { m.Runners = []string{"serve"} },
		func(m *codingManifest) { m.Specimens = []codingSpecimen{{Name: "script", Base: indexFix}} },
	} {
		m := c.manifest
		alter(&m)
		if err := freezeManifest(c.opts.Out, true, &m); err == nil {
			t.Fatal("incompatible resume accepted")
		}
	}
	models, err := CodingFrozenModels(c.opts.Out)
	if err != nil || !reflect.DeepEqual(models, c.manifest.Models) {
		t.Fatalf("frozen selection: %v %v", models, err)
	}
}

func TestCollectionScoreUnknownUsageAndRepairFailure(t *testing.T) {
	cells := []codingCell{{Model: "a", Runner: "pi", Attempts: []collectedAttempt{
		{State: "wrong_code", ElapsedMS: 10, CodingResponse: CodingResponse{Usage: &meter.Usage{InputTokens: 7}}},
		{State: "transport_error", ElapsedMS: 5},
	}}, {Model: "a", Runner: "pi", Attempts: []collectedAttempt{
		{State: "passed", ElapsedMS: 3, CodingResponse: CodingResponse{Usage: &meter.Usage{InputTokens: 11}}},
	}}}
	s := scoreCollection(cells)[0]
	if s.FirstGraded != 2 || s.FirstPass != 1 || s.Gradable != 1 || s.Solved != 1 || s.Tokens != nil ||
		s.ReportedTokens != 18 || s.ElapsedMS != 18 || s.Transport != 1 || s.Ungraded != 1 || s.Repairs != 1 || s.RepairGraded != 0 {
		t.Fatalf("wrong denominators/usage: %+v", s)
	}
}

func TestCollectionLockAndCheckpointErrors(t *testing.T) {
	out := t.TempDir()
	unlock, err := lockCollection(out)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if second, err := lockCollection(out); err == nil {
		second()
		t.Fatal("concurrent collection acquired same checkpoint")
	}
	path := filepath.Join(out, "bad.json")
	if err := os.WriteFile(path, []byte(`{"schema":1,"surprise":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	var m codingManifest
	if err := readCheckpoint(path, &m); err == nil {
		t.Fatal("unknown checkpoint fields accepted")
	}
	if _, err := CodingFrozenModels(t.TempDir()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing selection = %v", err)
	}
}

func TestCollectionRejectsInvalidSelectionAndCorruptResume(t *testing.T) {
	run := func(context.Context, CodingRequest) CodingResponse { return CodingResponse{} }
	base := CodingOptions{Dir: ".", Out: "out", Collector: "fixture", Run: run, Models: []string{"model"},
		Runners: []string{"pi"}, Cases: []string{"script"}, Concurrency: 2, Timeout: time.Second}
	for _, alter := range []func(*CodingOptions){
		func(o *CodingOptions) { o.Concurrency = 3 }, func(o *CodingOptions) { o.Timeout = 0 },
		func(o *CodingOptions) { o.Models = []string{"../escape"} }, func(o *CodingOptions) { o.Models = []string{"a", "a"} },
		func(o *CodingOptions) { o.Runners = []string{"cli"} }, func(o *CodingOptions) { o.Cases = []string{"unknown"} },
	} {
		o := base
		alter(&o)
		if err := validateCollection(o); err == nil {
			t.Fatal("invalid collection accepted")
		}
	}
	c := fixtureCollector(t, run)
	c.opts.Resume = true
	expected := c.report.Cells[0]
	saved := expected
	saved.Attempts = []collectedAttempt{{Phase: "first", State: "received", PromptHash: "changed"}}
	if err := writeCheckpoint(filepath.Join(c.opts.Out, saved.ID+".json"), saved); err != nil {
		t.Fatal(err)
	}
	if err := c.restoreCell(0, expected); err == nil {
		t.Fatal("changed prompt checkpoint accepted before dispatch")
	}
}
