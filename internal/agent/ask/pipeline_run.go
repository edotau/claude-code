package ask

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/pipeline"
	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/lanes/gitx"
	"github.com/edotau/claude-code/internal/lanes/lane"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/routing/agentconfig"
	"github.com/edotau/claude-code/internal/routing/route"
)

// DispatchAnswer is a skill dispatch's StageOutcome.Data: the route that answered and what it said.
type DispatchAnswer struct {
	Agent    string `json:"agent"`
	Model    string `json:"model"`
	Provider string `json:"provider"`
	Answer   string `json:"answer"`
}

// DecodeFile reads a typed JSON file: "stages" decodes a Pipeline, "prompt" or "action" decodes a Brief.
func DecodeFile(path string) (Request, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Request{}, err
	}
	doc, err := decodeJSONObject(raw)
	if err != nil {
		return Request{}, fileUsageError(path, err)
	}
	if _, ok := doc["stages"]; ok {
		p, err := decodePipeline(raw)
		if err != nil {
			return Request{}, fileUsageError(path, err)
		}
		return Request{Pipeline: &p}, nil
	}
	if _, hasPrompt := doc[promptKey]; hasPrompt {
		return decodeBriefFile(path, raw)
	}
	if _, hasAction := doc["action"]; hasAction {
		return decodeBriefFile(path, raw)
	}
	return Request{}, fileUsageError(path, errors.New(`want a pipeline ("stages") or brief ("prompt"|"action") JSON object`))
}

func decodeBriefFile(path string, raw []byte) (Request, error) {
	prompt, task, err := parseBrief(raw)
	if err != nil {
		return Request{}, fileUsageError(path, err)
	}
	return Request{Brief: &Brief{Prompt: prompt, Task: task}}, nil
}

func fileUsageError(path string, err error) error {
	wrapped := fmt.Errorf("%s: %w", path, err)
	return &agent.UsageError{Msg: wrapped.Error(), Err: wrapped}
}

// decodeStrictJSON decodes exactly one JSON value into dst, rejecting unknown fields and trailing data.
func decodeStrictJSON(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF { // a stray '}' or second document would be silently ignored
		return errors.New("trailing data after the JSON object")
	}
	return nil
}

// decodeJSONObject reads exactly one JSON object from raw.
func decodeJSONObject(raw []byte) (map[string]json.RawMessage, error) {
	var doc map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("not a JSON object: %w", err)
	}
	if doc == nil {
		return nil, errors.New("not a JSON object")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("trailing data after the JSON object")
	}
	return doc, nil
}

// decodePipeline reads exactly one valid pipeline document from raw.
func decodePipeline(raw []byte) (pipeline.Pipeline, error) {
	var p pipeline.Pipeline
	if err := decodeStrictJSON(raw, &p); err != nil {
		return p, err
	}
	return p, p.Validate()
}

