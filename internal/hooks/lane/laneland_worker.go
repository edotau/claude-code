package lane

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"go/scanner"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/lanes/adapter"
	"github.com/edotau/claude-code/internal/lanes/gitx"
	"github.com/edotau/claude-code/internal/lanes/lane"
	"github.com/edotau/claude-code/internal/lanes/review"
	"github.com/edotau/claude-code/internal/lanes/train"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// laneJob is one finished run in a lane: who to tell, its UNFIXED verdict, its plan task, and a still-done check.
type laneJob struct {
	lane, session, verdict, task, job string      // job: the background ask's id, "" for a leaf
	done                              func() bool // the run is still finished; rechecked right before enqueueing
}

// Bounds of the detached worker; vars so tests run in milliseconds.
var (
	laneFinishWait = 2 * time.Hour // a held leaf stop keeps the leaf running up to leafStopMaxWait
	laneExitWait   = time.Minute
	laneFinishPoll = 2 * time.Second
	laneSerialWait = time.Hour // another lane's judgement runs first, never concurrently
)

// laneUnfinished is the verdict of a run that never showed it finished: hold, never land.
const laneUnfinished = "unfinished"

const laneReviewTimeout = 45 * time.Minute

func laneStateDir() string {
	dir := filepath.Join(paths.StateDir(), "worktree")
	return paths.MoveLegacy(filepath.Join(dir, "lane-merge"), filepath.Join(dir, "lane-land"))
}

// runLeafLane waits for the leaf to finish (a held stop keeps it working), then judges its lane.
func runLeafLane(lanePath, session, transcript string) {
	finished := func() bool { return leafFinished(transcript) }
	verdict := laneUnfinished
	done := finished
	if waitUntil(laneFinishWait, finished) {
		seen := transcriptStamp(transcript) // taken before the read, so a write in between holds the lane
		verdict = laneVerdict(leafReport(transcript))
		done = func() bool { return finished() && transcriptStamp(transcript) == seen }
	}
	runLaneJob(laneJob{lane: lanePath, session: session, verdict: verdict, done: done})
}

// transcriptStamp is the transcript's mtime and size; it changes when the leaf runs again.
func transcriptStamp(path string) string {
	fi, err := os.Stat(path)
	if err != nil {
		return ""
	}
	return fi.ModTime().String() + strconv.FormatInt(fi.Size(), 10)
}

// leafFinished is Claude Code's finished mark in the leaf's meta.json; no readable mark is not finished.
func leafFinished(transcript string) bool {
	raw, err := os.ReadFile(LeafMeta(transcript))
	var m struct{ Finished bool }
	return err == nil && json.Unmarshal(raw, &m) == nil && m.Finished
}

// runJobLane judges the lane a finished background ask job worked in, once its process has exited.
func runJobLane(id string) {
	rec, err := agent.LoadRecord(id)
	if err != nil || rec.Tree == "" {
		return
	}
	lanePath := laneOf(rec.Tree)
	if lanePath == "" {
		return
	}
	done := func() bool { return jobFinished(rec) }
	verdict := laneUnfinished
	if waitUntil(laneExitWait, done) {
		env, _ := rec.SavedEnvelope()
		verdict = laneVerdict(env.Answer)
		if env.Handback != nil && env.Error == nil { // the typed outcome wins over the answer's text line
			verdict = HandbackVerdict(env.Handback)
		}
	}
	runLaneJob(laneJob{lane: lanePath, session: os.Getenv(paths.SessionIDEnv), verdict: verdict, task: rec.PlanTask, job: rec.ID,
		done: done})
}

// jobFinished reloads the record each call, so a job resumed later under a new PID is not seen as finished.
func jobFinished(rec agent.Record) bool { return !agent.RecordLive(rec) }

func waitUntil(limit time.Duration, done func() bool) bool {
	for end := time.Now().Add(limit); !done(); time.Sleep(laneFinishPoll) {
		if time.Now().After(end) {
			return false
		}
	}
	return true
}

