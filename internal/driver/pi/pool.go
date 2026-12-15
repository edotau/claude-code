package pi

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/servers"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/logx"
	"github.com/edotau/claude-code/internal/platform/proc"
)

const (
	poolModelsSchema       = "https://pi.dev/schemas/models.schema.json"
	defaultPiContextWindow = 128000
	defaultPiMaxTokens     = 16384
	defaultPiPoolMax       = 12
	workerReadyWait        = 15 * time.Second
	workerControlWait      = 5 * time.Second
)

// PoolRequest is one RPC turn on a pooled warm Pi worker; Schema, System and CodeMode apply to that turn only.
type PoolRequest struct {
	Provider        string          `json:"provider"`
	Model           string          `json:"model"`
	Effort          string          `json:"effort,omitempty"`
	Prompt          string          `json:"prompt"`
	Workdir         string          `json:"workdir,omitempty"`
	Tools           bool            `json:"tools"`
	Schema          json.RawMessage `json:"schema,omitempty"`
	System          string          `json:"system,omitempty"`
	Dispatch        string          `json:"dispatch,omitempty"`
	Owner           ids.TaskRef     `json:"owner,omitempty"`
	AgentType       string          `json:"agent_type,omitempty"`
	Try             int             `json:"try,omitempty"`
	CodeMode        string          `json:"codemode,omitempty"`
	Session         string          `json:"session,omitempty"`
	TargetProfile   string          `json:"target_profile,omitempty"`
	ReadOnly        bool            `json:"read_only,omitempty"`
	AllowedTools    []string        `json:"allowed_tools,omitempty"`
	DisallowedTools []string        `json:"disallowed_tools,omitempty"`
	MaxTurns        int             `json:"max_turns,omitempty"`
	DeadlineMS      int64           `json:"deadline_ms,omitempty"`
	ContextWindow   int             `json:"context_window,omitempty"`
	MaxOutput       int             `json:"max_output,omitempty"`
}

func (r PoolRequest) logValue() logx.Dispatch {
	return logx.Dispatch{
		AgentType: r.AgentType, Agent: ids.DispatchID(r.Dispatch).Agent(), Model: r.Model, Provider: r.Provider,
		Runner: "pi", ID: r.Dispatch,
	}
}

// PoolProviderSpec declares one (wire, profile[, surface]) provider block inside the pool's shared models.json.
type PoolProviderSpec struct {
	Wire    route.Wire
	Profile route.ProfileID
	Surface route.Surface
	BaseURL string
	Models  []string
	Facts   map[string]PoolModelFacts
}

// PoolModelCost is a model's price in USD per million tokens, as Pi's models.json carries it.
type PoolModelCost struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cacheRead"`
	CacheWrite float64 `json:"cacheWrite"`
}

