package ask

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/instruction"
	"github.com/edotau/claude-code/internal/agent/pack"
	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/hooks/quality"

	"github.com/edotau/claude-code/internal/platform/paths"

	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/route"
	"github.com/edotau/claude-code/internal/routing/router"
)

// reviewerClaims is a round's shared set of reviewer agents; concurrent failovers reserve successors through it.
type reviewerClaims struct {
	mu      sync.Mutex
	holders map[string]string // agent: reviewerKey of the round reviewer holding it
	peers   map[string]bool   // the round's initial agents: shared only once no free agent answered
}

// newReviewerClaims starts a round's claim set with its initial reviewers.
func newReviewerClaims(rs []Reviewer) *reviewerClaims {
	c := &reviewerClaims{holders: map[string]string{}, peers: map[string]bool{}}
	for _, r := range rs {
		if !c.peers[r.Agent] {
			c.holders[r.Agent], c.peers[r.Agent] = reviewerKey(r), true
		}
	}
	return c
}

// reserve claims agent for holder's failover: free, already holder's, or with share an initial reviewer's agent.
func (c *reviewerClaims) reserve(holder, agent string, share bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	h, held := c.holders[agent]
	switch {
	case !held:
		c.holders[agent] = holder
	case h != holder && (!share || !c.peers[agent]):
		return false
	}
	return true
}

// runReviewer fails over to successors the round has not claimed, skipping the author's family.
func runReviewer(ctx context.Context, r Reviewer, diff []byte, o ReviewOptions, in roundInput, claims *reviewerClaims) reviewReport {
	name := r.Agent
	extra := len(in.settled) + len(in.open)
	for _, f := range in.files {
		if fi, err := os.Stat(f); err == nil {
			extra += int(fi.Size())
		}
	}
	parts := reviewPartsWithSpec(name, diff, o.Adversarial, o.Focus, o.Rubric, o.Spec, extra)
	a := roundAttempt(ctx, name, parts, o, in)
	run := reviewerRun{Agent: name, Model: a.model, Status: "completed", SameFamily: r.SameFamily}
	if a.ok {
		return reviewReport{Run: run, Findings: a.fs, Usage: a.usage}
	}
	return failoverReviewer(ctx, r, run, a.fs, a.usage, diff, extra, o, in, claims)
}

// failoverReviewer tries two successors: free agents and r's own routes first, then a peer's agent (one review > none).
func failoverReviewer(ctx context.Context, r Reviewer, run reviewerRun, fs []quality.Finding, usage wire.Usage, diff []byte, extra int, o ReviewOptions, in roundInput, claims *reviewerClaims) reviewReport {
	run.Retried, run.Status = true, "not run"
	cands, listed := o.Fallbacks[reviewerKey(r)]
	if !listed { // a review outside a pipeline carries no route list
		cands = reviewFallbacks(ctx, r)
	}
	author := cmp.Or(router.ReviewFamily("", reviewAuthorModel()), agentid.Claude)
	tried, attempts := map[string]bool{reviewerKey(r): true}, 0 // the failed route itself is never retried
	for _, share := range []bool{false, true} {
		for _, next := range cands {
			if ctx.Err() != nil || attempts == 2 || tried[reviewerKey(next)] || !claims.reserve(reviewerKey(r), next.Agent, share) {
				continue
			}
			tried[reviewerKey(next)], attempts = true, attempts+1
			fmt.Fprintf(os.Stderr, "%s review: failed or unjudged; trying %s\n", r.Agent, reviewerLabel(next))
			o.Model = next.Model
			nextParts := reviewPartsWithSpec(next.Agent, diff, o.Adversarial, o.Focus, o.Rubric, o.Spec, extra)
			b := roundAttempt(ctx, next.Agent, nextParts, o, in)
			usage = sumReviewUsage(usage, b.usage)
			run.Agent, run.Model = next.Agent, cmp.Or(b.model, next.Model)
			run.SameFamily = router.ReviewFamily(next.Agent, next.Model) == author
			fs = b.fs
			if b.ok {
				run.Status = "completed"
				return reviewReport{Run: run, Findings: fs, Usage: usage}
			}
		}
	}
	return reviewReport{Run: run, Findings: fs, Usage: usage}
}

