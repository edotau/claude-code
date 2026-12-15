// Package remember is the memory hook module: index and recall injection, automatic reindex, capture and meditate.
// Every action is advisory; the module never denies, blocks or asks.
package remember

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/jev"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/redact"
	"github.com/edotau/claude-code/internal/platform/semroute"
)

// Defaults for the zero fields of Options.
const (
	moduleName             = "remember"
	defaultMaxBytes        = 2400 // shared per-prompt budget (keeps recall concise)
	defaultIndexBytes      = 2000
	defaultLimit           = 5
	defaultMeditateEvery   = 24 * time.Hour
	defaultMeditateTimeout = 3 * time.Second
	rememberJevTimeout     = 1000 * time.Millisecond
	detachedJevTimeout     = 5 * time.Second // outside the hook a queued model can be waited for
	subagentBytes          = 1024
	subagentLimit          = 3
)

// Options configures the module; zero fields take the defaults and the harness memory and state paths.
type Options struct {
	MemoryDir       string // notes directory; default <ConfigDir>/memory
	DBPath          string // bank database; default <StateDir>/memory/memory.db
	StateDir        string // harness state root; candidates.jsonl and meditate.json live under memory/
	PlansDir        string
	DraftsDir       string
	VaultEnv        map[string]string
	MaxBytes        int              // byte budget for one injected recall block; default 3000
	IndexBytes      int              // byte budget for the SessionStart MEMORY.md excerpt; default 4000
	IndexRows       int              // MEMORY.md row cap passed to WriteIndex; 0 keeps every row
	Agent           string           // CLAUDE_CODE_HOOK_AGENT of the session: "" is Claude Code; picks which handoffs it loads and writes
	Dispatched      bool             // the session is a dispatched child: SessionStart carries a short index excerpt only
	Limit           int              // most hits per prompt recall; default 5
	MeditateEvery   time.Duration    // meditate interval; default 24h
	MeditateTimeout time.Duration    // upper bound on one meditate pass; default 3s
	Resolver        graph.Resolver   // optional codegraph resolver for stale code citations; nil checks note links only
	Scrubber        *redact.Scrubber // optional vault-aware scrubber for captured text; default masks built-in tokens
	Jev             *jev.Client      // optional Open-Jev client for recall filtering and semantic capture; nil disables
	// DetachCapture starts the Stop-time semantic capture outside the hook; nil, or an error, runs it inline.
	DetachCapture func(event.HookInput) error
	DetachScreen  Detacher
	Now           func() time.Time
}

// Detacher starts a prompt's Jev injection screen outside the hook; nil, or an error, screens inline instead.
type Detacher func(event.HookInput) error

// handler is the remember module; it holds only resolved options, so one value serves every event.
type handler struct {
	opts Options
}

// New returns the remember hook module with defaults filled in.
func New(opts Options) event.HookHandler {
	explicitDir := strings.TrimSpace(opts.StateDir)
	o := withDefaults(opts)
	o.VaultEnv = maps.Clone(o.VaultEnv)
	if o.Jev == nil && explicitDir != "" {
		o.Jev = openRememberJev(explicitDir, rememberJevTimeout)
	}
	if o.Scrubber == nil {
		o.Scrubber = redact.NewScrubber()
	}
	return &handler{opts: o}
}

func openRememberJev(stateDir string, timeout time.Duration) *jev.Client {
	opt, ok := proc.ReadJevOptIn(stateDir)
	if !ok || !opt.HasModule(moduleName) {
		return nil
	}
	client, err := jev.NewClient(opt.Endpoint, timeout)
	if err != nil {
		return nil
	}
	return client.WithSkip(func() error {
		if _, active, reason := proc.JevGuard(stateDir, moduleName); !active {
			return errors.New("jev: " + reason)
		}
		return nil
	})
}

