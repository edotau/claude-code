package wthook

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
)

const (
	fixNowIdleEnv = "HARNESS_FIXNOW_IDLE" // vault env: the owner-idle window as a Go duration ("10m")
	fixNowIdle    = 10 * time.Minute
	fixNowFresh   = 24 * time.Hour // older records are history, not work
)

// fixNowWindow is the owner-idle window: HARNESS_FIXNOW_IDLE when it parses positive, else 10 minutes.
func fixNowWindow(ctx context.Context) time.Duration {
	if d, err := time.ParseDuration(strings.TrimSpace(proc.Value(ctx, fixNowIdleEnv))); err == nil && d > 0 {
		return d
	}
	return fixNowIdle
}

// mainSession is an interactive main thread: not a subagent, a dispatched leaf or a headless (sdk-*) job.
func mainSession(ctx context.Context, in *core.Input) bool {
	return in.SessionID != "" && in.AgentID == "" && in.Agent() == core.AgentClaude && !proc.InDispatch(ctx) &&
		!strings.HasPrefix(proc.Value(ctx, "CLAUDE_CODE_ENTRYPOINT"), "sdk-")
}

// directiveDue reports whether r is a fresh record of a directive kind.
func directiveDue(r worktree.Failure) bool {
	return r.Time >= time.Now().Add(-fixNowFresh).Unix() && slices.Contains(worktree.DirectiveKinds, r.Kind)
}

// fixNowHides withholds f's plain line from a main session while the directive path owns it (sent now, or open).
func fixNowHides(ctx context.Context, main bool, sent map[string]bool, f worktree.Failure) bool {
	return sent[f.ID] || main && directiveDue(f) && worktree.FailureOpen(ctx, worktree.FailuresDir(), f)
}

// notePrompt stamps a main session's user-typed prompt; a task notification or hand-back is not the owner.
func notePrompt(ctx context.Context, in *core.Input) error {
	if !mainSession(ctx, in) || core.AutomatedDelivery(in.Prompt) {
		return nil
	}
	return worktree.NotePrompt(worktree.FailuresDir(), in.SessionID)
}

// fixNowOffer is one session's view for its directives: the idle window and whether the owner is present.
type fixNowOffer struct {
	root, session     string
	window            time.Duration
	present, fallback bool
}

// fixNowLines offers each open directive-kind failure of the checkout, newest first; fallback allows plain notices.
func fixNowLines(ctx context.Context, in *core.Input, mainRepo string, fallback bool) (lines []string, sent map[string]bool, err error) {
	lines, sent, _, err = fixNowOffers(ctx, in, mainRepo, fallback)
	return lines, sent, err
}

// fixNowOffers is fixNowLines plus the checkout's failures it listed, so callers need not re-list.
func fixNowOffers(ctx context.Context, in *core.Input, mainRepo string, fallback bool) (lines []string, sent map[string]bool, matched []worktree.Failure, err error) {
	if !mainSession(ctx, in) {
		return nil, nil, nil, nil
	}
	root := worktree.FailuresDir()
	recs, err := worktree.ListFailures(root)
	if err != nil || !slices.ContainsFunc(recs, directiveDue) {
		return nil, nil, nil, err
	}
	o := newFixNowOffer(ctx, in, root, fallback)
	matched = repoFailures(recs, mainRepo)
	lines, sent, err = o.collect(ctx, matched)
	return lines, sent, matched, err
}

func newFixNowOffer(ctx context.Context, in *core.Input, root string, fallback bool) fixNowOffer {
	o := fixNowOffer{root: root, session: in.SessionID, window: fixNowWindow(ctx), fallback: fallback}
	typed := in.Prompt != "" && !core.AutomatedDelivery(in.Prompt) // this very prompt is the owner, whatever the stamp says
	o.present = typed || time.Since(worktree.LastPrompt(o.root, o.session)) < o.window
	return o
}

