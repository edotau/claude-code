// msg_tui_render.go paints the pure-Go chat TUI with the minimal/gemini high-contrast palettes.

package msg

import (
	"bytes"
	"cmp"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/cli/ui/ansi"
	"github.com/edotau/claude-code/internal/cli/ui/theme"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

const chatHelpText = "Enter send · ↑/↓ PgUp/PgDn scroll · /dm @name · /room #name · /all <msg> · /attach <path>"

// chatPalette holds precomputed truecolor/256 SGR escapes for the chat TUI (zero dim SGR).
type chatPalette struct {
	on          bool
	text        string
	bright      string
	muted       string
	accent      string
	focusBorder string
	idleBorder  string
	section     string
	activeBg    string
	badge       string
	online      string
	offline     string
	warn        string
	family      map[string]string
}

func chatPaletteFor(name string, colorOn bool) chatPalette {
	if !colorOn {
		return chatPalette{}
	}
	mode := theme.Look{}.Mode()
	fg := func(hex string, bold bool) string { return ansi.FgSeq(mode, ansi.Hex(hex), bold) }
	bg := func(hex string) string { return ansi.BgSeq(mode, ansi.Hex(hex)) }
	if name == "gemini" {
		return chatPalette{
			on: true, text: fg("#F0EBF8", false), bright: fg("#FFFFFF", true), muted: fg("#B4A7C7", false),
			accent: fg("#7FA6E0", true), focusBorder: fg("#C89BD8", false), idleBorder: fg("#7A638A", false),
			section: fg("#C89BD8", true), activeBg: bg("#2D1B3D"), badge: bg("#3D1F36") + fg("#FF9EBB", true),
			online: fg("#A6DA95", true), offline: fg("#7A638A", false), warn: fg("#EED49F", true),
			family: map[string]string{
				"claude": fg("#F5A97F", true), "codex": fg("#A6DA95", true), "gemini": fg("#7FA6E0", true),
				"copilot": fg("#C89BD8", true), "opencode": fg("#EED49F", true), "pi": fg("#9CC09F", true),
				"owner": fg("#FFFFFF", true), "other": fg("#E06B93", true),
			},
		}
	}
	minPal := theme.LoadPalettes().Powerline["minimal"]
	slot := func(k, field, fallback string) string {
		if m := minPal[k]; m != nil && m[field] != "" {
			return m[field]
		}
		return fallback
	}
	sage, gold, peach := slot("cwd", "fg", "#9CC09F"), slot("branch", "fg", "#EED49F"), slot("model", "fg", "#F5A97F")
	blue, green := slot("context", "fg", "#8AADF4"), slot("limit7d", "fg", "#A6DA95")
	slateBg, badgeBg := slot("effort", "bg", "#1E2A36"), slot("branch", "bg", "#2E2820")
	return chatPalette{
		on: true, text: fg("#E6ECF8", false), bright: fg("#F0F4FF", true), muted: fg("#A5ADCB", false),
		accent: fg(sage, true), focusBorder: fg(blue, false), idleBorder: fg("#6E738D", false),
		section: fg(blue, true), activeBg: bg(slateBg), badge: bg(badgeBg) + fg(gold, true),
		online: fg(green, true), offline: fg("#6E738D", false), warn: fg(gold, true),
		family: map[string]string{
			"claude": fg(peach, true), "codex": fg(green, true), "gemini": fg(blue, true),
			"copilot": fg("#C89BD8", true), "opencode": fg(gold, true), "pi": fg(sage, true),
			"owner": fg("#F0F4FF", true), "other": fg("#CAD3F5", true),
		},
	}
}

func (p chatPalette) wrap(seq, s string) string {
	if !p.on || seq == "" || s == "" {
		return s
	}
	return seq + s + ansi.Reset
}

func (p chatPalette) familySeq(name string) string {
	if !p.on {
		return ""
	}
	return p.family[senderFamily(name)]
}

func senderFamily(name string) string {
	n := strings.ToLower(strings.TrimPrefix(name, "@"))
	if n == "owner" || n == "user" || n == "human" {
		return "owner"
	}
	for _, fam := range []string{"gemini", "agy"} {
		if strings.HasPrefix(n, fam) {
			return "gemini"
		}
	}
	for _, fam := range []string{"claude", "codex", "copilot", "opencode", "pi"} {
		if strings.HasPrefix(n, fam) {
			return fam
		}
	}
	return "other"
}

func chatSideWidth(total int) int {
	return min(32, max(22, total*26/100))
}

func chatRightWidth(total int) int {
	return max(24, total-chatSideWidth(total)-1)
}

// renderChatFrame builds one full screen frame in memory with cursor-home and per-line clear escapes.
func renderChatFrame(st chatState, now time.Time, colorOn bool) []byte {
	w, h := max(st.width, 50), max(st.height, 12)
	pal := st.pal
	if pal.on != colorOn {
		pal = chatPaletteFor(st.themeName, colorOn) // state built without a stored palette
	}
	sideW := chatSideWidth(w)
	rightW := max(24, w-sideW-1)
	left := renderSidebar(st, sideW, h, pal)
	right := renderMainPane(st, rightW, h, now, pal)
	var buf bytes.Buffer
	buf.WriteString("\x1b[H")
	for i := range h {
		buf.WriteString(left[i])
		buf.WriteByte(' ')
		buf.WriteString(right[i])
		buf.WriteString("\x1b[K")
		if i+1 < h {
			buf.WriteByte('\n')
		}
	}
	buf.WriteString("\x1b[J")
	return buf.Bytes()
}

func renderSidebar(st chatState, width, height int, pal chatPalette) []string {
	inner := max(4, width-2)
	border := pal.idleBorder
	if st.focus == focusSide {
		border = pal.focusBorder
	}
	rooms, peers := sidebarGroups(st)
	bodyCap := max(1, height-2)
	content := appendSideItems(nil, " ROOMS", rooms, 0, st, inner, bodyCap, pal)
	if len(content)+1 < bodyCap {
		content = append(content, strings.Repeat(" ", inner))
		content = appendSideItems(content, " LIVE PEERS", peers, len(rooms), st, inner, bodyCap, pal)
	}
	for len(content) < bodyCap {
		content = append(content, strings.Repeat(" ", inner))
	}
	out := make([]string, 0, height)
	out = append(out, pal.wrap(border, "╭"+strings.Repeat("─", inner)+"╮"))
	for i := range bodyCap {
		out = append(out, pal.wrap(border, "│")+content[i]+pal.wrap(border, "│"))
	}
	return append(out, pal.wrap(border, "╰"+strings.Repeat("─", inner)+"╯"))
}

func appendSideItems(dst []string, title string, items []sideItem, base int, st chatState, inner, capRows int, pal chatPalette) []string {
	dst = append(dst, pal.wrap(pal.section, textutil.PadCells(title, inner, false)))
	if len(items) == 0 && len(dst) < capRows {
		return append(dst, pal.wrap(pal.muted, textutil.PadCells(" none online yet", inner, false)))
	}
	for i, it := range items {
		if len(dst) >= capRows {
			break
		}
		dst = append(dst, renderSideRow(it, it.chat == st.chat, st.focus == focusSide && st.cursor == base+i, inner, pal))
	}
	return dst
}

func sideRowParts(it sideItem, pal chatPalette) (dot, dotSeq, badge, tag string) {
	if it.peer != nil {
		dot, dotSeq = "○ ", pal.offline
		if it.peer.Online {
			dot, dotSeq = "● ", pal.online
		}
		if t := textutil.TruncateCells(textutil.OneLine(cmp.Or(it.peer.Model, it.peer.Status)), 10, "…"); t != "" {
			tag = " " + t
		}
	}
	if it.unread > 0 {
		badge = fmt.Sprintf(" [%d]", it.unread)
	}
	return dot, dotSeq, badge, tag
}

func sideRowColors(it sideItem, isActive, isCursor bool, pal chatPalette) (bg, leadSeq, nameSeq string) {
	leadSeq, nameSeq = pal.muted, pal.text
	if isActive || isCursor {
		bg, leadSeq = pal.activeBg, pal.accent
	}
	switch {
	case isCursor:
		nameSeq = pal.bright
	case it.peer != nil:
		nameSeq = pal.familySeq(it.label)
	case isActive:
		nameSeq = pal.accent
	}
	return bg, leadSeq, nameSeq
}

func renderSideRow(it sideItem, isActive, isCursor bool, inner int, pal chatPalette) string {
	lead := "  "
	if isActive {
		lead = "▸ "
	}
	dot, dotSeq, badge, tag := sideRowParts(it, pal)
	used := textutil.DisplayWidth(lead) + textutil.DisplayWidth(dot) + textutil.DisplayWidth(badge) + textutil.DisplayWidth(tag) + 1
	name := textutil.TruncateCells(textutil.OneLine(it.label), max(4, inner-used), "…")
	pad := max(0, inner-used-textutil.DisplayWidth(name))
	bg, leadSeq, nameSeq := sideRowColors(it, isActive, isCursor, pal)
	var b strings.Builder
	b.WriteString(pal.wrap(bg, " "))
	b.WriteString(pal.wrap(bg+leadSeq, lead))
	b.WriteString(pal.wrap(bg+dotSeq, dot))
	b.WriteString(pal.wrap(bg+nameSeq, name))
	b.WriteString(pal.wrap(pal.badge, badge))
	b.WriteString(pal.wrap(bg+pal.muted, tag))
	if pad > 0 {
		b.WriteString(pal.wrap(bg, strings.Repeat(" ", pad)))
	}
	return b.String()
}

func renderMainPane(st chatState, width, height int, now time.Time, pal chatPalette) []string {
	bodyRows := max(1, height-7)
	out := make([]string, 0, height)
	out = append(out, renderChatHeader(st, width, pal)...)
	out = append(out, renderTranscript(st, width, bodyRows, now, pal)...)
	out = append(out, renderComposer(st, width, pal)...)
	for len(out) < height {
		out = append(out, strings.Repeat(" ", width))
	}
	return out[:height]
}

func renderChatHeader(st chatState, width int, pal chatPalette) []string {
	members := chatMemberList(st)
	online := 0
	for _, p := range st.roster.Peers {
		if p.Online {
			online++
		}
	}
	rightMeta := fmt.Sprintf(" · ● %d online", online)
	if st.offset > 0 {
		rightMeta += fmt.Sprintf(" · ↑%d", st.offset)
	}
	who := ""
	if len(members) > 0 {
		who = " · " + strings.Join(members, ", ")
	}
	availWho := max(0, width-2-textutil.DisplayWidth(st.chat)-textutil.DisplayWidth(rightMeta))
	who = textutil.TruncateCells(who, availWho, "…")
	pad := max(0, width-1-textutil.DisplayWidth(st.chat)-textutil.DisplayWidth(who)-textutil.DisplayWidth(rightMeta))
	top := pal.wrap(pal.activeBg, " ") + pal.wrap(pal.activeBg+pal.accent, st.chat) +
		pal.wrap(pal.activeBg+pal.text, who) + pal.wrap(pal.activeBg+pal.online, rightMeta) +
		pal.wrap(pal.activeBg, strings.Repeat(" ", pad))
	keys := renderKeyLegend(st.themeName, width, pal)
	rule := pal.wrap(pal.idleBorder, strings.Repeat("─", width))
	return []string{top, keys, rule}
}

func renderKeyLegend(themeName string, width int, pal chatPalette) string {
	pairs := [][2]string{{"Tab", "pane"}, {"n", "new"}, {"r", "refresh"}, {"t", "theme:" + themeName}, {"Esc", "close"}}
	var plainBuf strings.Builder
	plainBuf.WriteByte(' ')
	for i, kv := range pairs {
		if i > 0 {
			plainBuf.WriteString(" · ")
		}
		plainBuf.WriteString(kv[0])
		plainBuf.WriteByte(' ')
		plainBuf.WriteString(kv[1])
	}
	plain := plainBuf.String()
	if textutil.DisplayWidth(plain) > width || !pal.on {
		return textutil.PadCells(textutil.TruncateCells(plain, width, "…"), width, false)
	}
	var b strings.Builder
	b.WriteByte(' ')
	for i, kv := range pairs {
		if i > 0 {
			b.WriteString(pal.wrap(pal.idleBorder, " · "))
		}
		b.WriteString(pal.wrap(pal.accent, kv[0]))
		b.WriteByte(' ')
		b.WriteString(pal.wrap(pal.muted, kv[1]))
	}
	if pad := width - textutil.DisplayWidth(plain); pad > 0 {
		b.WriteString(strings.Repeat(" ", pad))
	}
	return b.String()
}

func chatMemberList(st chatState) []string {
	if st.history != nil && len(st.history.Members) > 0 {
		return st.history.Members
	}
	for _, c := range st.roster.Chats {
		if c.Chat == st.chat && len(c.Members) > 0 {
			return c.Members
		}
	}
	return nil
}

// chatLine is one wrapped screen row inside the transcript.
type chatLine struct {
	blank bool
	time  string
	from  string
	text  string
	tail  string
	mark  string
	isNew bool
}

func chatLines(h *worktree.ChatHistory, width int, now time.Time) []chatLine {
	if h == nil {
		return nil
	}
	var out []chatLine
	prevFrom := ""
	for _, m := range h.Messages {
		if prevFrom != "" && prevFrom != m.From {
			out = append(out, chatLine{blank: true})
		}
		prevFrom = m.From
		ts := fmt.Sprintf("%s %3s", time.Unix(m.TS, 0).Format("15:04"), shortAge(now.Sub(time.Unix(m.TS, 0))))
		tail := filePills(m.Files)
		mark := msgReceipt(m, h.Self, h.Members)
		wrapW := max(12, width-textutil.DisplayWidth(ts)-textutil.DisplayWidth(m.From)-6)
		parts := wrapWords(m.Text, wrapW)
		for i, part := range parts {
			if i == 0 {
				out = append(out, chatLine{time: ts, from: m.From, text: part, isNew: m.Unread})
			} else {
				out = append(out, chatLine{text: strings.Repeat(" ", len(ts)+3) + part, isNew: m.Unread})
			}
		}
		last := &out[len(out)-1]
		last.tail, last.mark = tail, mark
	}
	return out
}

func renderTranscript(st chatState, width, rows int, now time.Time, pal chatPalette) []string {
	lines := st.wrapped(width, now)
	end := max(0, len(lines)-st.offset)
	start := max(0, end-rows)
	shown := lines[start:end]
	out := make([]string, 0, rows)
	if len(shown) == 0 {
		for range rows - 1 {
			out = append(out, strings.Repeat(" ", width))
		}
		empty := "  no messages yet — type below and press Enter"
		out = append(out, pal.wrap(pal.muted, textutil.PadCells(textutil.TruncateCells(empty, width, "…"), width, false)))
		return out
	}
	for range rows - len(shown) {
		out = append(out, strings.Repeat(" ", width))
	}
	for _, l := range shown {
		out = append(out, renderChatLine(l, width, pal))
	}
	return out
}

func renderChatLine(l chatLine, width int, pal chatPalette) string {
	if l.blank {
		return strings.Repeat(" ", width)
	}
	bar, barSeq := "  ", pal.idleBorder
	if l.isNew {
		bar, barSeq = "▎ ", pal.warn
	}
	var b strings.Builder
	b.WriteString(pal.wrap(barSeq, bar))
	prefixW := 2 + writeChatPrefix(&b, l, pal)
	mark := ""
	if l.mark != "" {
		mark = " " + l.mark
	}
	tailW := textutil.DisplayWidth(l.tail) + textutil.DisplayWidth(mark)
	body := textutil.TruncateCells(l.text, max(0, width-prefixW-tailW), "…")
	bodySeq := pal.text
	if l.isNew {
		bodySeq = pal.bright
	}
	b.WriteString(pal.wrap(bodySeq, body))
	used := prefixW + textutil.DisplayWidth(body) + writeChatTail(&b, l.tail, mark, width-prefixW-textutil.DisplayWidth(body), pal)
	if pad := width - used; pad > 0 {
		b.WriteString(strings.Repeat(" ", pad))
	}
	return b.String()
}

func writeChatPrefix(b *strings.Builder, l chatLine, pal chatPalette) int {
	if l.from == "" {
		return 0
	}
	t, f := l.time+" ", l.from+" "
	b.WriteString(pal.wrap(pal.muted, t))
	b.WriteString(pal.wrap(pal.familySeq(l.from), f))
	return textutil.DisplayWidth(t) + textutil.DisplayWidth(f)
}

func writeChatTail(b *strings.Builder, tail, mark string, room int, pal chatPalette) int {
	used := 0
	if w := textutil.DisplayWidth(tail); tail != "" && used+w <= room {
		b.WriteString(pal.wrap(pal.warn, tail))
		used += w
	}
	if w := textutil.DisplayWidth(mark); mark != "" && used+w <= room {
		mSeq := pal.muted
		if mark == " ✓✓" {
			mSeq = pal.online
		}
		b.WriteString(pal.wrap(mSeq, mark))
		used += w
	}
	return used
}

func renderComposer(st chatState, width int, pal chatPalette) []string {
	inner := max(4, width-2)
	border := pal.idleBorder
	promptSeq := pal.muted
	if st.focus == focusCompose {
		border = pal.accent
		promptSeq = pal.accent
	}
	prompt := " " + st.chat + " › "
	cursor := ""
	if st.focus == focusCompose {
		cursor = "█"
	}
	room := max(1, inner-textutil.DisplayWidth(prompt)-textutil.DisplayWidth(cursor)-1)
	shown := tailRunes(st.draft, room)
	pad := max(0, inner-textutil.DisplayWidth(prompt)-textutil.DisplayWidth(shown)-textutil.DisplayWidth(cursor))
	mid := pal.wrap(border, "│") + pal.wrap(promptSeq, prompt) + pal.wrap(pal.bright, shown) +
		pal.wrap(pal.accent, cursor) + strings.Repeat(" ", pad) + pal.wrap(border, "│")
	hint, isAlert := composerHint(st)
	hintSeq := pal.muted
	if isAlert {
		hintSeq = pal.warn
	}
	hintLine := pal.wrap(hintSeq, textutil.PadCells(textutil.TruncateCells(" "+hint, width, "…"), width, false))
	return []string{
		pal.wrap(border, "╭"+strings.Repeat("─", inner)+"╮"),
		mid,
		pal.wrap(border, "╰"+strings.Repeat("─", inner)+"╯"),
		hintLine,
	}
}

func composerHint(st chatState) (string, bool) {
	if hints := st.mentionHints(); len(hints) > 0 {
		return "Tab completes: " + strings.Join(hints, "  "), true
	}
	held := ""
	if len(st.files) > 0 {
		names := make([]string, len(st.files))
		for i, f := range st.files {
			names[i] = filepath.Base(f)
		}
		held = "📎 " + strings.Join(names, ", ") + " · "
	}
	if st.note != "" {
		return held + st.note, true
	}
	return held + chatHelpText, false
}

func filePills(files []worktree.MsgFile) string {
	if len(files) == 0 {
		return ""
	}
	var b strings.Builder
	for _, f := range files {
		b.WriteString(" [📎 ")
		b.WriteString(textutil.TruncateCells(filepath.Base(f.Path), 24, "…"))
		b.WriteByte(']')
	}
	return b.String()
}

func msgReceipt(m worktree.HistoryMessage, self string, members []string) string {
	if self == "" || m.From != self {
		return ""
	}
	readers := slices.DeleteFunc(slices.Clone(m.ReadBy), func(r string) bool { return r == self })
	others := slices.DeleteFunc(slices.Clone(members), func(r string) bool { return r == self })
	if len(others) > 0 {
		for _, o := range others {
			if !slices.Contains(readers, o) {
				return "✓"
			}
		}
		return "✓✓"
	}
	if len(readers) > 0 {
		return "✓✓"
	}
	return "✓"
}

func shortAge(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

func wrapWords(s string, width int) []string {
	var out []string
	for para := range strings.SplitSeq(s, "\n") {
		words := strings.Fields(para)
		if len(words) == 0 {
			out = append(out, "")
			continue
		}
		line := words[0]
		for _, w := range words[1:] {
			if textutil.DisplayWidth(line)+1+textutil.DisplayWidth(w) <= width {
				line += " " + w
			} else {
				out = append(out, line)
				line = w
			}
		}
		out = append(out, line)
	}
	if len(out) == 0 {
		return []string{""}
	}
	return out
}

func tailRunes(s string, limit int) string {
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[len(r)-limit:])
}
