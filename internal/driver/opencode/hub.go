package opencode

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/agent/retry"
	"github.com/edotau/claude-code/internal/agent/wire"

	"github.com/edotau/claude-code/internal/agent"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
)

// opencodeLogins is a seam over listOpencodeLogins, so tests never shell out to opencode auth.
var opencodeLogins = opencodeLoginsErr

// HubStart picks explicitProvider, else the first opencodeLadder entry with a login, else the first entry.
func HubStart(reg *providers.Registry, agentName, explicitProvider string) (*providers.Provider, error) {
	if explicitProvider != "" {
		p, err := reg.Get(explicitProvider)
		if err != nil {
			return nil, err
		}
		if p.OpencodeID == "" {
			return nil, fmt.Errorf("%s: provider %s has no opencodeID, so the hub cannot route to it", agentName, p.Name)
		}
		return p, nil
	}
	var first *providers.Provider
	// probed once, on the first ladder entry that resolves
	var logins []string
	var probeErr error
	probed := false
	for _, id := range reg.Routing.Opencode.LadderOrder() {
		p, err := opencodeLadderProvider(reg, id)
		if err != nil {
			continue
		}
		if first == nil {
			first = p
		}
		if !probed {
			logins, probeErr = opencodeLogins()
			probed = true
		}
		if slices.Contains(logins, OpencodeCredID(p.OpencodeID)) {
			return p, nil
		}
	}
	if first != nil {
		// a failed probe is not "logged out"
		if len(logins) == 0 && probeErr != nil {
			return nil, fmt.Errorf("%s: opencode logins could not be read: %w", agentName, probeErr)
		}
		return first, nil
	}
	return nil, fmt.Errorf("%s: no opencode ladder configured (set opencode.ladder in `claude-code configure routing`)", agentName)
}

// opencodeLadderProvider resolves matching registry OpencodeIDs or a synthetic opencode-go provider.
func opencodeLadderProvider(reg *providers.Registry, id string) (*providers.Provider, error) {
	for _, name := range reg.Names() {
		if p := reg.Providers[name]; p.OpencodeID == id {
			return p, nil
		}
	}
	if OpencodeCredID(id) == "opencode" {
		return &providers.Provider{Name: id, OpencodeID: id}, nil
	}
	return nil, fmt.Errorf("opencode ladder id %q: no provider has opencodeID %q", id, id)
}

// hubDispatch runs opencode on one ladder provider; Result.Agent stays fixed while Result.Provider names the account.
type hubDispatch struct {
	agent    string
	provider *providers.Provider
	// firstOutput, when non-zero, fails the dispatch if nothing streams within it — the free Zen dispatch's stall guard.
	firstOutput time.Duration
}

// newHubDispatch builds a hub dispatch Agent for agentName on provider; the registry is the Hub hook's, unused here.
func newHubDispatch(agentName string, provider *providers.Provider, _ *providers.Registry) agent.HubEngine {
	return hubDispatch{agent: agentName, provider: provider}
}

func (l hubDispatch) Name() string { return l.agent }

// HubProvider is the account this step dispatches on.
func (l hubDispatch) HubProvider() *providers.Provider { return l.provider }

// WithFirstOutput sets the free dispatch's idle timeout.
func (l hubDispatch) WithFirstOutput(d time.Duration) agent.Engine {
	l.firstOutput = d
	return l
}

// Caps is the opencode schema row's capability set, so the hub engine cannot drift from it.
func (l hubDispatch) Caps() agent.Caps { return row.CLI.Caps }

// Available requires the binary and this provider's login, reporting missing logins before dispatch.
func (l hubDispatch) Available() error {
	if _, err := paths.AgentBin("opencode"); err != nil {
		return err
	}
	_, err := opencodeCredential(l.provider.OpencodeID)
	return err
}

func (l hubDispatch) Run(ctx context.Context, req agent.RunOptions, sink wire.Sink) (wire.Result, error) {
	model := l.resolveModel(req.Model)
	res := wire.Result{Provider: l.provider.Name, Model: model, SessionID: req.SessionID}
	if model == "" {
		return res, retry.Fatal(l.agent, fmt.Errorf("%s: no model resolved", l.provider.Name))
	}
	if len(req.Prompt) > agent.MaxPromptBytes {
		return res, retry.Fatal(l.agent, agent.PromptTooLarge(len(req.Prompt), agent.MaxPromptBytes))
	}
	bin, env, argv, err := l.prepareLaunch(ctx, req, model)
	if err != nil {
		return res, retry.Fatal(l.agent, err)
	}
	p := agent.CLIPrep{Result: res, Prompt: req.Prompt, Env: env, Argv: argv}
	return l.runStream(ctx, bin, p, req, sink)
}

