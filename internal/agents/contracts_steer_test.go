package agents

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	dispatchexec "github.com/edotau/claude-code/internal/dispatch/exec"
	"github.com/edotau/claude-code/internal/dispatch/live"
	"github.com/edotau/claude-code/internal/verb"
)

func TestDispatchContractLifecycleAndCloseVerb(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "contracts")
	id := NewDispatchID(route.AgentClaude, time.Now())
	hop := route.Resolved{Agent: route.AgentClaude, Provider: route.ProviderDatabricks, Profile: "dev", Tier: route.TierFast}
	store, cid, err := openDispatchContract(DispatchRun{Owns: []string{"internal/a.go"}, ContractDir: dir}, id, hop)
	if err != nil || store == nil || cid != id.Contract() {
		t.Fatalf("openDispatchContract = (%v, %q, %v)", store, cid, err)
	}
	res := dispatchexec.Result{Completion: subagents.Completion{Status: status.DispatchOK, Answer: "done"}}
	if err := settleDispatchContract(store, cid, res, nil); err != nil {
		t.Fatalf("settleDispatchContract: %v", err)
	}
	got, err := store.Get(cid)
	if err != nil || got.State != status.ContractVerified {
		t.Fatalf("after settle state = (%+v, %v), want verified", got.State, err)
	}
	var out, errBuf bytes.Buffer
	if code := runAgentsContracts(t.Context(), []string{"--dir", dir, "--format", "json"}, verb.IO{Out: &out, Err: &errBuf}); code != verb.ExitOK {
		t.Fatalf("contracts list = %d (%s)", code, errBuf.String())
	}
	var listed []map[string]any
	if err := json.Unmarshal(out.Bytes(), &listed); err != nil || len(listed) != 1 {
		t.Fatalf("contracts list JSON = (%s, %v)", out.String(), err)
	}
	out.Reset()
	if code := runAgentsContracts(t.Context(), []string{"--dir", dir, "--close", string(cid)}, verb.IO{Out: &out, Err: &errBuf}); code != verb.ExitOK {
		t.Fatalf("contracts close = %d (%s)", code, errBuf.String())
	}
	if closed, err := store.Get(cid); err != nil || closed.State != status.ContractClosed {
		t.Fatalf("after close state = (%+v, %v), want closed", closed.State, err)
	}
}

type fakeLiveHandle struct {
	events chan subagents.StreamMsg
}

func (f *fakeLiveHandle) Events() <-chan subagents.StreamMsg { return f.events }
func (f *fakeLiveHandle) Wait(context.Context) (subagents.Completion, error) {
	return subagents.Completion{Status: status.DispatchOK}, nil
}
func (f *fakeLiveHandle) Steer(_ context.Context, prompt string) error {
	go func() {
		f.events <- subagents.StreamMsg{Kind: subagents.StreamText, Text: "echo:" + prompt}
		f.events <- subagents.StreamMsg{Kind: subagents.StreamDone}
	}()
	return nil
}
func (f *fakeLiveHandle) Cancel(context.Context, status.CancelPhase) error { return nil }
func (f *fakeLiveHandle) Close() error                                     { return nil }

func TestAgentsSteerOverLiveSocket(t *testing.T) {
	sockDir, err := os.MkdirTemp("/tmp", "cc-live-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	reg, err := live.New(sockDir, live.Options{
		IdleExpiry: time.Minute,
		OnBusy:     func(ids.DispatchID, string) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	id := NewDispatchID(route.AgentClaude, time.Now())
	h := &fakeLiveHandle{events: make(chan subagents.StreamMsg, 4)}
	res, err := reg.Hold(subagents.Trace{Dispatch: id}, h)
	if err != nil || res.Session == nil {
		t.Fatalf("Hold = (%+v, %v)", res, err)
	}
	var out, errBuf bytes.Buffer
	code := runAgentsSteer(t.Context(), []string{"--dir", sockDir, string(id), "hello", "world"}, verb.IO{Out: &out, Err: &errBuf})
	if code != verb.ExitOK || !bytes.Contains(out.Bytes(), []byte("echo:hello world")) {
		t.Fatalf("steer = (code=%d, out=%q, err=%q)", code, out.String(), errBuf.String())
	}
}
