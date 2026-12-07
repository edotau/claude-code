package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/tree"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/platform/textx"
)

// ErrNilFetch is returned by Dashboard.Run when fetchFn is nil.
var ErrNilFetch = errors.New("tui: nil dashboard fetch function")

const (
	defaultTitle    = "Claude Code Status"
	defaultInterval = time.Second
)

// FetchFunc retrieves a fresh dashboard Snapshot for periodic rendering.
type FetchFunc func(ctx context.Context) (Snapshot, error)

// DispatchRow summarizes one active or recent subagent dispatch for the TUI.
type DispatchRow struct {
	ID       string `json:"id"`
	Agent    string `json:"agent,omitempty"`
	Provider string `json:"provider,omitempty"`
	Profile  string `json:"profile,omitempty"`
	Runner   string `json:"runner,omitempty"`
	Role     string `json:"role,omitempty"`
	Model    string `json:"model,omitempty"`
	Status   string `json:"status"`
	Tokens   int64  `json:"tokens,omitempty"`
	Duration string `json:"duration,omitempty"`
	Depth    int    `json:"depth,omitempty"`
	Error    string `json:"error,omitempty"`
}

// SessionRow summarizes one live host Claude Code session for the TUI.
type SessionRow struct {
	ID         string `json:"id"`
	PID        int    `json:"pid"`
	CWD        string `json:"cwd,omitempty"`
	Entrypoint string `json:"entrypoint,omitempty"`
	Age        string `json:"age,omitempty"`
}

// LaneRow summarizes one worktree lane for the TUI.
type LaneRow struct {
	Name   string `json:"name"`
	Branch string `json:"branch,omitempty"`
	Role   string `json:"role,omitempty"`
	Status string `json:"status"`
}

// HealthState summarizes proxy daemon and secret vault health.
type HealthState struct {
	ProxyStatus  string   `json:"proxy_status,omitempty"`
	ProxyAddress string   `json:"proxy_address,omitempty"`
	VaultStatus  string   `json:"vault_status,omitempty"`
	VaultEntries int      `json:"vault_entries,omitempty"`
	Notes        []string `json:"notes,omitempty"`
}

// UsageState summarizes token consumption, spend, and quota usage.
type UsageState struct {
	Usage        meter.Usage `json:"usage"`
	Spend        meter.Spend `json:"spend"`
	QuotaPercent int         `json:"quota_percent,omitempty"`
	ActiveCount  int         `json:"active_count,omitempty"`
}

// Snapshot holds one complete multi-panel dashboard state.
type Snapshot struct {
	DispatchTree *tree.Tree    `json:"-"`
	Title        string        `json:"title,omitempty"`
	UpdatedAt    time.Time     `json:"updated_at"`
	Sessions     []SessionRow  `json:"sessions,omitempty"`
	Dispatches   []DispatchRow `json:"dispatches,omitempty"`
	Lanes        []LaneRow     `json:"lanes,omitempty"`
	Health       HealthState   `json:"health"`
	Usage        UsageState    `json:"usage"`
	Panels       []Panel       `json:"panels,omitempty"`
}

// Dashboard renders multi-panel status snapshots to an io.Writer.
type Dashboard struct {
	Out    io.Writer
	Screen *Screen
	Title  string
	Width  int
	Panels []Panel
}

// NewDashboard constructs a Dashboard writing to out.
func NewDashboard(out io.Writer) *Dashboard {
	scr := NewScreen(out)
	return &Dashboard{
		Out:    scr.Out,
		Screen: scr,
		Title:  defaultTitle,
		Width:  terminalWidth(out),
	}
}

// RenderOnce renders a single snapshot to the dashboard writer without looping.
func (d *Dashboard) RenderOnce(snap Snapshot) error {
	_, err := io.WriteString(d.writer(), d.Format(snap))
	return err
}

// Format renders snap into a multi-panel string respecting the target writer's color policy.
func (d *Dashboard) Format(snap Snapshot) string {
	limit := clampPanelWidth(d.width())
	theme := d.theme()
	panels := d.resolvePanels(snap)
	var b strings.Builder
	writeDashboardHeader(&b, d.resolveTitle(snap), snap.UpdatedAt, limit, theme)
	for i, panel := range panels {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(panel.Render(limit, theme))
	}
	return b.String()
}