func (l hubDispatch) runStream(ctx context.Context, bin string, p agent.CLIPrep, req agent.RunOptions, sink wire.Sink) (wire.Result, error) {
	cmd, tail, host, stop, err := opencodeChild(ctx, l.agent, bin, p.Env, p.Argv, p.Prompt, req)
	if err != nil {
		return p.Result, err
	}
	var runErr error
	defer func() { stop(runErr != nil) }()
	w, opts, parse := l.idleWatch(cmd, host)
	w.Follow(ctx)
	defer w.Stop()
	var res wire.Result
	res, runErr = agent.RunStreamWith(ctx, l.agent, cmd, tail, p.Result, sink, parse, opts)
	runErr = accountRefusal(l.agent, runErr)
	defer func() { host.after(res, runErr) }()
	if runErr != nil {
		return res, runErr
	}
	return res, refuseToolCallText(l.agent, req, res.Answer)
}

// idleWatch arms the free dispatch's first-output watch; a paid one has none before its first content.
func (l hubDispatch) idleWatch(cmd *exec.Cmd, host *hookHost) (*agent.IdleTimeout, agent.StreamOpts, hubParse) {
	limit := agent.IdleLimitFor(l.agent)
	w := agent.NewIdleTimeout(l.agent, cmp.Or(l.firstOutput, limit), nil)
	free := l.firstOutput != 0
	if !free {
		w.Pause()
	}
	lw := watchLimit(cmd)
	st := &idleState{w: w, limit: limit, free: free, lw: lw}
	return w, agent.StreamOpts{Idle: w, OnMeaningful: st.onSpeak, Cause: lw.Err}, host.parser(st.onEvent)
}

type hubParse = func(*bufio.Reader, wire.Sink, func(), ...wire.StreamLog) (wire.Result, error)

// idleState is the idle watch's view of the event stream; the parser goroutine alone touches it.
type idleState struct {
	w      *agent.IdleTimeout
	limit  time.Duration
	lw     *limitWatch
	free   bool
	spoke  bool
	inStep bool // opencode logs a tool only once it finishes, so a step's silence may be a running tool
}

// onEvent beats on decoded progress only (never retries or errors) and holds the watch off inside a step.
func (s *idleState) onEvent(ev openCodeEvent) {
	switch ev.Type {
	case "step_start":
		s.inStep = true
		if s.spoke {
			s.w.Pause()
		} else if s.free {
			s.w.Beat("step_start")
		}
	case "step_finish":
		s.inStep = false
		if s.spoke {
			s.w.Beat(ev.Type)
		}
	case "text", "reasoning", "tool", "tool_use":
		if s.spoke && !s.inStep {
			s.w.Beat(ev.Type)
		}
	}
}

func (s *idleState) onSpeak() {
	s.spoke = true
	s.w.Spoke()
	if s.limit > 0 {
		s.w.Rearm(s.limit, "first output")
		if s.inStep {
			s.w.Pause()
		}
	} else {
		s.w.Stop()
	}
	s.lw.markSpoke()
}

func (l hubDispatch) prepareLaunch(ctx context.Context, req agent.RunOptions, model string) (string, []string, []string, error) {
	if err := refuseToolsOffEnv(req); err != nil {
		return "", nil, nil, err
	}
	bin, err := paths.AgentBin("opencode")
	if err != nil {
		return "", nil, nil, err
	}
	h := agent.Headless{Prompt: req.Prompt, Effort: req.Effort, SessionID: req.SessionID, Tools: req.Tools,
		Autonomous: req.Autonomous, Attach: req.Attach, WorkDir: req.WorkDir}
	cred, err := opencodeCredential(l.provider.OpencodeID)
	if err != nil {
		return "", nil, nil, err
	}
	env, argv := opencodeRun(l.provider.OpencodeID+"/"+model, h)
	p := agent.CLIPrep{Env: env, Argv: argv}
	if _, err := agent.PrepareLaunch(ctx, agent.NewBaseEngine("opencode"), req, providers.Target{}, &p); err != nil {
		return "", nil, nil, err
	}
	env, argv = append(p.Env, cred...), p.Argv
	if req.SystemPrompt != "" {
		env, argv = opencodeSystemPrompt(env, argv, req.SystemPrompt)
	}
	if err := agent.CheckRouteNames(env, req.OverlaySet, req.OverlayUnset); err != nil {
		return "", nil, nil, err
	}
	// --env goes last so it wins
	env = append(env, req.Env...)
	return bin, env, argv, nil
}