// PoolModelFacts are the catalog facts that change the request body Pi sends for one model.
type PoolModelFacts struct {
	Name          string
	Reasoning     *bool
	Input         []string
	Cost          PoolModelCost
	Thinking      route.ThinkingMode
	MinEffort     route.Effort
	NoStore       bool
	FixedEffort   bool
	ContextWindow int
	MaxTokens     int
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

// PoolProviderNameForSurface names a (wire, profile[, surface]) provider inside the shared warm Pi models.json.
func PoolProviderNameForSurface(wire route.Wire, profile route.ProfileID, surface route.Surface) string {
	if surface == route.SurfaceGateway {
		return string(wire) + "-" + string(profile) + "-g"
	}
	return PoolProviderName(wire, profile)
}

type poolDocJSON struct {
	Schema    string                      `json:"$schema"`
	Providers map[string]poolProviderJSON `json:"providers"`
}

type poolProviderJSON struct {
	BaseURL string          `json:"baseUrl"`
	API     string          `json:"api"`
	APIKey  string          `json:"apiKey"`
	Models  []poolModelJSON `json:"models"`
}

type poolCompatJSON struct {
	SupportsEagerToolInputStreaming *bool `json:"supportsEagerToolInputStreaming,omitempty"`
	ForceAdaptiveThinking           *bool `json:"forceAdaptiveThinking,omitempty"`
	SupportsTemperature             *bool `json:"supportsTemperature,omitempty"`
	SupportsStore                   *bool `json:"supportsStore,omitempty"`
	SupportsStrictMode              *bool `json:"supportsStrictMode,omitempty"`
	SupportsMidConvoEffort          *bool `json:"supportsMidConvoEffort,omitempty"`
}

type poolModelJSON struct {
	ID               string          `json:"id"`
	Type             string          `json:"type"`
	Name             string          `json:"name"`
	Reasoning        bool            `json:"reasoning"`
	Input            []string        `json:"input"`
	Cost             PoolModelCost   `json:"cost"`
	ContextWindow    int             `json:"contextWindow"`
	MaxTokens        int             `json:"maxTokens"`
	Compat           *poolCompatJSON `json:"compat,omitempty"`
	ThinkingLevelMap map[string]any  `json:"thinkingLevelMap,omitempty"`
}

// BuildPoolModelsJSON builds a multi-provider models.json for warm Pi RPC workers.
func BuildPoolModelsJSON(keyEnv string, specs []PoolProviderSpec) ([]byte, error) {
	providers := make(map[string]poolProviderJSON, len(specs))
	for _, sp := range specs {
		api, ok := piAPI[sp.Wire]
		if !ok || sp.BaseURL == "" || len(sp.Models) == 0 {
			continue
		}
		base := normalizeEndpoint(sp.Wire, sp.BaseURL)
		models := make([]poolModelJSON, len(sp.Models))
		for i, id := range sp.Models {
			models[i] = poolModel(sp.Wire, id, sp.Facts[id])
		}
		providers[PoolProviderNameForSurface(sp.Wire, sp.Profile, sp.Surface)] = poolProviderJSON{
			BaseURL: base, API: api, APIKey: apiKeyRef(keyEnv), Models: models,
		}
	}
	if len(providers) == 0 {
		return nil, errors.New("pi pool: no providers with models")
	}
	return json.MarshalIndent(poolDocJSON{Schema: poolModelsSchema, Providers: providers}, "", " ")
}

// piLevels is Pi's thinking scale, lowest first; "off" is what the pool sets for a request without an effort.
var piLevels = []string{"off", string(route.EffortMinimal), string(route.EffortLow), string(route.EffortMedium),
	string(route.EffortHigh), string(route.EffortXHigh), "max"}

// poolModel is one models.json entry shaped by the model's catalog facts for the provider's wire.
func poolModel(wire route.Wire, id string, f PoolModelFacts) poolModelJSON {
	model := poolModelJSON{
		ID:            id,
		Type:          "chat",
		Name:          cmp.Or(f.Name, id),
		Reasoning:     f.Reasoning == nil || *f.Reasoning,
		Input:         poolInput(f.Input),
		Cost:          f.Cost,
		ContextWindow: cmp.Or(f.ContextWindow, defaultPiContextWindow),
		MaxTokens:     cmp.Or(f.MaxTokens, defaultPiMaxTokens),
		Compat:        poolCompat(wire, f),
	}
	if n := slices.Index(piLevels, string(f.MinEffort)); wire == route.WireResponses && n > 0 {
		model.ThinkingLevelMap = unsupportedLevels(n)
	}
	return model
}

// poolCompat is the explicit per-wire compat block, or nil for a wire with no Pi compat switches.
func poolCompat(wire route.Wire, f PoolModelFacts) *poolCompatJSON {
	adaptive := f.Thinking.Adaptive()
	switch wire {
	case route.WireAnthropic:
		return &poolCompatJSON{
			SupportsEagerToolInputStreaming: flag(false),
			ForceAdaptiveThinking:           flag(adaptive),
			SupportsTemperature:             flag(!adaptive),
		}
	case route.WireOpenAI:
		return &poolCompatJSON{SupportsStore: flag(!f.NoStore), SupportsStrictMode: flag(!f.NoStore)}
	case route.WireResponses:
		return &poolCompatJSON{SupportsMidConvoEffort: flag(!f.FixedEffort)}
	}
	return nil
}

var defaultPoolInput = []string{"text"}

// poolInput returns the model's input kinds; the result is only marshaled and must not be mutated.
func poolInput(in []string) []string {
	if len(in) == 0 {
		return defaultPoolInput
	}
	return in
}

var (
	levelMu    sync.Mutex
	levelCache [8]map[string]any
)

// unsupportedLevels is the shared null-level map for the n lowest Pi levels; Pi clamps a null level upward.
func unsupportedLevels(n int) map[string]any {
	levelMu.Lock()
	defer levelMu.Unlock()
	if levelCache[n] == nil {
		levels := make(map[string]any, n)
		for _, lvl := range piLevels[:n] {
			levels[lvl] = nil
		}
		levelCache[n] = levels
	}
	return levelCache[n]
}

var flagTrue, flagFalse = true, false

// flag returns a shared read-only pointer to b; compat flags are only marshaled and must not be mutated.
func flag(b bool) *bool {
	if b {
		return &flagTrue
	}
	return &flagFalse
}

// WritePoolAgentDir writes a shared models.json and the staged Pi extension into a private temp agent directory.
func WritePoolAgentDir(models []byte, hookBin string) (string, error) {
	dir, err := os.MkdirTemp("", "pi-pool-")
	if err != nil {
		return "", fmt.Errorf("pi pool: agent dir: %w", err)
	}
	if err := fsx.WriteAtomic(filepath.Join(dir, "models.json"), models, 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("pi pool: write models.json: %w", err)
	}
	if err := fsx.WriteAtomic(filepath.Join(dir, "settings.json"), settingsJSON(subagents.LaunchSpec{}, ""), 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("pi pool: write settings.json: %w", err)
	}
	if _, err := stageExtension(dir, hookBin); err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("pi pool: %w", err)
	}
	return dir, nil
}

