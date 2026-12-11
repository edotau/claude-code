package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/verb"
)

func runTrainingCLI(args ...string) (int, string, string) {
	var out, errBuf bytes.Buffer
	code := runGatewayTraining(context.Background(), args, verb.IO{
		In:  strings.NewReader(""),
		Out: &out,
		Err: &errBuf,
	})
	return code, out.String(), errBuf.String()
}

func TestGatewayTrainingCLILifecycleAndWrap(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())

	code, out, errOut := runTrainingCLI("--format", "json")
	var emptyDoc trainingStatusDoc
	if code != verb.ExitOK || json.Unmarshal([]byte(out), &emptyDoc) != nil || emptyDoc.Active {
		t.Fatalf("status(empty) = (%d, %q, %q)", code, out, errOut)
	}

	pid := strconv.Itoa(os.Getpid())
	code, out, errOut = runTrainingCLI("--acquire", "--pid", pid, "--label", "unit-v11", "--format", "json")
	if code != verb.ExitOK {
		t.Fatalf("acquire = (%d, %q, %q)", code, out, errOut)
	}
	var doc trainingStatusDoc
	if err := json.Unmarshal([]byte(out), &doc); err != nil || !doc.Active || doc.Hold == nil || doc.Hold.Label != "unit-v11" {
		t.Fatalf("acquire doc = (%+v, %v)", doc, err)
	}

	code, out, errOut = runTrainingCLI("--release", "--pid", pid, "--format", "json")
	var relDoc trainingStatusDoc
	if code != verb.ExitOK || json.Unmarshal([]byte(out), &relDoc) != nil || relDoc.Active || !relDoc.Released {
		t.Fatalf("release = (%d, %q, %q)", code, out, errOut)
	}

	code, _, errOut = runTrainingCLI("--label", "wrap-run", "--", "true")
	if code != verb.ExitOK {
		t.Fatalf("wrap(true) = (%d, err=%q)", code, errOut)
	}
	if _, active := proc.ActiveTrainingHold(proc.TrainingHoldPath(paths.StateDir())); active {
		t.Fatal("training hold remained active after wrapped command exited")
	}
}

func TestPlanOrWidenReroutesMagnitudeToCloudDuringTraining(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	holdPath := proc.TrainingHoldPath(paths.StateDir())
	if _, err := proc.AcquireTrainingHold(holdPath, os.Getpid(), "open-jev-v11"); err != nil {
		t.Fatalf("AcquireTrainingHold: %v", err)
	}

	plan, err := PlanOrWiden(context.Background(), route.AgentClaude, ResolveFlags{
		Provider: string(route.ProviderMagnitude),
		Model:    "qwen3-8-27b",
	})
	if err != nil {
		t.Fatalf("PlanOrWiden: %v", err)
	}
	if len(plan.Hops) == 0 {
		t.Fatalf("expected cloud reroute hop, got 0 hops (reason: %s, skipped: %+v)", plan.Reason, plan.Skipped)
	}
	if plan.Hops[0].Route.Provider == route.ProviderMagnitude {
		t.Fatalf("lead hop still routed to magnitude: %+v", plan.Hops[0].Route)
	}
	if !hasTrainingSkip(plan.Skipped) {
		t.Fatalf("skipped = %+v, want gate=training trace", plan.Skipped)
	}
}

func runJevCLI(args ...string) (int, string, string) {
	var out, errBuf bytes.Buffer
	code := runGatewayJev(context.Background(), args, verb.IO{
		In:  strings.NewReader(""),
		Out: &out,
		Err: &errBuf,
	})
	return code, out.String(), errBuf.String()
}

func TestGatewayJevCLIAndTrainingPause(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())

	code, out, errOut := runJevCLI("--format", "json")
	var doc jevStatusDoc
	if code != verb.ExitOK || json.Unmarshal([]byte(out), &doc) != nil || doc.Enabled {
		t.Fatalf("status(empty) = (%d, %q, %q)", code, out, errOut)
	}

	code, out, errOut = runJevCLI("on", "--format", "json")
	if code != verb.ExitOK || json.Unmarshal([]byte(out), &doc) != nil || !doc.Enabled || !doc.Active {
		t.Fatalf("on = (%d, %q, %q)", code, out, errOut)
	}
	if want := []string{"agent-routing", "remember", "review", "routing", "spawn"}; !slices.Equal(doc.Modules, want) {
		t.Fatalf("modules = %v, want %v", doc.Modules, want)
	}

	holdPath := proc.TrainingHoldPath(paths.StateDir())
	if _, err := proc.AcquireTrainingHold(holdPath, os.Getpid(), "27b"); err != nil {
		t.Fatalf("AcquireTrainingHold: %v", err)
	}
	code, out, errOut = runJevCLI("status", "--format", "json")
	doc = jevStatusDoc{}
	if code != verb.ExitOK || json.Unmarshal([]byte(out), &doc) != nil || !doc.Enabled || doc.Active || !strings.Contains(doc.Reason, "paused for active training") {
		t.Fatalf("status(held) = (%d, %q, %q)", code, out, errOut)
	}
	if _, err := proc.ReleaseTrainingHold(holdPath, os.Getpid()); err != nil {
		t.Fatalf("ReleaseTrainingHold: %v", err)
	}

	code, out, errOut = runJevCLI("off", "--format", "json")
	doc = jevStatusDoc{}
	if code != verb.ExitOK || json.Unmarshal([]byte(out), &doc) != nil || doc.Enabled || doc.Active {
		t.Fatalf("off = (%d, %q, %q)", code, out, errOut)
	}
}
