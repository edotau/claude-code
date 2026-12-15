package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/httpx"
	"github.com/edotau/claude-code/internal/platform/jev"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/verb"
)

type trainingStatusDoc struct {
	Schema   int                `json:"schema"`
	Active   bool               `json:"active"`
	Released bool               `json:"released,omitempty"`
	Hold     *proc.TrainingHold `json:"hold,omitempty"`
	Path     string             `json:"path"`
}

type trainingFlags struct {
	acquire bool
	release bool
	status  bool
	pid     int
	label   string
	format  string
}

func activeTrainingSummary() string {
	hold, ok := proc.ActiveTrainingHold(proc.TrainingHoldPath(paths.StateDir()))
	if !ok {
		return ""
	}
	return hold.Summary()
}

func hasTrainingSkip(skipped []route.SkipReason) bool {
	for _, s := range skipped {
		if s.Gate == "training" {
			return true
		}
	}
	return false
}

func shouldRerouteTraining(rf ResolveFlags, skipped []route.SkipReason) bool {
	if hasTrainingSkip(skipped) {
		return true
	}
	return rf.Provider == string(route.ProviderMagnitude) && activeTrainingSummary() != ""
}

func rerouteTrainingPlan(
	ctx context.Context, agent route.AgentID, rf ResolveFlags, prior []route.SkipReason,
) (route.RoutePlan, error) {
	next := rf
	if next.Provider == string(route.ProviderMagnitude) || next.Provider == "" {
		next.Provider, next.Profile = "", ""
	}
	wider, err := planCall(ctx, agent, next)
	if (err != nil || len(wider.Hops) == 0) && next.Model != "" {
		next.Model = ""
		wider, err = planCall(ctx, agent, next)
	}
	if err != nil || len(wider.Hops) == 0 {
		return wider, err
	}
	var prefix []route.SkipReason
	for _, s := range prior {
		if s.Gate == "training" {
			prefix = append(prefix, s)
		}
	}
	if len(prefix) == 0 {
		if summary := activeTrainingSummary(); summary != "" {
			prefix = append(prefix, route.SkipReason{
				Agent:  agent,
				Gate:   "training",
				Reason: "local compute reserved for active training (" + summary + ")",
			})
		}
	}
	wider.Skipped = append(prefix, wider.Skipped...)
	return wider, nil
}

