package opencode

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/servers"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/logx"
	"github.com/edotau/claude-code/internal/platform/textx"
)

// Silence windows bound how long readStream waits without any SSE bytes between events, steps, or tool calls.
const (
	streamSilence = 45 * time.Second
	stepSilence   = 3 * time.Minute
	toolSilence   = 5 * time.Minute
	lineMax       = 8 << 20
)

var (
	sseDataPrefix    = []byte("data: ")
	streamSilenceDur = streamSilence
	stepSilenceDur   = stepSilence
	toolSilenceDur   = toolSilence
)

// serveRun is one prompt on a leased session, followed through the server's event stream.
type serveRun struct {
	*run
	leases     servers.LeaseManager
	grant      servers.LeaseGrant
	srv        *server
	ctx        context.Context
	stop       context.CancelFunc
	loopDone   chan struct{}
	tools      map[string]string
	stepActive bool
}

var _ subagents.SessionHandle = (*serveRun)(nil)

// serveEvent is the part of one server event the runner reads.
type serveEvent struct {
	Type string `json:"type"`
	Data struct {
		SessionID string          `json:"sessionID"`
		Delta     string          `json:"delta"`
		ID        string          `json:"id"`
		Name      string          `json:"name"`
		Tool      string          `json:"tool"`
		Input     json.RawMessage `json:"input"`
		Reason    string          `json:"reason"`
		Tokens    *tokenUsage     `json:"tokens"`
		Error     *serveError     `json:"error"`
	} `json:"data"`
}

type serveError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
	Status  int    `json:"status"`
}

func (d *Driver) startServe(ctx context.Context, spec subagents.LaunchSpec, model *modelRef, env []string) (*serveRun, error) {
	holder, err := selfHolder()
	if err != nil {
		return nil, err
	}
	agentType := cmp.Or(strings.TrimSpace(spec.AgentType), string(spec.Route.Agent), "opencode")
	opts := sessionOpts{ID: spec.SessionID, Cold: spec.SessionID != "", Model: model,
		Permissions: toolRules(spec), Title: agentType + " " + string(spec.Trace.Dispatch)}
	rawOpts, err := json.Marshal(opts)
	if err != nil {
		return nil, err
	}
	req := servers.LeaseRequest{
		Dispatch: spec.Trace.Dispatch, Owner: spec.Trace.Owner, Try: spec.Try, AgentType: agentType, Profile: string(spec.Route.Profile),
		Bin: d.bin, Dir: spec.Workdir, Env: env, Holder: holder, Session: rawOpts,
	}
	mgr, grant, err := d.acquireLease(ctx, req, opts)
	d.logger.DispatchAttrs(logx.Dispatch{
		AgentType: agentType, Agent: string(spec.Route.Agent), Model: spec.Route.DisplayModel(),
		Provider: string(spec.Route.Provider), Profile: string(spec.Route.Profile), Runner: string(spec.Route.Runner),
		ID: string(spec.Trace.Dispatch),
	}).Debug("opencode serve start", "warm", grant.Warm, "error", err)
	if err != nil {
		return nil, err
	}
	runCtx, stop := context.WithCancel(ctx)
	s := &serveRun{run: newRun(spec), leases: mgr, grant: grant, ctx: runCtx, stop: stop, loopDone: make(chan struct{}),
		srv: &server{base: grant.Base, password: grant.Password}}
	s.sessionID = grant.Lease.ID
	body, err := s.openStream()
	if err == nil {
		err = s.prompt(runCtx, promptText(spec))
	}
	if err != nil {
		stop()
		if body != nil {
			err = errors.Join(err, body.Close())
		}
		return nil, errors.Join(err, mgr.Release(context.Background(), grant.Lease.Lease, true))
	}
	var notes []string
	if !grant.Warm {
		notes = d.versionNotes(ctx)
	}
	s.stepActive = true
	go s.loop(body, notes)
	return s, nil
}

func (d *Driver) acquireLease(
	ctx context.Context, req servers.LeaseRequest, opts sessionOpts,
) (servers.LeaseManager, servers.LeaseGrant, error) {
	if d.leases != nil {
		if grant, err := d.leases.Lease(ctx, req); err == nil {
			return d.leases, grant, nil
		}
	}
	grant, err := d.pool.lease(ctx, req, opts)
	return d.pool, grant, err
}

// ServeLease reports the lease this run holds and whether it sits on a warm server.
// A daemon that predates Lease.Path leaves it empty, so the path comes from the grant's Warm flag.
func (s *serveRun) ServeLease() (servers.Lease, bool) {
	l := s.grant.Lease
	l.Path = servers.PathCold
	if s.grant.Warm {
		l.Path = servers.PathLeased
	}
	return l, s.grant.Warm
}