// runLaneJob records the run's verdict, then judges the lane once every earlier trigger for it is judged.
func runLaneJob(j laneJob) {
	if os.MkdirAll(laneStateDir(), 0o700) != nil {
		return
	}
	base := filepath.Join(laneStateDir(), worktree.LaneInbox(j.lane))
	line := strconv.FormatInt(time.Now().Unix(), 10) + " " + j.verdict
	if err := paths.AppendLine(base+".verdicts", []byte(line)); err != nil {
		j.verdict = "verdict not recorded: " + err.Error()
	}
	ran, _ := paths.TryFileLock(base+".lock", laneSerialWait, func() error {
		judgeLane(j, base)
		return nil
	})
	if !ran && j.session != "" {
		laneNotice(j.session, "lane "+filepath.Base(j.lane)+" not judged: another worker held it; next: "+laneLandCmd(j.lane))
	}
}

// laneVerdictOf is the newest verdict a run in this lane recorded since the lane was made, else own.
func laneVerdictOf(base, lanePath, own string) string {
	made := int64(0) // a lane re-made at the same path ignores the old lane's verdicts
	if fi, err := os.Stat(filepath.Join(lanePath, ".git")); err == nil {
		made = fi.ModTime().Unix()
	}
	raw, _ := os.ReadFile(base + ".verdicts")
	newest := own
	for line := range bytes.SplitSeq(raw, []byte("\n")) {
		at, v, _ := strings.Cut(strings.TrimSpace(string(line)), " ")
		if ts, err := strconv.ParseInt(at, 10, 64); err == nil && ts >= made && v != "" {
			newest = v // appended oldest first, so the last valid line wins
		}
	}
	return newest
}

// judgeLane sweeps empty lanes, notifies on holds/restrictions, or enqueues ready lanes onto the Lanes v2 train.
func judgeLane(j laneJob, base string) {
	if !paths.IsDir(j.lane) {
		cleanLaneFiles(base)
		lateVerdict(j)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	store, err := lane.OpenStore(j.lane)
	if err != nil {
		notifyHold(j, "not a lane of a readable repo: "+err.Error())
		return
	}
	j.verdict = laneVerdictOf(base, j.lane, j.verdict)
	target := landTarget(store.MainDir)
	empty, dirty, err := laneState(ctx, store.MainDir, j.lane, target)
	if err != nil {
		notifyHold(j, "status unreadable: "+err.Error())
		return
	}
	if empty && !dirty {
		cleanLaneFiles(base)
		_, _ = adapter.HandleRemove(ctx, adapter.RemoveInput{
			WorktreePath: j.lane, CWD: store.MainDir, DeleteBranch: true, IsInUse: worktree.InUseBy,
		})
		return
	}
	if reason := holdReason(j, store.MainDir, target, dirty); reason != "" {
		notifyHold(j, reason)
		return
	}
	if j.verdict != "none" && !reviewedThisHead(j.lane, target) {
		startReview(j, target)
	}
	enqueueJudged(j, store.MainDir, target)
}

// enqueueJudged queues the lane's current head on its own budget: the review above can outlast judgeLane's minute.
func enqueueJudged(j laneJob, mainDir, target string) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if !paths.IsDir(j.lane) {
		return // an explicit land removed the lane while the review ran
	}
	head, err := gitx.New(j.lane).RevParse(ctx, "HEAD")
	if err != nil || head == "" {
		notifyHold(j, "HEAD unreadable")
		return
	}
	if queuedOrLanded(ctx, mainDir, target, filepath.Base(j.lane), head) {
		return
	}
	if _, err := train.Enqueue(ctx, nil, mainDir, target, filepath.Base(j.lane), head); err != nil {
		_, _ = worktree.ReportFailure(worktree.FailuresDir(), worktree.Failure{
			Kind: worktree.FailLaneGate, Subject: filepath.Base(j.lane), Summary: "enqueue failed: " + err.Error(), Log: laneLandCmd(j.lane),
		})
		notifyHold(j, "enqueue failed: "+err.Error())
	}
}