func (o fixNowOffer) collect(ctx context.Context, recs []worktree.Failure) (lines []string, sent map[string]bool, err error) {
	seen, sent := map[string]bool{}, map[string]bool{}
	for _, r := range slices.Backward(recs) {
		if len(lines) >= failureLines || ctx.Err() != nil {
			break
		}
		if seen[r.ID] || !directiveDue(r) {
			continue
		}
		seen[r.ID] = true
		got, oerr := o.offer(ctx, r)
		if len(got) > 0 { // a recorded delivery is always returned
			sent[r.ID], lines = true, append(lines, got...)
		}
		if errors.Is(oerr, paths.ErrLockTimeout) || ctx.Err() != nil { // busy log or spent budget: the rest next turn
			break
		}
		err = cmp.Or(err, oerr)
	}
	return lines, sent, err
}

// offer records one delivery of r and renders it: the directive, the plain fallback notice, or nothing.
func (o fixNowOffer) offer(ctx context.Context, r worktree.Failure) ([]string, error) {
	res, err := worktree.OfferFailure(ctx, o.root, r, o.session, o.fallback)
	switch {
	case err != nil:
		return nil, err
	case res == worktree.OfferDirective:
		return []string{fixNowText(r, o.present, o.window)}, nil
	case res == worktree.OfferNotice:
		line, _ := failureNotice(r)
		return []string{line, assets.HookFailureClaim(r.ID)}, nil
	}
	return nil, nil
}

func fixNowText(r worktree.Failure, present bool, window time.Duration) string {
	name := time.Now().Format("2006-01-02") + "-autofix-" + paths.Slug(string(r.Kind), "", 20, "failure") + "-" +
		paths.Slug(r.Subject, "", 48, "failure") + ".md"
	return assets.HookFixNow(assets.FixNow{ID: r.ID, Kind: string(r.Kind), Subject: r.Subject, Summary: r.Summary,
		Report: paths.MemorySub("reports", name), Idle: window.String(), Present: present})
}

// fixNowSpawn is the detached-start seam: sh runs the fix worker for one failure in dir.
var fixNowSpawn = func(dir string, args []string) bool {
	logDir := filepath.Join(paths.StateDir(), "worktree")
	if os.MkdirAll(logDir, 0o700) != nil {
		return false
	}
	log, err := os.OpenFile(filepath.Join(logDir, "fixnow.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return false
	}
	defer log.Close()
	return proc.SpawnDetached("sh", args, dir, log)
}

// fixNowAuditArg is the worker's retry entry: queue a fresh audit on the checkout's head (cwd).
const fixNowAuditArg = "--internal-fixnow-audit"

// fixNowReleaseArg is the worker's cleanup entry: drop the session's claim on a failure (args: id, session slug).
const fixNowReleaseArg = "--internal-fixnow-release"

// fixNowVerifyArg is the worker's gate: exit 0 only for an ok leaf in the dir (arg) with a DONE hand-back.
const fixNowVerifyArg = "--internal-fixnow-verify"

// leafDone reports whether the newest dispatch record that started in dir is ok and its typed hand-back says DONE.
func leafDone(dir string) bool {
	want := realPath(dir)
	recs, _ := agent.ReadRecent(agent.AllRecords)
	for _, r := range recs { // newest first
		if realPath(r.Cwd) != want {
			continue
		}
		env, ok := r.SavedEnvelope()
		return r.Status == "ok" && ok && env.Handback != nil && env.Handback.Status == "DONE"
	}
	return false
}

func realPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}

func init() {
	if len(os.Args) == 3 && os.Args[1] == fixNowVerifyArg {
		if leafDone(os.Args[2]) {
			os.Exit(0)
		}
		os.Exit(1)
	}
	if len(os.Args) == 4 && os.Args[1] == fixNowReleaseArg {
		_ = worktree.ReleaseFailure(worktree.FailuresDir(), os.Args[2], os.Args[3])
		os.Exit(0)
	}
	if len(os.Args) == 2 && os.Args[1] == fixNowAuditArg {
		cwd, err := os.Getwd()
		if err != nil {
			os.Exit(1)
		}
		repo, err := worktree.ResolveRepo(cwd)
		if err != nil {
			os.Exit(1)
		}
		line := worktree.StartAudit(repo.Main)
		fmt.Println(line)
		if strings.HasPrefix(line, "audit: not started") {
			os.Exit(1)
		}
		os.Exit(0)
	}
}

