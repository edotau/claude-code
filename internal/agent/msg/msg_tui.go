// msg_tui.go runs the pure-Go full-screen chat TUI (`claude-code agents msg --tui`) directly in-process.

package msg

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

const (
	chatPollEvery   = 350 * time.Millisecond
	chatHistoryCap  = 100
	chatDraftMax    = 4000
	chatDefaultRoom = "#all"
	chatGeneralRoom = "#general"
)

// chatFocus tracks which pane receives keyboard input.
type chatFocus int

const (
	focusCompose chatFocus = iota
	focusSide
)

// chatKey is one decoded keyboard event.
type chatKey struct {
	kind chatKeyKind
	text string
}

type chatKeyKind int

const (
	ckText chatKeyKind = iota
	ckUp
	ckDown
	ckPageUp
	ckPageDown
	ckTab
	ckEnter
	ckBackspace
	ckEsc
	ckCtrlC
	ckCtrlU
	ckOther
)

// sideItem is one row in the sidebar (either a #room or an @peer DM).
type sideItem struct {
	chat   string
	label  string
	unread int
	peer   *worktree.PeerInfo
}

// chatState is the pure TUI model between frames.
type chatState struct {
	self          string
	chat          string
	roster        ChatRoster
	history       *worktree.ChatHistory
	focus         chatFocus
	cursor        int
	offset        int
	draft         string
	files         []string
	note          string
	themeName     string
	width, height int
	quit          bool
	pal           chatPalette // built per theme change; renderChatFrame reads it instead of re-decoding palettes.json
	lines         []chatLine  // wrapped transcript for linesFor at linesW, refreshed by reload and resize
	linesFor      *worktree.ChatHistory
	linesW        int
	panelMark     time.Time // last MarkPanelActive call; PanelActive tolerates 15s, so touch every 5s
}

// RunMsgTUI runs the pure-Go full-screen chat panel directly against the local message store.
func RunMsgTUI(chat, from string) int {
	if runtime.GOOS == "windows" || !proc.IsTerminal(os.Stdin) || !proc.IsTerminal(os.Stdout) {
		fmt.Fprintln(os.Stderr, "agents msg --tui: needs a terminal (run in a tmux popup, split, or terminal tab)")
		return 1
	}
	reader := msgPanelSender(from)
	initial := cmp.Or(chat, chatDefaultRoom)
	if initial == "@all" {
		initial = chatDefaultRoom
	}
	if err := runChatLoop(initial, reader); err != nil {
		return msgFail(err)
	}
	return 0
}

func runChatLoop(initialChat, reader string) error {
	keys, restore, err := chatRawKeys()
	if err != nil {
		return fmt.Errorf("terminal raw mode: %w", err)
	}
	defer restore()
	defer func() { _ = os.Remove(filepath.Join(paths.StateDir(), "msgs", ".panel-active")) }()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	w, h := chatTermSize()
	st := chatState{self: reader, chat: initialChat, themeName: "minimal", width: w, height: h}
	st.pal = chatPaletteFor(st.themeName, true)
	st.reload()
	var prev bytes.Buffer
	if err := chatDraw(&st, &prev, true); err != nil {
		return err
	}
	tick := time.NewTicker(chatPollEvery)
	defer tick.Stop()
	return chatEventLoop(ctx, &st, &prev, keys, tick.C)
}

func chatEventLoop(ctx context.Context, st *chatState, prev *bytes.Buffer, keys <-chan chatKey, ticks <-chan time.Time) error {
	for !st.quit {
		select {
		case <-ctx.Done():
			return nil
		case <-ticks:
			st.reload()
			if err := chatDraw(st, prev, false); err != nil {
				return err
			}
		case k, ok := <-keys:
			if !ok {
				return nil
			}
			st.handleKey(k)
			drainChatKeys(st, keys) // a paste buffers many keys; only the last state is drawn
			if st.quit {
				return nil
			}
			if err := chatDraw(st, prev, true); err != nil {
				return err
			}
		}
	}
	return nil
}

