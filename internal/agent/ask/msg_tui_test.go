package ask

import (
	"testing"

	"github.com/edotau/claude-code/internal/dev/worktree"
)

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

// An arrow key split after ESC arrives as one key; an ESC whose tail never comes is the Esc key.
func TestChatPumpKeysJoinsSplitEscape(t *testing.T) {
	chunks, ch := make(chan []byte), make(chan chatKey, 8)
	go chatPumpKeys(chunks, ch)
	chunks <- []byte{0x1b}
	chunks <- []byte("[A")
	if k := <-ch; k.kind != ckUp {
		t.Fatalf("split up arrow = %+v, want ckUp", k)
	}
	chunks <- []byte{0x1b}
	if k := <-ch; k.kind != ckEsc {
		t.Fatalf("lone ESC = %+v, want ckEsc", k)
	}
	close(chunks)
	if k, ok := <-ch; ok {
		t.Fatalf("extra key after end of input: %+v", k)
	}
}
