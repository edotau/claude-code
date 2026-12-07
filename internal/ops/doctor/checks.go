package doctor

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/observe/audit"
	"github.com/edotau/claude-code/internal/observe/telemetry"
	"github.com/edotau/claude-code/internal/ops/desktop"
	"github.com/edotau/claude-code/internal/ops/remote"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/instruction"
)

const (
	// hookBinaryLimit is the harness-hook size budget (27 MiB).
	hookBinaryLimit = 27 << 20
	// doctorSSHTimeout is the ssh connect timeout of the tailnet probe; a probe is bounded by twice this.
	doctorSSHTimeout = 2 * time.Second
	MaskProbeTimeout = time.Second
)

// Output is the check report; the hooks area adds its timing table, which is not a pass or fail row.
type Output struct {
	Report
	Telemetry *HooksReport `json:"telemetry,omitempty"`
}

// UserHome is empty when the home directory is unknown; the hooks check reports that case itself.
func UserHome() string {
	home, _ := os.UserHomeDir()
	return home
}

// CheckHookErrors counts module errors recorded since the installed hook binary was built; older rows are history.
func CheckHookErrors(context.Context) []Finding {
	hookd := filepath.Join(paths.ConfigDir(), "bin", ".hookd")
	info, err := os.Stat(hookd)
	if err != nil {
		return []Finding{{Status: StatusSkip, Summary: "hook binary not installed", Detail: hookd}}
	}
	built := info.ModTime()
	var out []Finding
	for _, file := range ObserveFiles("telemetry") {
		faults, err := telemetry.NewRecorder(file).HookFaults(built)
		if err != nil {
			out = append(out, Finding{Status: StatusWarn, Summary: "telemetry unreadable: " + file, Detail: err.Error()})
		}
		for _, f := range faults {
			out = append(out, Finding{
				Status:  StatusWarn,
				Summary: fmt.Sprintf("%s %s: %s at %s", f.SubKind, f.Name, f.Error, f.Timestamp.Local().Format("01-02 15:04:05")),
				Detail:  f.Detail,
			})
		}
	}
	if len(out) == 0 {
		summary := "no module errors since the hook binary was built, " + built.Local().Format("01-02 15:04")
		return []Finding{{Status: StatusOK, Summary: summary}}
	}
	return out
}

// MCPSources lists every file that can declare an MCP server, Claude Desktop's included.
func MCPSources(opts Options) []MCPSource {
	sources := []MCPSource{
		{Name: "Code settings", Path: filepath.Join(opts.ConfigDir, "settings.json")},
		{Name: "Code config", Path: filepath.Join(opts.ConfigDir, ".claude.json")},
		{Name: "Code MCP", Path: filepath.Join(opts.ConfigDir, ".mcp.json")},
	}
	if opts.RepoRoot != opts.ConfigDir {
		sources = append(sources, MCPSource{Name: "Code project", Path: filepath.Join(opts.RepoRoot, ".mcp.json")})
	}
	// With an explicit config root Claude Code reads no ~/.claude.json, so neither does this inventory.
	if os.Getenv("CLAUDE_CONFIG_DIR") == "" {
		if home, err := os.UserHomeDir(); err == nil {
			sources = append(sources, MCPSource{Name: "Code home", Path: filepath.Join(home, ".claude.json")})
		}
	}
	if location, err := desktop.Locate(); err == nil {
		sources = append(sources, MCPSource{Name: "Desktop", Path: location.Path})
	}
	return sources
}

// CheckManifest reports whether rules/manifest.json decodes and passes the instruction schema; absent is a skip.
func CheckManifest(path string) []Finding {
	m, err := instruction.LoadManifest(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return []Finding{{Status: StatusSkip, Summary: "rules/manifest.json is absent", Detail: path}}
	case err != nil:
		return []Finding{{Status: StatusFail, Summary: "rules/manifest.json does not parse",
			Detail: err.Error()}}
	}
	return []Finding{{Status: StatusOK,
		Summary: fmt.Sprintf("rules/manifest.json parses (schema %d, %d sources)", m.Schema, len(m.Sources))}}
}

// InstalledBinaries lists the three binaries under their installed names; only .hookd has a size budget.
func InstalledBinaries() []Binary {
	exe, err := os.Executable()
	if err != nil {
		return nil
	}
	dir := filepath.Dir(exe)
	return []Binary{
		{Path: filepath.Join(dir, "claude-code")},
		{Path: filepath.Join(dir, ".hookd"), MaxBytes: hookBinaryLimit},
		{Path: filepath.Join(dir, ".rtkwrap")},
	}
}

// SelectChecks keeps the checks whose name or group was asked for and returns the names that matched nothing.
func SelectChecks(checks []Check, names []string) (selected []Check, unknown []string) {
	matched := map[string]bool{}
	for _, c := range checks {
		if slices.Contains(names, c.Name()) || slices.Contains(names, c.Group()) {
			selected = append(selected, c)
		}
		matched[c.Name()], matched[c.Group()] = true, true
	}
	for _, n := range names {
		if !matched[n] {
			unknown = append(unknown, n)
		}
	}
	return selected, unknown
}

// Badge pads the status to four columns before painting so colored and plain output align the same.
func Badge(theme ansi.Theme, st Status) string {
	padded := fmt.Sprintf("%-4s", st)
	switch st {
	case StatusOK:
		return theme.OK(padded)
	case StatusWarn:
		return theme.Warn(padded)
	case StatusFail:
		return theme.Err(padded)
	default:
		return theme.Dim(padded)
	}
}