// withDefaults fills zero option fields.
func withDefaults(o Options) Options {
	memDir, dbPath := bank.DefaultPaths()
	if o.MemoryDir == "" {
		o.MemoryDir = memDir
	}
	if o.DBPath == "" {
		o.DBPath = dbPath
	}
	if o.StateDir == "" {
		o.StateDir = paths.StateDir()
	}
	if o.MaxBytes <= 0 {
		o.MaxBytes = defaultMaxBytes
	}
	if o.IndexBytes <= 0 {
		o.IndexBytes = defaultIndexBytes
	}
	if o.IndexRows <= 0 {
		o.IndexRows = bank.DefaultIndexRows
	}
	if o.Limit <= 0 {
		o.Limit = defaultLimit
	}
	if o.MeditateEvery <= 0 {
		o.MeditateEvery = defaultMeditateEvery
	}
	if o.MeditateTimeout <= 0 {
		o.MeditateTimeout = defaultMeditateTimeout
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return o
}

// Name returns the module name.
func (h *handler) Name() string { return moduleName }

// Concurrent reports that remember never rewrites ToolInput and may run in parallel with siblings.
func (h *handler) Concurrent() bool { return true }

// Budget extends the handler deadline on Jev-capable events when opt-in Jev is active.
func (h *handler) Budget(ev event.HookEvent) time.Duration {
	if h.opts.Jev == nil {
		return 0
	}
	switch ev {
	case event.UserPromptSubmit, event.SubagentStart, event.Stop, event.PreCompact, event.SessionEnd:
		return rememberJevTimeout + 250*time.Millisecond
	default:
		return 0
	}
}

// Events lists every event the module handles.
func (h *handler) Events() []event.HookEvent {
	return []event.HookEvent{
		event.SessionStart, event.UserPromptSubmit, event.PreToolUse, event.PostToolUse,
		event.SubagentStart, event.Stop, event.PreCompact, event.SessionEnd,
	}
}

// Handle routes one event; a failure still returns an allow decision so the runtime can log it and continue.
func (h *handler) Handle(ctx context.Context, in event.HookInput) (event.HookDecision, error) {
	start := time.Now()
	dec, err := h.dispatch(ctx, in)
	if !dec.Action.IsValid() {
		dec.Action = event.ActionAllow
	}
	dec.Module = moduleName
	dec.ElapsedMS = float64(time.Since(start).Microseconds()) / 1000
	return dec, err
}

// dispatch picks the handler for the event.
func (h *handler) dispatch(ctx context.Context, in event.HookInput) (event.HookDecision, error) {
	if in.Event == event.UserPromptSubmit || in.Event == event.Stop {
		h.touchSeen(in.SessionID)
	}
	switch in.Event {
	case event.SessionStart:
		return h.onStart(ctx, in)
	case event.UserPromptSubmit:
		return h.onPrompt(ctx, in)
	case event.PreToolUse:
		return h.onTool(ctx, in)
	case event.PostToolUse:
		return h.onWrite(ctx, in)
	case event.SubagentStart:
		return h.onSubagent(ctx, in)
	case event.Stop, event.PreCompact:
		return h.onCapture(ctx, in)
	case event.SessionEnd:
		return h.onSessionEnd(ctx, in)
	}
	return allow(), nil
}

// allow is the no-op decision.
func allow() event.HookDecision { return event.HookDecision{Action: event.ActionAllow} }

// withContext injects text into the model context, or allows when there is nothing to say.
func withContext(text string) event.HookDecision {
	if strings.TrimSpace(text) == "" {
		return allow()
	}
	return event.HookDecision{Action: event.ActionContext, AdditionalContext: text}
}

// notify shows a one-line advisory to the user, or allows when there is nothing to say.
func notify(text string) event.HookDecision {
	if strings.TrimSpace(text) == "" {
		return allow()
	}
	return event.HookDecision{Action: event.ActionNotify, SystemMessage: text}
}

// openRead opens the bank read-only; missing DB skips quietly. Callers that run semantic recall attach semroute lazily.
func (h *handler) openRead() (*bank.Store, error) {
	if _, err := os.Stat(h.opts.DBPath); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return bank.OpenReadOnly(h.opts.MemoryDir, h.opts.DBPath)
}

func (h *handler) semanticTable() *semroute.Table {
	if h.opts.StateDir == "" {
		return nil
	}
	tbl, err := semroute.Shared(semroute.DefaultPath(h.opts.StateDir))
	if err != nil {
		return nil
	}
	return tbl
}

// memState is <StateDir>/memory, where the module's own files live beside memory.db.
func (h *handler) memState(name string) string {
	return filepath.Join(h.opts.StateDir, "memory", name)
}

// repoOf returns the checkout root and its repo name, or empty strings outside a git checkout.
// The name is paths.RepoName (origin's name), the one plans and note frontmatter use, not the folder's.
func repoOf(cwd string) (root, name string) {
	if cwd == "" {
		return "", ""
	}
	root, err := paths.RepoRoot(cwd)
	if err != nil {
		return "", ""
	}
	return root, paths.RepoName(root)
}

// sameDir reports whether two paths name one directory once links are resolved; an unresolvable path matches nothing.
func sameDir(a, b string) bool {
	ca, errA := fsx.Canonical(a)
	cb, errB := fsx.Canonical(b)
	return a != "" && b != "" && errA == nil && errB == nil && ca == cb
}

// relUnder returns target relative to root in slash form when target lies inside root.
func relUnder(root, target string) (string, bool) {
	if root == "" || target == "" {
		return "", false
	}
	croot, err := fsx.Canonical(root)
	if err != nil {
		return "", false
	}
	ctarget, err := fsx.Canonical(target)
	if err != nil {
		return "", false
	}
	rel, err := filepath.Rel(croot, ctarget)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

// toolPath reads the file a tool call names, resolving a relative path against cwd.
func toolPath(in event.HookInput) string {
	p := in.ToolPath()
	if p == "" {
		return ""
	}
	if !filepath.IsAbs(p) && in.CWD != "" {
		p = filepath.Join(in.CWD, p)
	}
	return filepath.Clean(p)
}

// closeStore closes a store and joins its error onto err.
func closeStore(s *bank.Store, err *error) {
	if s != nil {
		*err = errors.Join(*err, s.Close())
	}
}