// drainChatKeys applies only the keys buffered at entry, so steady input still yields to draws, ticks and ctx.
func drainChatKeys(s *chatState, keys <-chan chatKey) {
	for n := len(keys); n > 0 && !s.quit; n-- {
		select {
		case k, ok := <-keys:
			if !ok {
				return
			}
			s.handleKey(k)
		default:
			return
		}
	}
}

func chatDraw(st *chatState, prev *bytes.Buffer, force bool) error {
	st.width, st.height = chatTermSize()
	if st.linesW != chatRightWidth(st.width) {
		st.refreshLines()
	}
	frame := renderChatFrame(*st, time.Now(), true)
	if !force && bytes.Equal(frame, prev.Bytes()) {
		return nil
	}
	prev.Reset()
	prev.Write(frame)
	_, err := os.Stdout.Write(frame)
	return err
}

// refreshLines re-wraps the history; relative ages in the lines depend on now, so reload runs it every tick.
func (s *chatState) refreshLines() {
	s.linesW = chatRightWidth(s.width)
	s.linesFor = s.history
	s.lines = chatLines(s.history, s.linesW, time.Now())
}

// wrapped returns the stored lines when they match the history and width, else wraps fresh.
func (s chatState) wrapped(width int, now time.Time) []chatLine {
	if s.linesFor == s.history && s.linesW == width {
		return s.lines
	}
	return chatLines(s.history, width, now)
}

func (s *chatState) reload() {
	defer s.refreshLines()
	if time.Since(s.panelMark) >= 5*time.Second {
		worktree.MarkPanelActive()
		s.panelMark = time.Now()
	}
	if r, err := Roster(s.self); err == nil {
		s.roster = r
	} else {
		s.note = textutil.OneLine(err.Error())
		return
	}
	if s.chat == "" {
		s.chat = chatDefaultRoom
	}
	if h, err := worktree.HistoryMsgs(s.chat, s.self, chatHistoryCap, false); err == nil {
		s.history = &h
	} else {
		s.note = textutil.OneLine(err.Error())
	}
	s.clampCursor()
}

func (s *chatState) handleKey(k chatKey) {
	switch k.kind {
	case ckCtrlC:
		s.quit = true
	case ckEsc:
		s.handleEsc()
	case ckPageUp:
		s.scroll(max(1, s.height-8))
	case ckPageDown:
		s.scroll(-max(1, s.height-8))
	case ckTab:
		s.handleTab()
	default:
		if s.focus == focusSide {
			s.handleSideKey(k)
			return
		}
		s.handleComposeKey(k)
	}
}

func (s *chatState) handleEsc() {
	if s.draft != "" {
		s.draft = ""
		return
	}
	s.quit = true
}

func (s *chatState) handleTab() {
	if s.focus == focusCompose && s.completeMention() {
		return
	}
	if s.focus == focusCompose {
		s.focus = focusSide
	} else {
		s.focus = focusCompose
	}
	s.clampCursor()
}

func (s *chatState) handleSideKey(k chatKey) {
	items := s.allItems()
	switch k.kind {
	case ckUp:
		s.cursor = max(0, s.cursor-1)
	case ckDown:
		s.cursor = min(max(0, len(items)-1), s.cursor+1)
	case ckEnter:
		if s.cursor >= 0 && s.cursor < len(items) {
			s.openChat(items[s.cursor].chat)
			s.focus = focusCompose
		}
	case ckText:
		s.handleSideChar(k.text, len(items))
	}
}

func (s *chatState) handleSideChar(ch string, count int) {
	switch ch {
	case "k":
		s.cursor = max(0, s.cursor-1)
	case "j":
		s.cursor = min(max(0, count-1), s.cursor+1)
	case "q":
		s.quit = true
	case "r":
		s.reload()
	case "t":
		s.toggleTheme()
	case "n":
		s.draft = "/room #"
		s.focus = focusCompose
	}
}

