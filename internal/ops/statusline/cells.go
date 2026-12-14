package statusline

import (
	"cmp"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/inventory"
	"github.com/edotau/claude-code/internal/provider/routing/quota"
)

// SnapshotSchema is the schema version of Snapshot emitted by `claude-code statusline --format json`.
const SnapshotSchema = 1

// Gradient layout constants: user:short-path | full-model-id · ctx bar | +adds -dels.
const (
	sepPath  = " | "
	sepMinor = " · "
	barCells = 10
	// bodyLift mixes the separator gray after the path toward white so it reads on dark backgrounds.
	bodyLift = 0.35
	// ccMargin is the columns Claude Code keeps around the statusline: a 2-cell indent plus 2 at the right.
	ccMargin = 4
)

// Snapshot carries resolved statusline segments for mods/statusline and JSON callers (no profile or provider labels).
type Snapshot struct {
	Schema       int     `json:"schema"`
	User         string  `json:"user"`
	Path         string  `json:"path"`
	Model        string  `json:"model,omitempty"`
	ModelPrefix  string  `json:"model_prefix,omitempty"`
	Limits       string  `json:"limits,omitempty"`
	HasContext   bool    `json:"has_context,omitempty"`
	ContextPct   float64 `json:"context_pct,omitempty"`
	UsedTokens   int64   `json:"used_tokens,omitempty"`
	WindowTokens int64   `json:"window_tokens,omitempty"`
	Adds         int     `json:"adds,omitempty"`
	Dels         int     `json:"dels,omitempty"`
	BaseKind     string  `json:"base_kind,omitempty"`
}

// cellKind says how one rune is painted.
type cellKind uint8

const (
	kindRamp cellKind = iota
	kindSep
	kindFilled
	kindEmpty
)

type cell struct {
	ch   rune
	kind cellKind
}

// brk is a separator of n cells at cell index at; a wrapped row starts after it.
type brk struct{ at, n int }

type cellBuf struct {
	cells []cell
	brks  []brk
	body  int // first cell after the path and its separator
}

func (b *cellBuf) push(s string, kind cellKind) {
	for _, ch := range s {
		b.cells = append(b.cells, cell{ch, kind})
	}
}

// pushSep pushes a separator as a wrap point; its bar glyphs take the dim tone.
func (b *cellBuf) pushSep(s string) {
	b.brks = append(b.brks, brk{len(b.cells), utf8.RuneCountInString(s)})
	for _, ch := range s {
		kind := kindRamp
		if ch == '|' || ch == '│' {
			kind = kindSep
		}
		b.cells = append(b.cells, cell{ch, kind})
	}
}

// CollectSnapshot resolves statusline facts; includeGit=false skips git diff stats for zero-subprocess probes.
func CollectSnapshot(in Input, includeGit bool) Snapshot {
	cwd := sessionCwd(in)
	home, _ := os.UserHomeDir()
	rawProfile, routed := sessionProfile()
	prefix := routedModelPrefix(rawProfile, routed)
	s := Snapshot{
		Schema:      SnapshotSchema,
		User:        promptUser(),
		Path:        ShortPath(cwd, home),
		ModelPrefix: prefix,
		Model:       modelSegment(in, rawProfile, prefix),
	}
	cw := in.ContextWindow
	if cw.ContextWindowSize > 0 || cw.UsedPercentage > 0 || cw.CurrentContextTokens > 0 || cw.CurrentUsage != nil {
		ctx := in.Context()
		s.HasContext, s.WindowTokens, s.UsedTokens, s.ContextPct = true, ctx.WindowTokens, ctx.UsedTokens, ctx.Pct
	}
	if routed {
		s.Limits = billingSegment(rawProfile, time.Now())
	}
	if s.Limits == "" {
		s.Limits = limitsSegment(in)
	}
	if includeGit {
		repo, commonDir := resolveRepo(cwd)
		s.Adds, s.Dels, s.BaseKind, _ = treeDiffStatRepo(cwd, repo, commonDir)
	}
	return s
}

// ShortPath renders ~/<dots>/<base> (or /<dots>/<base>), with one middle dot (·) per intermediate directory level.
func ShortPath(path, home string) string {
	p := strings.TrimSpace(path)
	if p == "" || p == "." {
		return "~"
	}
	p = filepath.Clean(p)
	sep := string(filepath.Separator)
	h := strings.TrimRight(strings.TrimSpace(home), sep)
	if h != "" {
		if p == h {
			return "~"
		}
		if rel, ok := strings.CutPrefix(p, h+sep); ok {
			return formatRelLevels("~"+sep, rel, sep)
		}
	}
	if p == sep {
		return sep
	}
	if rel, ok := strings.CutPrefix(p, sep); ok {
		return formatRelLevels(sep, rel, sep)
	}
	return formatRelLevels("", p, sep)
}