// ObserveFiles lists <state>/<kind>/*.jsonl and <state>/observe/<kind>/*.jsonl, the day-file layouts writers use.
func ObserveFiles(kind string) []string {
	var out []string
	for _, dir := range []string{filepath.Join(paths.StateDir(), kind), filepath.Join(paths.StateDir(), "observe", kind)} {
		matches, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
		out = append(out, matches...)
	}
	slices.Sort(out)
	return out
}

// HookStat is one hook module's timings for one event; Bytes is the total context it added.
type HookStat struct {
	Event  string  `json:"event"`
	Module string  `json:"module"`
	Count  int     `json:"count"`
	P50MS  float64 `json:"p50_ms"`
	P95MS  float64 `json:"p95_ms"`
	Bytes  int     `json:"context_bytes"`
	Errors int     `json:"errors"`
	// LastError is the most recent failure's time and scrubbed detail; empty when none carried one.
	LastError string    `json:"last_error,omitempty"`
	Ms        []float64 `json:"-"`
}

type HooksReport struct {
	Files     []string    `json:"files"`
	Malformed int         `json:"malformed_lines"`
	Hooks     []*HookStat `json:"hooks"`
	// Sessions are the five sessions hooks injected the most context into; the totals count every session.
	Sessions     []*SessionStat `json:"sessions"`
	SessionCount int            `json:"session_count"`
	ContextBytes int            `json:"session_context_bytes"`
	Repeats      int            `json:"session_repeats"`
}

// SessionStat is what hooks injected into one session; Repeats counts each further offer of an item already offered.
type SessionStat struct {
	Session    string `json:"session"`
	Injections int    `json:"injections"`
	Bytes      int    `json:"context_bytes"`
	Items      int    `json:"items"`
	Repeats    int    `json:"repeats"`
	offered    map[string]bool
}

// sessionRows is how many sessions the summary lists; the totals line covers the rest.
const sessionRows = 5

// AddSessionSample folds one hook row into its session; a row with no session id or no context is not an injection.
func AddSessionSample(sessions map[string]*SessionStat, e telemetry.Event, items []string) {
	if e.Session == "" || e.Bytes == 0 {
		return
	}
	st := sessions[e.Session]
	if st == nil {
		st = &SessionStat{Session: e.Session, offered: map[string]bool{}}
		sessions[e.Session] = st
	}
	st.Injections++
	st.Bytes += e.Bytes
	for _, item := range items {
		st.Items++
		if st.offered[item] {
			st.Repeats++
		}
		st.offered[item] = true
	}
}

// SummarizeSessions sets the totals and keeps the sessions with the most injected bytes.
func SummarizeSessions(rep HooksReport, sessions map[string]*SessionStat) HooksReport {
	rep.Sessions, rep.SessionCount = []*SessionStat{}, len(sessions)
	for _, st := range sessions {
		rep.ContextBytes += st.Bytes
		rep.Repeats += st.Repeats
		rep.Sessions = append(rep.Sessions, st)
	}
	slices.SortFunc(rep.Sessions, func(a, b *SessionStat) int {
		if a.Bytes != b.Bytes {
			return b.Bytes - a.Bytes
		}
		return strings.Compare(a.Session, b.Session)
	})
	rep.Sessions = rep.Sessions[:min(len(rep.Sessions), sessionRows)]
	return rep
}

func AddHookSample(groups map[[2]string]*HookStat, e telemetry.Event) {
	key := [2]string{e.SubKind, e.Name}
	st := groups[key]
	if st == nil {
		st = &HookStat{Event: e.SubKind, Module: e.Name}
		groups[key] = st
	}
	st.Ms = append(st.Ms, e.ElapsedMS)
	st.Bytes += e.Bytes
	if e.Error != "" {
		st.Errors++
		if e.Detail != "" { // rows are read oldest first, so the last one kept is the most recent
			st.LastError = e.Timestamp.Local().Format("01-02 15:04") + "  " + e.Detail
		}
	}
}

// NearestRank picks the ceil(n*p/100)-th sorted sample, matching telemetry.Summarize.
func NearestRank(sorted []float64, p int) float64 {
	if len(sorted) == 0 {
		return 0
	}
	return sorted[(len(sorted)*p+99)/100-1]
}

type AuditReport struct {
	Files     []string      `json:"files"`
	Malformed int           `json:"malformed_lines"`
	Records   []audit.Entry `json:"records"`
}

// AuditDetail renders detail keys in sorted order so the same record always prints the same line.
func AuditDetail(d map[string]string) string {
	keys := slices.Sorted(maps.Keys(d))
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+d[k])
	}
	return strings.Join(parts, " ")
}

// CheckRemote probes ssh on every online tailnet peer; no tailscale is a skip, never a fail.
func CheckRemote(ctx context.Context) []Finding {
	client := remote.New(remote.Options{ConnectTimeout: doctorSSHTimeout})
	machines, err := client.Machines(ctx)
	if err != nil {
		return []Finding{{Status: StatusSkip, Summary: "tailnet machines unavailable", Detail: err.Error()}}
	}
	targets, _ := remote.ProbeTargets(machines, nil)
	if len(targets) == 0 {
		return []Finding{{Status: StatusOK, Summary: "no online tailnet peer to probe"}}
	}
	results := remote.ProbeMachines(ctx, client, targets)
	out := make([]Finding, 0, len(results))
	for _, r := range results {
		f := Finding{Status: StatusOK,
			Summary: fmt.Sprintf("ssh %s answered in %dms", r.Machine, r.Elapsed.Milliseconds())}
		if !r.OK {
			f = Finding{Status: StatusWarn, Summary: "ssh " + r.Machine + " did not answer", Detail: r.Reason,
				FixCommand: "claude-code remote probe " + r.Machine}
		}
		out = append(out, f)
	}
	return out
}