// Run executes a periodic refresh loop calling fetchFn and rendering until ctx is canceled.
func (d *Dashboard) Run(ctx context.Context, interval time.Duration, fetchFn FetchFunc) error {
	if fetchFn == nil {
		return ErrNilFetch
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if interval <= 0 {
		interval = defaultInterval
	}
	scr := d.screen()
	_ = scr.EnterAltScreen()
	_ = scr.HideCursor()
	defer func() {
		_ = scr.ShowCursor()
		_ = scr.ExitAltScreen()
	}()
	if err := d.refresh(ctx, fetchFn); err != nil {
		return err
	}
	return d.loop(ctx, interval, fetchFn)
}

func (d *Dashboard) loop(ctx context.Context, interval time.Duration, fetchFn FetchFunc) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := d.refresh(ctx, fetchFn); err != nil {
				return err
			}
		}
	}
}

func (d *Dashboard) refresh(ctx context.Context, fetchFn FetchFunc) error {
	snap, err := fetchFn(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	_ = d.screen().Clear()
	return d.RenderOnce(snap)
}

func (d *Dashboard) resolvePanels(snap Snapshot) []Panel {
	if len(snap.Panels) > 0 && !snap.hasDomainData() {
		return snap.Panels
	}
	if !snap.hasDomainData() && len(d.Panels) > 0 {
		return d.Panels
	}
	out := []Panel{d.dispatchPanel(snap, "", false)}
	if len(snap.Sessions) > 0 {
		out = append(out, SessionsPanel(snap.Sessions))
	}
	out = append(out,
		LanesPanel(snap.Lanes),
		HealthPanel(snap.Health),
		UsagePanel(snap.Usage),
	)
	return append(out, snap.Panels...)
}

func (d *Dashboard) dispatchPanel(snap Snapshot, selected string, interactive bool) Panel {
	p := DispatchesPanel(snap.Dispatches)
	if snap.DispatchTree == nil {
		return p
	}
	indent := len(panelIndent)
	if interactive {
		indent += 2
	}
	lines := tree.Lines(*snap.DispatchTree, tree.View{Theme: d.theme(),
		Width: clampPanelWidth(d.width()) - indent, Now: snap.UpdatedAt})
	p.Rows = nil
	p.PreDrawn = true
	for _, line := range lines {
		prefix := ""
		if interactive {
			prefix = "  "
			if line.ID != "" && string(line.ID) == selected {
				prefix = "▸ "
			}
		}
		p.Rows = append(p.Rows, prefix+line.Text)
	}
	return p
}

func (d *Dashboard) resolveTitle(snap Snapshot) string {
	if t := cleanRowText(snap.Title); t != "" {
		return t
	}
	if d != nil && cleanRowText(d.Title) != "" {
		return cleanRowText(d.Title)
	}
	return defaultTitle
}

func (d *Dashboard) screen() *Screen {
	if d != nil && d.Screen != nil {
		return d.Screen
	}
	return NewScreen(d.writer())
}

func (d *Dashboard) writer() io.Writer {
	if d == nil {
		return io.Discard
	}
	if d.Out != nil {
		return d.Out
	}
	if d.Screen != nil && d.Screen.Out != nil {
		return d.Screen.Out
	}
	return io.Discard
}

func (d *Dashboard) theme() ansi.Theme {
	return ansi.ThemeNamed(d.writer(), ansi.MinimalGradient)
}

func (d *Dashboard) width() int {
	if d != nil && d.Width > 0 {
		return d.Width
	}
	if d != nil && d.Screen != nil && d.Screen.Width > 0 {
		return d.Screen.Width
	}
	return DefaultWidth
}

func (s Snapshot) hasDomainData() bool {
	return len(s.Sessions) > 0 || len(s.Dispatches) > 0 || len(s.Lanes) > 0 || !s.Health.isEmpty() || !s.Usage.isEmpty()
}

func (h HealthState) isEmpty() bool {
	return h.ProxyStatus == "" && h.ProxyAddress == "" &&
		h.VaultStatus == "" && h.VaultEntries == 0 && len(h.Notes) == 0
}

func (u UsageState) isEmpty() bool {
	return u.Usage.IsZero() && u.Spend.USDMicros == 0 &&
		u.Spend.ShadowMicros == 0 && u.QuotaPercent == 0 && u.ActiveCount == 0
}

func writeDashboardHeader(b *strings.Builder, title string, updatedAt time.Time, limit int, theme ansi.Theme) {
	stamp := ""
	if !updatedAt.IsZero() {
		stamp = updatedAt.UTC().Format("15:04:05 UTC")
	}
	if stamp == "" {
		b.WriteString(theme.Heading(textx.Truncate(title, limit)))
		b.WriteString("\n\n")
		return
	}
	titleLimit := max(4, limit-len(stamp)-1)
	truncTitle := textx.Truncate(title, titleLimit)
	gap := max(1, limit-ansi.VisibleLen(truncTitle)-len(stamp))
	b.WriteString(theme.Heading(truncTitle))
	b.WriteString(strings.Repeat(" ", gap))
	b.WriteString(theme.Dim(stamp))
	b.WriteString("\n\n")
}

// DispatchesPanel builds the Dispatches panel from dispatch rows, highlighting selected when >= 0.
func DispatchesPanel(rows []DispatchRow) Panel {
	return dispatchesPanelSelected(rows, -1)
}

func dispatchesPanelSelected(rows []DispatchRow, selected int) Panel {
	running := 0
	for _, r := range rows {
		if r.Status == "running" {
			running++
		}
	}
	status := "idle"
	switch {
	case running > 0 && len(rows) > running:
		status = fmt.Sprintf("%d running · %d recent", running, len(rows)-running)
	case running > 0:
		status = fmt.Sprintf("%d running", running)
	case len(rows) > 0:
		status = fmt.Sprintf("%d recent", len(rows))
	}
	lines := make([]string, 0, len(rows))
	for i, r := range rows {
		prefix := "  "
		if selected >= 0 && i == selected {
			prefix = "▸ "
		}
		if selected < 0 {
			prefix = ""
		}
		lines = append(lines, prefix+formatDispatchRow(r))
	}
	return Panel{Title: "Dispatches", Rows: lines, Status: status}
}

// SessionsPanel builds the Live Sessions panel from host Claude Code session rows.
func SessionsPanel(rows []SessionRow) Panel {
	status := "none"
	if len(rows) > 0 {
		status = fmt.Sprintf("%d live", len(rows))
	}
	lines := make([]string, 0, len(rows))
	for _, r := range rows {
		parts := []string{nonEmpty(r.ID, "session"), fmt.Sprintf("pid %d", r.PID)}
		if r.Entrypoint != "" {
			parts = append(parts, r.Entrypoint)
		}
		if r.CWD != "" {
			parts = append(parts, r.CWD)
		}
		if r.Age != "" {
			parts = append(parts, r.Age)
		}
		lines = append(lines, strings.Join(parts, "  "))
	}
	return Panel{Title: "Sessions", Rows: lines, Status: status}
}

func formatDispatchRow(r DispatchRow) string {
	indent := ""
	if r.Depth > 0 {
		indent = strings.Repeat("  ", min(r.Depth, 4)) + "↳ "
	}
	parts := []string{indent + dispatchGlyph(r.Status) + " " + nonEmpty(r.ID, "dispatch")}
	if target := dispatchTarget(r); target != "" {
		parts = append(parts, target)
	}
	if r.Role != "" {
		parts = append(parts, r.Role)
	}
	if r.Model != "" {
		parts = append(parts, r.Model)
	}
	if r.Tokens > 0 {
		parts = append(parts, fmt.Sprintf("%d tok", r.Tokens))
	}
	if r.Duration != "" {
		parts = append(parts, r.Duration)
	}
	return strings.Join(parts, "  ")
}

func dispatchTarget(r DispatchRow) string {
	agent := r.Agent
	if agent != "" && r.Runner != "" && r.Runner != "cli" {
		agent += "/" + r.Runner
	}
	routeLabel := r.Provider
	if r.Profile != "" && r.Profile != r.Provider {
		routeLabel += "·" + r.Profile
	}
	if agent != "" && routeLabel != "" {
		return agent + " (" + routeLabel + ")"
	}
	if agent != "" {
		return agent
	}
	return routeLabel
}

func dispatchGlyph(status string) string {
	switch status {
	case "running":
		return "●"
	case "ok":
		return "✔"
	case "failed", "lost":
		return "✘"
	case "canceled":
		return "−"
	default:
		return "?"
	}
}

// LanesPanel builds the Lanes panel from worktree lane rows.
func LanesPanel(rows []LaneRow) Panel {
	status := "none"
	if len(rows) > 0 {
		status = fmt.Sprintf("%d open", len(rows))
	}
	lines := make([]string, 0, len(rows))
	for _, r := range rows {
		line := nonEmpty(r.Name, "lane")
		if r.Branch != "" && r.Branch != r.Name {
			line += " (" + r.Branch + ")"
		}
		if r.Role != "" {
			line += "  " + r.Role
		}
		if r.Status != "" {
			line += "  [" + r.Status + "]"
		}
		lines = append(lines, line)
	}
	return Panel{Title: "Lanes", Rows: lines, Status: status}
}

// HealthPanel builds the Proxy & Vault Health panel.
func HealthPanel(h HealthState) Panel {
	proxyStatus := nonEmpty(h.ProxyStatus, "unknown")
	vaultStatus := nonEmpty(h.VaultStatus, "unknown")
	proxyLine := "proxy: " + proxyStatus
	if h.ProxyAddress != "" {
		proxyLine += " (" + h.ProxyAddress + ")"
	}
	vaultLine := "vault: " + vaultStatus
	if h.VaultEntries > 0 {
		vaultLine += fmt.Sprintf(" (%d entries)", h.VaultEntries)
	}
	rows := []string{proxyLine, vaultLine}
	rows = append(rows, h.Notes...)
	return Panel{Title: "Proxy & Vault Health", Rows: rows, Status: overallHealth(proxyStatus, vaultStatus)}
}

func overallHealth(proxyStatus, vaultStatus string) string {
	p := strings.ToLower(strings.TrimSpace(proxyStatus))
	v := strings.ToLower(strings.TrimSpace(vaultStatus))
	if p == "fail" || p == "error" || v == "fail" || v == "error" {
		return "fail"
	}
	if p == "ok" && v == "ok" {
		return "ok"
	}
	if p == "warn" || v == "warn" {
		return "warn"
	}
	return "info"
}

// UsagePanel builds the Usage Summary panel from token, spend, and quota metrics.
func UsagePanel(u UsageState) Panel {
	cost := u.Spend.USDMicros
	if cost == 0 && u.Spend.ShadowMicros > 0 {
		cost = u.Spend.ShadowMicros
	}
	tokLine := fmt.Sprintf("tokens: %d total (in %d / out %d)",
		u.Usage.TotalTokens(), u.Usage.InputTokens, u.Usage.OutputTokens)
	spendLine := fmt.Sprintf("spend: %s  calls: %d", cost.FormatUSD(), u.Usage.Requests)
	rows := []string{tokLine, spendLine}
	if u.QuotaPercent > 0 || u.ActiveCount > 0 {
		rows = append(rows, fmt.Sprintf("quota: %d%%  active: %d", u.QuotaPercent, u.ActiveCount))
	}
	status := "ok"
	if u.QuotaPercent >= 90 {
		status = "warn"
	}
	return Panel{Title: "Usage Summary", Rows: rows, Status: status}
}

// FromDispatches converts core subagent dispatches into TUI DispatchRow entries.
func FromDispatches(list []subagents.Dispatch) []DispatchRow {
	if len(list) == 0 {
		return nil
	}
	out := make([]DispatchRow, 0, len(list))
	for _, d := range list {
		out = append(out, DispatchRow{
			ID:     string(d.ID),
			Role:   string(d.Role),
			Model:  string(d.Route.Model),
			Status: string(d.Status),
			Tokens: d.Usage.TotalTokens(),
		})
	}
	return out
}

// FromLanes converts core subagent worktree lanes into TUI LaneRow entries.
func FromLanes(list []subagents.Lane) []LaneRow {
	if len(list) == 0 {
		return nil
	}
	out := make([]LaneRow, 0, len(list))
	for _, l := range list {
		out = append(out, LaneRow{
			Name:   string(l.Name),
			Branch: l.Branch,
			Role:   string(l.Role),
			Status: string(l.Status),
		})
	}
	return out
}

func nonEmpty(s, fallback string) string {
	if clean := cleanRowText(s); clean != "" {
		return clean
	}
	return fallback
}
