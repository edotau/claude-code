package pi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/fsx"
)

const (
	defaultPiPoolMax  = 4
	workerReadyWait   = 15 * time.Second
	workerControlWait = 5 * time.Second
)

// PoolRequest is one RPC turn executed on a pooled warm Pi worker.
type PoolRequest struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Effort   string `json:"effort,omitempty"`
	Prompt   string `json:"prompt"`
	Workdir  string `json:"workdir,omitempty"`
	Tools    bool   `json:"tools"`
	// Schema is the stage's output JSON Schema; the worker loads handback with it for this turn only.
	Schema json.RawMessage `json:"schema,omitempty"`
	// System is appended to the worker's system prompt for this turn only.
	System string `json:"system,omitempty"`
	// Dispatch and Try name the turn on its proxy calls, so their usage rows are traced like a cold run's.
	Dispatch string `json:"dispatch,omitempty"`
	Try      int    `json:"try,omitempty"`
	// CodeMode is "on" to activate Pi's built-in codemode tool for this turn only.
	CodeMode string `json:"codemode,omitempty"`
}

// PoolProviderSpec declares one (wire, profile) provider block inside the pool's shared models.json.
type PoolProviderSpec struct {
	Wire    route.Wire
	Profile route.ProfileID
	BaseURL string
	Models  []string
	Facts   map[string]PoolModelFacts // catalog facts by model id; a model without an entry gets Pi's defaults
}

// PoolModelFacts are the catalog facts that change the request body Pi sends for one model.
type PoolModelFacts struct {
	Thinking      route.ThinkingMode // adaptive: Pi sends effort and never a token budget
	MinEffort     route.Effort       // levels below it are unsupported, so Pi clamps up instead of sending effort "none"
	NoStore       bool               // the chat endpoint answers 400 to `store`
	ContextWindow int                // model context window in tokens; 0 uses Pi's default (128k)
	MaxTokens     int                // model max output tokens; 0 uses Pi's default (16k)
}

// PoolStats reports live pool occupancy and hit/miss counters.
type PoolStats struct {
	Workers int
	Busy    int
	Hits    int64
	Misses  int64
}

// PoolProviderName names a (wire, profile) provider inside the shared warm Pi models.json.
func PoolProviderName(wire route.Wire, profile route.ProfileID) string {
	return string(wire) + "-" + string(profile)
}

// BuildPoolModelsJSON builds a multi-provider models.json for warm Pi RPC workers.
func BuildPoolModelsJSON(keyEnv string, specs []PoolProviderSpec) ([]byte, error) {
	providers := map[string]any{}
	key := noKey
	if keyEnv != "" {
		key = "$" + keyEnv
	}
	for _, sp := range specs {
		api, ok := piAPI[sp.Wire]
		if !ok || sp.BaseURL == "" || len(sp.Models) == 0 {
			continue
		}
		base := normalizeEndpoint(sp.Wire, sp.BaseURL)
		models := make([]any, 0, len(sp.Models))
		for _, id := range sp.Models {
			models = append(models, poolModel(sp.Wire, id, sp.Facts[id]))
		}
		providers[PoolProviderName(sp.Wire, sp.Profile)] = map[string]any{
			"baseUrl": base, "api": api, "apiKey": key, "models": models,
		}
	}
	if len(providers) == 0 {
		return nil, errors.New("pi pool: no providers with models")
	}
	return json.MarshalIndent(map[string]any{"providers": providers}, "", " ")
}

// piLevels is Pi's thinking scale, lowest first; "off" is what the pool sets for a request without an effort.
var piLevels = []string{"off", string(route.EffortMinimal), string(route.EffortLow), string(route.EffortMedium),
	string(route.EffortHigh), string(route.EffortXHigh)}

// poolModel is one models.json entry shaped by the model's catalog facts for the provider's wire.
func poolModel(wire route.Wire, id string, f PoolModelFacts) map[string]any {
	model := map[string]any{"id": id, "reasoning": true}
	if f.ContextWindow > 0 {
		model["contextWindow"] = f.ContextWindow
	}
	if f.MaxTokens > 0 {
		model["maxTokens"] = f.MaxTokens
	}
	compat := map[string]any{}
	if wire == route.WireAnthropic && f.Thinking.Adaptive() {
		compat["forceAdaptiveThinking"] = true
	}
	if wire == route.WireOpenAI && f.NoStore {
		compat["supportsStore"] = false
	}
	if len(compat) > 0 {
		model["compat"] = compat
	}
	if n := slices.Index(piLevels, string(f.MinEffort)); wire == route.WireResponses && n > 0 {
		levels := map[string]any{}
		for _, lvl := range piLevels[:n] {
			levels[lvl] = nil // Pi treats a null level as unsupported and clamps to the next supported one
		}
		model["thinkingLevelMap"] = levels
	}
	return model
}

