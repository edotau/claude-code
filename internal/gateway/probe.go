package gateway

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/proxy/dialect"
	"github.com/edotau/claude-code/internal/proxy/upstream"
	"github.com/edotau/claude-code/internal/verb"
)

const gatewayProbeLine = "claude-code gateway probe --provider ai-gateway --model <id> [--profile P] [--wire W] [--timeout 30s] [--format text|json]"

// probeBodyLimit bounds the reply read for the decode check; a 16-token answer is far smaller.
const probeBodyLimit = 256 * 1024

// prober sends one tiny request per side through the proxy's own upstream caller and stores nothing.
type prober struct {
	reg  *registry.Registry
	up   *upstream.Caller
	wire route.Wire // --wire: forces both sides onto one wire, listed or not
}

func runGatewayProbe(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("gateway probe", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	provider := fs.String("provider", string(route.ProviderAIGateway), "provider whose cell is compared with its serving cell")
	profile := fs.String("profile", "", "workspace profile, or its gw- mirror (default: the first ai-gateway profile)")
	model := fs.String("model", "", "plain model id to call once on each side")
	wire := fs.String("wire", "", "force one wire on both sides (openai|anthropic|responses|gemini); default: each listing's")
	timeout := fs.Duration("timeout", 30*time.Second, "time limit of each request")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(gatewayProbeLine))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "gateway probe", pos, *format); code != -1 {
		return code
	}
	switch {
	case route.ProviderID(*provider) != route.ProviderAIGateway:
		fmt.Fprintf(streams.Err, "claude-code gateway probe: --provider must be %s, not %q\n", route.ProviderAIGateway, *provider)
		return verb.ExitUsage
	case strings.TrimSpace(*model) == "":
		fmt.Fprintln(streams.Err, "claude-code gateway probe: --model is required")
		return verb.ExitUsage
	case *wire != "" && !route.Wire(*wire).Valid():
		fmt.Fprintf(streams.Err, "claude-code gateway probe: --wire %q is not a wire\n", *wire)
		return verb.ExitUsage
	}
	p, err := newProber(ctx, route.Wire(*wire))
	if err != nil {
		return verb.FailRuntime(streams, "gateway probe", err)
	}
	report, err := p.run(ctx, route.ProfileID(*profile), route.ModelID(strings.TrimSpace(*model)), *timeout)
	if err != nil {
		return verb.FailRuntime(streams, "gateway probe", err)
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, report)
	}
	writeProbeReport(streams.Out, report)
	return verb.ExitOK
}

// newProber reads the registry through the read-only overlay snapshot, so the probe never takes the vault write lock.
func newProber(ctx context.Context, wire route.Wire) (*prober, error) {
	reg, err := launchRegistry(ctx, "")
	if err != nil {
		return nil, err
	}
	lazy := &lazyVault{acq: auth.NewAcquirer(nil, nil)}
	up, err := upstream.NewCaller(upstream.Options{
		Creds: lazy, Forget: lazy.Forget, ForgetAuth: lazy.ForgetAuth, Profiles: reg,
	})
	if err != nil {
		return nil, err
	}
	return &prober{reg: reg, up: up, wire: wire}, nil
}

// run calls the model on the workspace's AI Gateway surface, then on its serving surface.
func (p *prober) run(ctx context.Context, profile route.ProfileID, model route.ModelID, limit time.Duration) (reach.ProbeReport, error) {
	gwProv, gwProfile, src, err := p.resolveProbeProfiles(profile)
	if err != nil {
		return reach.ProbeReport{}, err
	}
	report := reach.ProbeReport{Schema: reach.ProbeSchema, Model: model, CheckedAt: time.Now().UTC()}
	gwSide, gwTarget := p.gatewaySide(ctx, gwProv, gwProfile, model)
	dbxSide, dbxTarget := p.servingSide(src, model, gwSide.Wire)
	for _, s := range []struct {
		side   reach.ProbeSide
		target *route.Resolved
	}{{gwSide, gwTarget}, {dbxSide, dbxTarget}} {
		if s.target != nil {
			p.send(ctx, *s.target, &s.side, limit)
		}
		report.Sides = append(report.Sides, s.side)
	}
	return report, nil
}

// resolveProbeProfiles accepts a workspace profile (dev/qa/prod) or a legacy gw-* profile.
func (p *prober) resolveProbeProfiles(profile route.ProfileID) (route.ProviderID, route.ProfileID, route.ProfileID, error) {
	if legacy := p.reg.AIGatewayProfiles(); len(legacy) > 0 {
		if profile == "" {
			src, _ := registry.AIGatewaySourceProfile(legacy[0].ID)
			return route.ProviderAIGateway, legacy[0].ID, cmp.Or(src, legacy[0].ID), nil
		}
		gw := registry.AIGatewayProfileID(profile)
		if _, _, ok := p.reg.Profile(route.ProviderAIGateway, gw); ok {
			src, _ := registry.AIGatewaySourceProfile(gw)
			return route.ProviderAIGateway, gw, cmp.Or(src, profile), nil
		}
	}
	if src, ok := registry.AIGatewaySourceProfile(profile); ok {
		profile = src
	}
	if profile == "" {
		profs := p.reg.DatabricksProfiles()
		if len(profs) == 0 {
			return "", "", "", errors.New("no enabled Databricks workspace profile configured")
		}
		return route.ProviderDatabricks, profs[0].ID, profs[0].ID, nil
	}
	if _, _, ok := p.reg.Profile(route.ProviderDatabricks, profile); !ok {
		return "", "", "", fmt.Errorf("no Databricks workspace profile %s in the registry", profile)
	}
	return route.ProviderDatabricks, profile, profile, nil
}

