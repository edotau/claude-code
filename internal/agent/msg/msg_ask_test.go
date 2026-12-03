package msg

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/dev/worktree"
)

func TestTailMsgsMovesNoMarker(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	for _, msg := range []string{"one", "two", "three"} {
		if _, err := worktree.PostMsg("#room", "owner", msg, nil); err != nil {
			t.Fatal(err)
		}
	}
	got, err := worktree.TailMsgs("#room", 2)
	if err != nil || len(got) != 2 || got[0].Text != "two" || got[1].Text != "three" {
		t.Fatalf("TailMsgs = %+v, %v", got, err)
	}
	if members := worktree.ChatMembers("#room"); slices.Contains(members, "codex") {
		t.Fatalf("TailMsgs enrolled unexpected member: %v", members)
	}
	unread, err := worktree.ReadMsgs("#room", "codex")
	if err != nil || len(unread) != 3 {
		t.Fatalf("ReadMsgs after TailMsgs = %d, %v; want 3 unread", len(unread), err)
	}
}

func TestRoomReplyTargets(t *testing.T) {
	members := []string{"owner", "codex", "gemini", "claude-abc", "pi"}
	got := roomReplyTargets("#room", "owner", "hello everyone", members, true)
	if want := []string{"codex", "gemini", "claude"}; !slices.Equal(got, want) {
		t.Errorf("broadcast targets = %v, want %v", got, want)
	}
	narrowed := roomReplyTargets("#room", "owner", "hey @codex check this", members, true)
	if want := []string{"codex"}; !slices.Equal(narrowed, want) {
		t.Errorf("mention-narrowed = %v, want %v", narrowed, want)
	}
	skipSelf := roomReplyTargets("#room", "codex", "status update", members, true)
	if slices.Contains(skipSelf, "codex") || !slices.Contains(skipSelf, "gemini") {
		t.Errorf("skipSelf = %v, want no codex and yes gemini", skipSelf)
	}
}

func TestRunRoomReplyWorkerPostsAndFollowsUpOnce(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	origRun, origSpawn := roomReplyFn, roomSpawnFn
	t.Cleanup(func() { roomReplyFn, roomSpawnFn = origRun, origSpawn })
	var spawned []string
	roomSpawnFn = func(room, member string, seq int64, depth int) error {
		spawned = append(spawned, member+":"+string(rune('0'+depth)))
		return nil
	}
	roomReplyFn = func(_ context.Context, member, _ string) (wire.Result, error) {
		if member == "gemini" {
			return wire.Result{DispatchID: "d-err"}, errors.New("boom")
		}
		return wire.Result{Answer: "looks good @copilot", DispatchID: "d-ok"}, nil
	}
	msg, err := worktree.PostMsg("#room", "owner", "review this", nil)
	if err != nil {
		t.Fatal(err)
	}
	if code := RunRoomReplyWorker("#room", "codex", msg.Seq, 0); code != 0 {
		t.Fatalf("depth 0 exit = %d, want 0", code)
	}
	if !slices.Equal(spawned, []string{"copilot:1"}) {
		t.Fatalf("depth 0 follow-up = %v, want [copilot:1]", spawned)
	}
	spawned = nil
	if code := RunRoomReplyWorker("#room", "copilot", msg.Seq, 1); code != 0 {
		t.Fatalf("depth 1 exit = %d, want 0", code)
	}
	if len(spawned) != 0 {
		t.Fatalf("depth 1 must not recurse, spawned = %v", spawned)
	}
	if code := RunRoomReplyWorker("#room", "gemini", msg.Seq, 0); code == 0 {
		t.Fatalf("error worker exit = 0, want non-zero")
	}
	tail, err := worktree.TailMsgs("#room", 10)
	if err != nil || len(tail) != 4 || tail[3].Text != "gemini: no reply (d-err)" {
		t.Fatalf("tail after replies = %+v, %v", tail, err)
	}
}