// WritePoolAgentDir writes a shared models.json into a private temp agent directory.
func WritePoolAgentDir(models []byte) (string, error) {
	dir, err := os.MkdirTemp("", "pi-pool-")
	if err != nil {
		return "", fmt.Errorf("pi pool: agent dir: %w", err)
	}
	if err := fsx.WriteAtomic(filepath.Join(dir, "models.json"), models, 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("pi pool: write models.json: %w", err)
	}
	if err := fsx.WriteAtomic(filepath.Join(dir, poolHandbackFile), []byte(poolHandbackExt), 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("pi pool: write handback extension: %w", err)
	}
	return dir, nil
}

// Pool manages pre-warmed `pi --mode rpc --no-session` workers for instant dispatch reuse.
type Pool struct {
	bin        string
	agentDir   string
	sessionDir string // where workers keep session files; empty runs every turn without one
	env        []string
	maxWorkers int

	mu     sync.Mutex
	closed bool
	idle   []*worker
	busy   map[*worker]struct{}
	hits   atomic.Int64
	misses atomic.Int64
	seq    atomic.Int64
	wg     sync.WaitGroup
}

type workerLine struct {
	line []byte
	err  error
}

type worker struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	lines  chan workerLine
	stderr tail
	cwd    string
	tools  bool
	dead   atomic.Bool
}

// NewPool returns a warm Pi RPC worker pool backed by bin and a shared agentDir.
func NewPool(bin, agentDir, sessionDir string, env []string, maxWorkers int) *Pool {
	if maxWorkers <= 0 {
		maxWorkers = defaultPiPoolMax
	}
	return &Pool{
		bin: bin, agentDir: agentDir, sessionDir: sessionDir, env: append([]string{}, env...), maxWorkers: maxWorkers,
		busy: map[*worker]struct{}{},
	}
}

// Warm starts one warm worker for (cwd, tools) in the background if under capacity.
func (p *Pool) Warm(cwd string, tools bool) {
	p.mu.Lock()
	if p.closed || len(p.idle)+len(p.busy) >= p.maxWorkers {
		p.mu.Unlock()
		return
	}
	p.wg.Add(1)
	p.mu.Unlock()
	go func() {
		defer p.wg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), workerReadyWait)
		defer cancel()
		w, err := p.spawnWorker(ctx, cwd, tools)
		if err != nil {
			return
		}
		p.returnIdle(w)
	}()
}

// Stats returns live worker occupancy and warm hit/miss counts.
func (p *Pool) Stats() PoolStats {
	p.mu.Lock()
	defer p.mu.Unlock()
	return PoolStats{
		Workers: len(p.idle) + len(p.busy),
		Busy:    len(p.busy),
		Hits:    p.hits.Load(),
		Misses:  p.misses.Load(),
	}
}

// Run executes req on a warm worker (or spawns one), streaming every raw Pi JSONL record to emit.
func (p *Pool) Run(ctx context.Context, req PoolRequest, emit func(line []byte) error) (bool, error) {
	if req.Provider == "" || req.Model == "" || req.Prompt == "" {
		return false, errors.New("pi pool: provider, model and prompt are required")
	}
	w, warm, err := p.acquire(ctx, req.Workdir, req.Tools)
	if err != nil {
		return false, err
	}
	if warm {
		p.hits.Add(1)
	} else {
		p.misses.Add(1)
	}
	clean, runErr := p.executeTurn(ctx, w, req, warm, emit)
	if clean {
		p.release(w)
	} else {
		p.retire(w)
		p.Warm(w.cwd, w.tools)
	}
	return warm, runErr
}

func (p *Pool) acquire(ctx context.Context, cwd string, tools bool) (*worker, bool, error) {
	wantDir := canonicalDir(cwd)
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, false, errors.New("pi pool: closed")
	}
	for i, w := range p.idle {
		if w.tools != tools || w.dead.Load() {
			continue
		}
		if tools && wantDir != "" && w.cwd != wantDir {
			continue
		}
		p.idle = append(p.idle[:i], p.idle[i+1:]...)
		p.busy[w] = struct{}{}
		p.mu.Unlock()
		return w, true, nil
	}
	p.mu.Unlock()
	w, err := p.spawnWorker(ctx, wantDir, tools)
	if err != nil {
		return nil, false, err
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		w.stop()
		return nil, false, errors.New("pi pool: closed")
	}
	p.busy[w] = struct{}{}
	p.mu.Unlock()
	return w, false, nil
}

func (p *Pool) release(w *worker) {
	p.mu.Lock()
	delete(p.busy, w)
	if p.closed || w.dead.Load() || len(p.idle)+len(p.busy) >= p.maxWorkers {
		p.mu.Unlock()
		w.stop()
		return
	}
	p.idle = append(p.idle, w)
	p.mu.Unlock()
}

