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
	"time"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/provider/inventory"
	"github.com/edotau/claude-code/internal/provider/routing/quota"
)

// The gradient line as the old harness drew it: user:path | model · profile · ctx bar | +adds -dels.
const (
	sepPath  = " | "
	sepMinor = " · "
	barCells = 10
	// bodyLift mixes the separator gray after the path toward white so it reads on dark backgrounds.
	bodyLift = 0.35
	// ccMargin is the columns Claude Code keeps around the statusline: a 2-cell indent plus 2 at the right.
	ccMargin = 4
)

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

// lineFacts are the resolved segment values the gradient line paints.
type lineFacts struct {
	user, path, model, profile, limits string
	hasCtx                             bool
	ctxPct                             float64
	tokens, size                       int64
	adds, dels                         int
	baseKind                           string
}

func collectFacts(in Input) lineFacts {
	cwd := sessionCwd(in)
	repo, commonDir, root := resolveCheckout(cwd)
	home, _ := os.UserHomeDir()
	f := lineFacts{user: promptUser(), path: textx.ShortHome(root, home)}
	if f.path == "" {
		f.path = "~"
	}
	rawProfile, routed := sessionProfile()
	prefix := ""
	if routed {
		if strings.HasPrefix(rawProfile, "gw-") {
			prefix = "system.ai."
		} else {
			switch profileProvider(rawProfile) {
			case route.ProviderAIGateway:
				prefix = "system.ai."
			case route.ProviderDatabricks:
				prefix = databricksPrefix(rawProfile)
			}
		}
	}
	f.profile = endpointLabel(in, rawProfile, routed)
	f.model = modelSegment(in, prefix)
	cw := in.ContextWindow
	if cw.ContextWindowSize > 0 || cw.UsedPercentage > 0 {
		ctx := in.Context()
		f.hasCtx, f.size, f.tokens, f.ctxPct = true, cw.ContextWindowSize, ctx.UsedTokens, ctx.Pct
	}
	if routed {
		f.limits = billingSegment(rawProfile, time.Now())
	} else {
		f.limits = limitsSegment(in)
	}
	f.adds, f.dels, f.baseKind, _ = treeDiffStatRepo(cwd, repo, commonDir)
	return f
}

func sessionCwd(in Input) string {
	if dir := strings.TrimSpace(in.Workspace.CurrentDir); dir != "" {
		return dir
	}
	if dir := strings.TrimSpace(in.CWD); dir != "" {
		return dir
	}
	dir, _ := os.Getwd()
	return dir
}

func promptUser() string {
	if user := os.Getenv("USER"); user != "" {
		return user
	}
	return "user"
}

// sessionProfile reads the profile a harness launch routed through the loopback proxy (/p/<profile>).
func sessionProfile() (string, bool) {
	u, err := url.Parse(cmp.Or(os.Getenv("ANTHROPIC_BASE_URL"), os.Getenv("AGY_LLM_GATEWAY_URL")))
	if err != nil || (u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost") {
		return "", false
	}
	rest, ok := strings.CutPrefix(u.Path, "/p/")
	if !ok {
		return "", false
	}
	name, _, _ := strings.Cut(rest, "/")
	return name, name != ""
}

// billingSegment shows a proxied subscription session's billing route: the login and its last-seen utilization, or,
// while the subscription is held, the rule behind the hold and when it ends. "" for a login with no reading.
func billingSegment(profile string, now time.Time) string {
	tracker, err := quota.NewTracker(filepath.Join(paths.StateDir(), "providers", "quota.json"))
	if err != nil {
		return ""
	}
	state := tracker.Snapshot()
	for login, sub := range state.Subscriptions { // the readings name their own login; no registry lookup is needed
		if string(login.Profile()) != profile {
			continue
		}
		pct := int(math.Round(sub.Limits.PeakAt(now) * 100))
		free, until := state.Available(login, "", now)
		if free && sub.Yield.After(now) {
			free, until = false, sub.Yield
		}
		if !free && sub.Rule == 0 { // held for something other than a billing rule, such as a refused sign-in
			return fmt.Sprintf("bill failover · %s %d%% until %s", profile, pct, until.Local().Format("15:04"))
		}
		if !free {
			return fmt.Sprintf("bill failover r%d · %s %d%% until %s", sub.Rule, profile, pct, until.Local().Format("15:04"))
		}
		return fmt.Sprintf("bill %s %d%%", profile, pct)
	}
	return gatewaySegment(state, profile, now)
}

// gatewaySegment shows a held ai-gateway login's last refusal: hold end, when it was seen, the stated wait and the
// gateway header names it carried (never values). "" when the profile has no reading or its hold has ended.
func gatewaySegment(state quota.Snapshot, profile string, now time.Time) string {
	for login, g := range state.Gateways {
		if string(login.Profile()) != profile {
			continue
		}
		free, until := state.Available(login, g.Model, now)
		if free {
			return ""
		}
		names := "none"
		if len(g.Limits.HeaderNames) > 0 {
			names = strings.Join(g.Limits.HeaderNames, ",")
		}
		return fmt.Sprintf("gw held · %s until %s · refused %s retry %s · hdrs %s", login, until.Local().Format("15:04"),
			g.Limits.ObservedAt.Local().Format("15:04"), g.Limits.RetryAfter, names)
	}
	return ""
}