func (s *chatState) handleComposeKey(k chatKey) {
	switch k.kind {
	case ckUp:
		s.scroll(1)
	case ckDown:
		s.scroll(-1)
	case ckCtrlU:
		s.draft = ""
	case ckBackspace:
		if len(s.draft) > 0 {
			_, n := utf8.DecodeLastRuneInString(s.draft)
			s.draft = s.draft[:len(s.draft)-n]
		}
	case ckEnter:
		s.submit()
	case ckText:
		if len(s.draft)+len(k.text) <= chatDraftMax {
			s.draft += k.text
		}
	}
}

func (s *chatState) openChat(target string) {
	if target == "@all" {
		target = chatDefaultRoom
	}
	if target != s.chat {
		s.chat, s.offset, s.history = target, 0, nil
	}
	s.reload()
}

func (s *chatState) toggleTheme() {
	if s.themeName == "gemini" {
		s.themeName = "minimal"
	} else {
		s.themeName = "gemini"
	}
	s.pal = chatPaletteFor(s.themeName, true)
}

func (s *chatState) scroll(delta int) {
	bodyRows := max(3, s.height-7)
	maxOff := max(0, len(s.wrapped(chatRightWidth(s.width), time.Now()))-bodyRows)
	s.offset = min(max(s.offset+delta, 0), maxOff)
}

func (s *chatState) submit() {
	raw := strings.TrimSpace(s.draft)
	s.draft, s.note = "", ""
	if raw == "" {
		return
	}
	if strings.HasPrefix(raw, "/") {
		s.runSlash(raw)
		return
	}
	s.post(s.chat, raw)
}

func (s *chatState) runSlash(raw string) {
	cmd, arg, _ := strings.Cut(raw, " ")
	arg = strings.TrimSpace(arg)
	switch cmd {
	case "/room":
		s.openPrefixed("#", arg, "usage: /room #name")
	case "/dm":
		s.openPrefixed("@", arg, "usage: /dm @name")
	case "/all":
		s.openChat(chatDefaultRoom)
		if arg != "" {
			s.post(chatDefaultRoom, arg)
		}
	case "/attach":
		if arg == "" {
			s.note = "usage: /attach <path>"
			return
		}
		s.files = append(s.files, paths.ExpandHome(arg))
		s.note = "attached " + filepath.Base(arg)
	case "/theme":
		s.toggleTheme()
		s.note = "theme: " + s.themeName
	case "/quit":
		s.quit = true
	default:
		s.note = "unknown command: " + cmd + " (try /room, /dm, /all, /attach, /theme)"
	}
}

func (s *chatState) openPrefixed(sigil, arg, usage string) {
	if arg == "" {
		s.note = usage
		return
	}
	if !strings.HasPrefix(arg, sigil) {
		arg = sigil + arg
	}
	s.openChat(arg)
}

func (s *chatState) post(target, text string) {
	if _, err := worktree.PostMsg(target, s.self, text, s.files); err != nil {
		s.note = textutil.OneLine(err.Error())
		return
	}
	s.files = nil
	s.offset = 0
	s.reload()
}

// mentionHints returns sorted @peer matches for a trailing @prefix in the draft.
func (s *chatState) mentionHints() []string {
	idx := strings.LastIndexByte(s.draft, '@')
	if idx < 0 || (idx > 0 && s.draft[idx-1] != ' ') {
		return nil
	}
	prefix := strings.ToLower(s.draft[idx+1:])
	if strings.ContainsAny(prefix, " \t") {
		return nil
	}
	var hits []string
	seen := map[string]bool{}
	for _, p := range s.roster.Peers {
		if p.Name == "" || p.Name == s.self || seen[p.Name] {
			continue
		}
		if strings.HasPrefix(strings.ToLower(p.Name), prefix) {
			seen[p.Name] = true
			hits = append(hits, "@"+p.Name)
		}
	}
	slices.Sort(hits)
	return hits
}

func (s *chatState) completeMention() bool {
	hints := s.mentionHints()
	if len(hints) == 0 {
		return false
	}
	idx := strings.LastIndexByte(s.draft, '@')
	s.draft = s.draft[:idx] + hints[0] + " "
	return true
}

