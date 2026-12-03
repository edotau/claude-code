package msg

import (
	"context"
	"encoding/json"
	"flag"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/ask"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/dev/worktree/worktreetest"
	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
	"github.com/edotau/claude-code/internal/routing/agentconfig"
)

// TestMain is ask's hermetic setup for the tests that moved here: no live config, proxy, process scan or checkout.
func TestMain(m *testing.M) {
	ask.WireUI()
	agent.NoticeOut = io.Discard
	agent.StubProxyForTest("http://127.0.0.1:9999", "rtr-secret-test")
	agent.StubRefreshListingForTest()
	agentconfig.SetCatalogWarn(io.Discard)
	cleanup := hosttest.Setup()
	scan := worktree.ProcessScan
	worktreetest.StubProcessScanForTest(scan.In, scan.Up, scan.Procs, scan.Agents)
	cwd, err := os.MkdirTemp("", "msg-cwd") // an empty non-repo cwd keeps a dispatch's write watch off the live checkout
	if err == nil {
		err = os.Chdir(cwd)
	}
	if err != nil {
		panic(err)
	}
	code := m.Run()
	cleanup()
	_ = os.RemoveAll(cwd)
	os.Exit(code)
}

func TestSendParentFilesTheLiteralNoteOrSaysNoDispatcher(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv(proc.DispatchIDEnv, "")
	t.Setenv(paths.SessionIDEnv, "main-sess")
	reg := filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "sessions")
	pid := strconv.Itoa(os.Getpid())
	if err := os.MkdirAll(reg, 0o700); err != nil || os.WriteFile(filepath.Join(reg, pid+".json"), []byte(`{"pid":`+pid+`,"sessionId":"main-sess"}`), 0o600) != nil {
		t.Fatal("register session", err)
	}
	for _, note := range []string{"done with x.go", "-", "@notes.txt"} {
		if code := NoteParent(note); code != 0 {
			t.Fatalf("NoteParent %q = %d, want 0", note, code)
		}
	}
	got, err := worktree.DrainErr("main-sess")
	if err != nil || len(got) != 3 || worktree.NoteText(got[0]) != "done with x.go" || worktree.NoteText(got[1]) != "-" || worktree.NoteText(got[2]) != "@notes.txt" {
		t.Fatalf("inbox = %+v, %v; want the three literal notes", got, err)
	}

	t.Setenv(paths.SessionIDEnv, "")
	if code := NoteParent("nobody"); code != 0 {
		t.Errorf("no parent: code %d, want 0", code)
	}
}

func TestMsgToolsSendThenReadOnce(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	call := func(sender, tool, args string) (string, error) {
		for _, tl := range msgTools(sender) {
			if tl.Name == tool {
				return tl.Call(context.Background(), json.RawMessage(args))
			}
		}
		t.Fatalf("no tool %s", tool)
		return "", nil
	}
	sent, err := call("a", "msg_send", `{"to":"#t","text":"hi"}`)
	first, _ := call("b", "msg_read", `{"chat":"#t"}`)
	again, _ := call("b", "msg_read", `{}`)
	_, badErr := call("a", "msg_send", `{"to":"nobody","text":"x"}`)
	if err != nil || sent != "#t 1 sent" || !strings.Contains(first, "#t 1 from a: hi") || again != "no new messages" || badErr == nil {
		t.Errorf("sent=%q err=%v first=%q again=%q badErr=%v", sent, err, first, again, badErr)
	}
}

// An env dispatch id that is stale or not an ancestor is ignored, so --from stays required outside a session.
func TestMsgDispatchIgnoresStaleID(t *testing.T) {
	vaulttest.Use(t)
	rec := agent.NewRecord("codex", agent.RunOptions{}, time.Now())
	rec.Status, rec.PID = "running", os.Getpid()
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	t.Setenv(proc.DispatchIDEnv, rec.ID)
	if got, ok := msgDispatch(); !ok || got.Agent != "codex" {
		t.Fatalf("live dispatch = %+v, %v", got, ok)
	}
	rec.PID = 1
	if err := rec.Save(); err != nil {
		t.Fatal(err)
	}
	if _, ok := msgDispatch(); ok {
		t.Fatal("accepted a dispatch that is no ancestor")
	}
}

func TestMsgSendCallParentNote(t *testing.T) {
	t.Setenv(proc.DispatchIDEnv, "")
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	if text, err := msgSendCall("claude", json.RawMessage(`{"to":"@parent","text":"progress"}`)); err != nil || text != "no dispatcher to notify" {
		t.Fatalf("parent note = %q, %v", text, err)
	}
	if _, err := msgSendCall("claude", json.RawMessage(`{"to":"@parent","text":"x","files":["f"]}`)); err == nil {
		t.Fatal("parent note swallowed an attachment")
	}
}