// profileProvider is the provider of a profile per login-state.json; "" when the profile is not listed.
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

// endpointLabel formats the active profile cell with its provider glyph and endpoint tag, e.g. "◆ dev (databricks)".
func endpointLabel(in Input, profile string, routed bool) string {
	if routed {
		tag, glyph := routedEndpointBadge(profile)
		if tag != "" && glyph != "" {
			return glyph + " " + profile + " (" + tag + ")"
		}
		if tag != "" {
			return profile + " (" + tag + ")"
		}
		return profile
	}
	low := strings.ToLower(in.Model.ID + " " + in.Model.DisplayName)
	if len(in.Quota) > 0 || strings.Contains(low, "gemini") || strings.HasPrefix(in.Model.DisplayName, "Orchestrator (") {
		return "✦ agy (google)"
	}
	return ""
}

func routedEndpointBadge(profile string) (tag, glyph string) {
	if strings.HasPrefix(profile, "gw-") || strings.HasPrefix(profile, "digitalbtd-") {
		return "databricks", "◆"
	}
	switch profile {
	case "gemini-api":
		return "google", "✦⚿"
	case "agy":
		return "google", "✦"
	case "dev", "qa", "prod":
		return "databricks", "◆"
	case "ultra":
		return "anthropic", "✳"
	case "api":
		return "anthropic", "✳⚿"
	case "chatgpt":
		return "openai", "◎"
	case "openai-api":
		return "openai", "◎⚿"
	case "magnitude":
		return "local", "◈"
	}
	switch profileProvider(profile) {
	case route.ProviderGoogle:
		return "google", "✦⚿"
	case route.ProviderDatabricks, route.ProviderAIGateway:
		return "databricks", "◆"
	case route.ProviderAnthropic:
		return "anthropic", "✳"
	case route.ProviderOpenAI:
		return "openai", "◎"
	case route.ProviderGitHub:
		return "github", "◉"
	case route.ProviderMagnitude:
		return "local", "◈"
	}
	return "", ""
}

// databricksPrefix returns "system.ai." when profile's cached served rows use AI Gateway ids, else "databricks-".
func databricksPrefix(profile string) string {
	cache := inventory.NewServedCache(filepath.Join(paths.StateDir(), "providers", "served-cache.json"), 0)
	if entry, ok := cache.Entry(string(route.ProviderDatabricks.Login(route.ProfileID(profile)))); ok {
		for _, m := range entry.Models {
			if strings.HasPrefix(string(m.Served), "system.ai.") {
				return "system.ai."
			}
		}
	}
	return "databricks-"
}

// modelSegment is the payload's model id without a [1m] tag; else the display name.
// A Databricks profile serves Claude as databricks-claude-<id> (or system.ai.claude-<id> on gateway), shown in full.
func modelSegment(in Input, prefix string) string {
	id := strings.TrimSuffix(strings.TrimSpace(in.Model.ID), "[1m]")
	if id == "" {
		name := in.Model.DisplayName
		if i := strings.Index(name, " · "); i >= 0 {
			name = name[:i]
		}
		return strings.TrimSpace(strings.ReplaceAll(name, " (1M context)", ""))
	}
	if prefix != "" && strings.HasPrefix(id, "claude-") {
		id = prefix + id
	}
	return id
}

// limitsSegment is "7d:N%" from the payload's seven-day window; "" when absent or its reset has passed.
func limitsSegment(in Input) string {
	w := in.RateLimits.SevenDay
	if w == nil || w.UsedPercentage == nil {
		return ""
	}
	if w.ResetsAt != 0 && w.ResetsAt <= time.Now().Unix() {
		return ""
	}
	return fmt.Sprintf("7d:%d%%", clampPct(int(*w.UsedPercentage+0.5)))
}

func clampPct(n int) int { return min(max(n, 0), 100) }

// tokenCount is n in whole thousands, a half rounding up; a million and up keeps one decimal.
func tokenCount(n int64) string {
	if n < 1000 {
		return strconv.FormatInt(max(n, 0), 10)
	}
	if k := (n + 500) / 1000; k < 1000 {
		return strconv.FormatInt(k, 10) + "k"
	}
	return strconv.FormatFloat(math.Round(float64(n)/1e5)/10, 'f', -1, 64) + "M"
}