// PoolOptions tunes warm floor, idle worker reaping, and structured logging for a Pool.
type PoolOptions struct {
	WarmFloor    int
	IdleTTL      time.Duration
	Logger       *logx.Logger
	Instructions []string
	IPC          IPCHandlers
	Records      string
}

// Pool manages pre-warmed `pi --mode rpc --no-session` workers for instant dispatch reuse.
type Pool struct {
	bin          string
	agentDir     string
	sessionDir   string
	instructions []string
	env          []string
	maxWorkers   int
	warmFloor    int
	idleTTL      time.Duration
	logger       *logx.Logger

	mu       sync.Mutex
	closed   bool
	done     chan struct{}
	idle     []*worker
	busy     map[*worker]struct{}
	spawning int
	starting map[workerSpot]int
	hits     atomic.Int64
	misses   atomic.Int64
	seq      atomic.Int64
	wg       sync.WaitGroup
	active   map[string]*worker
	ipc      IPCHandlers
	records  string
	holder   servers.Holder
	muxOnce  sync.Once
	mux      *IPCMux
	scratch  string
}

// workerSpot is what a warm worker is started for: a turn takes one only in its own folder.
type workerSpot struct {
	cwd   string
	tools bool
}

// livePools are this process's open pools, so a pooled session can steer the one running its dispatch.
var livePools = struct {
	sync.Mutex
	set map[*Pool]struct{}
}{set: map[*Pool]struct{}{}}

var errNoActiveTurn = errors.New("pi pool: no active pooled turn for dispatch")

var errWorkerStopped = errors.New("pi pool: worker stopped")

type workerLine struct {
	line []byte
	err  error
}

type worker struct {
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	lines    chan workerLine
	quit     chan struct{}
	stderr   tail
	cwd      string
	tools    bool
	fresh    bool
	lastUsed time.Time
	dead     atomic.Bool
	stopOnce sync.Once
	cmdCh    chan workerCmd
	ui       func(context.Context, json.RawMessage) (map[string]any, error)
	life     context.Context
	end      context.CancelFunc
	rec      *workerRecord
}

// workerCmd is one JSONL line for the worker's writer goroutine and the channel that reports its write.
type workerCmd struct {
	line []byte
	done chan error
}