func formatRelLevels(rootPrefix, rel, sep string) string {
	parts := strings.Split(rel, sep)
	base := parts[len(parts)-1]
	if len(parts) <= 1 {
		return rootPrefix + base
	}
	return rootPrefix + strings.Repeat("·", len(parts)-1) + sep + base
}

func sessionCwd(in Input) string {
	if dir := strings.TrimSpace(in.Workspace.CurrentDir); dir != "" {
		return dir
	}
	if dir := strings.TrimSpace(in.CWD); dir != "" {
		return dir
	}
	if dir := strings.TrimSpace(in.Workspace.ProjectDir); dir != "" {
		return dir
	}
	dir, _ := os.Getwd()
	return dir
}

func promptUser() string {
	if user := cmp.Or(os.Getenv("USER"), os.Getenv("LOGNAME")); user != "" {
		return user
	}
	return "user"
}

func proxyBasePath() (string, bool) {
	raw := cmp.Or(
		os.Getenv("ANTHROPIC_BASE_URL"),
		os.Getenv("AGY_LLM_GATEWAY_URL"),
		os.Getenv("COPILOT_PROVIDER_BASE_URL"),
		os.Getenv("OPENAI_BASE_URL"),
	)
	u, err := url.Parse(raw)
	if err != nil || (u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost") {
		return "", false
	}
	return u.Path, true
}

// sessionProfile reads the profile a harness launch routed through the loopback proxy (/p/<profile>).
func sessionProfile() (string, bool) {
	path, ok := proxyBasePath()
	if !ok {
		return "", false
	}
	rest, ok := strings.CutPrefix(path, "/p/")
	if !ok {
		return "", false
	}
	name, _, _ := strings.Cut(rest, "/")
	return name, name != ""
}

func sessionGatewayTag() bool {
	path, ok := proxyBasePath()
	if !ok {
		return false
	}
	if path == "/g" || strings.HasPrefix(path, "/g/") {
		return true
	}
	if rest, ok := strings.CutPrefix(path, "/p/"); ok {
		_, tail, has := strings.Cut(rest, "/")
		return has && (tail == "g" || strings.HasPrefix(tail, "g/"))
	}
	return false
}

func routedModelPrefix(profile string, routed bool) string {
	if !routed || profile == "" {
		return ""
	}
	if profile == "ai-gateway" || sessionGatewayTag() {
		return "system.ai."
	}
	switch profile {
	case "dev", "qa", "prod":
		return databricksPrefix(profile)
	case "ultra", "api", "agy", "gemini-api", "chatgpt", "openai-api", "magnitude":
		return ""
	}
	switch profileProvider(profile) {
	case route.ProviderAIGateway:
		return "system.ai."
	case route.ProviderDatabricks:
		return databricksPrefix(profile)
	default:
		return ""
	}
}

var quotaTrackers sync.Map // path -> *quota.Tracker

func cachedQuotaTracker(path string) (*quota.Tracker, error) {
	if v, ok := quotaTrackers.Load(path); ok {
		tr := v.(*quota.Tracker)
		if err := tr.Refresh(); err != nil {
			return nil, err
		}
		return tr, nil
	}
	tr, err := quota.NewTracker(path)
	if err != nil {
		return nil, err
	}
	actual, loaded := quotaTrackers.LoadOrStore(path, tr)
	if loaded {
		tr = actual.(*quota.Tracker)
		_ = tr.Refresh()
	}
	return tr, nil
}