// laneDir is the checkout p's dispatches work in: the named lane's worktree, "" (the caller's) when p names none.
func laneDir(p pipeline.Pipeline) (string, error) {
	if p.Lane == "" {
		return "", nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	repo, err := worktree.ResolveRepo(cwd)
	if err != nil {
		return "", err
	}
	store, err := lane.OpenStore(repo.Main)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(store.LanesRoot, p.Lane)
	fi, err := os.Lstat(dir) // Lstat: a symlink named like a lane is not that lane's worktree
	if !paths.SafeName(p.Lane) || err != nil || !fi.IsDir() {
		return "", fmt.Errorf("lane %q: no worktree under %s", p.Lane, store.LanesRoot)
	}
	if own, err := worktree.ResolveRepo(dir); err != nil || own.Main != repo.Main {
		return "", fmt.Errorf("lane %q: %s is not a worktree of %s", p.Lane, dir, repo.Main)
	}
	return dir, nil
}

// runScope is where and on what a pipeline's dispatches work: the lane checkout, pinned diff base and owned paths.
type runScope struct {
	dir   string   // "" = the caller's checkout
	scope string   // the baseRef's commit, pinned once: every dispatch diffs the working tree against it; "" = none
	owns  []string // the pipeline's owned paths, stated in every dispatch's brief
}

// pipelineScope resolves p's lane and pins its baseRef before any dispatch runs.
func pipelineScope(ctx context.Context, p pipeline.Pipeline) (runScope, error) {
	dir, err := laneDir(p)
	if err != nil || p.BaseRef == "" {
		return runScope{dir: dir, owns: p.Owns}, err
	}
	base, err := gitx.New(cmp.Or(dir, ".")).RevParse(ctx, p.BaseRef)
	if err != nil {
		return runScope{}, fmt.Errorf("baseRef %q: %w", p.BaseRef, err)
	}
	return runScope{dir: dir, scope: base, owns: p.Owns}, nil
}

// skillAsk runs one skill dispatch as an ask in the scope on each of its routes in order, stopping at the first answer.
func (in runScope) skillAsk(ctx context.Context, req pipeline.ExecRequest) (pipeline.StageOutcome, error) {
	dir := in.dir
	prompt := skillPrompt(req, in.scope, in.owns...)
	return pipeline.RunWithFallback(ctx, req.Routes, func(ctx context.Context, ov agentconfig.Overlay) (pipeline.StageOutcome, error) {
		var before string
		if !req.Stage.ReadOnly {
			before = checkoutState(ctx, dir)
		}
		ov.Fallback = route.FallbackNone // the route list is the only fallback: the ask never picks an unlisted agent
		env, rc := runOne(ctx, Request{Overlay: ov, Prompt: prompt, Workdir: dir})
		if err := ctx.Err(); err != nil { // cancelled: the next route must not start
			return pipeline.StageOutcome{}, err
		}
		cut := env.Status == wire.StatusPartial || env.Status == wire.StatusStalled
		if cut && !req.Stage.ReadOnly {
			// a writer cut off mid-run may have changed files: another route would repeat the task on top of them
			return pipeline.StageOutcome{}, fmt.Errorf("%s stopped mid-run (status %s) on a writing stage; no other route is tried: %s",
				routeLabel(ov), env.Status, routeCause(env))
		}
		if rc != 0 || env.Status != wire.StatusOK {
			err := fmt.Errorf("%s exit %d status %q: %s", routeLabel(ov), rc, env.Status, routeCause(env))
			return pipeline.StageOutcome{}, nextRoute(ctx, dir, before, req.Stage.ReadOnly, err)
		}
		data := DispatchAnswer{Agent: env.Agent, Model: env.Model, Provider: env.Provider, Answer: env.Answer}
		out, err := answerOutcome(env.Answer, data, req.Stage.OnFail != nil)
		if err != nil {
			return out, nextRoute(ctx, dir, before, req.Stage.ReadOnly, fmt.Errorf("%s: %w", routeLabel(ov), err))
		}
		return out, nil
	})
}

// verdictAsk is appended to a stage with onFail: only a stated status can tell the runner to repair.
const verdictAsk = `End your reply with one JSON object and nothing after it: ` +
	`{"status":"passed"|"failed"|"stopped","findingsOpen":<count>,"stopReason":"<why, when not passed>"}`

// answerOutcome reads the status object ending the answer; without one it passed, unless the stage needs a verdict.
func answerOutcome(answer string, data DispatchAnswer, needVerdict bool) (pipeline.StageOutcome, error) {
	out := pipeline.StageOutcome{Status: pipeline.StatusPassed, Data: data}
	verdict := trailingVerdict(answer)
	switch verdict.Status {
	case pipeline.StatusPassed, pipeline.StatusFailed, pipeline.StatusStopped:
		out.Status, out.FindingsOpen, out.StopReason = verdict.Status, verdict.FindingsOpen, verdict.StopReason
	default:
		if needVerdict { // a prose answer read as passed would skip the stage's repair
			return out, errors.New("answer ends with no status object")
		}
	}
	return out, nil
}

// skillVerdict is the status object a skill answer may end with.
type skillVerdict struct {
	Status       pipeline.Status `json:"status"`
	FindingsOpen int             `json:"findingsOpen"`
	StopReason   string          `json:"stopReason"`
}

// trailingVerdict is the JSON object that ends answer, zero when none decodes whole.
func trailingVerdict(answer string) skillVerdict {
	text := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(answer), "```")) // models fence the object
	// Walk braces from the end: one inside stopReason does not decode, so the object's own brace is found next.
	for i := strings.LastIndex(text, "{"); i >= 0; i = strings.LastIndex(text[:i], "{") {
		var v skillVerdict
		if json.Unmarshal([]byte(text[i:]), &v) == nil {
			return v
		}
	}
	return skillVerdict{}
}

// skillPrompt is the dispatch's task: a brief header (mode, skill), the stage's prompt, then the dispatch's own focus.
func skillPrompt(req pipeline.ExecRequest, scope string, owns ...string) string {
	header := "Skill: " + req.Stage.Skill
	if req.Stage.ReadOnly { // the header line the brief rules read: a read-only stage must not run as a writing dispatch
		header = "Mode: read-only review\n" + header // the Mode line agent.IsReadOnlyReviewBrief holds to no writes
	}
	if scope != "" { // base against the working tree: a check after a repair sees the repair, committed or not
		header += "\nScope: git diff " + scope
	}
	if len(owns) > 0 { // the pipeline's declared ownership: a writer edits only these paths
		header += "\nOwns: " + strings.Join(owns, ", ")
	}
	parts := []string{header, req.Stage.Prompt}
	if req.Focus != "" {
		parts = append(parts, "Focus: "+req.Focus)
	}
	if failed := failedAnswers(req.Failed); failed != "" {
		parts = append(parts, "The check this repair follows failed with:\n\n"+failed)
	}
	if req.Stage.OnFail != nil {
		parts = append(parts, verdictAsk)
	}
	return strings.Join(parts, "\n\n")
}