// reviewFallbacks is r's ordered successors: roster hops, then its ladder's; the author's family only when r is in it.
func reviewFallbacks(ctx context.Context, r Reviewer) []Reviewer {
	roster := rosterHops(r.Agent, rosterCands(ctx))
	hops, _ := ReviewHops(ctx, r.Agent, route.FallbackAgents)
	author := cmp.Or(router.ReviewFamily("", reviewAuthorModel()), agentid.Claude)
	var out []Reviewer
	for _, next := range mergeReviewHops(roster, hops) {
		if router.ReviewFamily(next.Agent, next.Model) != author || r.SameFamily {
			out = append(out, Reviewer{Agent: next.Agent, Model: next.Model})
		}
	}
	return out
}

// openFindings returns unresolved findings from the newest round, excluding anything already settled.
func (st reviewFile) openFindings() []roundFinding {
	if len(st.Rounds) == 0 {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(st.Rounds[len(st.Rounds)-1].Findings), func(f roundFinding) bool {
		return f.Resolution != "" || slices.ContainsFunc(st.Settled, func(s roundFinding) bool {
			return s.ID == f.ID || sameIssue(s, f)
		})
	})
}

// carryPriorFindings reloads a distinct prior ledger from disk before carrying unresolved findings.
func carryPriorFindings(r *reviewRound, curID string, previous reviewFile) error {
	if previous.ID == "" || previous.ID == curID {
		return nil
	}
	fresh, err := loadReview(previous.ID)
	if err != nil {
		return fmt.Errorf("reload prior review %s: %w", previous.ID, err)
	}
	carryFindings(r, fresh.openFindings())
	return nil
}

// carryFindings keeps unresolved issues when a delta omits them, remapping colliding IDs across ledgers.
func carryFindings(r *reviewRound, open []roundFinding) {
	used := map[string]bool{}
	for _, f := range r.Findings {
		used[f.ID] = true
	}
	for _, old := range open {
		if slices.ContainsFunc(r.Findings, func(f roundFinding) bool { return sameIssue(old, f) }) {
			continue
		}
		if used[old.ID] {
			old.ID = uniqueCarryID(old.ID, used)
		}
		used[old.ID] = true
		r.Findings = append(r.Findings, old)
	}
}

func uniqueCarryID(base string, used map[string]bool) string {
	for n := 1; ; n++ {
		cand := fmt.Sprintf("carry-%s-%d", base, n)
		if !used[cand] {
			return cand
		}
	}
}

// previousReview is the latest compatible ledger for a new final round.
func (st reviewFile) previousReview() (reviewFile, bool) {
	var best reviewFile
	files, _ := filepath.Glob(filepath.Join(reviewDir(), "*.json"))
	for _, path := range files {
		b, err := os.ReadFile(path)
		var prev reviewFile
		if err != nil || decodeTree(b, &prev) == "" || !st.inheritsFrom(prev) || len(prev.Rounds) == 0 {
			continue
		}
		if best.ID == "" || prev.Updated.After(best.Updated) {
			best = prev
		}
	}
	return best, best.ID != ""
}

// openBlock lists unresolved ids so delta reviewers can check existing debt.
func openBlock(st reviewFile) string {
	open := st.openFindings()
	if len(open) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\nOpen findings from earlier rounds (do not omit unresolved debt):\n")
	writeFindings(&b, open, nil)
	return b.String()
}

// reviewedTree captures the exact tree before reviewer dispatch.
func reviewedTree(st reviewFile, reviewed string) string {
	if reviewed == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), reviewDiffTimeout)
	defer cancel()
	tree, _ := treeOf(ctx, st.Tree, "")
	return tree
}

// verifiedTree clears an invalid cursor if the checkout moved or a reviewer did not run.
func verifiedTree(st reviewFile, reviewed, cursor string, reports []reviewReport) string {
	if reviewed == "" || cursor == "" || slices.ContainsFunc(reports, func(r reviewReport) bool {
		return r.Run.Status == "not run"
	}) {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), reviewDiffTimeout)
	defer cancel()
	current, err := treeOf(ctx, st.Tree, "")
	if err != nil || current != cursor {
		return ""
	}
	return cursor
}

// finalDelta uses the chosen prior ledger's tree when there is one, against target when pinned.
func finalDelta(ctx context.Context, root string, prev reviewFile, ok bool, target string, full []byte) []byte {
	if ok {
		return deltaReviewAt(ctx, root, prev.ReviewedTree, target, full)
	}
	return full
}