func sidebarGroups(s chatState) (rooms, peers []sideItem) {
	unread := map[string]int{}
	for _, c := range s.roster.Chats {
		unread[c.Chat] = c.Unread
	}
	return sidebarRooms(s, unread), sidebarPeers(s, unread)
}

func sidebarRooms(s chatState, unread map[string]int) []sideItem {
	var rooms []sideItem
	seen := map[string]bool{}
	add := func(name string) {
		if strings.HasPrefix(name, "#") && !seen[name] {
			seen[name] = true
			rooms = append(rooms, sideItem{chat: name, label: name, unread: unread[name]})
		}
	}
	add(chatDefaultRoom)
	add(chatGeneralRoom)
	for _, c := range s.roster.Chats {
		if c.Kind == "room" {
			add(c.Chat)
		}
	}
	add(s.chat)
	return rooms
}

func sidebarPeers(s chatState, unread map[string]int) []sideItem {
	seen := map[string]bool{"": true, "all": true, s.self: true}
	var list []worktree.PeerInfo
	add := func(p worktree.PeerInfo) {
		if !seen[p.Name] {
			seen[p.Name] = true
			list = append(list, p)
		}
	}
	for _, p := range s.roster.Peers {
		add(p)
	}
	for _, c := range s.roster.Chats {
		if c.Kind == "dm" && strings.HasPrefix(c.Chat, "@") {
			add(worktree.PeerInfo{Name: c.Chat[1:], Kind: "claude"})
		}
	}
	if name, ok := strings.CutPrefix(s.chat, "@"); ok {
		add(worktree.PeerInfo{Name: name, Kind: "claude"})
	}
	slices.SortStableFunc(list, comparePeers)
	peers := make([]sideItem, len(list))
	for i := range list {
		p := list[i]
		peers[i] = sideItem{chat: "@" + p.Name, label: p.Name, unread: unread["@"+p.Name], peer: &p}
	}
	return peers
}

func comparePeers(a, b worktree.PeerInfo) int {
	if a.Online != b.Online {
		if a.Online {
			return -1
		}
		return 1
	}
	return strings.Compare(a.Name, b.Name)
}

func (s *chatState) allItems() []sideItem {
	rooms, peers := sidebarGroups(*s)
	return append(rooms, peers...)
}

func (s *chatState) clampCursor() {
	n := len(s.allItems())
	if n == 0 {
		s.cursor = 0
		return
	}
	s.cursor = min(max(s.cursor, 0), n-1)
}

// decodeChatKeys parses raw terminal input bytes into chatKey events.
func decodeChatKeys(b []byte) []chatKey {
	var out []chatKey
	for len(b) > 0 {
		n, k := decodeChatKey(b)
		if k.kind != ckOther {
			out = append(out, k)
		}
		b = b[n:]
	}
	return out
}

var chatCtrlKeys = map[byte]chatKeyKind{
	0x03: ckCtrlC, 0x04: ckCtrlC, 0x15: ckCtrlU, '\t': ckTab, '\r': ckEnter, '\n': ckEnter, 0x7f: ckBackspace, 0x08: ckBackspace,
}

var chatEscSeqs = []struct {
	seq  []byte
	kind chatKeyKind
}{
	{[]byte("\x1b[5~"), ckPageUp}, {[]byte("\x1b[6~"), ckPageDown},
	{[]byte("\x1b[A"), ckUp}, {[]byte("\x1bOA"), ckUp}, {[]byte("\x1b[B"), ckDown}, {[]byte("\x1bOB"), ckDown},
}

func decodeChatKey(b []byte) (int, chatKey) {
	for _, s := range chatEscSeqs {
		if bytes.HasPrefix(b, s.seq) {
			return len(s.seq), chatKey{kind: s.kind}
		}
	}
	if kind, ok := chatCtrlKeys[b[0]]; ok {
		return 1, chatKey{kind: kind}
	}
	if b[0] == 0x1b {
		if n, _ := chatEscLen(b); n > 0 {
			return n, chatKey{kind: ckOther}
		}
		return 1, chatKey{kind: ckEsc}
	}
	if b[0] < 0x20 {
		return 1, chatKey{kind: ckOther}
	}
	r, size := utf8.DecodeRune(b)
	return size, chatKey{kind: ckText, text: string(r)}
}