// failedAnswers is what the failed check said, per dispatch that did not pass: the findings a repair must act on.
func failedAnswers(failed *pipeline.StageResult) string {
	if failed == nil {
		return ""
	}
	results := failed.Dispatches
	if len(results) == 0 {
		results = []pipeline.DispatchResult{{DispatchID: failed.StageID, Outcome: failed.Outcome}}
	}
	var parts []string
	for _, r := range results {
		if a, ok := r.Outcome.Data.(DispatchAnswer); ok && r.Outcome.Status != pipeline.StatusPassed {
			parts = append(parts, "## "+r.DispatchID+" ("+a.Agent+")\n\n"+strings.TrimSpace(a.Answer))
		}
	}
	return strings.Join(parts, "\n\n")
}

// stagePlan is one stage's resolved routes for --dry-run: its own, or each dispatch's.
type stagePlan struct {
	Stage      string                      `json:"stage"`
	Routes     []agentconfig.Overlay       `json:"routes,omitempty"`
	Dispatches []pipeline.ResolvedDispatch `json:"dispatches,omitempty"`
	Repair     *stagePlan                  `json:"repair,omitempty"`
}

// pipelinePlan prints each stage's effective routes of an already valid p; no handler runs.
func pipelinePlan(p pipeline.Pipeline, out io.Writer) int {
	plan := make([]stagePlan, 0, len(p.Stages))
	for _, st := range p.Stages {
		sp, err := planStage(p, st)
		if err == nil && st.OnFail != nil {
			var rp stagePlan
			rp, err = planStage(p, st.OnFail.Repair)
			sp.Repair = &rp
		}
		if err != nil {
			return verbFail("dispatch", helptext.ExitUsage, "%v", err)
		}
		plan = append(plan, sp)
	}
	if err := helptext.WriteJSON(out, plan); err != nil {
		return verbFail("dispatch", helptext.ExitRuntime, "%v", err)
	}
	return 0
}

func planStage(p pipeline.Pipeline, st pipeline.Stage) (stagePlan, error) {
	sp := stagePlan{Stage: st.ID}
	var err error
	if len(st.FanOut) > 0 {
		sp.Dispatches, err = pipeline.EffectiveFanOut(p.Overlay, st)
	} else {
		sp.Routes, err = pipeline.EffectiveRoutes(p.Overlay, st)
	}
	return sp, err
}

// nextRoute marks err for the next route unless a writing stage changed dir: a rerun would redo it on partial work.
func nextRoute(ctx context.Context, dir, before string, readOnly bool, err error) error {
	// "" is a snapshot that could not be taken: with no proof the checkout is untouched, a writer is not re-run
	if after := checkoutState(ctx, dir); !readOnly && (before == "" || after == "" || after != before) {
		return fmt.Errorf("%w; it may have changed the checkout on a writing stage, so no other route is tried", err)
	}
	return fmt.Errorf("%w: %w", pipeline.ErrNextRoute, err)
}

// checkoutState fingerprints dir: HEAD, status, tracked diff, and each untracked file's size and mtime; "" on error.
func checkoutState(ctx context.Context, dir string) string {
	root := cmp.Or(dir, ".")
	g := gitx.New(root)
	head, err := g.RevParse(ctx, "HEAD")
	if err != nil {
		return ""
	}
	st, err := g.Read(ctx, "status", "--porcelain=v1", "-z", "--untracked-files=all")
	if err != nil {
		return ""
	}
	diff, err := g.Read(ctx, "diff", "--binary", "HEAD") // an edit to an already dirty file keeps its status line
	if err != nil {
		return ""
	}
	top, err := g.Read(ctx, "rev-parse", "--show-toplevel")
	if err != nil {
		return ""
	}
	h := sha256.New()
	h.Write(diff)
	for e := range strings.SplitSeq(string(st), "\x00") { // an edit to an untracked file changes neither status nor diff
		if name, ok := strings.CutPrefix(e, "?? "); ok {
			if fi, err := os.Stat(filepath.Join(strings.TrimSpace(string(top)), name)); err == nil {
				fmt.Fprintf(h, "%s\x00%d\x00%d\x00", name, fi.Size(), fi.ModTime().UnixNano())
			}
		}
	}
	return fmt.Sprintf("%s\x00%s\x00%x", head, st, h.Sum(nil))
}

// routeCause is why a route did not answer: the envelope's own error, else a fallback message.
func routeCause(env wire.Envelope) string {
	if env.Error != nil {
		return strings.TrimSpace(env.Error.Kind + " " + env.Error.Message)
	}
	return "no cause reported"
}

func routeLabel(ov agentconfig.Overlay) string {
	return strings.Trim(ov.Agent+" "+ov.Model, " ")
}