func runGatewayTraining(ctx context.Context, args []string, streams verb.IO) int {
	var tf trainingFlags
	fs := flag.NewFlagSet("gateway training", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.BoolVar(&tf.acquire, "acquire", false, "record an active training hold for --pid (default parent PID)")
	fs.BoolVar(&tf.release, "release", false, "release the active training hold")
	fs.BoolVar(&tf.status, "status", false, "report current training hold status (default)")
	fs.IntVar(&tf.pid, "pid", 0, "owner PID for --acquire or guarded --release")
	fs.StringVar(&tf.label, "label", "", "short training job label")
	fs.StringVar(&tf.format, "format", "text", "output format (text|json)")

	usage := verb.SubUsage(fs, "[-- <command> [args...]]")
	pos, code := verb.ParseFlags(fs, args, streams, usage)
	if code != -1 {
		return code
	}
	if err := validateTrainingArgs(tf, pos); err != nil {
		fmt.Fprintf(streams.Err, "claude-code gateway training: %v\n", err)
		verb.PaintUsage(streams.Err, usage)
		return verb.ExitUsage
	}
	holdPath := proc.TrainingHoldPath(paths.StateDir())
	if len(pos) > 0 {
		return runWrappedTraining(ctx, holdPath, tf.label, pos, streams)
	}
	if tf.acquire {
		return runAcquireTraining(holdPath, tf, streams)
	}
	if tf.release {
		return runReleaseTraining(holdPath, tf, streams)
	}
	return runStatusTraining(holdPath, tf.format, streams)
}

func validateTrainingArgs(tf trainingFlags, pos []string) error {
	if tf.format != "text" && tf.format != "json" {
		return fmt.Errorf("unsupported --format %q (use text or json)", tf.format)
	}
	modes := 0
	for _, set := range []bool{tf.acquire, tf.release, tf.status, len(pos) > 0} {
		if set {
			modes++
		}
	}
	if modes > 1 {
		return errors.New("choose at most one of --acquire, --release, --status, or a wrapped command")
	}
	return nil
}

func runAcquireTraining(holdPath string, tf trainingFlags, streams verb.IO) int {
	pid := tf.pid
	if pid <= 0 {
		pid = os.Getppid()
	}
	hold, err := proc.AcquireTrainingHold(holdPath, pid, tf.label)
	if err != nil {
		return verb.FailRuntime(streams, "gateway training", err)
	}
	if tf.format == "json" {
		return verb.WriteJSONExit(streams, trainingStatusDoc{Schema: 1, Active: true, Hold: &hold, Path: holdPath})
	}
	fmt.Fprintf(streams.Out, "training hold active: %s (%s)\n", hold.Summary(), holdPath)
	return verb.ExitOK
}

func runReleaseTraining(holdPath string, tf trainingFlags, streams verb.IO) int {
	released, err := proc.ReleaseTrainingHold(holdPath, tf.pid)
	if err != nil {
		return verb.FailRuntime(streams, "gateway training", err)
	}
	if tf.format == "json" {
		return verb.WriteJSONExit(streams, trainingStatusDoc{Schema: 1, Active: false, Released: released, Path: holdPath})
	}
	if released {
		fmt.Fprintf(streams.Out, "training hold released (%s)\n", holdPath)
		return verb.ExitOK
	}
	fmt.Fprintln(streams.Out, "training hold: already inactive")
	return verb.ExitOK
}

func runStatusTraining(holdPath, format string, streams verb.IO) int {
	hold, active := proc.ActiveTrainingHold(holdPath)
	doc := trainingStatusDoc{Schema: 1, Active: active, Path: holdPath}
	if active {
		doc.Hold = &hold
	}
	if format == "json" {
		return verb.WriteJSONExit(streams, doc)
	}
	if active {
		fmt.Fprintf(streams.Out, "training hold: active (%s)\n", hold.Summary())
		return verb.ExitOK
	}
	fmt.Fprintln(streams.Out, "training hold: inactive")
	return verb.ExitOK
}

func runWrappedTraining(ctx context.Context, holdPath, label string, argv []string, streams verb.IO) int {
	if strings.TrimSpace(label) == "" {
		label = filepath.Base(argv[0])
	}
	selfPID := os.Getpid()
	if _, err := proc.AcquireTrainingHold(holdPath, selfPID, label); err != nil {
		return verb.FailRuntime(streams, "gateway training", err)
	}
	defer func() { _, _ = proc.ReleaseTrainingHold(holdPath, selfPID) }()

	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = streams.In, streams.Out, streams.Err
	err := cmd.Run()
	if err == nil {
		return verb.ExitOK
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return exitErr.ExitCode()
	}
	return verb.FailRuntime(streams, "gateway training", err)
}

type jevStatusDoc struct {
	Schema       int                `json:"schema"`
	Configured   bool               `json:"configured"`
	Enabled      bool               `json:"enabled"`
	Active       bool               `json:"active"`
	Reason       string             `json:"reason,omitempty"`
	Endpoint     string             `json:"endpoint,omitempty"`
	Modules      []string           `json:"modules,omitempty"`
	ServedModels []string           `json:"served_models,omitempty"`
	Hold         *proc.TrainingHold `json:"hold,omitempty"`
	Path         string             `json:"path"`
}

func jevRoutingEndpoint() (string, bool) {
	ep, active, _ := proc.JevGuard(paths.StateDir(), "routing")
	return ep, active
}

func runGatewayJev(_ context.Context, args []string, streams verb.IO) int {
	var modulesCSV, endpoint, format string
	fs := flag.NewFlagSet("gateway jev", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&modulesCSV, "modules", "", "comma-separated modules (remember,spawn,review,routing,guide)")
	fs.StringVar(&endpoint, "endpoint", "", "loopback /v1/systemone endpoint override")
	fs.StringVar(&format, "format", "text", "output format (text|json)")
	usage := verb.SubUsage(fs, "[on|off|status]")
	pos, code := verb.ParseFlags(fs, args, streams, usage)
	if code != -1 {
		return code
	}
	action, err := parseJevAction(pos, format, endpoint)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code gateway jev: %v\n", err)
		verb.PaintUsage(streams.Err, usage)
		return verb.ExitUsage
	}
	stateDir := paths.StateDir()
	if action == "on" || action == "off" {
		if err := applyJevOptIn(stateDir, action == "on", endpoint, modulesCSV); err != nil {
			return verb.FailRuntime(streams, "gateway jev", err)
		}
	}
	return renderJevStatus(stateDir, format, streams)
}