// chatEscLen is the CSI (ESC [ … final 0x40-0x7E) or SS3 (ESC O x) length at b's start, 0 for none; !whole: cut off.
func chatEscLen(b []byte) (n int, whole bool) {
	if len(b) < 2 || b[0] != 0x1b || !strings.ContainsRune("[O", rune(b[1])) {
		return 0, true
	}
	if b[1] == 'O' {
		return min(3, len(b)), len(b) >= 3
	}
	end := bytes.IndexFunc(b[2:], func(r rune) bool { return r < 0x20 || r >= 0x40 }) // first byte past the parameters
	if end < 0 {
		return len(b), false
	}
	if c := b[2+end]; c >= 0x40 && c <= 0x7e {
		return 2 + end + 1, true
	}
	return 2 + end, true // not a final byte: the sequence ends before it
}

// chatWholeKeys is how many leading bytes of b are complete keys, plus those keys; the rest is still arriving.
func chatWholeKeys(b []byte) (int, []chatKey) {
	var keys []chatKey
	i := 0
	for i < len(b) {
		rest := b[i:]
		loneEsc := len(rest) == 1 && rest[0] == 0x1b // Esc, or the head of a sequence whose tail is in the next read
		if _, whole := chatEscLen(rest); !whole || loneEsc || (rest[0] >= utf8.RuneSelf && !utf8.FullRune(rest)) {
			break
		}
		n, k := decodeChatKey(rest)
		if k.kind != ckOther {
			keys = append(keys, k)
		}
		i += n
	}
	return i, keys
}

// chatEscWait is how long a cut rune or escape sequence (a lone ESC included) waits for its tail.
const chatEscWait = 50 * time.Millisecond

// chatPumpKeys decodes chunks into keys and closes ch; a tail cut by a read boundary waits chatEscWait for the rest.
func chatPumpKeys(chunks <-chan []byte, ch chan<- chatKey) {
	defer close(ch)
	var pending []byte
	for {
		var wait <-chan time.Time
		if len(pending) > 0 {
			wait = time.After(chatEscWait)
		}
		whole, open := len(pending), true // on timeout or end of input, decode what is left as is
		var keys []chatKey
		select {
		case b, ok := <-chunks:
			open = ok
			if ok {
				pending = append(pending, b...)
				whole, keys = chatWholeKeys(pending)
			} else {
				keys = decodeChatKeys(pending)
			}
		case <-wait:
			keys = decodeChatKeys(pending)
		}
		for _, k := range keys {
			ch <- k
		}
		pending = append(pending[:0], pending[whole:]...)
		if !open {
			return
		}
	}
}

func chatStty(args ...string) (string, error) {
	cmd := exec.CommandContext(context.Background(), "stty", args...)
	cmd.Stdin = os.Stdin
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func chatRawKeys() (<-chan chatKey, func(), error) {
	saved, err := chatStty("-g")
	if err != nil {
		return nil, nil, err
	}
	if _, err := chatStty("-icanon", "-echo", "-isig", "min", "1"); err != nil {
		return nil, nil, err
	}
	_, _ = io.WriteString(os.Stdout, "\x1b[?1049h\x1b[?25l")
	ch, chunks := make(chan chatKey, 32), make(chan []byte)
	go func() {
		defer close(chunks)
		buf := make([]byte, 256)
		for {
			n, err := os.Stdin.Read(buf)
			if n > 0 {
				chunks <- bytes.Clone(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()
	go chatPumpKeys(chunks, ch)
	return ch, func() {
		_, _ = io.WriteString(os.Stdout, "\x1b[?25h\x1b[?1049l")
		_, _ = chatStty(saved)
	}, nil
}

func chatTermSize() (int, int) {
	w, h, err := proc.Size(int(os.Stdout.Fd()))
	if err != nil || w <= 0 || h <= 0 {
		return 100, 30
	}
	return w, h
}
