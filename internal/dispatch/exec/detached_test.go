package exec

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/proxy/daemon"
)

func TestRecordPersistsAnswerWithConfigurableCap(t *testing.T) {
	orig := MaxRecordAnswerBytes
	t.Cleanup(func() { MaxRecordAnswerBytes = orig })

	t.Run("full answer under cap", func(t *testing.T) {
		MaxRecordAnswerBytes = 64
		dir := t.TempDir()
		sess := newFake(subagents.Completion{Status: status.DispatchOK, Answer: "short final result"})
		sup := New(dir, fakeDriver{session: sess}, nil)
		id := ids.DispatchID("20261207T224600.000-claude")
		res := runFake(t, context.Background(), sup, subagents.LaunchSpec{
			Trace: subagents.Trace{Dispatch: id},
			Env:   []string{DetachedEnv + "=1"},
		})
		if res.Record.Answer != "short final result" || res.Record.AnswerTruncated || !res.Record.Detached {
			t.Fatalf("record = %+v", res.Record)
		}
		disk, err := readRecordFile(sup.RecordPath(id))
		if err != nil || disk.Answer != "short final result" || !disk.Detached {
			t.Fatalf("disk record = %+v, err = %v", disk, err)
		}
	})

	t.Run("clipped on utf8 rune boundary over cap", func(t *testing.T) {
		MaxRecordAnswerBytes = 5
		dir := t.TempDir()
		// "abc" (3 bytes) + "é" (2 bytes) + "é" (2 bytes) => cap 5 keeps "abcé".
		sess := newFake(subagents.Completion{Status: status.DispatchOK, Answer: "abcéé"})
		sup := New(dir, fakeDriver{session: sess}, nil)
		id := ids.DispatchID("20261207T224601.000-claude")
		res := runFake(t, context.Background(), sup, subagents.LaunchSpec{Trace: subagents.Trace{Dispatch: id}})
		if res.Record.Answer != "abcé" || !res.Record.AnswerTruncated {
			t.Fatalf("clipped = %q truncated=%v, want %q/true", res.Record.Answer, res.Record.AnswerTruncated, "abcé")
		}
		if res.Completion.Answer != "abcéé" {
			t.Fatalf("completion answer = %q, want unclipped", res.Completion.Answer)
		}
	})
}

func TestDetachedManagerLifecycleAndRecordStreamFallback(t *testing.T) {
	dir := t.TempDir()
	id := ids.DispatchID("20261207T224700.000-claude")
	evPath := filepath.Join(dir, string(id)+".events.jsonl")
	mgr := NewDetachedManager("/bin/sh", dir)
	info, err := mgr.Start(context.Background(), daemon.DetachedStart{
		ID: id, Agent: route.AgentClaude, Model: "sonnet", Workdir: dir, Task: "ping",
		Args: []string{"-c", detachedOKScript(id, filepath.Join(dir, string(id)+".json"), evPath)},
	})
	if err != nil || info.PID <= 0 {
		t.Fatalf("Start = %+v, err = %v", info, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	snap, err := mgr.Wait(ctx, id)
	if err != nil || snap.Info.Status != status.DispatchOK || snap.Dispatch == nil || snap.Dispatch.Answer != "hello from detached" {
		t.Fatalf("Wait = %+v, err = %v", snap, err)
	}
	if mgr.Active() != 0 {
		t.Fatalf("Active = %d, want 0", mgr.Active())
	}
	assertStreamFallback(t, ctx, mgr, id, evPath, "hello from detached")
}

func detachedOKScript(id ids.DispatchID, recPath, evPath string) string {
	return `cat >/dev/null
cat > "` + evPath + `" <<'EOF'
{"schema":1,"trace":{"dispatch":"` + string(id) + `"},"kind":"text","text":"hello from detached"}
{"schema":1,"trace":{"dispatch":"` + string(id) + `"},"kind":"done"}
EOF
cat > "` + recPath + `" <<'EOF'
{"schema":2,"id":"` + string(id) + `","status":"ok","detached":true,"answer":"hello from detached","route":{"agent":"claude","model":"sonnet"}}
EOF
`
}

func assertStreamFallback(t *testing.T, ctx context.Context, mgr *DetachedManager, id ids.DispatchID, evPath, want string) {
	t.Helper()
	if err := os.Remove(evPath); err != nil {
		t.Fatalf("remove events: %v", err)
	}
	var envs []event.StreamEnvelope
	if err := mgr.Stream(ctx, id, func(line []byte) error {
		var env event.StreamEnvelope
		if err := json.Unmarshal(line, &env); err != nil {
			return err
		}
		envs = append(envs, env)
		return nil
	}); err != nil {
		t.Fatalf("Stream fallback: %v", err)
	}
	if len(envs) != 2 || envs[0].Text != want || envs[1].Kind != subagents.StreamDone {
		t.Fatalf("fallback envs = %+v", envs)
	}
}

func TestDetachedManagerCancelAndCrashSettle(t *testing.T) {
	dir := t.TempDir()
	mgr := NewDetachedManager("/bin/sh", dir)

	// Crash without terminal record -> settled as lost immediately on exit.
	crashID := ids.DispatchID("20261207T224800.000-claude")
	crashRec := filepath.Join(dir, string(crashID)+".json")
	crashScript := `printf '{"schema":2,"id":"` + string(crashID) + `","status":"running"}' > "` + crashRec + `"; exit 2`
	if _, err := mgr.Start(context.Background(), daemon.DetachedStart{
		ID: crashID, Agent: route.AgentClaude, Workdir: dir, Args: []string{"-c", crashScript},
	}); err != nil {
		t.Fatalf("Start crash: %v", err)
	}
	snap, err := mgr.Wait(context.Background(), crashID)
	if err != nil || snap.Info.Status != status.DispatchLost || snap.Dispatch == nil || snap.Dispatch.Status != status.DispatchLost {
		t.Fatalf("crash snap = %+v, err = %v; want lost", snap, err)
	}

	// Live sleep -> Cancel terminates it and settles promptly.
	cancelID := ids.DispatchID("20261207T224801.000-claude")
	if _, err := mgr.Start(context.Background(), daemon.DetachedStart{
		ID: cancelID, Agent: route.AgentClaude, Workdir: dir, Args: []string{"-c", "sleep 30"},
	}); err != nil {
		t.Fatalf("Start cancel: %v", err)
	}
	if mgr.Active() != 1 {
		t.Fatalf("Active = %d, want 1", mgr.Active())
	}
	got, err := mgr.Cancel(context.Background(), cancelID)
	if err != nil || got.Info.Status == status.DispatchRunning {
		t.Fatalf("Cancel = %+v, err = %v", got, err)
	}
	if !strings.Contains(got.Info.Error, "terminated") && got.Info.Status != status.DispatchLost {
		t.Fatalf("unexpected cancel info: %+v", got.Info)
	}
}