func buildCells(f lineFacts) cellBuf {
	b := cellBuf{cells: make([]cell, 0, 96), brks: make([]brk, 0, 8)}
	b.push(f.path, kindRamp)
	b.pushSep(sepPath)
	b.body = len(b.cells)
	emitted := false
	for _, text := range []string{f.model, f.profile} {
		if text == "" {
			continue
		}
		if emitted {
			b.pushSep(sepMinor)
		}
		b.push(text, kindRamp)
		emitted = true
	}
	if f.hasCtx {
		b.pushContext(f, emitted)
	}
	return b
}

// RenderGradient draws the old harness's default gradient statusline; color false drops every escape.
func RenderGradient(in Input, color bool) string {
	line := paintFacts(collectFacts(in), detectMode(), lineWidth())
	if !color {
		return stripSGR(line)
	}
	return line
}

// lineWidth is $COLUMNS less Claude Code's margin; 0 means no wrap, and Claude Code trims what does not fit.
func lineWidth() int {
	n, err := strconv.Atoi(strings.TrimSpace(os.Getenv("COLUMNS")))
	if err != nil || n <= ccMargin {
		return 0
	}
	return n - ccMargin
}

func paintFacts(f lineFacts, mode colorMode, width int) string {
	var out strings.Builder
	out.WriteString(userGreen)
	out.WriteString(f.user)
	out.WriteString(sgrReset)
	out.WriteString(paint(mode, tonePunct, ":", false))
	col := utf8.RuneCountInString(f.user) + 1
	col = wrapCells(&out, buildCells(f), mode, col, width)
	if f.adds == 0 && f.dels == 0 {
		return out.String()
	}
	vel := velocityText(f, mode)
	if width > 0 && col+len(sepPath)+utf8.RuneCountInString(stripSGR(vel)) > width {
		out.WriteByte('\n')
	} else {
		out.WriteString(paint(mode, toneDim, sepPath, false))
	}
	out.WriteString(vel)
	return out.String()
}

// wrapCells writes cells from col, starting a new row before a segment that would cross width (0: never).
func wrapCells(out *strings.Builder, b cellBuf, mode colorMode, col, width int) int {
	bodyDim := towardWhite(toneDim, bodyLift)
	total := float64(max(len(b.cells)-1, 1))
	next := 0
	buf := make([]byte, 0, 48)
	for i := 0; i < len(b.cells); {
		if next < len(b.brks) && b.brks[next].at == i {
			sep := b.brks[next]
			next++
			end := len(b.cells)
			if next < len(b.brks) {
				end = b.brks[next].at
			}
			if width > 0 && col > 0 && col+end-sep.at > width {
				out.WriteByte('\n')
				col, i = 0, sep.at+sep.n
				continue
			}
		}
		tone, dim := gradAt(gemini, float64(i)/total), toneDim
		if i >= b.body {
			tone, dim = bright(tone), bodyDim
		}
		out.Write(appendCell(buf[:0], b.cells[i], mode, tone, dim))
		col++
		i++
	}
	return col
}

func appendCell(buf []byte, c cell, mode colorMode, tone, dim rgb) []byte {
	switch c.kind {
	case kindSep, kindEmpty:
		buf = appendFg(buf, mode, dim, false)
	case kindFilled: // regular weight: a bold ━ draws thicker than the ─ track beside it
		buf = appendFg(buf, mode, tone, false)
	default:
		buf = appendFg(buf, mode, tone, true)
	}
	buf = utf8.AppendRune(buf, c.ch)
	return append(buf, sgrReset...)
}

// velocityText paints "+A -D" in the add and delete tones, then a dim "·pin" or "·fork" for a non-default base.
func velocityText(f lineFacts, mode colorMode) string {
	parts := make([]string, 0, 2)
	if f.adds != 0 {
		parts = append(parts, paint(mode, toneAdd, "+"+strconv.Itoa(f.adds), false))
	}
	if f.dels != 0 {
		parts = append(parts, paint(mode, toneDel, "-"+strconv.Itoa(f.dels), false))
	}
	out := strings.Join(parts, " ")
	if f.baseKind != "" {
		out += paint(mode, toneDim, "·"+f.baseKind, false)
	}
	return out
}

func stripSGR(s string) string { return ansi.Strip(s) }

// pushContext pushes "ctx ━━──── N% · used/size [7d:N%]", led by a separator when something precedes it.
func (b *cellBuf) pushContext(f lineFacts, lead bool) {
	if lead {
		b.pushSep(sepMinor)
	}
	n := (clampPct(int(f.ctxPct+0.5))*barCells + 50) / 100
	b.push("ctx ", kindRamp)
	b.push(strings.Repeat("━", n), kindFilled)
	b.push(strings.Repeat("─", barCells-n), kindEmpty)
	b.push(fmt.Sprintf(" %d%%", clampPct(int(math.Round(f.ctxPct)))), kindRamp)
	b.pushSep(sepMinor)
	b.push(tokenCount(f.tokens)+"/"+tokenCount(f.size), kindRamp)
	if f.limits != "" {
		b.pushSep(" ")
		b.push(f.limits, kindRamp)
	}
}