func (p *Pool) returnIdle(w *worker) {
	p.mu.Lock()
	if p.closed || w.dead.Load() || len(p.idle)+len(p.busy) >= p.maxWorkers {
		p.mu.Unlock()
		w.stop()
		return
	}
	p.idle = append(p.idle, w)
	p.mu.Unlock()
}

func (p *Pool) retire(w *worker) {
	p.mu.Lock()
	delete(p.busy, w)
	p.mu.Unlock()
	w.stop()
}

func (p *Pool) spawnWorker(ctx context.Context, cwd string, tools bool) (*worker, error) {
	argv := []string{"--mode", "rpc", "--no-session"}
	if p.sessionDir != "" { // each turn's new_session then writes a file a later cold run can continue
		argv = []string{"--mode", "rpc", "--session-dir", p.sessionDir}
	}
	argv = append(argv, isolation...)
	argv = append(argv, "-e", filepath.Join(p.agentDir, poolHandbackFile))
	if !tools { // --no-tools would also keep the handback extension tool from activating
		argv = append(argv, "--no-builtin-tools")
	} else {
		argv = append(argv, "-e", "builtin:codemode")
	}
	cmd := exec.Command(p.bin, argv...)
	if cwd != "" {
		cmd.Dir = cwd
	}
	cmd.Env = append(append([]string{}, p.env...),
		"PI_CODING_AGENT_DIR="+p.agentDir, "PI_OFFLINE=1", "PI_SKIP_VERSION_CHECK=1")
	isolate(cmd)
	cmd.WaitDelay = exitGrace
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("pi pool: stdin: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("pi pool: stdout: %w", err)
	}
	w := &worker{cmd: cmd, stdin: stdin, lines: make(chan workerLine, 64), cwd: canonicalDir(cwd), tools: tools}
	cmd.Stderr = &w.stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("pi pool: start: %w", err)
	}
	go w.readLoop(stdout)
	if err := w.control(ctx, map[string]any{"id": "init", "type": "get_state"}); err != nil {
		msg := w.stderr.String()
		w.stop()
		if msg != "" {
			return nil, fmt.Errorf("pi pool: warmup: %w (stderr: %s)", err, msg)
		}
		return nil, fmt.Errorf("pi pool: warmup: %w", err)
	}
	return w, nil
}

func (w *worker) readLoop(stdout io.Reader) {
	defer close(w.lines)
	br := bufio.NewReader(stdout)
	for {
		line, err := br.ReadBytes('\n')
		w.lines <- workerLine{line: bytes.TrimSpace(line), err: err}
		if err != nil {
			return
		}
	}
}

func (p *Pool) executeTurn(
	ctx context.Context, w *worker, req PoolRequest, warm bool, emit func([]byte) error,
) (bool, error) {
	id := p.seq.Add(1)
	cctx, cancel := context.WithTimeout(ctx, workerControlWait)
	defer cancel()
	if err := w.control(cctx, map[string]any{"id": fmt.Sprintf("ns-%d", id), "type": "new_session"}); err != nil {
		return false, err
	}
	sm := map[string]any{
		"id": fmt.Sprintf("sm-%d", id), "type": "set_model",
		"provider": req.Provider, "modelId": req.Model,
	}
	if err := w.control(cctx, sm); err != nil {
		return false, err
	}
	level := req.Effort
	if level == "" {
		level = "off"
	}
	th := map[string]any{"id": fmt.Sprintf("th-%d", id), "type": "set_thinking_level", "level": level}
	_ = w.control(cctx, th)
	session, _ := w.sessionID(cctx, fmt.Sprintf("gs-%d", id)) // empty when Pi does not say; the turn still runs
	if err := w.prepareTurn(cctx, id, req); err != nil {
		return false, err
	}
	meta, _ := json.Marshal(map[string]any{"type": "pool_status", "warm": warm, "session": session})
	if err := emit(meta); err != nil {
		return false, err
	}
	if err := w.writeJSON(map[string]any{"id": "turn-1", "type": "prompt", "message": req.Prompt}); err != nil {
		return false, err
	}
	return w.streamUntilSettled(ctx, emit)
}

// prepareTurn sends one combined /turn-setup command for system text, trace headers, codemode, and handback schema.
func (w *worker) prepareTurn(ctx context.Context, id int64, req PoolRequest) error {
	if len(req.Schema) == 0 && req.System == "" && req.Dispatch == "" && req.CodeMode == "" {
		return nil
	}
	msg, err := poolSetupPrompt(req)
	if err != nil {
		return err
	}
	return w.control(ctx, map[string]any{"id": fmt.Sprintf("su-%d", id), "type": "prompt", "message": msg})
}