// NewPool returns a warm Pi RPC worker pool backed by bin and a shared agentDir, configured with opts.
func NewPool(bin, agentDir, sessionDir string, env []string, maxWorkers int, opts PoolOptions) *Pool {
	if maxWorkers <= 0 {
		maxWorkers = defaultPiPoolMax
	}
	floor := max(opts.WarmFloor, 0)
	if floor > maxWorkers {
		floor = maxWorkers
	}
	logger := opts.Logger
	if logger == nil {
		logger = logx.Default().Component("pi.pool")
	}
	p := &Pool{
		bin: bin, agentDir: agentDir, sessionDir: sessionDir, env: append([]string{}, env...),
		maxWorkers: maxWorkers, warmFloor: floor, idleTTL: opts.IdleTTL, logger: logger,
		instructions: slices.Clone(opts.Instructions), ipc: opts.IPC, records: opts.Records, holder: holderSelf(),
		busy: map[*worker]struct{}{}, done: make(chan struct{}), active: map[string]*worker{},
	}
	livePools.Lock()
	livePools.set[p] = struct{}{}
	livePools.Unlock()
	if p.idleTTL > 0 {
		p.wg.Add(1)
		go p.trimLoop()
	}
	return p
}

// UpdateModels atomically rewrites the shared models.json that workers read when they start.
func (p *Pool) UpdateModels(models []byte) error {
	if p.agentDir == "" {
		return errors.New("pi pool: no agent dir")
	}
	if !json.Valid(models) {
		return errors.New("pi pool: models.json is not valid JSON")
	}
	if err := fsx.WriteAtomic(filepath.Join(p.agentDir, "models.json"), models, 0o600); err != nil {
		return fmt.Errorf("pi pool: update models.json: %w", err)
	}
	return nil
}

// trimLoop reaps expired idle workers on a timer: acquire and release alone never run in a pool that went quiet.
func (p *Pool) trimLoop() {
	defer p.wg.Done()
	tick := time.NewTicker(max(p.idleTTL/4, time.Second))
	defer tick.Stop()
	for {
		select {
		case <-p.done:
			return
		case now := <-tick.C:
			p.mu.Lock()
			expired := p.takeExpiredIdleLocked(now)
			p.mu.Unlock()
			stopWorkers(expired)
		}
	}
}

// Warm starts one warm worker for (cwd, tools) in the background if under capacity.
func (p *Pool) Warm(cwd string, tools bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.startLocked(workerSpot{cwd, tools})
}

// Ensure tops (cwd, tools) up to want warm workers; ready counts those up or starting before, started the new ones.
func (p *Pool) Ensure(cwd string, tools bool, want int) (ready, started int) {
	spot := workerSpot{cwd, tools}
	p.mu.Lock()
	defer p.mu.Unlock()
	ready = p.starting[spot]
	for _, w := range p.idle {
		if w.cwd == cwd && w.tools == tools && !w.dead.Load() {
			ready++
		}
	}
	for ready+started < want && p.startLocked(spot) {
		started++
	}
	return ready, started
}

// Drop stops the idle workers started in dirs, so those folders can be removed, and returns how many it stopped.
func (p *Pool) Drop(dirs []string) int {
	p.mu.Lock()
	var gone []*worker
	p.idle = slices.DeleteFunc(p.idle, func(w *worker) bool {
		if !slices.Contains(dirs, w.cwd) {
			return false
		}
		gone = append(gone, w)
		return true
	})
	p.mu.Unlock()
	var wg sync.WaitGroup
	for _, w := range gone {
		wg.Go(w.stop)
	}
	wg.Wait()
	return len(gone)
}

// startLocked starts one worker in the background; false when the pool is closed or full.
func (p *Pool) startLocked(spot workerSpot) bool {
	if p.closed || len(p.idle)+len(p.busy)+p.spawning >= p.maxWorkers {
		return false
	}
	if p.starting == nil {
		p.starting = map[workerSpot]int{}
	}
	p.spawning++
	p.starting[spot]++
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		defer p.startedOne(spot)
		ctx, cancel := context.WithTimeout(context.Background(), workerReadyWait)
		defer cancel()
		w, err := p.spawnWorker(ctx, spot.cwd, spot.tools)
		if err != nil {
			p.mu.Lock()
			p.spawning--
			p.mu.Unlock()
			p.logger.Warn("warm worker spawn failed", "cwd", spot.cwd, "tools", spot.tools, "error", err)
			return
		}
		p.returnWarmIdle(w)
	}()
	return true
}

