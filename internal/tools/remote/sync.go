package remote

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// FleetSyncSchema is the versioned JSON schema emitted by FleetSyncReport.
const FleetSyncSchema = 1

// FleetSyncOptions controls which tailnet hosts are inspected or synced.
type FleetSyncOptions struct {
	Hosts      []string
	StatusOnly bool
	NoPull     bool
	NoInstall  bool
	CheckDBX   bool
}

// FleetHostRow records one host's git, install, proxy, and Databricks state.
type FleetHostRow struct {
	Host       string `json:"host"`
	Self       bool   `json:"self,omitempty"`
	OS         string `json:"os,omitempty"`
	Head       string `json:"head"`
	Dirty      int    `json:"dirty"`
	Pull       string `json:"pull"`
	Install    string `json:"install"`
	Proxy      string `json:"proxy"`
	Databricks string `json:"databricks,omitempty"`
	Status     string `json:"status"`
	DurationMS int64  `json:"duration_ms"`
	Detail     string `json:"detail,omitempty"`
}

// FleetSyncReport is the concurrent status or rollout summary across tailnet harness hosts.
type FleetSyncReport struct {
	Schema     int            `json:"schema"`
	Mode       string         `json:"mode"`
	Passed     bool           `json:"passed"`
	DurationMS int64          `json:"duration_ms"`
	Hosts      []FleetHostRow `json:"hosts"`
	Skipped    []string       `json:"skipped,omitempty"`
}

// SyncFleet inspects or fast-forwards, installs, and checks harness hosts concurrently.
func SyncFleet(ctx context.Context, c *Client, opts FleetSyncOptions) (FleetSyncReport, error) {
	started := time.Now()
	targets, skipped, err := resolveFleetTargets(ctx, c, opts.Hosts)
	if err != nil {
		return FleetSyncReport{}, err
	}
	script := buildFleetScript(opts)
	rows := make([]FleetHostRow, len(targets))
	autoSkipped := make([]string, len(targets))
	var wg sync.WaitGroup
	for i, m := range targets {
		wg.Go(func() {
			row, skipReason := runFleetHost(ctx, c, m, script, len(opts.Hosts) == 0)
			rows[i] = row
			autoSkipped[i] = skipReason
		})
	}
	wg.Wait()
	return assembleFleetReport(started, opts, rows, autoSkipped, skipped), nil
}

func resolveFleetTargets(ctx context.Context, c *Client, wanted []string) ([]Machine, []string, error) {
	machines, err := c.Machines(ctx)
	if err != nil {
		return nil, nil, err
	}
	if len(wanted) > 0 {
		return resolveNamedFleetHosts(ctx, c, machines, wanted)
	}
	var out, peers []Machine
	var skipped []string
	for _, m := range machines {
		switch {
		case m.Self:
			out = append(out, m)
		case !m.Online || m.isMobileOS() || m.IsWindows():
		case m.Gateway:
			// A rollout must never pull or install on the router that carries the LAN; naming it still works.
			skipped = append(skipped, fmt.Sprintf("%s: gateway (serves routes or an exit node)", m.Name))
		default:
			peers = append(peers, m)
		}
	}
	probes := ProbeMachines(ctx, c, peers)
	for i, p := range probes {
		if p.OK {
			out = append(out, peers[i])
		} else {
			skipped = append(skipped, fmt.Sprintf("%s: ssh unreachable", peers[i].Name))
		}
	}
	return out, skipped, nil
}

func resolveNamedFleetHosts(ctx context.Context, c *Client, machines []Machine, wanted []string) ([]Machine, []string, error) {
	seen := map[string]bool{}
	var out []Machine
	for _, raw := range wanted {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		m, err := lookupFleetHost(ctx, c, machines, name)
		if err != nil {
			return nil, nil, err
		}
		if !seen[m.DNSName] {
			seen[m.DNSName] = true
			out = append(out, m)
		}
	}
	return out, nil, nil
}

func lookupFleetHost(ctx context.Context, c *Client, machines []Machine, name string) (Machine, error) {
	if IsLocalHost(name) || strings.EqualFold(name, "self") {
		for _, m := range machines {
			if m.Self {
				return m, nil
			}
		}
	}
	return LookupMachine(ctx, c, name)
}

