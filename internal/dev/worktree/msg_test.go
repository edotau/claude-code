package worktree

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
)

func msgPost(t *testing.T, from, text string, files ...string) {
	t.Helper()
	if _, err := PostMsg("#duo", from, text, files); err != nil {
		t.Fatal(err)
	}
}

// msgRead returns the comma-joined texts reader sees and the attachment copies among them.
func msgRead(t *testing.T, reader string) (texts string, copies []string) {
	t.Helper()
	got, err := ReadMsgs("#duo", reader)
	if err != nil {
		t.Fatal(err)
	}
	var ts []string
	for _, m := range got {
		ts = append(ts, m.Text)
		for _, f := range m.Files {
			copies = append(copies, f.Copy)
		}
	}
	return strings.Join(ts, ","), copies
}

func TestMsgReadersSeeOnlyNewForeignPosts(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	attach := filepath.Join(t.TempDir(), "note.txt")
	if err := os.WriteFile(attach, []byte("body"), 0o600); err != nil {
		t.Fatal(err)
	}
	msgPost(t, "alpha", "one", attach)
	msgPost(t, "beta", "two")
	msgPost(t, "alpha", "three")
	got, copies := msgRead(t, "beta")
	_, statErr := os.Stat(strings.Join(copies, ""))
	again, _ := msgRead(t, "beta")
	mine, _ := msgRead(t, "alpha")
	chats, roomsErr := ChatsFor("alpha")
	_, badErr := PostMsg("#../x", "alpha", "hi", nil)
	for _, c := range []struct{ name, got, want string }{
		{"beta first read", got, "one,three"},
		{"beta second read", again, ""},
		{"alpha read", mine, "two"},
		{"alpha chats", strings.Join(chats, ","), "#duo"},
	} {
		if c.got != c.want {
			t.Errorf("%s = %q, want %q", c.name, c.got, c.want)
		}
	}
	if statErr != nil || roomsErr != nil || !errors.Is(badErr, ErrMsgInput) {
		t.Fatalf("copy stat %v, chats %v, bad name %v", statErr, roomsErr, badErr)
	}
}