// fixNowRetry is the typed retry argv per kind and whether the worker marks it done (an audit closes itself).
func fixNowRetry(r worktree.Failure) (argv []string, markDone bool) {
	switch {
	case r.Kind == worktree.FailProxyDown || r.Kind == worktree.FailProxy5xx:
		return []string{"doctor", "proxy"}, true
	case r.Kind == worktree.FailAudit && !strings.HasPrefix(r.Subject, "head test "):
		return []string{fixNowAuditArg}, false
	}
	return nil, true
}

// fixNowDispatch claims r and starts one detached worker: the fix leaf in its own lane, then the retry.
func fixNowDispatch(r worktree.Failure, session, mainRepo string) (lane string, ok bool) {
	self, err := paths.SelfBinary()
	if err != nil {
		return "", false
	}
	me := worktree.SessionSlug(session)
	if holder, err := worktree.ClaimFailure(worktree.FailuresDir(), r.ID, me); err != nil || holder != me {
		return "", false
	}
	lane = "fixnow-" + r.ID[:min(7, len(r.ID))]
	const script = `id=$1; s=$2; lane=$3; d=$4; shift 4; rel() { "$0" ` + fixNowReleaseArg + ` "$id" "$s"; }; ` +
		`dir=$("$0" worktree create "$lane") || { rel; exit 0; }; ` +
		`fix=$("$0" failures claim "$id" --session "$s") || { rel; exit 0; }; ` +
		`(cd "$dir" && sh -c "$fix") || { rel; exit 0; }; ` +
		`"$0" ` + fixNowVerifyArg + ` "$dir" || { rel; exit 0; }; ` +
		`if [ $# -gt 0 ]; then "$0" "$@" || { rel; exit 0; }; fi; [ "$d" = 1 ] && "$0" failures done "$id"`
	argv, markDone := fixNowRetry(r)
	done := "0"
	if markDone {
		done = "1"
	}
	args := append([]string{"-c", script, self, r.ID, me, lane, done}, argv...)
	if !fixNowSpawn(cmp.Or(r.Repo, mainRepo), args) {
		_ = worktree.ReleaseFailure(worktree.FailuresDir(), r.ID, me)
		return lane, false
	}
	return lane, true
}

// FixNow (Stop, main session) dispatches a fix leaf and a retry per failure this session is due; never blocks.
func FixNow(in *core.Input) core.Result {
	ctx, cancel := core.HookContext("worktree-fixnow")
	defer cancel()
	if !mainSession(ctx, in) {
		return core.Result{}
	}
	_, mainRepo := paths.CheckoutOf(newRun(ctx, in).dir)
	_, sent, recs, err := fixNowOffers(ctx, in, mainRepo, false)
	res := core.Result{}
	if err != nil {
		res.Stderr = assets.HookFailuresWarn(err.Error())
	}
	var out, failed []string
	for _, r := range recs {
		if !sent[r.ID] {
			continue
		}
		sent[r.ID] = false
		if lane, ok := fixNowDispatch(r, in.SessionID, mainRepo); ok {
			out = append(out, "fix-now: dispatched "+r.ID+" to claude in lane "+lane+"; retry queued after a DONE hand-back")
		} else {
			failed = append(failed, "fix-now: spawn failed for "+r.ID)
		}
	}
	res.Context = strings.Join(out, "\n")
	if len(failed) > 0 {
		res.Stderr = strings.TrimSpace(res.Stderr + "\n" + strings.Join(failed, "\n"))
	}
	return res
}