// deltaReviewAt diffs previous against target (or the live checkout tree when target is empty).
func deltaReviewAt(ctx context.Context, root, previous, target string, full []byte) []byte {
	if previous == "" {
		return full
	}
	current := target
	if current == "" {
		var err error
		if current, err = treeOf(ctx, root, ""); err != nil {
			return full
		}
	}
	if current == previous {
		return full
	}
	out, err := gitRead(ctx, root, "diff", "--end-of-options", previous, current)
	if err != nil || strings.TrimSpace(out) == "" {
		return full
	}
	return []byte(out)
}

// fixOnce decides and edits in one typed writable ask for a small set of findings.
func (d *reviewLoop) fixOnce(ctx context.Context, stat *loopRoundStat, open []roundFinding) ([]fixOutcome, error) {
	loopLogf("fixing %d finding(s) on %s", len(open), d.fixer)
	check := d.conceptOnly(ctx)
	outs, usage, err := d.runFixer(d.root, fixOncePrompt(d.root, d.lens.concept, open, nativeSchema(d.fixer)), true)
	addFixTokens(d.job, stat, usage)
	if err == nil {
		err = check()
	}
	return outs, err
}

// fixOncePrompt combines the triage choices with edits, retaining the usual outcome format.
func fixOncePrompt(root, concept string, open []roundFinding, native bool) string {
	prompt := triagePrompt(root, concept, open, native)
	prompt = strings.Replace(prompt, "Mode: read-only review\n\n", "Mode: fix findings\n\n", 1)
	prompt = strings.Replace(prompt, "edit nothing. ", "edit each finding you choose to fix. ", 1)
	if concept == "" {
		prompt += "\nEdit only the listed findings in the working tree. "
	} else {
		prompt += "\nEdit only the concept file " + concept + "; repo files are evidence only. "
	}
	return prompt + "Check with compile and vet only; " + fixerNoTests +
		" Never git stash, checkout, reset, restore or commit. Report one outcome for every id after editing.\n"
}

// editFindings is a round's fix pass: compete from round --compete on, one ask for few findings, else triage and edit.
func editFindings(ctx context.Context, d *reviewLoop, stat *loopRoundStat, open []roundFinding, fixRoot string,
	before map[string]string, clean bool) (outs []fixOutcome, generated map[string]string, err error) {
	switch {
	case d.o.Compete > 0 && stat.N >= d.o.Compete && d.conceptDir == "" && clean: // candidates start from HEAD: uncommitted edits are not in it
		generated = generatedSnapshot(d.root)
		outs, err = competeFix(ctx, d, stat, open)
	case len(open) <= 4:
		generated = generatedSnapshot(d.root)
		outs, err = d.fixOnce(ctx, stat, open)
	default:
		if outs, err = d.triage(ctx, stat, open, fixRoot, before); err == nil {
			generated = generatedSnapshot(d.root)
			err = editFixes(ctx, d, stat, open, outs)
		}
	}
	return outs, generated, err
}

// diffReports runs the selected reviewers or marks an empty diff not run.
func diffReports(ctx context.Context, rs []Reviewer, st, previous reviewFile, patch []byte, files []string, o ReviewOptions) []reviewReport {
	reports := make([]reviewReport, len(rs))
	if len(bytes.TrimSpace(patch)) == 0 {
		fmt.Fprintf(os.Stderr, "review: empty diff from %s; nothing reviewed\n", cmp.Or(st.Base, st.Head))
		for i, r := range rs {
			reports[i] = reviewReport{Run: reviewerRun{Agent: r.Agent, Status: "not run", SameFamily: r.SameFamily}}
		}
		return reports
	}
	var shards []part
	if !o.NoShard {
		shards = shardDiff(patch, cmp.Or(o.Quorum, len(rs))) // a spare reviewer never turns a whole diff into shards
	}
	return runReviewersSharded(ctx, rs, patch, shards, o, roundInput{files: files,
		settled: settledBlock(st.Settled), open: openBlock(previous)})
}

// snapshotAround runs build and returns the patch id of root against base when it was the same before and after.
func snapshotAround(root, base string, build func() error) (string, error) {
	before := patchOf(root, base)
	if err := build(); err != nil {
		return "", err
	}
	if patchOf(root, base) != before {
		return "", nil
	}
	return before, nil
}