// gatewaySide builds the AI Gateway surface route from the cached gateway listing or a verified row; nil is no request.
func (p *prober) gatewaySide(
	ctx context.Context, gwProv route.ProviderID, gwProfile route.ProfileID, model route.ModelID,
) (reach.ProbeSide, *route.Resolved) {
	spec, prof, _ := p.reg.Profile(gwProv, gwProfile)
	principals := prof.Principals(spec)
	effProf := prof
	if len(principals) > 0 {
		effProf = principals[0]
	}
	host := cmp.Or(effProf.WorkspaceHost, effProf.Endpoint.Host)
	au := spec.EffectiveAuth(effProf)
	authKind := reach.AuthKind(cmp.Or(string(effProf.Auth), au.Kind))
	side := reach.ProbeSide{Cell: reach.Cell{
		Provider: gwProv, Profile: gwProfile, Host: host,
		Auth: authKind, Group: reach.GroupGateway, Model: model,
	}}
	listWire, listed := gatewayListedWire(ctx, host, gwProfile, model)
	side.Served = route.ModelID(gatewayServedPrefix) + model
	side.Wire = cmp.Or(p.wire, listWire)
	if !side.Wire.Valid() {
		side.ErrorKind = "not listed"
		return side, nil
	}
	ep, err := (&gatewayGroup{spec: spec}).endpoint(host, side.Wire)
	if err != nil {
		side.ErrorKind = err.Error()
		return side, nil
	}
	if !listed {
		side.ErrorKind = "not listed"
	}
	target := route.Resolved{
		Provider: gwProv, Profile: gwProfile, Login: gwProv.Login(gwProfile),
		Auth: string(authKind), Model: side.Served, Served: side.Served, Wire: side.Wire, Surface: route.SurfaceGateway,
		EndpointSpec: &ep, AuthSpec: &au,
	}
	side.Endpoint, _ = registry.Endpoint(target, spec, effProf)
	return side, &target
}

// gatewayListedWire finds the model's wire in the cached system.ai listing, else in the profile's verified rows.
func gatewayListedWire(ctx context.Context, host string, gwProfile route.ProfileID, model route.ModelID) (route.Wire, bool) {
	if models, ok := cachedGatewayModelsForHost(dbxServedCache(), host); ok {
		for _, m := range models {
			if route.ModelID(strings.TrimPrefix(string(m.ID), gatewayServedPrefix)) == model {
				return m.Wire, true
			}
		}
	}
	rows, err := verifiedRows(ctx)
	if err != nil {
		return "", false
	}
	for _, c := range rows.byGWProfile[gwProfile] {
		if c.Cell.Model == model {
			return c.Wire, true
		}
	}
	return "", false
}

// servingSide builds the workspace's serving-endpoint route; a model its listing omits borrows the gateway's wire.
func (p *prober) servingSide(src route.ProfileID, model route.ModelID, gwWire route.Wire) (reach.ProbeSide, *route.Resolved) {
	cell := reach.Cell{Provider: route.ProviderDatabricks, Profile: src, Group: reach.GroupServing, Model: model}
	side := reach.ProbeSide{Cell: cell}
	spec, prof, ok := p.reg.Profile(route.ProviderDatabricks, src)
	if !ok {
		side.ErrorKind = "no registry row for " + string(route.ProviderDatabricks.Login(src))
		return side, nil
	}
	login := route.ProviderDatabricks.Login(src)
	entry, _ := dbxServedCache().Entry(string(login))
	side.Cell.Host = cmp.Or(prof.WorkspaceHost, entry.Host)
	side.Cell.Auth = reach.AuthKind(spec.EffectiveAuth(prof).Kind)
	side.Served = registry.ServedInProfile(spec, prof, model, entry.Models)
	sm, listed := listedModel(spec, prof, entry.Models, model)
	regWire, _ := registry.ModelWireFor(spec, prof, model)
	side.Wire = cmp.Or(p.wire, sm.Wire, regWire, gwWire)
	if !side.Wire.Valid() {
		side.ErrorKind = "not listed"
		return side, nil
	}
	if !listed {
		side.ErrorKind = "not listed"
	}
	target := StampResolved(p.reg, route.Resolved{
		Provider: route.ProviderDatabricks, Profile: src, Login: login,
		Model: side.Served, Served: side.Served, Wire: side.Wire,
	})
	side.Endpoint, _ = registry.Endpoint(target, spec, prof)
	return side, &target
}

