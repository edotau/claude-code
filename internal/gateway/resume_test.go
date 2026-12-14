package gateway

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"testing"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/store/reachdb"
)

func TestResumeFlagsAndCLIModelArg(t *testing.T) {
	if id, cont := resumeTarget([]string{"-r"}); id != "" || cont {
		t.Fatalf("resumeTarget(bare -r) = (%q, %v), want empty", id, cont)
	}
	if id, cont := resumeTarget([]string{"--resume=abc-123", "-c"}); id != "abc-123" || !cont {
		t.Fatalf("resumeTarget(--resume=abc-123 -c) = (%q, %v)", id, cont)
	}
	lf := hoistResumeOverrides(launchFlags{rest: []string{"-r", "sess-1", "--profile", "dev", "--model", "sonnet[1m]", "--", "--profile", "ignored"}})
	if lf.profile != "dev" || lf.model != "sonnet" || !lf.window || !slices.Equal(lf.rest, []string{"-r", "sess-1", "--", "--profile", "ignored"}) {
		t.Fatalf("hoistResumeOverrides(after -r) = %+v", lf)
	}
	kept := hoistResumeOverrides(launchFlags{profile: "qa", rest: []string{"-r", "sess-1", "--profile", "dev"}})
	if kept.profile != "qa" {
		t.Fatalf("hoistResumeOverrides overwrote earlier profile: got %q", kept.profile)
	}
	if !longContext("claude-sonnet-5-5[1m]") || longContext("claude-sonnet-5-5") {
		t.Fatal("longContext did not match [1m] marker properly")
	}
	r := route.Resolved{Model: "claude-opus-5-5", Served: "databricks-claude-opus-5-5"}
	if got := cliModelArg(r, launchFlags{window: true}); got != "databricks-claude-opus-5-5[1m]" {
		t.Fatalf("cliModelArg([1m]) = %q", got)
	}
	if got := cliModelArg(r, launchFlags{alias: models.CLIAlias{Name: "opusplan", Pass: true}}); got != "opusplan" {
		t.Fatalf("cliModelArg(pass alias) = %q, want opusplan", got)
	}
}

func completeTestRoute(profile route.ProfileID, endpoint string) route.Resolved {
	return route.Resolved{
		Agent: route.AgentClaude, Provider: route.ProviderDatabricks, Profile: profile,
		Login: route.ProviderDatabricks.Login(profile), Model: "claude-sonnet-5-5",
		Served: "databricks-claude-sonnet-5-5", CLIModel: "databricks-claude-sonnet-5-5",
		Wire: route.WireAnthropic, Runner: route.RunnerCLI, Surface: route.SurfaceProxy,
		Exposure: string(reach.ExposureProxy), ViaProxy: true, Endpoint: endpoint,
		EndpointSpec: &route.EndpointSpec{BaseURL: endpoint},
		AuthSpec:     &route.AuthSpec{Kind: "m2m"},
	}
}

func TestSessionCellsAndLoadSessionRoute(t *testing.T) {
	ctx := context.Background()
	seedTestReachDB(t,
		testReachCheck("user-dev", reach.GroupServing, "claude-sonnet-5-5", "databricks-claude-sonnet-5-5"),
		testReachCheck("user-qa", reach.GroupServing, "claude-sonnet-5-5", "databricks-claude-sonnet-5-5"),
	)
	r := completeTestRoute("user-dev", "https://dev.example/serving-endpoints")
	all, err := sessionCells(ctx, r, launchFlags{})
	if err != nil || len(all) != 2 {
		t.Fatalf("sessionCells(unpinned) = (%v, %v), want 2 cells", all, err)
	}
	pinned, err := sessionCells(ctx, r, launchFlags{profile: "user-dev"})
	if err != nil || len(pinned) != 1 || pinned[0] != routeCell(r) {
		t.Fatalf("sessionCells(pinned) = (%v, %v), want 1 cell", pinned, err)
	}
	dropped := reach.Cell{Provider: route.ProviderDatabricks, Profile: "gone", Group: reach.GroupServing, Model: "claude-sonnet-5-5"}.ID()
	resumed, err := sessionCells(ctx, r, launchFlags{resumedCells: []reach.CellID{routeCell(r), dropped}})
	if err != nil || len(resumed) != 1 || resumed[0] != routeCell(r) {
		t.Fatalf("sessionCells(resumed subset) = (%v, %v), want 1 surviving cell", resumed, err)
	}
	if _, err := sessionCells(ctx, r, launchFlags{resumedCells: []reach.CellID{dropped, dropped + "2"}}); err == nil {
		t.Fatal("sessionCells(no verified resumed cells) = nil, want error")
	}

	id := "11111111-2222-4333-8444-555555555555"
	if err := reachdb.RecordSessionRoute(paths.StateDir(), id, r, all); err != nil {
		t.Fatalf("recordSessionRoute: %v", err)
	}
	rec, found, err := reachdb.LoadSessionRoute(paths.StateDir(), id)
	if !found || err != nil || len(rec.Cells) != 2 || rec.Route.Login != r.Login {
		t.Fatalf("loadSessionRoute(valid) = (%+v, %v, %v)", rec, found, err)
	}
	oldID := "11111111-2222-4333-8444-666666666666"
	rawOld, _ := json.Marshal(r)
	_ = os.WriteFile(reachdb.SessionRoutePath(paths.StateDir(), oldID), rawOld, 0o600)
	if _, found, err := reachdb.LoadSessionRoute(paths.StateDir(), oldID); !found || err == nil {
		t.Fatalf("loadSessionRoute(old shape) = (found=%v, err=%v), want error", found, err)
	}
	badID := "11111111-2222-4333-8444-777777777777"
	_ = os.WriteFile(reachdb.SessionRoutePath(paths.StateDir(), badID), []byte(`{"schema":1,"route":{},"cells":[]}`), 0o600)
	if _, found, err := reachdb.LoadSessionRoute(paths.StateDir(), badID); !found || err == nil {
		t.Fatalf("loadSessionRoute(incomplete) = (found=%v, err=%v), want error", found, err)
	}
}

func TestFinishLaunchRouteAllowsAccountMove(t *testing.T) {
	stored := completeTestRoute("user-dev", "https://dev.example/serving-endpoints")
	same := stored
	if _, err := finishLaunchRoute(same, launchFlags{resumed: stored}); err != nil {
		t.Fatalf("finishLaunchRoute(same) = %v, want nil", err)
	}
	// D9 (owner 2026-12-12): a resume may move to another login or endpoint, with a note, instead of being refused.
	otherLogin := completeTestRoute("user-qa", "https://dev.example/serving-endpoints")
	if got, err := finishLaunchRoute(otherLogin, launchFlags{resumed: stored, model: "claude-sonnet-5-5"}); err != nil ||
		got.Login != otherLogin.Login {
		t.Fatalf("finishLaunchRoute(different login) = (%s, %v), want (%s, nil)", got.Login, err, otherLogin.Login)
	}
	otherEP := completeTestRoute("user-dev", "https://dev.example/ai-gateway")
	if got, err := finishLaunchRoute(otherEP, launchFlags{resumed: stored, model: "claude-sonnet-5-5"}); err != nil ||
		got.Endpoint != otherEP.Endpoint {
		t.Fatalf("finishLaunchRoute(different endpoint) = (%s, %v), want (%s, nil)", got.Endpoint, err, otherEP.Endpoint)
	}
}