// diffScope is the range `<v> review` acts on: Kind uncommitted|base|commit|pr, Ref the base branch or commit sha.
type diffScope struct{ Kind, Ref string }

// parseScope validates that at most one scope flag was set; none selects uncommitted.
func parseScope(uncommitted bool, base, commit string, pr bool) (diffScope, error) {
	for _, ref := range []string{base, commit} {
		if strings.HasPrefix(ref, "-") {
			return diffScope{}, fmt.Errorf("review: --base/--commit ref %q must not start with -", ref)
		}
	}
	n := 0
	for _, set := range []bool{uncommitted, base != "", commit != "", pr} {
		if set {
			n++
		}
	}
	if n > 1 {
		return diffScope{}, errors.New("review: at most one of --uncommitted, --base, --commit, --pr")
	}
	switch {
	case base != "":
		return diffScope{Kind: "base", Ref: base}, nil
	case commit != "":
		return diffScope{Kind: "commit", Ref: commit}, nil
	case pr:
		return diffScope{Kind: "pr"}, nil
	default:
		return diffScope{Kind: "uncommitted"}, nil
	}
}

// rangeDiff is `git diff <ref>...HEAD`, or `git diff <ref> HEAD` when ref is the empty tree.
func rangeDiff(ctx context.Context, cwd, ref string) (string, error) {
	if empty, err := emptyTree(ctx, cwd); err == nil && ref == empty {
		return gitRead(ctx, cwd, "diff", "--end-of-options", ref, "HEAD")
	}
	return gitRead(ctx, cwd, "diff", "--end-of-options", ref+"...HEAD")
}

// untrackedCap caps how much of one untracked file's content Diff inlines.
const untrackedCap = 64 * 1024

// untrackedTotalCap caps all untracked content Diff inlines together.
const untrackedTotalCap = 512 * 1024

// binarySniff is how many leading bytes are checked for a NUL (binary) marker.
const binarySniff = 8 * 1024

// diff materializes s's diff in cwd via proc. Empty content is an error, not an empty slice.
func diff(ctx context.Context, cwd string, s diffScope) ([]byte, error) {
	var out string
	var err error
	switch s.Kind {
	case "base":
		out, err = rangeDiff(ctx, cwd, s.Ref)
		if err == nil {
			if head, e := gitRead(ctx, cwd, "rev-parse", "HEAD"); e == nil {
				if base, e := scopeBase(ctx, cwd, s, strings.TrimSpace(head)); e == nil {
					out = commitContext(ctx, cwd, base) + out
				}
			}
		}
	case "commit":
		// first-parent: a merge's default combined diff is empty for a clean merge
		out, err = gitRead(ctx, cwd, "show", "--no-color", "--format=", "--diff-merges=first-parent", "--end-of-options", s.Ref)
	case "pr":
		out, err = prDiff(ctx, cwd)
	default:
		out, err = uncommittedDiff(ctx, cwd)
	}
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(out) == "" {
		return nil, errors.New("nothing in scope")
	}
	return []byte(out), nil
}

// prDiff is the diff of HEAD against the remote's default branch.
func prDiff(ctx context.Context, cwd string) (string, error) {
	base, err := prRef(ctx, cwd)
	if err != nil {
		return "", err
	}
	return rangeDiff(ctx, cwd, base)
}

// prRef is origin/<default>, not the local branch.
func prRef(ctx context.Context, cwd string) (string, error) {
	base, err := gitRead(ctx, cwd, "rev-parse", "--abbrev-ref", "origin/HEAD")
	return strings.TrimSpace(base), err
}

// emptyTree is the empty tree's id, the baseline of a repository or commit with no parent.
func emptyTree(ctx context.Context, cwd string) (string, error) {
	empty, err := gitRead(ctx, cwd, "hash-object", "-t", "tree", os.DevNull)
	return strings.TrimSpace(empty), err
}

// scopeBase is the commit s's diff starts from, the baseline a resumed round diffs against; head is HEAD at the start.
func scopeBase(ctx context.Context, cwd string, s diffScope, head string) (string, error) {
	ref := s.Ref
	switch s.Kind {
	case "commit":
		if p, err := gitRead(ctx, cwd, "rev-parse", "--verify", "--end-of-options", ref+"^1"); err == nil {
			return strings.TrimSpace(p), nil
		}
		return emptyTree(ctx, cwd)
	case "pr":
		var err error
		if ref, err = prRef(ctx, cwd); err != nil {
			return "", err
		}
	case "base":
		if empty, err := emptyTree(ctx, cwd); err == nil && ref == empty {
			return ref, nil // the pinned baseline of an initial commit is a tree, which merge-base rejects
		}
	default:
		return head, nil
	}
	base, err := gitRead(ctx, cwd, "merge-base", "--end-of-options", ref, head)
	return strings.TrimSpace(base), err
}