func (p *Pool) startedOne(spot workerSpot) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.starting[spot]--; p.starting[spot] <= 0 {
		delete(p.starting, spot)
	}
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
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return false, errors.New("pi pool: closed")
	}
	p.wg.Add(1)
	p.mu.Unlock()
	defer p.wg.Done()
	w, warm, err := p.acquire(ctx, req.Workdir, req.Tools)
	if err != nil {
		return false, err
	}
	if warm {
		p.hits.Add(1)
	} else {
		p.misses.Add(1)
	}
	turnLog := p.logger.DispatchAttrs(req.logValue()).With("try", req.Try, "warm", warm)
	turnLog.Debug("pi turn started")
	w.rec.lease(w.leaseFor(req, p.holder))
	clean, runErr := p.executeTurn(ctx, w, req, warm, emit)
	w.rec.lease(nil)
	if clean {
		p.release(w)
		turnLog.Debug("pi turn finished", "error", runErr)
	} else {
		p.retire(w)
		p.Warm(w.cwd, w.tools)
		turnLog.Warn("pi worker retired after turn", "error", runErr)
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
	expired := p.takeExpiredIdleLocked(time.Now())
	var picked *worker
	for i := len(p.idle) - 1; i >= 0; i-- {
		w := p.idle[i]
		if w.tools != tools || w.dead.Load() {
			continue
		}
		if tools && wantDir != "" && w.cwd != wantDir {
			continue
		}
		copy(p.idle[i:], p.idle[i+1:])
		last := len(p.idle) - 1
		p.idle[last] = nil
		p.idle = p.idle[:last]
		p.busy[w] = struct{}{}
		picked = w
		break
	}
	refill := picked != nil && len(p.idle) < p.warmFloor
	p.mu.Unlock()
	stopWorkers(expired)
	if picked != nil {
		if refill {
			p.Warm(wantDir, tools)
		}
		return picked, true, nil
	}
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
	w.lastUsed = time.Now()
	p.idle = append(p.idle, w)
	expired := p.takeExpiredIdleLocked(w.lastUsed)
	p.mu.Unlock()
	stopWorkers(expired)
}

func (p *Pool) returnWarmIdle(w *worker) {
	p.mu.Lock()
	p.spawning--
	if p.closed || w.dead.Load() || len(p.idle)+len(p.busy) >= p.maxWorkers {
		p.mu.Unlock()
		w.stop()
		return
	}
	w.lastUsed = time.Now()
	p.idle = append(p.idle, w)
	p.mu.Unlock()
}

func (p *Pool) takeExpiredIdleLocked(now time.Time) []*worker {
	if p.idleTTL <= 0 || len(p.idle) <= p.warmFloor {
		return nil
	}
	var keep, drop []*worker
	for _, w := range p.idle {
		if len(p.idle)-len(drop) > p.warmFloor && !w.lastUsed.IsZero() && now.Sub(w.lastUsed) >= p.idleTTL {
			drop = append(drop, w)
			continue
		}
		keep = append(keep, w)
	}
	p.idle = keep
	return drop
}

func stopWorkers(list []*worker) {
	for _, w := range list {
		w.stop()
	}
}

func (p *Pool) retire(w *worker) {
	p.mu.Lock()
	delete(p.busy, w)
	p.mu.Unlock()
	w.stop()
}

// workerArgv is a warm worker's Pi command line; --no-tools is avoided so the handback extension tool still activates.
func (p *Pool) workerArgv(tools bool) []string {
	argv := []string{"--mode", "rpc", "--no-session"}
	if p.sessionDir != "" {
		argv = []string{"--mode", "rpc", "--session-dir", p.sessionDir}
	}
	argv = append(argv, isolation...)
	argv = append(argv, "-e", filepath.Join(p.agentDir, extEntryFile))
	if !tools {
		argv = append(argv, "--no-builtin-tools")
	} else {
		argv = append(argv, "-e", "builtin:codemode")
		argv = append(argv, instructionArgs(p.instructions)...)
	}
	return argv
}