// billingSegment shows weekly remaining subscription quota as 7d:N% (plus failover/hold windows when active).
func billingSegment(profile string, now time.Time) string {
	tracker, err := cachedQuotaTracker(filepath.Join(paths.StateDir(), "providers", "quota.json"))
	if err != nil {
		return ""
	}
	state := tracker.Snapshot()
	for login, sub := range state.Subscriptions {
		if string(login.Profile()) != profile {
			continue
		}
		free, until := state.Available(login, "", now)
		if free && sub.Yield.After(now) {
			free, until = false, sub.Yield
		}
		w := sub.Limits.SevenDay
		if free && (!sub.Limits.Seen() || (!w.ResetAt.IsZero() && !w.ResetAt.After(now))) {
			return ""
		}
		usedPct := clampPct(int(math.Round(sub.Limits.PeakAt(now) * 100)))
		remPct := clampPct(100 - usedPct)
		if !free && sub.Rule == 0 {
			return fmt.Sprintf("7d:%d%% · failover until %s", remPct, until.Local().Format("15:04"))
		}
		if !free {
			return fmt.Sprintf("7d:%d%% · failover r%d until %s", remPct, sub.Rule, until.Local().Format("15:04"))
		}
		return fmt.Sprintf("7d:%d%%", remPct)
	}
	return gatewaySegment(state, profile, now)
}

// gatewaySegment shows a held gateway window without rendering login, provider, or profile identifiers.
func gatewaySegment(state quota.Snapshot, profile string, now time.Time) string {
	for scope, g := range state.SurfaceGateways {
		parts := strings.SplitN(scope, "|", 3)
		login := route.LoginID(parts[0])
		var authKind reach.AuthKind
		var surf route.Surface
		if len(parts) > 1 {
			authKind = reach.AuthKind(parts[1])
		}
		if len(parts) > 2 {
			surf = route.Surface(parts[2])
		}
		if !gatewayProfileMatches(login.Profile(), profile) {
			continue
		}
		free, until := state.AvailableSurface(login, authKind, surf, g.Model, now)
		if !free {
			return formatGatewayHoldSegment(g, until)
		}
	}
	for login, g := range state.Gateways {
		if !gatewayProfileMatches(login.Profile(), profile) {
			continue
		}
		free, until := state.Available(login, g.Model, now)
		if !free {
			return formatGatewayHoldSegment(g, until)
		}
	}
	return ""
}

func gatewayProfileMatches(loginProf route.ProfileID, activeProfile string) bool {
	return string(loginProf) == activeProfile
}

func formatGatewayHoldSegment(g quota.Gateway, until time.Time) string {
	names := "none"
	if len(g.Limits.HeaderNames) > 0 {
		names = strings.Join(g.Limits.HeaderNames, ",")
	}
	return fmt.Sprintf("gw held until %s · refused %s retry %s · hdrs %s", until.Local().Format("15:04"),
		g.Limits.ObservedAt.Local().Format("15:04"), g.Limits.RetryAfter, names)
}

// profileProvider resolves a custom profile's provider from login-state.json when naming conventions do not settle it.
func profileProvider(profile string) route.ProviderID {
	if profile == "" {
		return ""
	}
	logins, err := inventory.NewStateStore(filepath.Join(paths.StateDir(), "providers", "login-state.json")).Load()
	if err != nil {
		return ""
	}
	for _, st := range logins {
		if string(st.Profile) == profile {
			return st.Provider
		}
	}
	return ""
}

// databricksPrefix returns "system.ai." when profile's cached served rows use AI Gateway ids, else "databricks-".
func databricksPrefix(profile string) string {
	cache := inventory.NewServedCache(filepath.Join(paths.StateDir(), "providers", "served-cache.json"), 0)
	prefix := "databricks-"
	cache.VisitEntry(string(route.ProviderDatabricks.Login(route.ProfileID(profile))), func(entry inventory.ServedEntry) {
		for _, m := range entry.Models {
			if strings.HasPrefix(string(m.Served), "system.ai.") {
				prefix = "system.ai."
				return
			}
		}
	})
	return prefix
}

// modelSegment resolves the full served model id without [1m], falling back to DisplayName only when ID is absent.
func modelSegment(in Input, profile, prefix string) string {
	id := strings.TrimSuffix(strings.TrimSpace(in.Model.ID), "[1m]")
	if wire := copilotWireOverride(id); wire != "" {
		id = wire
	}
	if id == "" {
		name := in.Model.DisplayName
		if i := strings.Index(name, " · "); i >= 0 {
			name = name[:i]
		}
		return strings.TrimSpace(strings.ReplaceAll(name, " (1M context)", ""))
	}
	if strings.HasPrefix(id, "databricks-") || strings.HasPrefix(id, "system.ai.") || prefix == "" {
		return id
	}
	if prefix == "system.ai." && !strings.HasSuffix(id, "-high") {
		return prefix + id
	}
	if served, ok := cachedServedModel(profile, prefix, id); ok {
		return served
	}
	return prefix + id
}