// uncommittedDiff is `git diff HEAD` plus the untracked files' block.
func uncommittedDiff(ctx context.Context, cwd string) (string, error) {
	ref := "HEAD"
	if _, herr := gitRead(ctx, cwd, "rev-parse", "--verify", "--quiet", "HEAD"); herr != nil {
		// No commits yet: diff the working tree against the empty tree, so edits made after `git add` count too.
		var eerr error
		if ref, eerr = emptyTree(ctx, cwd); eerr != nil {
			return "", eerr
		}
	}
	return diffSince(ctx, cwd, ref)
}

// diffSince is `git diff <ref>` (ref to the working tree, tracked edits) plus the untracked files' block.
func diffSince(ctx context.Context, cwd, ref string) (string, error) {
	out, err := gitRead(ctx, cwd, "diff", "--end-of-options", ref)
	if err != nil {
		return "", err
	}
	untracked, err := untrackedBlock(ctx, cwd)
	if err != nil {
		return "", err
	}
	if untracked != "" {
		out = strings.TrimRight(out, "\n") + "\n" + untracked
	}
	return commitContext(ctx, cwd, ref) + out, nil
}

// commitContext adds at most ten compact subjects as intent context, not as patch hunks.
func commitContext(ctx context.Context, cwd, base string) string {
	log, err := gitRead(ctx, cwd, "log", "--oneline", "-10", "--end-of-options", base+"..HEAD")
	if err != nil || strings.TrimSpace(log) == "" {
		return ""
	}
	return "Commit subjects (base..HEAD):\n" + strings.TrimSpace(log) + "\n\n"
}

// generatedSnapshot records inputs whose edits require regenerated guidance after a writable fix pass.
func generatedSnapshot(root string) map[string]string {
	files := map[string]string{}
	if _, err := os.Stat(filepath.Join(root, "rules", "manifest.json")); err != nil {
		return files // not a repository with the generation pipeline
	}
	for _, dir := range []string{"rules", "docs/reference", "skills", "internal/assets"} {
		_ = filepath.WalkDir(filepath.Join(root, dir), func(path string, entry os.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err == nil {
				b, _ := os.ReadFile(path)
				files[filepath.ToSlash(rel)] = string(b)
			}
			return nil
		})
	}
	return files
}

// refreshGenerated writes stale generated docs and rebuilds the guidance DB when source files change.
func refreshGenerated(root string, before map[string]string) error {
	for file, now := range generatedSnapshot(root) {
		if old, exists := before[file]; !exists || old != now {
			return writeGenerated(root)
		}
	}
	for file := range before {
		if _, err := os.Stat(filepath.Join(root, file)); os.IsNotExist(err) {
			return writeGenerated(root)
		}
	}
	return nil
}

// laneIndexTimeout bounds the lane's own `index --write` (a cold `go run` build of cmd/claude-code included).
var laneIndexTimeout = 5 * time.Minute

func writeGenerated(root string) error {
	if top, ok := instruction.HarnessRoot(root); ok { // a harness checkout regenerates with its own code
		return laneIndexWrite(top)
	}
	return writeGeneratedInProcess(root)
}

// writeGeneratedInProcess refreshes INDEX.md, agent renders and the guidance DB with this binary's indexer.
func writeGeneratedInProcess(root string) error {
	stale, err := instruction.Stale(root)
	if err != nil && !strings.Contains(err.Error(), "embeds a different") {
		return fmt.Errorf("refresh generated docs: %w", err)
	}
	if err != nil {
		loopLogf("generated docs skipped: %v", err)
	}
	for _, f := range stale {
		if f.Path != "docs/INDEX.md" && (!strings.HasPrefix(f.Path, "agents/") || !strings.HasSuffix(f.Path, ".md")) {
			continue
		}
		if err := paths.AtomicWrite(filepath.Join(root, f.Path), []byte(f.Body), 0o644); err != nil {
			return fmt.Errorf("refresh %s: %w", f.Path, err)
		}
	}
	if _, err := instruction.RebuildDB(root, false); err != nil {
		return fmt.Errorf("rebuild guidance DB: %w", err)
	}
	return nil
}