func TestChatRosterJSONAndVendorFamilies(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	if _, err := worktree.PostMsg("#discover", "alpha", "hello", nil); err != nil {
		t.Fatal(err)
	}
	code, out, stderr := hosttest.CaptureOutput(t, func() int { return RosterMsg("codex", "json") })
	var roster ChatRoster
	if code != 0 || json.Unmarshal([]byte(out), &roster) != nil || roster.Self != "codex" {
		t.Fatalf("roster: exit %d: %s %s", code, out, stderr)
	}
	if len(roster.Chats) != 2 || roster.Chats[0].Unread != 1 || len(roster.Peers) != 6 {
		t.Fatalf("roster = %+v", roster)
	}
	assertChatJSONKeys(t, out, "chats", []string{"chat", "kind", "unread", "total", "members", "last_seq", "last_ts", "last_from", "last_text"})
	assertChatJSONKeys(t, out, "peers", []string{"name", "kind", "online", "status", "model", "cwd", "pid", "dispatch_id"})
	assertOfflineVendors(t, roster.Peers)
}

func assertOfflineVendors(t *testing.T, peers []worktree.PeerInfo) {
	t.Helper()
	for _, peer := range peers {
		if peer.Online || peer.Kind != "vendor" || peer.Status != "offline" {
			t.Fatalf("offline vendor = %+v", peer)
		}
	}
}

func assertChatJSONKeys(t *testing.T, raw, field string, want []string) {
	t.Helper()
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &envelope); err != nil {
		t.Fatal(err)
	}
	var entries []map[string]json.RawMessage
	if err := json.Unmarshal(envelope[field], &entries); err != nil || len(entries) == 0 {
		t.Fatalf("%s entries: %s, %v", field, raw, err)
	}
	got := []string{}
	for key := range entries[0] {
		got = append(got, key)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("%s keys = %v, want %v", field, got, want)
	}
}

func TestVendorPeersIncludesRunningDispatchMetadata(t *testing.T) {
	recs := []agent.Record{
		{ID: "live-one", Agent: "codex", Status: "running", PID: 123,
			Request: agent.RunOptions{Model: "model", WorkDir: "/repo"}},
		{ID: "live-two", Agent: "codex", Status: "running"},
		{ID: "finished", Agent: "gemini", Status: "ok"},
		{ID: "session", Agent: "claude", Status: "running"},
	}
	peers := vendorPeers(recs)
	if len(peers) != 7 || peers[0].DispatchID != "live-one" || peers[0].Model != "model" || peers[0].Cwd != "/repo" {
		t.Fatalf("vendor peers = %+v", peers)
	}
	if !peers[0].Online || peers[0].PID != 123 || peers[1].Name != "codex" {
		t.Fatalf("running vendors = %+v", peers[:2])
	}
}

func TestHistoryMsgJSONPeekAndJoin(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	if _, err := worktree.PostMsg("#thread", "alpha", "own", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := worktree.PostMsg("#thread", "beta", "reply", nil); err != nil {
		t.Fatal(err)
	}
	code, out, stderr := hosttest.CaptureOutput(t, func() int { return HistoryMsg("#thread", "alpha", "json", 10, true) })
	var history worktree.ChatHistory
	if code != 0 || json.Unmarshal([]byte(out), &history) != nil || len(history.Messages) != 2 {
		t.Fatalf("history: exit %d: %s %s", code, out, stderr)
	}
	assertChatJSONKeys(t, out, "messages", []string{"schema", "seq", "ts", "from", "text", "files", "read_by", "unread"})
	unread, err := worktree.ReadMsgs("#thread", "alpha")
	if err != nil || len(unread) != 1 || unread[0].Text != "reply" {
		t.Fatalf("peek consumed inbox = %v, %v", unread, err)
	}
}

func TestMsgViewModes(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	cases := []struct {
		args    []string
		pos     []string
		code    int
		handled bool
	}{
		{nil, nil, 0, false},
		{[]string{"--join"}, []string{"#new"}, 0, true},
		{[]string{"--history", "0", "--peek"}, []string{"#new"}, 0, true},
		{[]string{"--roster"}, nil, 0, true},
		{[]string{"--peek"}, nil, 2, true},
		{[]string{"--join", "--roster"}, nil, 2, true},
		{[]string{"--chat", "#new"}, nil, 2, true},
	}
	for _, tc := range cases {
		fs := flag.NewFlagSet("msg", flag.ContinueOnError)
		view := MsgViewFlags(fs)
		if err := fs.Parse(tc.args); err != nil {
			t.Fatal(err)
		}
		handled := false
		code, _, _ := hosttest.CaptureOutput(t, func() int {
			var code int
			code, handled = view.Run(tc.pos, "pi", "json", nil)
			return code
		})
		if code != tc.code || handled != tc.handled {
			t.Fatalf("%v: code %d, handled %v", tc.args, code, handled)
		}
	}
}