func TestPostMsgKeepsSenderOutOfInbox(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	if _, err := PostMsg("@owner", "sender", "one", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(chatCursor("@owner", "sender")); !os.IsNotExist(err) {
		t.Fatalf("sender joined inbox: %v", err)
	}
	if err := joinChat("@owner", "sender"); err != nil {
		t.Fatal(err)
	} // pre-migration store
	if _, err := PostMsg("#room", "sender", "room", nil); err != nil {
		t.Fatal(err)
	}
	chats, err := ChatsFor("sender")
	if err != nil || !slices.Equal(chats, []string{"#room"}) {
		t.Fatalf("sender chats %v, %v", chats, err)
	}
	if raw, err := os.ReadFile(chatCursor("@owner", "sender")); err != nil || string(raw) != "0" {
		t.Fatalf("legacy cursor changed: %q, %v", raw, err)
	}
	chats, err = ChatsFor("owner")
	if err != nil || !slices.Contains(chats, "@owner") {
		t.Fatalf("owner chats %v, %v", chats, err)
	}
	msgs, err := ReadMsgs("@owner", "owner")
	if err != nil || len(msgs) != 1 || msgs[0].Text != "one" {
		t.Fatalf("owner lost message: %v, %v", msgs, err)
	}
	if _, err := PostMsg("@sender", "owner", "reply", nil); err != nil {
		t.Fatal(err)
	}
	msgs, err = ReadMsgs("@sender", "sender")
	if err != nil || len(msgs) != 1 || msgs[0].Text != "reply" {
		t.Fatalf("sender lost reply: %v, %v", msgs, err)
	}
}

func TestCallerNameWithinSkipsOuterSession(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv(paths.SessionIDEnv, "child-session")
	raw, _ := json.Marshal(SessionEntry{PID: os.Getpid(), SessionID: "child-session", Name: "child-name"})
	path := filepath.Join(paths.ConfigDir(), "sessions", "fixture.json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if got := CallerNameWithin(os.Getppid()); got != "child-name" {
		t.Fatalf("child name = %q", got)
	}
	if got := CallerNameWithin(os.Getpid()); got != "" {
		t.Fatalf("inherited outer session = %q", got)
	}
}

func registerChatPeer(t *testing.T, name string, pid int) {
	t.Helper()
	raw, err := json.Marshal(SessionEntry{PID: pid, SessionID: name + "-session", Name: name, Status: "idle", Cwd: "/repo"})
	if err != nil {
		t.Fatal(err)
	}
	if err := paths.AtomicWrite(filepath.Join(paths.ConfigDir(), "sessions", name+".json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRoomMentionsEnrollAndNotify(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	registerChatPeer(t, "alpha", os.Getpid())
	registerChatPeer(t, "beta", os.Getpid())
	msgPost(t, "alpha", "@beta @beta @codex @alpha hello")
	if got := chatMembers("#duo"); !slices.Equal(got, []string{"alpha", "beta", "codex"}) {
		t.Fatalf("members = %v", got)
	}
	notices, err := DrainErr("beta-session")
	if err != nil || len(notices) != 1 || notices[0].Kind != msgKind {
		t.Fatalf("mention notices = %v, %v", notices, err)
	}
	notices, err = DrainErr("alpha-session")
	if err != nil || len(notices) != 0 {
		t.Fatalf("sender notices = %v, %v", notices, err)
	}
}

func TestBroadcastEnrollsLiveAndReachesFutureVendors(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	registerChatPeer(t, "alpha", os.Getpid())
	registerChatPeer(t, "beta", os.Getpid())
	registerChatPeer(t, "dead", 0)
	for _, chat := range []string{"@all", "#all"} {
		if _, err := PostMsg(chat, "alpha", "broadcast", nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(chatLog("@all")); !os.IsNotExist(err) {
		t.Fatalf("alias stored separately: %v", err)
	}
	if got := chatMembers("#all"); !slices.Equal(got, []string{"alpha", "beta"}) {
		t.Fatalf("broadcast members = %v", got)
	}
	notices, err := DrainErr("beta-session")
	if err != nil || len(notices) != 2 {
		t.Fatalf("broadcast notices = %v, %v", notices, err)
	}
	assertFutureBroadcastReader(t)
}

func assertFutureBroadcastReader(t *testing.T) {
	t.Helper()
	chats, err := ChatsFor("gemini")
	if err != nil || !slices.Equal(chats, []string{"#all"}) {
		t.Fatalf("future vendor chats = %v, %v", chats, err)
	}
	items, err := CollectInbox([]string{"@all"}, "gemini")
	if err != nil || len(items) != 2 || items[0].Chat != "#all" {
		t.Fatalf("alias read = %v, %v", items, err)
	}
}

func TestHistoryPeekAndReadReceipts(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	msgPost(t, "alpha", "one")
	msgPost(t, "beta", "two")
	msgPost(t, "alpha", "three")
	peek, err := HistoryMsgs("#duo", "beta", 2, true)
	if err != nil || len(peek.Messages) != 2 || peek.Messages[0].Text != "two" || peek.Messages[0].Unread {
		t.Fatalf("peek includes own post = %+v, %v", peek, err)
	}
	if !peek.Messages[1].Unread || readInt(chatCursor("#duo", "beta")) != 0 {
		t.Fatalf("peek moved cursor or lost unread state: %+v", peek)
	}
	assertHistoryReceipts(t)
}

func assertHistoryReceipts(t *testing.T) {
	t.Helper()
	history, err := HistoryMsgs("#duo", "beta", 1, false)
	if err != nil || len(history.Messages) != 1 || readInt(chatCursor("#duo", "beta")) != 3 {
		t.Fatalf("history consume = %+v, %v", history, err)
	}
	peek, err := HistoryMsgs("#duo", "alpha", 0, true)
	if err != nil || len(peek.Messages) != 3 || !slices.Equal(peek.Messages[2].ReadBy, []string{"beta"}) {
		t.Fatalf("receipts = %+v, %v", peek, err)
	}
	if err := JoinChat("#duo", "beta"); err != nil || readInt(chatCursor("#duo", "beta")) != 3 {
		t.Fatalf("join reset cursor: %v", err)
	}
}

func TestHistoryJoinsOnlyOnConsumeAndDefaultsLimit(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	for range 52 {
		msgPost(t, "alpha", "message")
	}
	peek, err := HistoryMsgs("#duo", "pi", -2, true)
	if err != nil || len(peek.Messages) != 50 || peek.Messages[0].Seq != 3 {
		t.Fatalf("default window = %+v, %v", peek, err)
	}
	if _, err := os.Stat(chatCursor("#duo", "pi")); !os.IsNotExist(err) {
		t.Fatalf("peek enrolled reader: %v", err)
	}
	got, err := HistoryMsgs("#duo", "pi", 1, false)
	if err != nil || !slices.Contains(got.Members, "pi") || readInt(chatCursor("#duo", "pi")) != 52 {
		t.Fatalf("consume did not join: %+v, %v", got, err)
	}
}

func TestChatHistoryAndJoinValidateInput(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	if _, err := HistoryMsgs("../bad", "pi", 1, true); !errors.Is(err, ErrMsgInput) {
		t.Fatalf("invalid history chat: %v", err)
	}
	if err := JoinChat("@alpha", "pi"); !errors.Is(err, ErrMsgInput) {
		t.Fatalf("joined inbox: %v", err)
	}
}

func TestListChatsDoesNotEnrollStranger(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	seedDiscoverableChats(t)
	got, err := ListChats("stranger")
	if err != nil || got[0].Chat != "#public" || got[0].Unread != 1 || got[0].Total != 1 {
		t.Fatalf("stranger summary = %+v, %v", got, err)
	}
	if _, err := os.Stat(chatCursor("#public", "stranger")); !os.IsNotExist(err) {
		t.Fatalf("summary enrolled reader: %v", err)
	}
}

func TestPanelHeartbeatAndLiveRoster(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	if PanelActive() {
		t.Fatal("missing heartbeat is active")
	}
	MarkPanelActive()
	msg := Message{From: "alpha", Text: strings.Repeat("long ", 100)}
	if got := msgNotice("#duo", msg); got != "[chat] alpha in #duo (open in chat panel)" {
		t.Fatalf("panel notice = %q", got)
	}
	old := time.Now().Add(-16 * time.Second)
	if err := os.Chtimes(filepath.Join(msgsDir(), ".panel-active"), old, old); err != nil {
		t.Fatal(err)
	}
	if PanelActive() || !strings.Contains(msgNotice("#duo", msg), "read: claude-code") {
		t.Fatal("expired heartbeat suppressed normal notice")
	}
	registerChatPeer(t, "alpha", os.Getpid())
	registerChatPeer(t, "dead", 0)
	peers := LiveClaudePeers()
	if len(peers) != 1 || peers[0].Name != "alpha" || !peers[0].Online || peers[0].Kind != "claude" {
		t.Fatalf("live peers = %+v", peers)
	}
}

func seedDiscoverableChats(t *testing.T) {
	t.Helper()
	for _, chat := range []string{"#public", "@beta"} {
		if _, err := PostMsg(chat, "alpha", "hello", nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := PostMsg("@private", "other", "private", nil); err != nil {
		t.Fatal(err)
	}
	if err := JoinChat("#empty", "other"); err != nil {
		t.Fatal(err)
	}
}

// BenchmarkReadMsgsQuiet200 times steady msg-inbox polling on a caught-up 200-message chat log.
func BenchmarkReadMsgsQuiet200(b *testing.B) {
	b.Setenv("CLAUDE_CONFIG_DIR", b.TempDir())
	const msgCount = 200
	for i := range msgCount {
		if _, err := PostMsg("#bench", "alpha", fmt.Sprintf("message %d payload text for realistic jsonl size", i), nil); err != nil {
			b.Fatal(err)
		}
	}
	if got, err := ReadMsgs("#bench", "beta"); err != nil || len(got) != msgCount {
		b.Fatalf("warmup ReadMsgs = %d, %v; want %d", len(got), err, msgCount)
	}
	b.ReportAllocs()
	for b.Loop() {
		if got, err := ReadMsgs("#bench", "beta"); err != nil || len(got) != 0 {
			b.Fatalf("steady ReadMsgs = %d, %v; want 0", len(got), err)
		}
	}
}

func appendTorn(t *testing.T, path string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("{torn\n")
	_ = f.Close()
}

func fastPost(t *testing.T, text string) {
	t.Helper()
	if _, err := PostMsg("#fast", "alpha", text, nil); err != nil {
		t.Fatal(err)
	}
}

func wantFastQuiet(t *testing.T, want bool, msg string) {
	t.Helper()
	if got := readMsgsQuiet(chatLog("#fast"), chatCursor("#fast", "beta")); got != want {
		t.Fatalf("readMsgsQuiet = %v; %s", got, msg)
	}
}

func TestReadMsgsQuietFastPathAndFallback(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	fastPost(t, "one")
	wantFastQuiet(t, false, "missing cursor must not take quiet fast path")
	if got, err := ReadMsgs("#fast", "beta"); err != nil || len(got) != 1 {
		t.Fatalf("first ReadMsgs = %+v, %v", got, err)
	}
	wantFastQuiet(t, true, "caught-up reader should take quiet fast path")
	fastPost(t, "two")
	wantFastQuiet(t, false, "new post must invalidate quiet fast path")
	// Corrupt tail must fall back to full locked scan and still deliver "two".
	appendTorn(t, chatLog("#fast"))
	if _, ok := chatLastSeq(chatLog("#fast")); ok {
		t.Fatal("corrupt tail must fail chatLastSeq")
	}
	if got, err := ReadMsgs("#fast", "beta"); err != nil || len(got) != 1 || got[0].Text != "two" {
		t.Fatalf("fallback ReadMsgs = %+v, %v; want two", got, err)
	}
}
