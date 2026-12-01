package ask

import (
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/cli/ui/ansi"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

var escStripRe = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)

func TestDecodeChatKeys(t *testing.T) {
	got := decodeChatKeys([]byte("\x1b[A\x1b[B\x1b[5~\x1b[6~\t\r\x7f\x15\x1bhi"))
	want := []chatKeyKind{ckUp, ckDown, ckPageUp, ckPageDown, ckTab, ckEnter, ckBackspace, ckCtrlU, ckEsc, ckText, ckText}
	if len(got) != len(want) {
		t.Fatalf("got %d keys (%+v), want %d", len(got), got, len(want))
	}
	for i, k := range want {
		if got[i].kind != k {
			t.Errorf("key[%d] = %v, want %v", i, got[i].kind, k)
		}
	}
}

func TestChatStatePostSlashMentionAndTheme(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	st := chatState{
		self: "owner", chat: "#all", themeName: "minimal", width: 100, height: 28,
		roster: ChatRoster{Self: "owner", Peers: []worktree.PeerInfo{
			{Name: "codex", Kind: "vendor", Online: true},
			{Name: "gemini", Kind: "vendor", Online: true},
		}},
	}
	st.draft = "hey @ge"
	if !st.completeMention() || st.draft != "hey @gemini " {
		t.Fatalf("completeMention left %q", st.draft)
	}
	st.draft = "hello agents"
	st.handleKey(chatKey{kind: ckEnter})
	if st.history == nil || len(st.history.Messages) != 1 || st.history.Messages[0].Text != "hello agents" {
		t.Fatalf("post failed: hist=%+v note=%q", st.history, st.note)
	}
	st.draft = "/room #design"
	st.handleKey(chatKey{kind: ckEnter})
	if st.chat != "#design" {
		t.Fatalf("chat = %q, want #design", st.chat)
	}
	st.draft = "/theme"
	st.handleKey(chatKey{kind: ckEnter})
	if st.themeName != "gemini" {
		t.Fatalf("theme = %q, want gemini", st.themeName)
	}
	st.handleKey(chatKey{kind: ckEsc})
	if !st.quit {
		t.Fatal("Esc on empty draft must quit")
	}
}

func makeHistMsg(seq int64, ts int64, from, text string, readBy []string, unread bool) worktree.HistoryMessage {
	m := worktree.HistoryMessage{ReadBy: readBy, Unread: unread}
	m.Seq, m.TS, m.From, m.Text = seq, ts, from, text
	return m
}

func TestRenderChatFrameMinimalAndGeminiNoDimAndFitsWidth(t *testing.T) {
	now := time.Now()
	st := chatState{
		self: "owner", chat: "#all", themeName: "minimal", width: 100, height: 24,
		roster: ChatRoster{
			Self:  "owner",
			Chats: []worktree.ChatSummary{{Chat: "#all", Kind: "room", Unread: 2, Total: 2, Members: []string{"owner", "gemini"}}},
			Peers: []worktree.PeerInfo{{Name: "gemini", Kind: "vendor", Online: true, Model: "argon"}},
		},
		history: &worktree.ChatHistory{
			Chat: "#all", Self: "owner", Members: []string{"owner", "gemini"},
			Messages: []worktree.HistoryMessage{
				makeHistMsg(1, now.Add(-2*time.Minute).Unix(), "owner", "status check", []string{"gemini"}, false),
				makeHistMsg(2, now.Add(-10*time.Second).Unix(), "gemini", "all green", nil, true),
			},
		},
	}
	for _, th := range []string{"minimal", "gemini"} {
		st.themeName = th
		raw := string(renderChatFrame(st, now, true))
		if strings.Contains(raw, ansi.Dim) {
			t.Errorf("%s frame used hard-to-read SGR dim", th)
		}
		plain := escStripRe.ReplaceAllString(raw, "")
		lines := strings.Split(plain, "\n")
		if len(lines) != st.height {
			t.Fatalf("%s frame has %d lines, want %d", th, len(lines), st.height)
		}
		for i, l := range lines {
			if n := textutil.DisplayWidth(l); n > st.width {
				t.Errorf("%s row %d width %d > %d: %q", th, i, n, st.width, l)
			}
		}
		for _, want := range []string{"ROOMS", "LIVE PEERS", "#all", "gemini", "status check", "all green", "✓✓"} {
			if !strings.Contains(plain, want) {
				t.Errorf("%s frame missing %q:\n%s", th, want, plain)
			}
		}
	}
	if !slices.Equal(wrapWords("one two three four", 7), []string{"one two", "three", "four"}) {
		t.Errorf("wrapWords unexpected: %v", wrapWords("one two three four", 7))
	}
}
