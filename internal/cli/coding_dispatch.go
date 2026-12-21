package cli

import (
	"context"
	"net/url"
	"os"
	"regexp"
	"strings"

	"github.com/edotau/claude-code/internal/agents"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/eval"
	dispatchexec "github.com/edotau/claude-code/internal/dispatch/exec"
	driverregistry "github.com/edotau/claude-code/internal/driver/registry"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/platform/redact"
)

func dispatchCoding(ctx context.Context, drivers *driverregistry.Registry, req eval.CodingRequest) eval.CodingResponse {
	rt, err := gateway.ResolveOverlay(ctx, route.Overlay{Agent: route.AgentOpencode, Provider: route.ProviderDatabricks,
		Pool: route.PoolDatabricks, Model: route.ModelID(req.Model), Runner: route.Runner(req.Runner),
		Surface: route.SurfaceServing, Fallback: route.FallbackNone})
	if err != nil {
		return eval.CodingResponse{Outcome: "not_run", Reason: "route_unavailable"}
	}
	if !exactCodingRoute(req, rt) {
		return eval.CodingResponse{Outcome: "not_run", Reason: "exact_route_unavailable"}
	}
	version := ""
	if driver, ok := drivers.Lookup(rt.Agent, rt.Runner); ok {
		version, _ = driver.Version(ctx)
	}
	run := agents.DispatchRun{Plan: route.RoutePlan{Hops: []route.Hop{{Route: rt}}},
		Prompt: req.Prompt, Workdir: req.Workdir, Tools: req.Tools}
	result, err := agents.RunDispatch(ctx, drivers, run)
	return codingDispatchResult(req, result, err, version)
}

func exactCodingRoute(req eval.CodingRequest, r route.Resolved) bool {
	return r.Provider == route.ProviderDatabricks && r.Surface == route.SurfaceServing &&
		string(r.Model) == req.Model && string(r.Runner) == req.Runner
}

func codingProvenance(spec subagents.LaunchSpec) eval.CodingProvenance {
	r := spec.Route
	return eval.CodingProvenance{Dispatch: string(spec.Trace.Dispatch), Provider: string(r.Provider),
		Profile: string(r.Profile), Model: string(r.Model), Served: r.DisplayModel(), Runner: string(r.Runner),
		Agent: string(r.Agent), Wire: string(r.Wire), Surface: string(r.Surface), Effort: string(r.Effort)}
}

func codingDispatchResult(req eval.CodingRequest, result dispatchexec.Result, err error, version string) eval.CodingResponse {
	comp := result.Completion
	spec := subagents.LaunchSpec{Trace: comp.Trace, Route: comp.Route, Workdir: req.Workdir}
	out := eval.CodingResponse{Provenance: codingProvenance(spec)}
	out.Provenance.DriverVersion = safeCodingText(version, spec)
	out.Provenance.Status, out.Provenance.ErrorKind = string(comp.Status), string(comp.ErrorKind)
	out.Provenance.ToolsObserved = comp.Evidence.ToolsObserved
	out.Provenance.Tries = len(result.Tries)
	out.Provenance.ReportedModel = safeCodingText(result.Record.ReportedModel, spec)
	out.Text, out.Partial = safeCodingText(comp.Answer, spec), safeCodingText(comp.PartialOutput, spec)
	if comp.Usage.TotalTokens() > 0 {
		out.Usage = &comp.Usage
	}
	if err != nil || comp.Status != status.DispatchOK {
		out.Outcome, out.Reason = "transport_error", "dispatch_failed"
	}
	if !exactCodingRoute(req, comp.Route) || len(result.Tries) != 1 {
		out.Outcome, out.Reason = "transport_error", "dispatch_protocol_mismatch"
	}
	if len(result.Tries) == 0 || len(result.Tries) == 1 && !result.Tries[0].Started {
		out.Outcome, out.Reason = "not_run", "driver_not_started"
	}
	if len(comp.Answer) > 256<<10 {
		out.Outcome, out.Reason = "transport_error", "response_size_limit"
	}
	return out
}

var codingHostPattern = regexp.MustCompile(`(?i)[a-z0-9._-]+\.(?:azuredatabricks\.net|cloud\.databricks\.com|biscrum\.com)`)

func safeCodingText(text string, spec subagents.LaunchSpec) string {
	values := []string{spec.Workdir}
	if home, err := os.UserHomeDir(); err == nil {
		values = append(values, home)
	}
	for _, endpoint := range []string{spec.Route.Endpoint, spec.Route.EndpointInfo().BaseURL} {
		if u, err := url.Parse(endpoint); err == nil && u.Hostname() != "" {
			values = append(values, u.Hostname())
		}
	}
	for _, e := range spec.Env {
		key, value, _ := strings.Cut(e, "=")
		upper := strings.ToUpper(key)
		if strings.Contains(upper, "TOKEN") || strings.Contains(upper, "SECRET") || strings.Contains(upper, "KEY") {
			values = append(values, value)
		}
	}
	text = redact.NewScrubber(values...).String(text[:min(len(text), 256<<10)])
	return codingHostPattern.ReplaceAllString(text, "[REDACTED_HOST]")
}