// resolveModel uses opus for empty input, maps aliases via the provider, and parses raw IDs directly.
func (l hubDispatch) resolveModel(reqModel string) string {
	reqModel = strings.TrimPrefix(reqModel, l.provider.OpencodeID+"/")
	var id string
	switch {
	case reqModel == "":
		id = l.provider.Models[models.Opus]
	case slices.Contains(models.AliasNames, reqModel):
		id = l.provider.Models[reqModel]
	default:
		id = providers.PlainTarget(l.provider, strings.TrimSpace(reqModel)).Model
	}
	return models.Strip1M(opencodeModel(l.provider, id))
}

// limitErrRE reads the error.error field of opencode's own logger line.
var limitErrRE = regexp.MustCompile(`error\.error="((?:[^"\\]|\\.)*)"`)

// maxLogLine bounds the partial line kept between writes.
const maxLogLine = 64 << 10

// limitWatch scans opencode's stderr log lines: a quota or auth "stream error" is the run's cause and ends the child.
type limitWatch struct {
	kill  func() error
	mu    sync.Mutex
	buf   []byte
	err   error
	spoke bool
}

// watchLimit tees cmd's stderr into a limitWatch whose Err feeds StreamOpts.Cause.
func watchLimit(cmd *exec.Cmd) *limitWatch {
	w := &limitWatch{kill: func() error { return cmd.Cancel() }}
	if cmd.Stderr != nil {
		cmd.Stderr = io.MultiWriter(cmd.Stderr, w)
	} else {
		cmd.Stderr = w
	}
	return w
}

// markSpoke marks the root run's first output: a later log line no longer ends the child.
func (w *limitWatch) markSpoke() {
	w.mu.Lock()
	w.spoke = true
	w.mu.Unlock()
}

func (w *limitWatch) Err() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}

func (w *limitWatch) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.buf = append(w.buf, p...)
	var hit *retry.Error
	for hit == nil {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		hit = limitCause(string(w.buf[:i]))
		w.buf = w.buf[i+1:]
	}
	if len(w.buf) > maxLogLine {
		w.buf = nil
	}
	first := hit != nil && w.err == nil && !w.spoke
	if first {
		w.err = hit
	}
	w.mu.Unlock()
	if first {
		_ = w.kill()
	}
	return len(p), nil
}

// limitCause is the quota or auth failure a logger line reports, else nil; transient kinds stay with opencode's retry.
func limitCause(line string) *retry.Error {
	if !strings.Contains(line, "level=ERROR") || !strings.Contains(line, `message="stream error"`) {
		return nil
	}
	// only the root run's own model stream decides: opencode tolerates a failed title or small-model call
	if !strings.Contains(line, " small=false ") || !strings.Contains(line, " mode=primary ") {
		return nil
	}
	m := limitErrRE.FindStringSubmatch(line)
	if m == nil {
		return nil
	}
	reason, err := strconv.Unquote(`"` + m[1] + `"`)
	if err != nil {
		reason = m[1]
	}
	// the console link holds an org id: keep the sentence that states the limit and its reset
	e := retry.Classify("opencode", accountRefusal("opencode", errors.New(shortReason(reason))), false)
	if e.Kind != retry.KindQuota && e.Kind != retry.KindAuth {
		return nil
	}
	return e
}

// Billing and region preferences refuse the account, not the model's availability.
func accountRefusal(name string, err error) error {
	if err == nil {
		return nil
	}
	if e, ok := errors.AsType[*retry.Error](err); ok && e.Kind == retry.KindQuota {
		return err
	}
	low := strings.ToLower(err.Error())
	if !strings.Contains(low, "insufficient balance") && !strings.Contains(low, "hosted outside europe and the united states") {
		return err
	}
	return &retry.Error{Kind: retry.KindQuota, Agent: name, Progressed: retry.Progressed(err), Err: errors.New(shortReason(err.Error()))}
}

// shortReason keeps the sentence stating the limit, dropping the console link after it.
func shortReason(reason string) string {
	reason, _, _ = strings.Cut(reason, ". ")
	reason, _, _ = strings.Cut(reason, "http")
	return strings.TrimSpace(reason)
}
