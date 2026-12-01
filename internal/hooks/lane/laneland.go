// Package lane lands a finished leaf's linked worktree and queues the ones it cannot land.
package lane

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/hooks/quality"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/routing/inflight"
)

// laneLandArg starts the detached worker (laneland_worker.go): `leaf <lane> <session> <transcript>`.
const laneLandArg = "--internal-lane-land"

// A private detached entry, like the bench worker's: it outlives the hook's budget.
func init() {
	switch {
	case len(os.Args) == 6 && os.Args[1] == laneLandArg && os.Args[2] == "leaf":
		runLeafLane(os.Args[3], os.Args[4], os.Args[5])
		os.Exit(0)
	case len(os.Args) == 3 && os.Args[1] == agent.LaneLandJobArg:
		runJobLane(os.Args[2])
		os.Exit(0)
	}
}

// laneSpawn starts the detached worker outside any lane; a seam so tests spawn nothing.
var laneSpawn = func(args []string) bool {
	self, err := paths.SelfBinary()
	return err == nil && proc.SpawnDetached(self, args, paths.StateDir(), nil)
}

// Queue (UserPromptSubmit) lists this repo's queued lanes, each with its next command.
func Queue(in *core.Input) core.Result {
	return core.Result{Context: laneQueueContext(in.CWD, in.SessionID)}
}

// Land (SubagentStop) hands a stopped leaf's lane to the detached worker and returns at once.
func Land(in *core.Input) core.Result {
	if in.AgentID == "" || in.AgentTranscriptPath == "" {
		return core.Result{}
	}
	lane := LeafLane(in)
	if lane == "" {
		return core.Result{}
	}
	_ = os.MkdirAll(paths.StateDir(), 0o700)
	if !laneSpawn([]string{laneLandArg, "leaf", lane, in.SessionID, in.AgentTranscriptPath}) {
		return core.Result{Stderr: "lane-land: could not start the land worker for " + lane}
	}
	return core.Result{}
}

// LeafLane is the linked worktree the leaf was spawned in (meta.json), else the one lane all its claims sit in.
func LeafLane(in *core.Input) string {
	var meta struct {
		WorktreePath string `json:"worktreePath"`
	}
	if raw, err := os.ReadFile(LeafMeta(in.AgentTranscriptPath)); err == nil && json.Unmarshal(raw, &meta) == nil && meta.WorktreePath != "" {
		return laneOf(meta.WorktreePath)
	}
	return claimedLane(in.SessionID, in.AgentID)
}

// claimedLane is the one lane the claims ledger shows agentID writing in; none or several is no guess.
func claimedLane(session, agentID string) string {
	file := filepath.Join(worktree.ClaimsDir(), fmt.Sprintf("%d-%s.jsonl", inflight.SessionOwner(), worktree.SessionSlug(session)))
	var lanes []string
	for line := range bytes.SplitSeq(quality.TailOf(file), []byte("\n")) {
		var c worktree.Claim
		if json.Unmarshal(line, &c) != nil || c.Agent != agentID || c.Path == "" {
			continue
		}
		if l := laneOf(c.Path); l != "" && !slices.Contains(lanes, l) {
			lanes = append(lanes, l)
		}
	}
	if len(lanes) != 1 {
		return ""
	}
	return lanes[0]
}

func LeafMeta(transcript string) string {
	return strings.TrimSuffix(transcript, ".jsonl") + ".meta.json"
}

// laneOf is p's checkout when it is a linked worktree under its repo's lane root (or the dotted legacy root).
func laneOf(p string) string {
	top, main := paths.CheckoutOf(p)
	if top == "" || paths.SamePath(top, main) {
		return ""
	}
	root := paths.LaneRoot(main)
	legacy := filepath.Join(filepath.Dir(root), filepath.Base(filepath.Clean(main)))
	if !paths.InsideDir(top, root) && !paths.InsideDir(top, legacy) {
		return ""
	}
	return paths.Canon(top)
}

// laneVerdict is "none" for a clean typed return or UNFIXED line, "missing" without one, else the unfixed items.
func laneVerdict(report string) string {
	items := quality.HandbackItems(report)
	switch {
	case len(items) == 0:
		return "missing"
	case quality.UnfixedNone(items):
		return "none"
	}
	// leaves run no tests by rule, so a "tests not run" note is not unfixed work
	items = slices.DeleteFunc(items, func(it string) bool { return strings.HasPrefix(strings.ToLower(it), "tests not run") })
	if len(items) == 0 {
		return "none"
	}
	return strings.Join(items, "; ")
}

// HandbackVerdict is the unfixed verdict of a typed hand-back.
func HandbackVerdict(h *wire.Handback) string {
	done := h.Status == "DONE" || h.Status == "DONE_WITH_CONCERNS"
	v := laneVerdict(h.Footer())
	if v == h.Status && done {
		return "none" // concerns with no unfixed items land as ready
	}
	if v != "none" || done {
		return v
	}
	return h.Status // a decorated "none." item never clears an unfinished run
}

// handbackMessage is a SubagentHandback call's report, "" for another tool or an empty one.
func handbackMessage(name string, input json.RawMessage) string {
	var hb struct{ Message string }
	if name != "SubagentHandback" || json.Unmarshal(input, &hb) != nil {
		return ""
	}
	return hb.Message
}