// connClock records one request's connection milestones; dual-stack dials call ConnectStart concurrently, hence mu.
type connClock struct {
	mu                          sync.Mutex
	dial, secured, ready, first time.Time
	reused                      bool
}

// trace keeps the first dial start, so a losing dual-stack attempt cannot shorten the setup time.
func (c *connClock) trace() *httptrace.ClientTrace {
	stamp := func(t *time.Time, keepFirst bool) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if !keepFirst || t.IsZero() {
			*t = time.Now()
		}
	}
	return &httptrace.ClientTrace{
		ConnectStart:         func(_, _ string) { stamp(&c.dial, true) },
		TLSHandshakeDone:     func(tls.ConnectionState, error) { stamp(&c.secured, false) },
		GotFirstResponseByte: func() { stamp(&c.first, false) },
		GotConn: func(info httptrace.GotConnInfo) {
			stamp(&c.ready, false)
			c.reused = info.Reused
		},
	}
}

// fill writes the timings: setup apart, then TTFB and total from the ready connection, so reused and fresh compare.
func (c *connClock) fill(side *reach.ProbeSide, end time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	side.ConnReused = c.reused
	if !c.reused && !c.dial.IsZero() {
		side.ConnectMs = max(cmp.Or(c.secured, c.ready).Sub(c.dial).Milliseconds(), 0)
	}
	if c.ready.IsZero() {
		return
	}
	side.TotalMs = end.Sub(c.ready).Milliseconds()
	if !c.first.IsZero() {
		side.TTFBMs = c.first.Sub(c.ready).Milliseconds()
	}
}

// send times one minimal request from the ready connection, so neither a token mint nor a handshake counts as latency.
func (p *prober) send(ctx context.Context, target route.Resolved, side *reach.ProbeSide, limit time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	clock := &connClock{}
	ctx = httptrace.WithClientTrace(ctx, clock.trace())
	resp, err := p.up.Do(ctx, upstream.Request{Target: target, Body: minimalBody(target.Wire, target.Served)})
	if err != nil {
		clock.fill(side, time.Now())
		var ce *upstream.CallError
		side.ErrorKind = "transport"
		if errors.As(err, &ce) {
			side.HTTPStatus, side.ErrorKind = ce.StatusCode, cmp.Or(ce.Reason, string(ce.Kind), "transport")
		}
		return
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, probeBodyLimit))
	_ = resp.Body.Close()
	clock.fill(side, time.Now())
	side.HTTPStatus, side.Reachable, side.ErrorKind = resp.StatusCode, true, ""
	side.Decodes, side.DecodeErr = decodesOnWire(target.Wire, body, readErr)
}

// decodesOnWire reports whether a 2xx body parses with the wire's own codec, the one the proxy would use.
func decodesOnWire(wire route.Wire, body []byte, readErr error) (bool, string) {
	if readErr != nil {
		return false, "read body: " + readErr.Error()
	}
	codec, err := dialect.DefaultRegistry().For(wire)
	if err != nil {
		return false, err.Error()
	}
	if _, _, err := codec.DecodeResponse(body); err != nil {
		return false, err.Error()
	}
	return true, ""
}

// writeProbeReport prints one row per side; latency columns stay empty when no request left.
func writeProbeReport(w io.Writer, r reach.ProbeReport) {
	theme := ansi.ThemeFor(w)
	t := ansi.Table{Columns: []string{"CELL", "SERVED AS", "WIRE", "REACHABLE", "HTTP", "CONNECT", "TTFB", "TOTAL", "DECODES", "NOTE"}, Theme: theme}
	yesNo := map[bool]string{true: "yes", false: "no"}
	for _, s := range r.Sides {
		ms := func(v int64) string {
			if s.HTTPStatus == 0 {
				return "-"
			}
			return strconv.FormatInt(v, 10) + "ms"
		}
		note := s.ErrorKind
		if s.DecodeErr != "" {
			note = s.DecodeErr
		}
		if s.ConnReused {
			note = strings.TrimSpace(note + " (reused connection)")
		}
		t.Rows = append(t.Rows, []string{
			string(s.Cell.Provider.Login(s.Cell.Profile)), cmp.Or(string(s.Served), "-"), cmp.Or(string(s.Wire), "-"),
			yesNo[s.Reachable], cmp.Or(strings.TrimLeft(strconv.Itoa(s.HTTPStatus), "0"), "-"),
			ms(s.ConnectMs), ms(s.TTFBMs), ms(s.TotalMs), yesNo[s.Decodes], note,
		})
	}
	verb.WriteLine(w, t.Render())
	fmt.Fprintln(w, theme.Dim(fmt.Sprintf("model %s, one request of max %d tokens per side; nothing stored", r.Model, discoverMaxTokens)))
}