func (s *serveRun) openStream() (io.ReadCloser, error) {
	req, err := s.srv.request(s.ctx, http.MethodGet, "/api/event", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := loopback.Do(req)
	if err != nil {
		return nil, fmt.Errorf("opencode event stream: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		return nil, errors.Join(fmt.Errorf("opencode event stream: HTTP %d", resp.StatusCode), resp.Body.Close())
	}
	return resp.Body, nil
}

func (s *serveRun) prompt(ctx context.Context, text string) error {
	path := "/api/session/" + url.PathEscape(s.sessionID) + "/prompt"
	return s.srv.call(ctx, http.MethodPost, path, map[string]string{"text": text}, nil)
}

// loop follows the stream, reconnecting while the session stays busy and failing after two unreachable drops.
func (s *serveRun) loop(body io.ReadCloser, notes []string) {
	defer close(s.loopDone)
	defer s.release()
	s.emitKind(subagents.StreamStatus, s.leaseNote(), nil)
	for _, note := range notes {
		s.emitKind(subagents.StreamStatus, note, nil)
	}
	for unreachable := 0; ; {
		if s.readStream(body) {
			return
		}
		if s.ctx.Err() != nil {
			s.endStopped()
			return
		}
		s.emitKind(subagents.StreamStatus, "event stream dropped; re-reading the session", nil)
		settled, busy := s.reconcile()
		if settled {
			return
		}
		if busy {
			unreachable = 0
		} else if unreachable++; unreachable >= 2 {
			s.finish(status.DispatchFailed, status.ErrTransient, "event stream dropped twice; session unreachable", "")
			return
		}
		var err error
		if body, err = s.openStream(); err != nil {
			s.finish(status.DispatchFailed, status.ErrTransient, err.Error(), "")
			return
		}
	}
}

func (s *serveRun) leaseNote() string {
	where := "cold server"
	if s.grant.Warm {
		where = "warm " + s.grant.Lease.Slot
	}
	return fmt.Sprintf("leased %s on %s, session %s", s.grant.Lease.Lease, where, s.sessionID)
}

// readStream handles events until the run ends (true) or the stream ends, goes silent or the run is stopped.
func (s *serveRun) readStream(body io.ReadCloser) bool {
	lines, quit := make(chan []byte), make(chan struct{})
	defer func() { s.flushPending(); close(quit); s.note(body.Close()) }()
	go scanLines(body, lines, quit)
	timer := time.NewTimer(s.silenceWindow())
	defer timer.Stop()
	flush := time.NewTicker(deltaFlushWindow)
	defer flush.Stop()
	for {
		select {
		case line, ok := <-lines:
			if !ok {
				return false
			}
			if len(line) > 0 && s.handleLine(line) {
				return true
			}
			timer.Reset(s.silenceWindow())
		case <-flush.C:
			s.flushPending()
		case <-timer.C:
			return false
		case <-s.ctx.Done():
			return false
		}
	}
}

func (s *serveRun) silenceWindow() time.Duration {
	if len(s.tools) > 0 {
		return toolSilenceDur
	}
	if s.stepActive {
		return stepSilenceDur
	}
	return streamSilenceDur
}

// slabSize is the chunk scanLines carves cloned data lines from, so a burst of lines costs one allocation.
const slabSize = 4 << 10

// scanLines forwards SSE data lines and emits nil heartbeats for comments or headers without cloning.
func scanLines(r io.Reader, out chan<- []byte, quit <-chan struct{}) {
	defer close(out)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 4<<10), lineMax)
	var slab []byte
	for sc.Scan() {
		raw := sc.Bytes()
		if len(raw) == 0 {
			continue
		}
		var msg []byte
		if bytes.HasPrefix(raw, sseDataPrefix) {
			if len(slab)+len(raw) > cap(slab) {
				slab = make([]byte, 0, max(slabSize, len(raw)))
			}
			n := len(slab)
			slab = append(slab, raw...)
			msg = slab[n:len(slab):len(slab)]
		}
		select {
		case out <- msg:
		case <-quit:
			return
		}
	}
	_ = sc.Err()
}

func (s *serveRun) handleLine(line []byte) bool {
	data, ok := bytes.CutPrefix(line, sseDataPrefix)
	if !ok {
		return false
	}
	var ev serveEvent
	if json.Unmarshal(data, &ev) != nil || ev.Data.SessionID != s.sessionID {
		return false
	}
	return s.handle(ev, data)
}

// handle maps one session event to the stream; true when it ends the run.
func (s *serveRun) handle(ev serveEvent, raw []byte) bool {
	if strings.HasPrefix(ev.Type, "session.execution.") || ev.Type == "session.deleted" {
		return s.handleEnd(ev)
	}
	s.handleProgress(ev, raw)
	return false
}