// leafReport is the leaf's delivered SubagentHandback message, else its final assistant text.
func leafReport(transcript string) string {
	refused := map[string]bool{} // a denied hand-back (is_error result) was never delivered
	for _, line := range slices.Backward(bytes.Split(quality.TailOf(transcript), []byte("\n"))) {
		role, blocks, ok := quality.TurnEntry(line)
		if !ok {
			continue
		}
		if role == "user" {
			for _, b := range blocks {
				refused[b.ToolUseID] = refused[b.ToolUseID] || b.IsError
			}
			continue
		}
		for _, b := range slices.Backward(blocks) {
			if m := handbackMessage(b.Name, b.Input); m != "" && !refused[b.ID] {
				return m
			}
		}
	}
	text, _ := quality.LastTurn(transcript)
	return text
}

// laneQueueMax caps the queue lines one prompt shows.
const laneQueueMax = 5

// laneTipTime is the commit time of the lane's branch tip (0 when unknown); a seam so tests need no git.
var laneTipTime = worktree.HeadCommitTime

// laneRefTime is the mtime of the lane's loose branch ref (0 when unknown); a seam so tests need no git.
var laneRefTime = worktree.HeadRefTime

// laneQueueWait bounds the tip reads; lanes still undecided then stay listed.
const laneQueueWait = 300 * time.Millisecond

type tipMove struct {
	i     int
	moved bool
}

// collectMoves records up to pending results into drop, giving up at laneQueueWait; returns the undecided count.
func collectMoves(done <-chan tipMove, pending int, drop []bool) int {
	timer := time.NewTimer(laneQueueWait)
	defer timer.Stop()
	for ; pending > 0; pending-- {
		select {
		case r := <-done:
			drop[r.i] = r.moved
		case <-timer.C:
			return pending
		}
	}
	return 0
}

// liveQueued is the queued lanes whose tip has not moved since queueing, plus the count left undecided at timeout.
func liveQueued(main string) ([]worktree.QueuedLane, int) {
	queued := worktree.Queued(main)
	if len(queued) == 0 {
		return nil, 0
	}
	drop := make([]bool, len(queued))
	done := make(chan tipMove, len(queued))
	pending := 0
	for i, q := range queued {
		if !paths.IsDir(q.Lane) {
			drop[i] = true
			continue
		}
		if t := laneRefTime(q.Lane); t > 0 && t <= q.QueuedAt {
			continue // ref unchanged since queueing: live, no commit read
		}
		pending++
		go func() { done <- tipMove{i, laneTipTime(q.Lane) > q.QueuedAt} }()
	}
	undecided := collectMoves(done, pending, drop)
	live := queued[:0]
	for i, q := range queued {
		if drop[i] {
			_ = worktree.DequeueIf(q.Lane, q.Seq, q.QueuedAt, q.Reason) // skip delete if a worker refreshed the entry meanwhile
			continue
		}
		live = append(live, q)
	}
	return live, undecided
}

func laneQueueKey(q worktree.QueuedLane) string {
	return textutil.SHA256Hex(fmt.Appendf(nil, "%s|%s|%s|%s", q.Lane, q.Branch, q.Reason, q.Detail))[:16]
}

// freshQueueLines returns every lane's key, the lines not in seen (capped), the merged seen set and fresh count.
func freshQueueLines(lanes []worktree.QueuedLane, seen []string) (keys, lines, merged []string, fresh int) {
	for _, k := range seen {
		if !slices.Contains(merged, k) {
			merged = append(merged, k)
		}
	}
	for _, q := range lanes {
		k := laneQueueKey(q)
		keys = append(keys, k)
		if slices.Contains(seen, k) {
			continue
		}
		merged = append(merged, k)
		if fresh++; fresh <= laneQueueMax {
			lines = append(lines, assets.HookLaneQueueLine(filepath.Base(q.Lane), q.Branch, q.Reason, q.Detail, q.Next))
		}
	}
	hist := slices.DeleteFunc(merged, func(k string) bool { return slices.Contains(keys, k) })
	hist = hist[max(0, len(hist)-max(0, laneSeenMax-len(keys))):] // cap the inactive history only: every active key stays suppressed
	return keys, lines, append(hist, keys...), fresh
}

// laneSeenMax caps the per-session seen history, newest kept.
const laneSeenMax = 200

// laneQueueContext shows a queued lane's line once per session, then one count line when the queue changes.
func laneQueueContext(cwd, session string) string {
	if !paths.FileExists(worktree.LandQueueFile()) {
		return ""
	}
	top, main := paths.CheckoutOf(cmp.Or(cwd, "."))
	if top == "" {
		return ""
	}
	lanes, undecided := liveQueued(paths.Canon(main))
	seenFile := filepath.Join(paths.StateDir(), "lane-queue-seen", worktree.SessionSlug(session))
	var prev, seen []string
	if session != "" {
		raw, _ := os.ReadFile(seenFile)
		cur, hist, _ := strings.Cut(string(raw), "\n---\n")
		prev, seen = strings.Fields(cur), strings.Fields(cur+" "+hist)
	}
	keys, lines, merged, fresh := freshQueueLines(lanes, seen)
	if session != "" {
		if slices.Equal(keys, prev) {
			return ""
		}
		_ = os.MkdirAll(filepath.Dir(seenFile), 0o700)
		body := strings.Join(keys, "\n") + "\n---\n" + strings.Join(merged, "\n") + "\n"
		_ = paths.AtomicWriteNoSync(seenFile, []byte(body), 0o600)
		if fresh == 0 && len(lanes) > 0 {
			lines = append(lines, fmt.Sprintf("land queue: %d lanes queued; claude-code worktree list shows each", len(lanes)))
		}
	}
	if fresh > laneQueueMax {
		lines = append(lines, assets.HookLaneQueueMore(fresh-laneQueueMax))
	}
	if undecided > 0 {
		lines = append(lines, fmt.Sprintf("lane-land-queue: %d lanes undecided after %v; rechecked next prompt", undecided, laneQueueWait))
	}
	return strings.Join(lines, "\n")
}