// laneIndexWrite runs the lane's own `index --write` (as make generate does): this binary's indexer may predate it.
func laneIndexWrite(root string) error {
	ctx, cancel := context.WithTimeout(context.Background(), laneIndexTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "run", "./cmd/claude-code", "index", "--write")
	cmd.Dir = root
	cmd.Env = proc.GoFlagsEnv(append(os.Environ(), "CLAUDE_CONFIG_DIR="+root), "-buildvcs=false", "-trimpath")
	proc.OwnGroup(cmd) // timeout kills the indexer `go run` launched, not only the go driver
	cmd.WaitDelay = proc.ExecWaitDelay
	if out, err := cmd.CombinedOutput(); err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return fmt.Errorf("lane index --write: %w: %s", err, textutil.CapRunes(msg, 2000, "…"))
		}
		return fmt.Errorf("lane index --write: %w", err)
	}
	return nil
}

// untrackedBlock renders untracked text files as "new file: <path>" plus content, capped per file and overall.
func untrackedBlock(ctx context.Context, cwd string) (string, error) {
	if top := paths.GitTop(ctx, cwd); top != "" { // from a subdirectory, list the whole repo like `git diff HEAD` does
		cwd = top
	}
	raw, err := gitReadRaw(ctx, cwd, "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return "", err
	}
	listing := textutil.SplitNUL(raw)
	var b strings.Builder
	total, skipped := 0, 0
	for _, rel := range listing {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if total >= untrackedTotalCap {
			skipped++
			continue
		}
		total += appendUntrackedWithin(&b, cwd, rel, untrackedTotalCap-total)
	}
	if skipped > 0 {
		fmt.Fprintf(&b, "… %d more untracked files not inlined\n", skipped)
	}
	return b.String(), nil
}

// appendUntrackedWithin renders one untracked file, inlining at most limit bytes of its content.
func appendUntrackedWithin(b *strings.Builder, cwd, rel string, limit int) int {
	path := filepath.Join(cwd, rel)
	info, lerr := os.Lstat(path)
	if lerr != nil {
		fmt.Fprintf(b, "new file: %s (unreadable, skipped: %v)\n", rel, lerr)
		return 0
	}
	if !info.Mode().IsRegular() {
		b.WriteString(skippedSpecialNote(rel, info))
		return 0
	}
	if pack.SecretLike(rel) {
		fmt.Fprintf(b, "new file: %s (credential-like name, not inlined)\n", rel)
		return 0
	}
	data, rerr := readCapped(path)
	if rerr != nil {
		fmt.Fprintf(b, "new file: %s (unreadable, skipped: %v)\n", rel, rerr)
		return 0
	}
	if bytes.IndexByte(data[:min(len(data), binarySniff)], 0) >= 0 {
		fmt.Fprintf(b, "new file: %s (binary, skipped)\n", rel)
		return 0
	}
	data = data[:min(len(data), limit)] // keeps the running total within untrackedTotalCap
	fmt.Fprintf(b, "new file: %s\n%s\n", rel, data)
	if info.Size() > int64(len(data)) {
		fmt.Fprintf(b, "(truncated at %d bytes)\n", len(data))
	}
	return len(data)
}

// skippedSpecialNote is the "new file" line for a symlink or other non-regular untracked file.
func skippedSpecialNote(rel string, info fs.FileInfo) string {
	kind := "special file"
	if info.Mode()&os.ModeSymlink != 0 {
		kind = "symlink"
	}
	return fmt.Sprintf("new file: %s (%s, skipped)\n", rel, kind)
}

// readCapped reads at most untrackedCap bytes of path without loading a larger file whole.
func readCapped(path string) ([]byte, error) {
	data, err := readPrefix(path, untrackedCap+1)
	if err != nil {
		return nil, err
	}
	if len(data) > untrackedCap {
		data = data[:untrackedCap]
	}
	return data, nil
}

func reviewPromptWithSpec(adversarial bool, spec, focus string) string {
	p := assets.ReviewNeutral()
	switch {
	case spec != "":
		p = assets.ReviewSpec()
	case adversarial:
		p = assets.ReviewAdversarial(cleanVerdict)
	}
	if focus != "" {
		p += "\nFocus: " + focus
	}
	return p
}