// sessionID asks the worker for the id of its current session.
func (w *worker) sessionID(ctx context.Context, id string) (string, error) {
	if err := w.writeJSON(map[string]any{"id": id, "type": "get_state"}); err != nil {
		return "", err
	}
	for {
		line, err := w.readLineCtx(ctx)
		if err != nil {
			return "", err
		}
		var ev struct {
			Type string `json:"type"`
			ID   string `json:"id"`
			Data struct {
				SessionID string `json:"sessionId"`
			} `json:"data"`
		}
		if json.Unmarshal(line, &ev) == nil && ev.Type == "response" && ev.ID == id {
			return ev.Data.SessionID, nil
		}
	}
}

func (w *worker) writeJSON(cmd map[string]any) error {
	raw, err := json.Marshal(cmd)
	if err != nil {
		return err
	}
	_, err = w.stdin.Write(append(raw, '\n'))
	return err
}

func (w *worker) control(ctx context.Context, cmd map[string]any) error {
	wantID, _ := cmd["id"].(string)
	if err := w.writeJSON(cmd); err != nil {
		return err
	}
	for {
		line, err := w.readLineCtx(ctx)
		if err != nil {
			return err
		}
		var ev struct {
			Type    string `json:"type"`
			ID      string `json:"id"`
			Success *bool  `json:"success"`
			Error   string `json:"error"`
		}
		if json.Unmarshal(line, &ev) != nil || ev.Type != "response" || ev.ID != wantID {
			continue
		}
		if ev.Success != nil && !*ev.Success {
			return fmt.Errorf("pi rpc %s: %s", cmd["type"], ev.Error)
		}
		return nil
	}
}

func (w *worker) streamUntilSettled(ctx context.Context, emit func([]byte) error) (bool, error) {
	for {
		line, err := w.readLineCtx(ctx)
		if err != nil {
			if ctx.Err() != nil {
				_ = w.writeJSON(map[string]any{"type": "abort"})
			} else if msg := w.stderr.String(); msg != "" {
				err = fmt.Errorf("%w (stderr: %s)", err, msg)
			}
			return false, err
		}
		if err := emit(line); err != nil {
			_ = w.writeJSON(map[string]any{"type": "abort"})
			return false, err
		}
		if done := w.inspectStreamLine(line); done {
			return true, nil
		}
	}
}

// inspectStreamLine cancels blocking extension UI dialogs and reports whether the turn has settled.
func (w *worker) inspectStreamLine(line []byte) bool {
	var ev struct {
		Type    string `json:"type"`
		ID      string `json:"id"`
		Method  string `json:"method"`
		Success *bool  `json:"success"`
		Data    struct {
			Disposition string `json:"disposition"`
		} `json:"data"`
	}
	if json.Unmarshal(line, &ev) != nil {
		return false
	}
	if ev.Type == "extension_ui_request" && isDialogUIMethod(ev.Method) && ev.ID != "" {
		_ = w.writeJSON(map[string]any{"type": "extension_ui_response", "id": ev.ID, "cancelled": true})
		return false
	}
	if ev.Type == "agent_settled" {
		return true
	}
	if ev.Type == "response" && ev.ID == "turn-1" {
		return (ev.Success != nil && !*ev.Success) || ev.Data.Disposition == "handled"
	}
	return false
}

func (w *worker) readLineCtx(ctx context.Context) ([]byte, error) {
	select {
	case r, ok := <-w.lines:
		if !ok {
			w.dead.Store(true)
			return nil, io.EOF
		}
		if r.err != nil {
			w.dead.Store(true)
		}
		return r.line, r.err
	case <-ctx.Done():
		w.dead.Store(true)
		return nil, ctx.Err()
	}
}

func (w *worker) stop() {
	w.dead.Store(true)
	if w.stdin != nil {
		_ = w.stdin.Close()
	}
	if w.cmd != nil && w.cmd.Process != nil {
		_ = signalGroup(w.cmd.Process, false)
		done := make(chan struct{})
		go func() { _ = w.cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(exitGrace):
			_ = signalGroup(w.cmd.Process, true)
			<-done
		}
		_ = signalGroup(w.cmd.Process, true)
	}
}

// Close stops every idle and active worker and removes the shared agent directory.
func (p *Pool) Close() error {
	p.mu.Lock()
	p.closed = true
	idle := p.idle
	p.idle = nil
	busy := make([]*worker, 0, len(p.busy))
	for w := range p.busy {
		busy = append(busy, w)
	}
	p.busy = map[*worker]struct{}{}
	p.mu.Unlock()
	for _, w := range idle {
		w.stop()
	}
	for _, w := range busy {
		w.stop()
	}
	p.wg.Wait()
	if p.agentDir != "" {
		return os.RemoveAll(p.agentDir)
	}
	return nil
}

func canonicalDir(dir string) string {
	if dir == "" {
		return ""
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return dir
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real
	}
	return abs
}
