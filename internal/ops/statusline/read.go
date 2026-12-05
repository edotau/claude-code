package statusline

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/servers"
	"github.com/edotau/claude-code/internal/observe/budget"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/store/ledger"
)

// ReadBudget is the hard latency ceiling for gathering local read-only statusline state.
const ReadBudget = 45 * time.Millisecond

// ProxyState describes the local router proxy daemon status read from proxy.json.
type ProxyState struct {
	Present bool   `json:"present"`
	Alive   bool   `json:"alive"`
	PID     int    `json:"pid,omitempty"`
	Addr    string `json:"addr,omitempty"`
	Status  string `json:"status"`
}

// State holds the read-only local telemetry gathered for the statusline.
type State struct {
	TodayUsage meter.Usage `json:"today_usage"`
	TodaySpend meter.Spend `json:"today_spend"`
	HasLedger  bool        `json:"has_ledger"`
	Proxy      ProxyState  `json:"proxy"`
}

// ReadOptions configures custom file paths, timeout budget, or a fixed clock for ReadState; zero values use defaults.
type ReadOptions struct {
	StateDir  string
	DBPath    string
	ProxyPath string
	Budget    time.Duration
	Now       time.Time
}

// Read gathers read-only local state from stateDir (or paths.StateDir() if empty) within ReadBudget.
func Read(ctx context.Context, stateDir string) State {
	return ReadState(ctx, ReadOptions{StateDir: stateDir})
}

// ReadState reads today's spend and proxy liveness; every probe shares one ReadBudget deadline.
func ReadState(ctx context.Context, opts ReadOptions) State {
	if ctx == nil {
		ctx = context.Background()
	}
	budgetDur := opts.Budget
	if budgetDur <= 0 {
		budgetDur = ReadBudget
	}
	ctx, cancel := context.WithTimeout(ctx, budgetDur)
	defer cancel()

	stateDir := opts.StateDir
	if stateDir == "" {
		stateDir = paths.StateDir()
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	// The proxy probe runs beside the ledger read so a contended database cannot starve it of the shared budget.
	proxy := make(chan ProxyState, 1)
	go func() { proxy <- readProxyState(ctx, stateDir, opts.ProxyPath) }()
	var st State
	st.TodayUsage, st.TodaySpend, st.HasLedger = readTodaySpend(ctx, stateDir, opts.DBPath, now)
	st.Proxy = <-proxy
	return st
}

func readTodaySpend(
	ctx context.Context,
	stateDir, explicitDB string,
	now time.Time,
) (meter.Usage, meter.Spend, bool) {
	dbPath := resolveExistingFile(explicitDB,
		filepath.Join(stateDir, "usage", "ledger.db"),
		filepath.Join(stateDir, "ledger.db"),
	)
	if dbPath == "" {
		return meter.Usage{}, meter.Spend{}, false
	}
	store, err := ledger.OpenReadOnly(ctx, dbPath, "")
	if err != nil {
		return meter.Usage{}, meter.Spend{}, false
	}
	defer func() { _ = store.Close() }()

	start, end := budget.WindowFor(meter.ScopeDay, now)
	usage, spend, err := store.Totals(ctx, ledger.Filter{Since: start, Until: end})
	if err != nil {
		return meter.Usage{}, meter.Spend{}, false
	}
	return usage, spend, true
}

type proxyRuntimeDoc struct {
	servers.ServerRuntime
	Port int `json:"port,omitempty"`
}

func readProxyState(ctx context.Context, stateDir, explicitProxy string) ProxyState {
	proxyPath := resolveExistingFile(explicitProxy,
		filepath.Join(stateDir, "harness", "proxy.json"),
		filepath.Join(stateDir, "proxy.json"),
	)
	if proxyPath == "" {
		return ProxyState{Present: false, Alive: false, Status: "off"}
	}
	raw, err := os.ReadFile(proxyPath)
	if err != nil {
		return ProxyState{Present: false, Alive: false, Status: "off"}
	}
	var doc proxyRuntimeDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return ProxyState{Present: true, Alive: false, Status: "down"}
	}
	alive := proc.AliveContext(ctx, doc.PID, doc.Start)
	status := "down"
	if alive {
		status = "up"
	}
	return ProxyState{
		Present: true,
		Alive:   alive,
		PID:     doc.PID,
		Addr:    resolveProxyAddr(doc),
		Status:  status,
	}
}

func resolveProxyAddr(doc proxyRuntimeDoc) string {
	for _, ep := range doc.Endpoints {
		if ep.Addr != "" {
			return ep.Addr
		}
	}
	if doc.Port > 0 {
		return "127.0.0.1:" + strconv.Itoa(doc.Port)
	}
	return ""
}

func resolveExistingFile(explicit string, candidates ...string) string {
	if explicit != "" {
		if isNonEmptyRegularFile(explicit) {
			return explicit
		}
		return ""
	}
	for _, path := range candidates {
		if isNonEmptyRegularFile(path) {
			return path
		}
	}
	return ""
}

func isNonEmptyRegularFile(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}