func copilotWireOverride(id string) string {
	if os.Getenv("COPILOT_PROVIDER_BASE_URL") == "" {
		return ""
	}
	wire := strings.TrimSpace(os.Getenv("COPILOT_PROVIDER_WIRE_MODEL"))
	if wire == "" {
		return ""
	}
	if id == "" {
		return wire
	}
	bare := strings.TrimPrefix(strings.TrimPrefix(wire, "databricks-"), "system.ai.")
	if strings.ReplaceAll(id, ".", "-") == strings.ReplaceAll(bare, ".", "-") {
		return wire
	}
	return ""
}

func cachedServedModel(profile, prefix, id string) (string, bool) {
	if profile == "" {
		return "", false
	}
	cache := inventory.NewServedCache(filepath.Join(paths.StateDir(), "providers", "served-cache.json"), 0)
	keys := []string{
		string(route.ProviderDatabricks.Login(route.ProfileID(profile))),
	}
	if prefix == "system.ai." {
		keys = append(keys, "databricks:gateway")
	}
	canon := strings.TrimSuffix(id, "-high")
	for _, key := range keys {
		var matched string
		cache.VisitEntry(key, func(entry inventory.ServedEntry) {
			for _, m := range entry.Models {
				if string(m.ID) == id || string(m.ID) == canon || string(m.Served) == id {
					if m.Served != "" {
						matched = string(m.Served)
					} else {
						matched = string(m.ID)
					}
					return
				}
			}
		})
		if matched != "" {
			return matched, true
		}
	}
	return "", false
}

// limitsSegment formats weekly remaining quota as "7d:N%" from the seven-day rate-limit window; "" when absent/expired.
func limitsSegment(in Input) string {
	if w := in.RateLimits.SevenDay; w != nil && w.UsedPercentage != nil {
		if w.ResetsAt != 0 && w.ResetsAt <= time.Now().Unix() {
			return ""
		}
		usedPct := clampPct(int(math.Round(*w.UsedPercentage)))
		return fmt.Sprintf("7d:%d%%", clampPct(100-usedPct))
	}
	for name, b := range in.Quota {
		low := strings.ToLower(name)
		if b.RemainingFraction != nil && (strings.Contains(low, "weekly") || strings.Contains(low, "7d")) {
			return fmt.Sprintf("7d:%d%%", clampPct(int(math.Round(*b.RemainingFraction*100))))
		}
	}
	return ""
}

func clampPct(n int) int { return min(max(n, 0), 100) }

// tokenCount formats <1k exact, 1k..9.9k with one decimal, 10k..999k as whole k, and >=1M with one decimal.
func tokenCount(n int64) string {
	v := max(n, 0)
	if v < 1000 {
		return strconv.FormatInt(v, 10)
	}
	if v < 9950 {
		tenths := (v + 50) / 100
		if tenths%10 == 0 {
			return strconv.FormatInt(tenths/10, 10) + "k"
		}
		return strconv.FormatInt(tenths/10, 10) + "." + strconv.FormatInt(tenths%10, 10) + "k"
	}
	if k := (v + 500) / 1000; k < 1000 {
		return strconv.FormatInt(k, 10) + "k"
	}
	return strconv.FormatFloat(math.Round(float64(v)/1e5)/10, 'f', -1, 64) + "M"
}

func buildCells(s Snapshot) cellBuf {
	b := cellBuf{cells: make([]cell, 0, 96), brks: make([]brk, 0, 8)}
	b.push(s.Path, kindRamp)
	b.pushSep(sepPath)
	b.body = len(b.cells)
	if s.Model != "" {
		b.push(s.Model, kindRamp)
	}
	if s.HasContext {
		b.pushContext(s, s.Model != "")
	}
	return b
}

// RenderGradient draws the gradient statusline from Input; color false drops every escape.
func RenderGradient(in Input, color bool) string {
	return RenderSnapshot(CollectSnapshot(in, true), color, 0)
}

// RenderSnapshot paints a collected Snapshot at cols (0 uses $COLUMNS less Claude Code's margin, or unwrapped).
func RenderSnapshot(s Snapshot, color bool, cols int) string {
	width := lineWidth(cols)
	line := paintSnapshot(s, detectMode(), width)
	if !color {
		return stripSGR(line)
	}
	return line
}

