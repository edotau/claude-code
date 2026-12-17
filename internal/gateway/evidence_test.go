package gateway

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/servers"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	dispatchexec "github.com/edotau/claude-code/internal/dispatch/exec"
	"github.com/edotau/claude-code/internal/driver/opencode"
	"github.com/edotau/claude-code/internal/driver/pi"
	"github.com/edotau/claude-code/internal/provider/inventory"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/provider/routing/pick"
	"github.com/edotau/claude-code/internal/provider/routing/table"
)

func TestVerifiedSnapshotExpiresWithoutFileChange(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	c := testReachCheck("dev", reach.GroupServing, "claude-sonnet-5-5", "databricks-claude-sonnet-5-5")
	c.CheckedAt = now.Add(-freshWindow + time.Second)
	seedTestReachDB(t, c)
	rows, err := verifiedRowsAt(context.Background(), now)
	if err != nil || len(rows.checks) != 1 {
		t.Fatalf("fresh snapshot = %+v, %v", rows, err)
	}
	expired, err := verifiedRowsAt(context.Background(), now.Add(time.Second))
	if err != nil || len(expired.cells) != 0 || len(expired.checks) != 0 || expired == rows {
		t.Fatalf("expired snapshot remained verified: %+v, %v", expired, err)
	}
}

func TestListedReadinessNeedsFreshServingEvidence(t *testing.T) {
	now := time.Now().UTC()
	c := testReachCheck("dev", reach.GroupServing, "claude-sonnet-5-5", "databricks-claude-sonnet-5-5")
	c.CheckedAt = now.Add(-time.Hour)
	for _, name := range []string{"fresh", "missing", "stale", "future", "failed", "gateway", "other profile"} {
		t.Run(name, func(t *testing.T) {
			check := c
			switch name {
			case "missing":
				check = reach.Check{}
			case "stale":
				check.CheckedAt = now.Add(-freshWindow)
			case "future":
				check.CheckedAt = now.Add(time.Second)
			case "failed":
				check.Status = reach.CheckFail
			case "gateway":
				check.Cell.Group = reach.GroupGateway
			case "other profile":
				check.Cell.Profile = "qa"
			}
			check.CheckedAt = check.CheckedAt.Truncate(time.Millisecond)
			verified, _ := freshReachRows([]reach.Check{check}, now)
			entry := inventory.ServedEntry{Models: []reach.ServedModel{{ID: c.Cell.Model, Ready: true, Wire: c.Wire}}}
			spec := registry.ProviderSpec{ID: route.ProviderDatabricks}
			rows := appendServedEntryRows(nil, spec, registry.ProfileSpec{ID: "dev"}, entry, nil, now, verified.cells)
			if len(rows) != 1 || rows[0].Ready != (name == "fresh") {
				t.Fatalf("listing = %+v", rows)
			}
			if name != "fresh" && !strings.Contains(rows[0].State, "not verified") {
				t.Fatalf("unverified listing lost explanation: %+v", rows)
			}
			cells := []inventory.CellSpec{{Models: []route.ModelID{c.Cell.Model}}}
			requireVerified(cells, route.ProviderDatabricks, "dev", verified.cells)
			if cells[0].Verified[c.Cell.Model] != rows[0].Ready {
				t.Fatalf("listing and resolution disagree: %+v vs %+v", rows, cells)
			}
		})
	}
}