// passKinds are server events forwarded as one stream kind with no other handling.
var passKinds = map[string]string{
	"session.tool.called":        subagents.StreamToolUse,
	"session.tool.success":       subagents.StreamToolResult,
	"session.tool.failed":        subagents.StreamToolResult,
	"session.step.started":       subagents.StreamStatus,
	"session.retry.scheduled":    subagents.StreamStatus,
	"session.compaction.started": subagents.StreamStatus,
}

func (s *serveRun) handleProgress(ev serveEvent, raw []byte) {
	switch ev.Type {
	case "session.text.delta":
		s.addText(ev.Data.Delta, raw)
	case "session.reasoning.delta":
		s.addThinking(ev.Data.Delta, raw)
	case "session.step.ended":
		s.stepActive = false
		if ev.Data.Tokens != nil {
			s.addUsage(ev.Data.Tokens.meter(), raw)
		}
	case "session.tool.input.started":
		if s.tools == nil {
			s.tools = map[string]string{}
		}
		s.tools[ev.Data.ID] = ev.Data.Name
	default:
		if ev.Type == "session.step.started" {
			s.stepActive = true
		}
		if kind, ok := passKinds[ev.Type]; ok {
			toolName := firstOf(ev.Data.Name, ev.Data.Tool, s.tools[ev.Data.ID])
			s.trackTool(ev.Type, ev.Data.ID, toolName)
			s.emit(subagents.StreamMsg{Kind: kind, Text: toolText(ev), ToolName: toolName, Raw: raw})
		}
	}
}

func (s *serveRun) trackTool(evType, id, name string) {
	switch evType {
	case "session.tool.called":
		if id != "" {
			if s.tools == nil {
				s.tools = map[string]string{}
			}
			s.tools[id] = name
		}
	case "session.tool.success", "session.tool.failed":
		delete(s.tools, id)
	}
}

// toolTextLimit keeps a tool call's input readable in a tail without copying a whole file write into the log.
const toolTextLimit = 240

// toolText is a called tool's input, cut to toolTextLimit; any other event keeps its type as the text.
func toolText(ev serveEvent) string {
	if ev.Type != "session.tool.called" || len(ev.Data.Input) == 0 {
		return strings.TrimPrefix(ev.Type, "session.")
	}
	return textx.Truncate(string(ev.Data.Input), toolTextLimit)
}

// handleEnd settles the run from a terminal event; execution.started is the one execution event that is not.
func (s *serveRun) handleEnd(ev serveEvent) bool {
	switch ev.Type {
	case "session.execution.succeeded":
		s.stepActive = false
		s.terminal = true
		s.finish(status.DispatchOK, "", "", s.text.String())
	case "session.execution.failed":
		s.stepActive = false
		s.terminal = true
		s.finishError(ev.Data.Error)
	case "session.execution.interrupted":
		s.stepActive = false
		s.terminal = true
		s.canceled.Store(true)
		s.finish(status.DispatchCanceled, status.ErrCanceled, "interrupted: "+ev.Data.Reason, "")
	case "session.deleted":
		s.stepActive = false
		s.finish(status.DispatchFailed, status.ErrFatal, "the session was deleted on the server", "")
	default:
		return false
	}
	return true
}

func (s *serveRun) finishError(e *serveError) {
	if e == nil {
		s.finish(status.DispatchFailed, status.ErrFatal, "opencode reported a failed run without an error", "")
		return
	}
	msg := firstOf(e.Message, e.Type)
	s.finish(status.DispatchFailed, classify(e.Status, msg), msg, "")
}

// endStopped finishes a run stopped by Cancel, Close or the start context, interrupting the server's turn.
func (s *serveRun) endStopped() {
	if !s.canceled.Load() {
		s.note(s.interrupt())
	}
	s.finish(status.DispatchCanceled, status.ErrCanceled, "stopped before the run ended", "")
}

// reconcile re-reads the session after a dropped stream, reporting whether it settled or is still busy.
func (s *serveRun) reconcile() (bool, bool) {
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	var got struct {
		Data struct {
			Outcome string `json:"outcome"`
		} `json:"data"`
	}
	if err := s.srv.call(ctx, http.MethodGet, "/api/session/"+url.PathEscape(s.sessionID), nil, &got); err != nil {
		s.emitKind(subagents.StreamStatus, "re-reading the session failed: "+err.Error(), nil)
		return false, false
	}
	if got.Data.Outcome == "" {
		return false, true
	}
	text, failure := s.lastReply(ctx)
	if len(text) > s.text.Len() {
		s.text.Reset()
		s.text.WriteString(text)
	}
	s.stepActive = false
	s.terminal = true
	switch got.Data.Outcome {
	case "succeeded":
		s.finish(status.DispatchOK, "", "", s.text.String())
	case "interrupted":
		s.canceled.Store(true)
		s.finish(status.DispatchCanceled, status.ErrCanceled, "interrupted", "")
	default:
		s.finishError(failure)
	}
	return true, false
}