func lineWidth(cols int) int {
	n := cols
	if n <= 0 {
		var err error
		n, err = strconv.Atoi(strings.TrimSpace(os.Getenv("COLUMNS")))
		if err != nil {
			return 0
		}
	}
	if n <= ccMargin {
		return 0
	}
	return n - ccMargin
}

func paintSnapshot(s Snapshot, mode colorMode, width int) string {
	var out strings.Builder
	out.Grow(256)
	out.WriteString(userGreen)
	out.WriteString(s.User)
	out.WriteString(sgrReset)
	out.WriteString(paint(mode, tonePunct, ":", false))
	col := utf8.RuneCountInString(s.User) + 1
	col = wrapCells(&out, buildCells(s), mode, col, width)
	if s.Adds == 0 && s.Dels == 0 {
		return out.String()
	}
	vel := velocityText(s, mode)
	if width > 0 && col+len(sepPath)+utf8.RuneCountInString(stripSGR(vel)) > width {
		out.WriteByte('\n')
	} else {
		out.WriteString(paint(mode, toneDim, sepPath, false))
	}
	out.WriteString(vel)
	return out.String()
}

// wrapCells writes cells from col, coalescing adjacent SGR runs and wrapping before segments that cross width.
func wrapCells(out *strings.Builder, b cellBuf, mode colorMode, col, width int) int {
	bodyDim := towardWhite(toneDim, bodyLift)
	total := float64(max(len(b.cells)-1, 1))
	next := 0
	buf := make([]byte, 0, 48)
	var cur spanStyle
	for i := 0; i < len(b.cells); {
		if next < len(b.brks) && b.brks[next].at == i {
			sep := b.brks[next]
			next++
			end := len(b.cells)
			if next < len(b.brks) {
				end = b.brks[next].at
			}
			if width > 0 && col > 0 && col+end-sep.at > width {
				if cur.set {
					out.WriteString(sgrReset)
					cur = spanStyle{}
				}
				out.WriteByte('\n')
				col, i = 0, sep.at+sep.n
				continue
			}
		}
		tone, dim := gradAt(gemini, float64(i)/total), toneDim
		if i >= b.body {
			tone, dim = bright(tone), bodyDim
		}
		out.Write(appendCell(buf[:0], b.cells[i], mode, tone, dim, &cur))
		col++
		i++
	}
	if cur.set {
		out.WriteString(sgrReset)
	}
	return col
}

func appendCell(buf []byte, c cell, mode colorMode, tone, dim rgb, cur *spanStyle) []byte {
	switch c.kind {
	case kindSep, kindEmpty:
		buf = appendTransition(buf, mode, dim, false, cur)
	case kindFilled: // regular weight: a bold ━ draws thicker than the ─ track beside it
		buf = appendTransition(buf, mode, tone, false, cur)
	default:
		buf = appendTransition(buf, mode, tone, true, cur)
	}
	return utf8.AppendRune(buf, c.ch)
}

// velocityText paints "+A -D" in the add and delete tones, then a dim "·pin" or "·fork" for a non-default base.
func velocityText(s Snapshot, mode colorMode) string {
	parts := make([]string, 0, 2)
	if s.Adds != 0 {
		parts = append(parts, paint(mode, toneAdd, "+"+strconv.Itoa(s.Adds), false))
	}
	if s.Dels != 0 {
		parts = append(parts, paint(mode, toneDel, "-"+strconv.Itoa(s.Dels), false))
	}
	out := strings.Join(parts, " ")
	if s.BaseKind != "" {
		out += paint(mode, toneDim, "·"+s.BaseKind, false)
	}
	return out
}

func stripSGR(s string) string { return ansi.Strip(s) }

// pushContext pushes "ctx ━━──── N% · used/size [limits]", led by a separator when something precedes it.
func (b *cellBuf) pushContext(s Snapshot, lead bool) {
	if lead {
		b.pushSep(sepMinor)
	}
	n := (clampPct(int(s.ContextPct+0.5))*barCells + 50) / 100
	b.push("ctx ", kindRamp)
	b.push(strings.Repeat("━", n), kindFilled)
	b.push(strings.Repeat("─", barCells-n), kindEmpty)
	b.push(fmt.Sprintf(" %d%%", clampPct(int(math.Round(s.ContextPct)))), kindRamp)
	b.pushSep(sepMinor)
	b.push(tokenCount(s.UsedTokens)+"/"+tokenCount(s.WindowTokens), kindRamp)
	if s.Limits != "" {
		b.pushSep(" ")
		b.push(s.Limits, kindRamp)
	}
}