func buildFleetScript(opts FleetSyncOptions) string {
	var b strings.Builder
	b.WriteString(`export PATH="$HOME/.local/bin:$HOME/go/bin:/opt/homebrew/bin:/usr/local/go/bin:/usr/local/bin:$PATH"` + "\n")
	b.WriteString(`dir="${CLAUDE_CONFIG_DIR:-$HOME/.claude}"` + "\n")
	b.WriteString(`if [ ! -d "$dir/.git" ]; then printf '__FLEET_SKIP__\tno-checkout\n'; exit 0; fi` + "\n")
	b.WriteString(`cd "$dir" || exit 1` + "\n")
	b.WriteString(`dirty=$(git status --porcelain --untracked-files=no 2>/dev/null | wc -l | tr -d ' ')` + "\n")
	b.WriteString(`head=$(git rev-parse --short HEAD 2>/dev/null || printf '?')` + "\n")
	b.WriteString(`pull="-"; install="-"; proxy="down"; dbx="-"; status="ok"` + "\n")
	if !opts.StatusOnly {
		writeFleetSyncSteps(&b, opts)
	}
	b.WriteString(`tries=1; [ "$install" = "ok" ] && tries=15` + "\n")
	b.WriteString(`while [ "$proxy" = "down" ] && [ "$tries" -gt 0 ]; do tries=$((tries-1)); ` +
		`if curl -fsS --max-time 2 http://127.0.0.1:18765/healthz >/dev/null 2>&1; then proxy="ok"; elif [ "$tries" -gt 0 ]; then sleep 1; fi; done` + "\n")
	if opts.CheckDBX {
		writeFleetDBXStep(&b)
	}
	b.WriteString(`printf '__FLEET_ROW__\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$head" "${dirty:-0}" "$pull" "$install" "$proxy" "$dbx" "$status"` + "\n")
	return b.String()
}

func writeFleetSyncSteps(b *strings.Builder, opts FleetSyncOptions) {
	if !opts.NoPull {
		b.WriteString(`git fetch --quiet origin main >/dev/null 2>&1 || true` + "\n")
		b.WriteString(`counts=$(git rev-list --left-right --count HEAD...origin/main 2>/dev/null || printf '0 0')` + "\n")
		b.WriteString(`ahead=$(printf '%s' "$counts" | awk '{print $1}'); behind=$(printf '%s' "$counts" | awk '{print $2}')` + "\n")
		b.WriteString(`if [ "${behind:-0}" -gt 0 ]; then` + "\n")
		b.WriteString(`  if [ "${dirty:-0}" -gt 0 ]; then pull="dirty-skip"; status="warn"` + "\n")
		b.WriteString(`  elif out=$(git pull --ff-only origin main 2>&1); then pull="ff"; head=$(git rev-parse --short HEAD 2>/dev/null || printf '%s' "$head")` + "\n")
		b.WriteString(`  else pull="failed"; status="failed"; printf '%s\n' "$out"; fi` + "\n")
		b.WriteString(`elif [ "${ahead:-0}" -gt 0 ]; then pull="ahead"; else pull="up-to-date"; fi` + "\n")
	}
	if !opts.NoInstall {
		b.WriteString(`if [ "$status" != "failed" ]; then` + "\n")
		b.WriteString(`  if out=$(make install </dev/null 2>&1); then install="ok"; case "$out" in *restarted*) proxy="restarted" ;; *"in flight"*) proxy="deferred" ;; esac` + "\n")
		b.WriteString(`  else install="failed"; status="failed"; printf '%s\n' "$out"; fi` + "\n")
		b.WriteString(`fi` + "\n")
	}
}

func writeFleetDBXStep(b *strings.Builder) {
	b.WriteString(`out=$(claude-code databricks check --no-discover --no-import 2>&1); rc=$?` + "\n")
	b.WriteString(`case "$out" in` + "\n")
	b.WriteString(`  *"root key"*|*"OS keyring"*) dbx="keychain-locked"; [ "$status" = "ok" ] && status="warn" ;;` + "\n")
	b.WriteString(`  *"  error"*|*"\terror"*) dbx="error"; status="failed"; printf '%s\n' "$out" ;;` + "\n")
	b.WriteString(`  *) if [ "$rc" -eq 0 ]; then dbx="ok"; else dbx="error"; status="failed"; printf '%s\n' "$out"; fi ;;` + "\n")
	b.WriteString(`esac` + "\n")
}