// queuedOrLanded is true when an explicit land already queued this head or put it on target; requeueing is redundant.
func queuedOrLanded(ctx context.Context, mainDir, target, name, head string) bool {
	if onTarget, err := gitx.New(mainDir).IsAncestor(ctx, head, "refs/heads/"+cmp.Or(target, "main")); err == nil && onTarget {
		return true
	}
	items, err := train.ListQueue(ctx, mainDir, target)
	return err == nil && slices.ContainsFunc(items, func(it train.QueueItem) bool { return it.Lane == name && it.TipOID == head })
}

func cleanLaneFiles(base string) {
	for _, f := range []string{base + ".verdicts", base + ".log"} {
		_ = os.Remove(f)
	}
}

func laneState(ctx context.Context, mainDir, lanePath, target string) (empty, dirty bool, err error) {
	st, err := gitx.New(lanePath).StatusV2(ctx)
	if err != nil {
		return false, false, err
	}
	dirty = len(st) > 0
	baseRef := cmp.Or(target, "HEAD")
	mainHead, err := gitx.New(mainDir).RevParse(ctx, baseRef)
	if err != nil {
		return false, dirty, err
	}
	cnt, err := gitx.New(lanePath).Read(ctx, "rev-list", "--count", mainHead+"..HEAD")
	if err != nil {
		return false, dirty, err
	}
	return strings.TrimSpace(string(cnt)) == "0", dirty, nil
}

func holdReason(j laneJob, mainDir, target string, dirty bool) string {
	switch {
	case j.job != "" && j.verdict == laneUnfinished:
		return "job cut off before it finished (retry with claude-code agents ask --retry " + j.job + " --recover)"
	case j.verdict == laneUnfinished || j.done != nil && !j.done():
		return "leaf or job not finished"
	case j.verdict == "missing":
		return "leaf report has no UNFIXED line"
	case dirty:
		return "uncommitted edits in lane"
	}
	if who, _ := worktree.InUseBy(j.lane); who != "" {
		return "lane busy: " + capText(who)
	}
	if hit := dropCommentOnly(j.lane, target, restrictionFiles(laneChanged(j.lane, target))); len(hit) > 0 {
		return "adds a restriction, waits for owner yes: " + capText(strings.Join(hit, ", "))
	}
	_ = mainDir
	return ""
}

func notifyHold(j laneJob, reason string) {
	if j.session != "" {
		laneNotice(j.session, "lane "+filepath.Base(j.lane)+" held ("+reason+"); next: "+laneLandCmd(j.lane))
	}
}

// landTarget is the main checkout's branch lanes land on ("" when unreadable).
func landTarget(mainDir string) string {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	out, _, _ := proc.Git(ctx, mainDir, "symbolic-ref", "--short", "HEAD")
	return strings.Join(out, "")
}

// reviewedThisHead reports whether Lanes v2 review notes already cover the lane's current patch.
func reviewedThisHead(lanePath, base string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	v, ok, err := review.NewStore(lanePath).RecordedForRange(ctx, cmp.Or(base, "main"), "HEAD")
	return err == nil && ok && v.Clean
}

// startReview runs the lane's review loop for a leaf that ended with UNFIXED items.
func startReview(j laneJob, base string) {
	ctx, cancel := context.WithTimeout(context.Background(), laneReviewTimeout)
	defer cancel()
	self, err := os.Executable()
	if err != nil {
		return
	}
	cmd := exec.CommandContext(ctx, self, "review", "loop", "--base", cmp.Or(base, "main"))
	cmd.Dir = j.lane
	_ = cmd.Run()
}