func (p *Pool) spawnWorker(ctx context.Context, cwd string, tools bool) (*worker, error) {
	cmd := exec.Command(p.bin, p.workerArgv(tools)...)
	if cwd != "" {
		cmd.Dir = cwd
	}
	cmd.Env = append(append(append([]string{}, p.env...), p.ipcEnv()...),
		"PI_CODING_AGENT_DIR="+p.agentDir, "PI_OFFLINE=1", "PI_SKIP_VERSION_CHECK=1")
	sid := p.newServerID()
	if sid != "" {
		cmd.Env = append(cmd.Env, servers.ServerIDEnv+"="+string(sid))
	}
	proc.PrepareGroup(cmd)
	cmd.WaitDelay = exitGrace
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("pi pool: stdin: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("pi pool: stdout: %w", err)
	}
	w := &worker{
		cmd: cmd, stdin: stdin, lines: make(chan workerLine, 64), quit: make(chan struct{}),
		cwd: canonicalDir(cwd), tools: tools, fresh: true, lastUsed: time.Now(),
		cmdCh: make(chan workerCmd, 16), ui: p.ipc.UI,
	}
	w.life, w.end = context.WithCancel(context.Background())
	cmd.Stderr = &w.stderr
	if err := cmd.Start(); err != nil {
		w.end()
		return nil, fmt.Errorf("pi pool: start: %w", err)
	}
	w.rec = p.recordWorker(sid, cmd.Process.Pid)
	go w.readLoop(stdout)
	go w.writeLoop()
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
		select {
		case w.lines <- workerLine{line: bytes.TrimSpace(line), err: err}:
		case <-w.quit:
			return
		}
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
	skipNew := w.fresh && req.Session == ""
	w.fresh = false
	if !skipNew {
		if err := w.openSession(cctx, id, p.sessionDir, req.Session); err != nil {
			return false, err
		}
	}
	wantSession := p.sessionDir != "" || req.Session != ""
	session, err := w.configureTurn(cctx, id, req, wantSession, p.logger)
	if err != nil {
		return false, err
	}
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
	p.markActive(req.Dispatch, w)
	defer p.clearActive(req.Dispatch, w)
	return w.streamUntilSettled(ctx, emit)
}

// configureTurn pipelines set_model, set_thinking_level, and optional get_state in one burst over w.stdin.
func (w *worker) configureTurn(
	ctx context.Context, id int64, req PoolRequest, wantSession bool, logger *logx.Logger,
) (string, error) {
	smID, thID, gsID := fmt.Sprintf("sm-%d", id), fmt.Sprintf("th-%d", id), ""
	level := cmp.Or(req.Effort, "off")
	cmds := []map[string]any{
		{"id": smID, "type": "set_model", "provider": req.Provider, "modelId": req.Model},
		{"id": thID, "type": "set_thinking_level", "level": level},
	}
	if wantSession {
		gsID = fmt.Sprintf("gs-%d", id)
		cmds = append(cmds, map[string]any{"id": gsID, "type": "get_state"})
	}
	for _, cmd := range cmds {
		if err := w.writeJSON(cmd); err != nil {
			return "", err
		}
	}
	return w.awaitConfigureTurn(ctx, req, level, smID, thID, gsID, len(cmds), logger)
}

func (w *worker) awaitConfigureTurn(
	ctx context.Context, req PoolRequest, level, smID, thID, gsID string, pending int, logger *logx.Logger,
) (string, error) {
	var session string
	var smErr error
	for pending > 0 {
		line, err := w.readLineCtx(ctx)
		if err != nil {
			return "", err
		}
		var ev struct {
			Type    string `json:"type"`
			ID      string `json:"id"`
			Method  string `json:"method"`
			Success *bool  `json:"success"`
			Error   string `json:"error"`
			Data    struct {
				Cancelled bool   `json:"cancelled"`
				SessionID string `json:"sessionId"`
			} `json:"data"`
		}
		if json.Unmarshal(line, &ev) != nil || w.cancelDialog(ev.Type, ev.Method, ev.ID, line) || ev.Type != "response" {
			continue
		}
		switch ev.ID {
		case smID:
			pending--
			if ev.Success != nil && !*ev.Success {
				smErr = fmt.Errorf("pi rpc set_model: %s", ev.Error)
			}
		case thID:
			pending--
			if ev.Success != nil && !*ev.Success && logger != nil {
				logger.DispatchAttrs(req.logValue()).Warn("pi set_thinking_level failed", "level", level, "error", ev.Error)
			}
		case gsID:
			if gsID != "" {
				pending--
				session = ev.Data.SessionID
			}
		}
	}
	return session, smErr
}