func TestCompatibleWarmRunners(t *testing.T) {
	scope := &RunnerAffinity{Workdir: t.TempDir(), Tools: true, OpenCodeBin: "/bin/opencode", OpenCodeEnv: []string{}}
	base := servers.ServerRuntime{Schema: 1, ID: servers.ProcCoworker.Instance("warm"),
		Status: servers.ServerUp, PID: 2, Start: "worker", Holder: &servers.Holder{PID: 1, Start: "holder"}}
	for _, runner := range []route.Runner{route.RunnerPi, route.RunnerServe} {
		r := base
		r.Runner, r.Agent = string(runner), "opencode"
		r.SpecKey = pi.AffinityKey(scope.Workdir, scope.Tools)
		if runner == route.RunnerServe {
			r.SpecKey = opencode.AffinityKey(scope.OpenCodeBin, scope.OpenCodeEnv)
		}
		for _, name := range []string{"compatible", "busy", "wrong key", "dead", "unknown start", "seated"} {
			t.Run(string(runner)+"/"+name, func(t *testing.T) {
				r := r
				switch name {
				case "busy":
					r.Lease = &servers.Lease{}
				case "wrong key":
					r.SpecKey = "other"
				case "unknown start":
					r.Start = ""
				case "seated":
					r.Seats = 1
				}
				alive := func(_ int, start string) bool { return name != "dead" && start != "" }
				got := compatibleRunners("opencode", scope, []servers.ServerRuntime{r}, alive)
				if got[runner] != (name == "compatible") {
					t.Fatalf("warm=%v", got)
				}
			})
		}
	}
	if warmRunners(context.Background(), "opencode", ResolveFlags{Affinity: scope, Session: "resume"}) != nil {
		t.Fatal("resumed session should not earn warm affinity")
	}
}

func TestRoutingEvidenceLoadsBoundedLocalHistory(t *testing.T) {
	dir := filepath.Join(seedTestReachDB(t), "state", "dispatch")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	r := route.Resolved{Agent: route.AgentOpencode, Provider: route.ProviderDatabricks, Profile: "dev", Auth: "m2m",
		Model: "claude-sonnet-5-5", Wire: route.WireAnthropic, Runner: route.RunnerPi,
		Surface: route.SurfaceServing, Tier: route.TierStandard}
	id := ids.DispatchID("20261216T110000.001-opencode")
	d := subagents.Dispatch{Schema: dispatchexec.RecordSchema, ID: id, Time: now, Route: r, Status: status.DispatchOK,
		FirstTokenMS: 100, Evidence: subagents.ExecutionEvidence{Terminal: "confirmed"}}
	var index strings.Builder
	for _, suffix := range []string{"001", "002"} {
		d.ID = ids.DispatchID("20261216T110000." + suffix + "-opencode")
		writeEvidenceJSON(t, filepath.Join(dir, string(d.ID)+".json"), d)
		line, _ := json.Marshal(dispatchexec.SessionLink{Dispatch: d.ID})
		index.Write(line)
		index.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(dir, dispatchexec.SessionIndexName), []byte(index.String()+index.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	e := routingEvidence(context.Background(), "opencode", ResolveFlags{Pool: "databricks"}, now)
	tbl, err := table.LoadJSON([]byte(`{"schema":1,"pool":"databricks"}`))
	if err != nil {
		t.Fatal(err)
	}
	in := pick.Input{Evidence: e, Table: tbl, Now: now, Overlay: route.Overlay{
		Agent: r.Agent, Model: r.Model, Pool: route.PoolDatabricks, Tier: r.Tier}, Inventory: reach.Inventory{Entries: []reach.ReachEntry{{
		Agent: r.Agent, Provider: r.Provider, Profile: r.Profile, Auth: reach.AuthM2M, Surface: r.Surface,
		Model: r.Model, Wire: r.Wire, Runner: r.Runner, Exposure: reach.ExposureProxy, Verified: true}}}}
	plan, err := pick.Plan(in)
	if err != nil || len(plan.Hops) != 1 || !strings.Contains(plan.Hops[0].Reason, "100ms (n=2)") {
		t.Fatalf("deduplicated local history not applied: %+v, %v", plan, err)
	}
	writeEvidenceJSON(t, filepath.Join(dir, string(d.ID)+".json"), strings.Repeat("x", 129<<10))
	if _, err := readObservation(dir, d.ID); err == nil {
		t.Fatal("oversized malformed observation accepted")
	}
}

func writeEvidenceJSON(t *testing.T, path string, value any) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err == nil {
		err = os.WriteFile(path, raw, 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
}