// lastReply is the text and error of the newest assistant message; a read failure leaves both empty.
func (s *serveRun) lastReply(ctx context.Context) (string, *serveError) {
	var got struct {
		Data []struct {
			Type    string      `json:"type"`
			Error   *serveError `json:"error"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"data"`
	}
	path := "/api/session/" + url.PathEscape(s.sessionID) + "/message?order=desc&limit=20"
	if err := s.srv.call(ctx, http.MethodGet, path, nil, &got); err != nil {
		s.emitKind(subagents.StreamStatus, "reading the session's messages failed: "+err.Error(), nil)
		return "", nil
	}
	for _, m := range got.Data {
		if m.Type != "assistant" {
			continue
		}
		var b strings.Builder
		for _, c := range m.Content {
			if c.Type == "text" {
				b.WriteString(c.Text)
			}
		}
		return b.String(), m.Error
	}
	return "", nil
}

func (s *serveRun) interrupt() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return s.srv.call(ctx, http.MethodPost, "/api/session/"+url.PathEscape(s.sessionID)+"/interrupt", nil, nil)
}

// Steer queues a message into the running session.
func (s *serveRun) Steer(ctx context.Context, msg string) error { return s.prompt(ctx, msg) }

// Cancel interrupts the server's turn and stops following; the run ends canceled with its partial output.
func (s *serveRun) Cancel(context.Context, status.CancelPhase) error {
	s.canceled.Store(true)
	err := s.interrupt()
	s.stop()
	return err
}

// Close stops following, waits for the reader and reports any release failure.
func (s *serveRun) Close() error {
	s.markClosed()
	s.stop()
	<-s.loopDone
	return s.lastErr()
}

// release frees the seat once the run has ended; only a failed run drops its session, a stopped one can be continued.
func (s *serveRun) release() {
	drop := s.comp.Status != status.DispatchOK && s.comp.Status != status.DispatchCanceled
	s.note(s.leases.Release(context.Background(), s.grant.Lease.Lease, drop))
}

func firstOf(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// toolRules translates LaunchSpec tool filters into OpenCode v2 last-match-wins permission rules.
func toolRules(spec subagents.LaunchSpec) []permissionRule {
	if !spec.Tools {
		return []permissionRule{{Action: "*", Resource: "*", Effect: "deny"}}
	}
	if len(spec.AllowedTools) > 0 {
		rules := []permissionRule{{Action: "*", Resource: "*", Effect: "deny"}}
		for _, t := range spec.AllowedTools {
			if act := opencodeAction(t); act != "" {
				rules = appendUniqueRule(rules, permissionRule{Action: act, Resource: "*", Effect: "allow"})
			}
		}
		if spec.ReadOnly {
			rules = appendUniqueRule(rules, permissionRule{Action: "edit", Resource: "*", Effect: "deny"})
		}
		return rules
	}
	rules := []permissionRule{{Action: "*", Resource: "*", Effect: "allow"}}
	if spec.ReadOnly {
		rules = appendUniqueRule(rules, permissionRule{Action: "edit", Resource: "*", Effect: "deny"})
	}
	for _, t := range spec.DisallowedTools {
		if act := opencodeAction(t); act != "" {
			rules = appendUniqueRule(rules, permissionRule{Action: act, Resource: "*", Effect: "deny"})
		}
	}
	return rules
}

func opencodeAction(tool string) string {
	switch strings.ToLower(strings.TrimSpace(tool)) {
	case "bash", "shell":
		return "shell"
	case "read", "glob", "grep":
		return "read"
	case "edit", "write", "multiedit", "notebookedit":
		return "edit"
	case "webfetch", "websearch":
		return "webfetch"
	case "agent", "task", "subagent":
		return "task"
	default:
		return ""
	}
}

func appendUniqueRule(rules []permissionRule, next permissionRule) []permissionRule {
	for i := range rules {
		if rules[i].Action == next.Action && rules[i].Resource == next.Resource {
			rules[i].Effect = next.Effect
			return rules
		}
	}
	return append(rules, next)
}

// promptText puts a system prompt ahead of the task; the session API has no separate system field.
func promptText(spec subagents.LaunchSpec) string {
	if spec.SystemPrompt == "" {
		return spec.Prompt
	}
	return spec.SystemPrompt + "\n\n" + spec.Prompt
}