// openSession starts a fresh session, or loads the file of the session this turn continues.
func (w *worker) openSession(ctx context.Context, id int64, dir, session string) error {
	if session == "" {
		return w.control(ctx, map[string]any{"id": fmt.Sprintf("ns-%d", id), "type": "new_session"})
	}
	path := sessionFile(dir, session)
	if path == "" {
		return fmt.Errorf("pi pool: no session file for %q", session)
	}
	return w.control(ctx, map[string]any{"id": fmt.Sprintf("ss-%d", id), "type": "switch_session", "sessionPath": path})
}

// prepareTurn sends one combined /turn-setup command for system text, trace headers, codemode, tools, and pacing.
func (w *worker) prepareTurn(ctx context.Context, id int64, req PoolRequest) error {
	if len(req.Schema) == 0 && req.System == "" && req.Dispatch == "" && req.CodeMode == "" && req.AgentType == "" &&
		!req.ReadOnly && len(req.DisallowedTools) == 0 && len(req.AllowedTools) == 0 &&
		req.MaxTurns <= 0 && req.DeadlineMS <= 0 {
		return nil
	}
	msg, err := poolSetupPrompt(req)
	if err != nil {
		return err
	}
	return w.control(ctx, map[string]any{"id": fmt.Sprintf("su-%d", id), "type": "prompt", "message": msg})
}

// writeJSON queues cmd for the writer goroutine and waits for its write.
func (w *worker) writeJSON(cmd map[string]any) error { return w.send(context.Background(), cmd) }

// send queues one JSONL command; commands from the turn and from Steer pipeline through cmdCh without a lock.
func (w *worker) send(ctx context.Context, cmd map[string]any) error {
	raw, err := json.Marshal(cmd)
	if err != nil {
		return err
	}
	c := workerCmd{line: append(raw, '\n'), done: make(chan error, 1)}
	select {
	case w.cmdCh <- c:
	case <-w.quit:
		return errWorkerStopped
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-c.done:
		return err
	case <-w.quit:
		return errWorkerStopped
	case <-ctx.Done():
		return ctx.Err()
	}
}