func runFleetHost(ctx context.Context, c *Client, m Machine, script string, auto bool) (FleetHostRow, string) {
	started := time.Now()
	row := FleetHostRow{Host: m.Name, Self: m.Self, OS: m.OS, Head: "?", Pull: "-", Install: "-", Proxy: "down", Status: "failed"}
	out, err := execFleetHost(ctx, c, m, script)
	row.DurationMS = time.Since(started).Milliseconds()
	if err != nil {
		row.Detail = clipFleetDetail(err.Error() + "\n" + out)
		return row, ""
	}
	return parseFleetOutput(row, out, auto)
}

func execFleetHost(ctx context.Context, c *Client, m Machine, script string) (string, error) {
	var stdout, stderr bytes.Buffer
	if m.Self {
		cmd := exec.CommandContext(ctx, "sh", "-c", script)
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		return stdout.String() + "\n" + stderr.String(), err
	}
	res, err := c.Run(ctx, m, []string{"sh", "-c", script}, Streams{Stdout: &stdout, Stderr: &stderr})
	combined := stdout.String() + "\n" + stderr.String()
	if err != nil {
		return combined, err
	}
	if res.SSHFailed || res.ExitCode != 0 {
		return combined, fmt.Errorf("exit %d", res.ExitCode)
	}
	return combined, nil
}

func parseFleetOutput(row FleetHostRow, raw string, auto bool) (FleetHostRow, string) {
	var detailLines []string
	parsed := false
	for line := range strings.SplitSeq(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if reason, ok := strings.CutPrefix(trimmed, "__FLEET_SKIP__\t"); ok {
			if auto {
				return row, fmt.Sprintf("%s: %s", row.Host, reason)
			}
			row.Status, row.Detail = "failed", reason
			return row, ""
		}
		if payload, ok := strings.CutPrefix(trimmed, "__FLEET_ROW__\t"); ok {
			applyFleetSentinel(&row, payload)
			parsed = true
			continue
		}
		if trimmed != "" {
			detailLines = append(detailLines, trimmed)
		}
	}
	if !parsed {
		row.Status = "failed"
		row.Detail = clipFleetDetail(strings.Join(detailLines, "\n"))
		return row, ""
	}
	if row.Status != "ok" && len(detailLines) > 0 {
		row.Detail = clipFleetDetail(strings.Join(detailLines, "\n"))
	}
	return row, ""
}

func applyFleetSentinel(row *FleetHostRow, payload string) {
	parts := strings.Split(payload, "\t")
	if len(parts) < 7 {
		row.Status = "failed"
		return
	}
	row.Head = parts[0]
	row.Dirty, _ = strconv.Atoi(parts[1])
	row.Pull = parts[2]
	row.Install = parts[3]
	row.Proxy = parts[4]
	if parts[5] != "-" {
		row.Databricks = parts[5]
	}
	row.Status = parts[6]
}

func assembleFleetReport(
	started time.Time, opts FleetSyncOptions, rows []FleetHostRow, autoSkipped, probeSkipped []string,
) FleetSyncReport {
	mode := "sync"
	if opts.StatusOnly {
		mode = "status"
	}
	skipped := append([]string(nil), probeSkipped...)
	kept := make([]FleetHostRow, 0, len(rows))
	passed := true
	for i, row := range rows {
		if autoSkipped[i] != "" {
			skipped = append(skipped, autoSkipped[i])
			continue
		}
		if row.Status == "failed" {
			passed = false
		}
		kept = append(kept, row)
	}
	return FleetSyncReport{
		Schema: FleetSyncSchema, Mode: mode, Passed: passed,
		DurationMS: time.Since(started).Milliseconds(), Hosts: kept, Skipped: skipped,
	}
}

func clipFleetDetail(s string) string {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) <= 1024 {
		return trimmed
	}
	return trimmed[len(trimmed)-1024:]
}