// resolveSpecFile resolves path against cwd and checks that it is a readable regular file.
func resolveSpecFile(cwd, path string) (string, error) {
	abs := path
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(cwd, path)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("--spec %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("--spec %s: must be a regular file", path)
	}
	return abs, nil
}

// reviewEffortArgs fits a reviewer into the 180 s review: gemini carbon took 166 s at medium effort, 16 s at low.
func reviewEffortArgs(agentName string) []string {
	if strings.ToLower(strings.TrimSpace(agentName)) == agentid.Gemini {
		return []string{"--effort", "low"}
	}
	return nil
}

// reviewArgs builds the `ask` argv for a review, attaching the diff as a temp file; cleanup removes it in foreground.
func reviewArgs(agentName string, diff []byte, adversarial, background bool, focus, rubric, model string) ([]string, func(), error) {
	return reviewArgsWithSpec(agentName, diff, adversarial, background, focus, rubric, model, "")
}

func reviewArgsWithSpec(agentName string, diff []byte, adversarial, background bool, focus, rubric, model, spec string) ([]string, func(), error) {
	dir, err := paths.EnsureDispatchDir()
	if err != nil {
		return nil, nil, err
	}
	f, err := os.CreateTemp(dir, "review-*.diff")
	if err != nil {
		return nil, nil, err
	}
	if _, err := f.Write(diff); err != nil {
		_ = f.Close()           // best-effort cleanup; the write error is already being returned
		_ = os.Remove(f.Name()) // best-effort cleanup; the write error is already being returned
		return nil, nil, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(f.Name()) // best-effort cleanup; the close error is already being returned
		return nil, nil, err
	}
	args := []string{"--agent", agentName, "--fallback", route.FallbackAgents, "--attach", f.Name(), "--tools=false", "--timeout", "180s"} // 90s per retry arm; bounds runaway zero-tool reviews
	args = append(args, reviewEffortArgs(agentName)...)
	if spec != "" {
		args = append(args, "--attach", spec)
	}
	if background {
		args = append(args, "--background")
	}
	if rubric != "" {
		args = append(args, "--rubric", rubric)
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	args = append(args, reviewPromptWithSpec(adversarial, spec, focus))
	cleanup := func() {}
	if !background {
		cleanup = func() { _ = os.Remove(f.Name()) } // best-effort cleanup of the review diff temp file
	}
	return args, cleanup, nil
}

// reviewBudgetFor returns the per-part character budget for agentName, clamped to its CLI prompt ceiling.
func reviewBudgetFor(agentName string) int {
	budget := reviewBudget
	if s, ok := agent.LookupSchema(agentName); ok {
		if cap := cmp.Or(s.CLI.PromptMaxBytes, s.CLI.PromptVia.MaxBytes()); cap > 0 {
			if usable := cap - 4096; usable > 0 && usable < budget {
				budget = usable
			}
		}
	}
	return budget
}

// reviewPartsWithSpec splits an oversized diff for agentName; extra is other input every part carries (round context).
func reviewPartsWithSpec(agentName string, diff []byte, adversarial bool, focus, rubric, spec string, extra int) []part {
	promptLen := len(reviewPromptWithSpec(adversarial, spec, focus)) + extra
	if fi, err := os.Stat(rubric); rubric != "" && err == nil {
		promptLen += int(fi.Size())
	}
	if fi, err := os.Stat(spec); spec != "" && err == nil {
		promptLen += int(fi.Size())
	}
	return splitDiff(diff, promptLen, reviewBudgetFor(agentName))
}

// setReviewProgress stores p on the job record, when there is one.
func setReviewProgress(job *agent.Record, p string) {
	if job == nil {
		return
	}
	job.Progress = p
	_ = job.Save()
}

// lastDispatchError is the newest error text of agent's dispatches started at or after since, never an older run's.
func lastDispatchError(name string, since time.Time) string {
	for _, r := range agent.RecordsSince(since) { // every record since: other agents' newer jobs must not hide this dispatch's failure
		if r.Agent == name && r.Failed() && !r.Time.Before(since) {
			return textutil.PreviewRedacted(r.Error, 400)
		}
	}
	return "see claude-code agents status --agent " + name
}