// writeLoop is the worker's one stdin writer; stop closes stdin, which also fails a blocked write.
func (w *worker) writeLoop() {
	for {
		select {
		case c := <-w.cmdCh:
			_, err := w.stdin.Write(c.line)
			c.done <- err
		case <-w.quit:
			return
		}
	}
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
			Method  string `json:"method"`
			Success *bool  `json:"success"`
			Error   string `json:"error"`
			Data    struct {
				Cancelled bool `json:"cancelled"`
			} `json:"data"`
		}
		if json.Unmarshal(line, &ev) != nil {
			continue
		}
		if w.cancelDialog(ev.Type, ev.Method, ev.ID, line) || ev.Type != "response" || ev.ID != wantID {
			continue
		}
		if ev.Success != nil && !*ev.Success {
			return fmt.Errorf("pi rpc %s: %s", cmd["type"], ev.Error)
		}
		if ev.Data.Cancelled {
			return fmt.Errorf("pi rpc %s: cancelled by an extension", cmd["type"])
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

// cancelDialog answers an extension_ui_request: a wired UI handler gets each request, else dialogs are cancelled.
func (w *worker) cancelDialog(typ, method, id string, line []byte) bool {
	if typ != "extension_ui_request" {
		return false
	}
	dialog := isDialogUIMethod(method) && id != ""
	if w.ui == nil {
		if dialog {
			_ = w.writeJSON(map[string]any{"type": "extension_ui_response", "id": id, "cancelled": true})
		}
		return dialog
	}
	raw := slices.Clone(line)
	go func() {
		out := answerUI(w.life, w.ui, raw)
		if !dialog {
			return
		}
		resp := maps.Clone(out)
		resp["type"], resp["id"] = "extension_ui_response", id
		_ = w.writeJSON(resp)
	}()
	return dialog
}

// inspectStreamLine cancels blocking extension UI dialogs and reports whether the turn has settled.
func (w *worker) inspectStreamLine(line []byte) bool {
	if !bytes.Contains(line, []byte("agent_settled")) &&
		!bytes.Contains(line, []byte("extension_ui_request")) &&
		!bytes.Contains(line, []byte(`"response"`)) {
		return false
	}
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
	if w.cancelDialog(ev.Type, ev.Method, ev.ID, line) {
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
	w.stopOnce.Do(func() {
		w.dead.Store(true)
		if w.end != nil {
			w.end()
		}
		if w.quit != nil {
			close(w.quit)
		}
		if w.stdin != nil {
			_ = w.stdin.Close()
		}
		if w.cmd != nil && w.cmd.Process != nil {
			_ = proc.SignalGroup(w.cmd.Process, false)
			done := make(chan struct{})
			go func() { _ = w.cmd.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(exitGrace):
				_ = proc.SignalGroup(w.cmd.Process, true)
				<-done
			}
			_ = proc.SignalGroup(w.cmd.Process, true)
		}
		w.rec.remove()
	})
}

// Close stops every idle and active worker and removes the shared agent directory.
func (p *Pool) Close() error {
	p.mu.Lock()
	if !p.closed {
		close(p.done)
	}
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
	livePools.Lock()
	delete(livePools.set, p)
	livePools.Unlock()
	p.muxOnce.Do(func() {})
	if p.mux != nil {
		_ = p.mux.Close()
	}
	if p.scratch != "" {
		_ = os.RemoveAll(p.scratch)
	}
	if p.agentDir != "" {
		return os.RemoveAll(p.agentDir)
	}
	return nil
}

// ipcEnv starts the pool's IPC mux on first use and returns its CLAUDE_CODE_PI_IPC_SOCK assignment, if any.
func (p *Pool) ipcEnv() []string {
	p.muxOnce.Do(func() {
		if p.agentDir == "" {
			return
		}
		mux, scratch, err := startStagedMux(p.agentDir, p.ipc)
		if err != nil {
			p.logger.Warn("pi ipc mux not started; extensions fail open", "error", err)
			return
		}
		p.mux, p.scratch = mux, scratch
	})
	if p.mux == nil {
		return nil
	}
	return []string{p.mux.Env()}
}

func (p *Pool) markActive(dispatchID string, w *worker) {
	if dispatchID == "" {
		return
	}
	p.mu.Lock()
	p.active[dispatchID] = w
	p.mu.Unlock()
}

func (p *Pool) clearActive(dispatchID string, w *worker) {
	p.mu.Lock()
	if p.active[dispatchID] == w {
		delete(p.active, dispatchID)
	}
	p.mu.Unlock()
}

func (p *Pool) activeWorker(dispatchID string) *worker {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.active[dispatchID]
}

// Steer sends a steering message to the worker running dispatchID's turn; it waits only for the stdin write.
func (p *Pool) Steer(ctx context.Context, dispatchID, message string) error {
	if dispatchID == "" || strings.TrimSpace(message) == "" {
		return errors.New("pi pool: steer needs a dispatch id and a message")
	}
	w := p.activeWorker(dispatchID)
	if w == nil {
		return fmt.Errorf("%w %q", errNoActiveTurn, dispatchID)
	}
	return w.send(ctx, map[string]any{"type": "steer", "message": message})
}

// steerLivePools steers dispatchID on whichever open pool in this process is running it.
func steerLivePools(ctx context.Context, dispatchID, message string) error {
	livePools.Lock()
	pools := slices.Collect(maps.Keys(livePools.set))
	livePools.Unlock()
	for _, p := range pools {
		if p.activeWorker(dispatchID) != nil {
			return p.Steer(ctx, dispatchID, message)
		}
	}
	return fmt.Errorf("%w %q", errNoActiveTurn, dispatchID)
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