// laneLandCmd is the land command for lane; flags go before the name.
func laneLandCmd(lanePath string) string {
	return "claude-code worktree land " + filepath.Base(lanePath)
}

// laneTextCap bounds a notice detail, so one lane's line stays one line.
const laneTextCap = 300

func capText(s string) string {
	return textutil.CapRunes(s, laneTextCap, "...")
}

// laneChanged is the files the lane's commits change against the main checkout's branch.
func laneChanged(lanePath, target string) []string {
	if target == "" {
		return []string{"(land target unknown)"} // fail closed: no auto-land without the diff
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	files, ok, _ := proc.Git(ctx, lanePath, "diff", "--name-only", target+"...HEAD")
	if !ok {
		return []string{"(diff unreadable)"}
	}
	return files
}

// restrictionFiles is the changed files that can add a block, deny or narrower sandbox (owner review).
func restrictionFiles(files []string) []string {
	return slices.DeleteFunc(slices.Clone(files), func(f string) bool {
		base := filepath.Base(f)
		return !strings.HasPrefix(f, "internal/hooks/safety/") && f != "internal/platform/settings/hookspec.go" &&
			(!strings.HasPrefix(base, "settings") || !strings.HasSuffix(base, ".json")) && !strings.HasPrefix(f, "(")
	})
}

// dropCommentOnly drops Go files whose tokens match the merge base's once comments are ignored; directives count.
func dropCommentOnly(lanePath, target string, files []string) []string {
	if target == "" {
		return files
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	mb, ok, _ := proc.Git(ctx, lanePath, "merge-base", target, "HEAD")
	if !ok || len(mb) == 0 {
		return files
	}
	return slices.DeleteFunc(slices.Clone(files), func(f string) bool {
		if !strings.HasSuffix(f, ".go") {
			return false
		}
		oldSrc, ok1, _ := proc.Git(ctx, lanePath, "show", mb[0]+":"+f)
		newSrc, ok2, _ := proc.Git(ctx, lanePath, "show", "HEAD:"+f)
		return ok1 && ok2 && sameGoTokens(strings.Join(oldSrc, "\n"), strings.Join(newSrc, "\n"))
	})
}

// sameGoTokens reports whether a and b scan to the same tokens, ignoring ordinary comments and whitespace.
func sameGoTokens(a, b string) bool {
	ta, tb := goTokens(a), goTokens(b)
	return ta != nil && tb != nil && slices.Equal(ta, tb)
}

// goTokens lists "tok lit" pairs; non-nil empty slice for empty source, nil when the source does not scan cleanly.
func goTokens(src string) []string {
	var sc scanner.Scanner
	fset := token.NewFileSet()
	failed := false
	sc.Init(fset.AddFile("", fset.Base(), len(src)), []byte(src), func(token.Position, string) { failed = true }, scanner.ScanComments)
	out := []string{}
	for {
		_, tok, lit := sc.Scan()
		if tok == token.EOF {
			break
		}
		if tok == token.COMMENT && !strings.HasPrefix(lit, "//go:") && !strings.HasPrefix(lit, "//line ") &&
			!strings.HasPrefix(lit, "// +build") {
			continue
		}
		out = append(out, tok.String()+" "+lit)
	}
	if failed {
		return nil
	}
	return out
}

// lateVerdict tells the session a run finished unclean after its lane already landed, so it is fixed on main.
func lateVerdict(j laneJob) {
	if j.verdict == "none" || j.session == "" {
		return
	}
	laneNotice(j.session, "lane "+filepath.Base(j.lane)+" landed before this run's report was judged; it reported: "+
		capText(j.verdict)+"; fix it on the working branch now")
}

// laneNotice appends a lane-land notice to the session's inbox; a failed append is dropped.
func laneNotice(session, text string) {
	_ = worktree.Append(session, worktree.Notice{TS: time.Now().Unix(), Kind: "lane-land", From: "lane-land", Text: text})
}
