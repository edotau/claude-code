package wthook

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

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
	if !mainSession(ctx, in) {
		return nil, nil, nil
	}
	root := worktree.FailuresDir()
	recs, err := worktree.ListFailures(root)
	if err != nil || !slices.ContainsFunc(recs, directiveDue) {
		return nil, nil, err
	}
	o := newFixNowOffer(ctx, in, root, fallback)
	return o.collect(ctx, repoFailures(recs, mainRepo))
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

// fixNowRetry is the command that re-runs the check a failure of kind recorded.
func fixNowRetry(k worktree.FailureKind) []string {
	if k == worktree.FailProxyDown || k == worktree.FailProxy5xx {
		return []string{"doctor", "proxy"}
	}
	return []string{"agents", "diff", "--check"}
}

// fixNowDispatch claims r for the session and starts one detached worker: the fix leaf, the retry, then failures done.
func fixNowDispatch(r worktree.Failure, session, mainRepo string) bool {
	self, err := paths.SelfBinary()
	if err != nil {
		return false
	}
	me := worktree.SessionSlug(session)
	if holder, err := worktree.ClaimFailure(worktree.FailuresDir(), r.ID, me); err != nil || holder != me {
		return false
	}
	const script = `id=$1; fix=$("$0" failures claim "$id" --session "$2") || exit 0; sh -c "$fix"; shift 2; ` +
		`"$0" "$@" && "$0" failures done "$id"`
	args := append([]string{"-c", script, self, r.ID, me}, fixNowRetry(r.Kind)...)
	return fixNowSpawn(cmp.Or(r.Repo, mainRepo), args)
}

// FixNow (Stop, main session) dispatches a fix leaf and a retry per failure this session is due; never blocks.
func FixNow(in *core.Input) core.Result {
	ctx, cancel := core.HookContext("worktree-fixnow")
	defer cancel()
	if !mainSession(ctx, in) {
		return core.Result{}
	}
	_, mainRepo := paths.CheckoutOf(newRun(ctx, in).dir)
	_, sent, err := fixNowLines(ctx, in, mainRepo, false)
	res := core.Result{}
	if err != nil {
		res.Stderr = assets.HookFailuresWarn(err.Error())
	}
	recs, _ := worktree.ListFailures(worktree.FailuresDir())
	var out []string
	for _, r := range recs {
		if sent[r.ID] && fixNowDispatch(r, in.SessionID, mainRepo) {
			out = append(out, "fix-now: dispatched "+r.ID+" to claude; retry queued")
			sent[r.ID] = false
		}
	}
	res.Context = strings.Join(out, "\n")
	return res
}