func parseJevAction(pos []string, format, endpoint string) (string, error) {
	if format != "text" && format != "json" {
		return "", fmt.Errorf("unsupported --format %q (use text or json)", format)
	}
	if len(pos) > 1 {
		return "", errors.New("expected at most one action: on, off, or status")
	}
	action := "status"
	if len(pos) == 1 {
		action = strings.ToLower(strings.TrimSpace(pos[0]))
	}
	if !slices.Contains([]string{"on", "off", "status"}, action) {
		return "", fmt.Errorf("unknown action %q (use on, off, or status)", action)
	}
	if strings.TrimSpace(endpoint) != "" {
		if _, err := jev.NewClient(endpoint, 0); err != nil {
			return "", err
		}
	}
	return action, nil
}

func applyJevOptIn(stateDir string, enabled bool, endpoint, modulesCSV string) error {
	prior, hasPrior := proc.ReadJevOptIn(stateDir)
	ep := strings.TrimSpace(endpoint)
	if ep == "" && hasPrior {
		ep = prior.Endpoint
	}
	var modules []string
	if strings.TrimSpace(modulesCSV) != "" {
		modules = verb.SplitCSV(modulesCSV)
	} else if hasPrior && len(prior.Modules) > 0 {
		modules = prior.Modules
	}
	_, err := proc.WriteJevOptIn(stateDir, enabled, ep, modules)
	return err
}

func renderJevStatus(stateDir, format string, streams verb.IO) int {
	opt, configured := proc.ReadJevOptIn(stateDir)
	hold, held := proc.ActiveTrainingHold(proc.TrainingHoldPath(stateDir))
	doc := jevStatusDoc{
		Schema:       1,
		Configured:   configured,
		Enabled:      opt.Enabled,
		Active:       opt.Enabled && !held,
		Endpoint:     opt.Endpoint,
		Modules:      opt.Modules,
		ServedModels: probeJevModels(opt.Endpoint),
		Path:         proc.JevOptInPath(stateDir),
	}
	if held {
		doc.Hold = &hold
	}
	switch {
	case !opt.Enabled:
		doc.Reason = "disabled"
	case held:
		doc.Reason = "paused for active training (" + hold.Summary() + ")"
	}
	if format == "json" {
		return verb.WriteJSONExit(streams, doc)
	}
	served := ""
	if len(doc.ServedModels) > 0 {
		served = "; served: " + strings.Join(doc.ServedModels, ", ")
	}
	if !doc.Enabled {
		fmt.Fprintf(streams.Out, "jev opt-in: disabled (%s%s)\n", doc.Path, served)
		return verb.ExitOK
	}
	mods := strings.Join(doc.Modules, ",")
	if doc.Reason != "" {
		fmt.Fprintf(streams.Out, "jev opt-in: enabled (modules: %s; %s%s)\n", mods, doc.Reason, served)
		return verb.ExitOK
	}
	fmt.Fprintf(streams.Out, "jev opt-in: active (modules: %s%s)\n", mods, served)
	return verb.ExitOK
}

// probeJevModels asks loopback Open-Jev /v1/models (250ms fail-open) so gateway jev status shows the active backend.
func probeJevModels(endpoint string) []string {
	target := strings.TrimSpace(endpoint)
	if target == "" {
		target = jev.DefaultEndpoint
	}
	target = strings.TrimSuffix(strings.TrimRight(target, "/"), "/v1/systemone") + "/v1/models"
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil
	}
	resp, err := httpx.NewLoopbackClient(250 * time.Millisecond).Do(req)
	if err != nil {
		return nil
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var doc struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&doc) != nil {
		return nil
	}
	var out []string
	for _, item := range doc.Data {
		if id := strings.TrimSpace(item.ID); id != "" {
			out = append(out, id)
		}
	}
	return out
}
