package waves

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/dev/plans"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/lanes/adapter"
	"github.com/edotau/claude-code/internal/lanes/gitx"
	"github.com/edotau/claude-code/internal/lanes/refs"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// Options is the ask --waves library contract.
type Options struct {
	Plan                        string
	From, To                    int
	DryRun, Status, Fresh, JSON bool
	Gate                        string
	Collapse                    string // collector lane name: pick passing wave lanes into it instead of per-leaf tests
	Route                       []string
	Provider                    string
	Profiles                    []string
	Timeout                     time.Duration
	Dir                         string
	Lanes                       bool // each task runs in its own worktree lane (WORKTREE_MODE not off); false keeps Dir
	Executable                  string
	Out, Err                    io.Writer
	notify                      func(w WaveState, report string) // a background job's per-wave notice hook
}

type runHooks struct {
	launch func(context.Context, string, []Spec, LaunchOptions) ([]Envelope, error)
	check  CheckEnv
}

type runner struct {
	o                        Options
	h                        runHooks
	state                    State
	plan                     plans.WavePlan // read once; Blocked by looks up ticks and waves across it
	path, dir, slug, reports string
	day                      time.Time              // fixed at start so report names agree across midnight
	launched                 map[string]bool        // leaf ids this run launches, in any wave; their kept dependents relaunch
	checked                  map[string]checkResult // verify results taken at release, reused by verifyLeaf
	group                    string                 // the phase proxy id of the wave being run
	lanes                    laneSet                // each leaf's lane, filled per wave when o.Lanes
}

type checkResult struct {
	passed bool
	result *stepResult
}

// Run prints the wave report and returns the dispatch exit code.
func Run(ctx context.Context, o Options) int { return runWith(ctx, o, runHooks{launch: Launch}) }

func runWith(ctx context.Context, o Options, h runHooks) int {
	if o.Out == nil {
		o.Out = os.Stdout
	}
	if o.Err == nil {
		o.Err = os.Stderr
	}
	r := runner{o: o, h: h}
	code, err := r.run(ctx)
	if err != nil {
		fmt.Fprintln(o.Err, err)
		if code == 0 {
			code = 1
		}
	}
	if err := render(o.Out, r.state, o.JSON); err != nil {
		fmt.Fprintln(o.Err, err)
		return 1
	}
	return code
}

func (r *runner) run(ctx context.Context) (int, error) {
	if err := r.prepare(); err != nil {
		return 2, err
	}
	if r.o.Status {
		s, err := StateLoad(r.path)
		r.state = s
		if err != nil {
			return 1, err
		}
		return 0, nil
	}
	parse := plans.ParseWaves
	if filepath.Ext(r.o.Plan) == ".jsonl" {
		parse = plans.ParseManifest
	}
	p, err := parse(r.o.Plan)
	if err != nil {
		return 2, err
	}
	if err = r.validate(p); err != nil {
		return 2, err
	}
	r.plan = p
	if r.o.DryRun {
		r.preview(p)
		return 0, nil
	}
	if ctx.Err() != nil {
		r.state.Next = "stopped, same command resumes"
		return 4, ctx.Err()
	}
	return r.locked(ctx, p)
}

// locked loads the resume state and runs the plan under its run lock.
func (r *runner) locked(ctx context.Context, p plans.WavePlan) (int, error) {
	unlock, err := r.lock()
	if err != nil {
		return 1, err
	}
	defer unlock()
	if err = r.load(); err != nil {
		return 1, err
	}
	return r.execute(ctx, p)
}

// lock holds the plan's run lock, so a second run of one plan cannot launch duplicate writers.
func (r *runner) lock() (func(), error) {
	if err := os.MkdirAll(r.dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(r.dir, "run.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if !paths.TryLock(f) {
		_ = f.Close()
		return nil, fmt.Errorf("another run of %s holds %s", r.o.Plan, f.Name())
	}
	return func() { _ = f.Close() }, nil
}

func (r *runner) execute(ctx context.Context, p plans.WavePlan) (int, error) {
	if len(p.Manual) > 0 && r.selected(0) {
		fmt.Fprintln(r.o.Err, "wave 0: main-session steps only; skipped")
	}
	initWaveCollapse(r)
	for _, w := range p.Waves {
		if !r.selected(w.Number) {
			continue
		}
		w.Tasks = append(append([]plans.WaveTask(nil), w.Tasks...), p.Manual...)
		if code, err := r.wave(ctx, w); code != 0 || err != nil {
			return code, err
		}
	}
	r.state.Next = nextAfterWaves(r.o)
	return 0, r.state.Save(r.path)
}

func initWaveCollapse(r *runner) {
	if r.o.Collapse == "" {
		return
	}
	r.state.Collector = r.o.Collapse
	if !r.o.Lanes {
		fmt.Fprintln(r.o.Err, "waves: --collapse has no lanes to pick (lanes mode is off)")
		return
	}
	seedCollapsedLanes(r)
}

func nextAfterWaves(o Options) string {
	if o.Collapse != "" && o.Lanes {
		return "claude-code worktree collapse --land " + o.Collapse
	}
	return ""
}

// seedCollapsedLanes maps leaves already collapsed in prior runs to the collector dir so resumed waves fork from it.
func seedCollapsedLanes(r *runner) {
	repo, err := worktree.ResolveRepo(r.o.Dir)
	if err != nil {
		return
	}
	colDir := filepath.Join(repo.Root, r.o.Collapse)
	if !paths.IsDir(colDir) {
		return
	}
	if r.lanes.byID == nil {
		r.lanes.byID = map[string]lane{}
	}
	for _, w := range r.state.Waves {
		for _, l := range w.Leaves {
			if l.Collapsed != "" {
				r.lanes.byID[l.ID] = lane{dir: colDir, base: r.state.Base}
			}
		}
	}
}

func (r *runner) prepare() error {
	var err error
	r.o.Dir, err = filepath.Abs(r.o.Dir)
	if err != nil {
		return err
	}
	r.o.Plan, err = filepath.Abs(r.o.Plan)
	if err != nil {
		return err
	}
	r.slug = planSlug(r.o.Plan)
	r.day = time.Now()
	// keyed by the full path too: two repos' same-named plans never share resume state
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(r.o.Plan)))[:8]
	r.dir, r.reports = filepath.Join(paths.StateDir(), "waves", r.slug+"-"+key), paths.MemorySubDir("reports")
	r.path = filepath.Join(r.dir, "state.json")
	r.state.Plan = r.o.Plan
	r.adoptLegacy(filepath.Join(paths.StateDir(), "waves", r.slug, "state.json"))
	return nil
}

// adoptLegacy moves this plan's pre-hash <slug>/state.json to the keyed path, so an in-flight run still resumes.
func (r *runner) adoptLegacy(old string) {
	if _, err := os.Stat(r.path); !errors.Is(err, os.ErrNotExist) {
		return
	}
	if s, err := StateLoad(old); err != nil || s.Plan != r.o.Plan {
		return
	}
	if os.MkdirAll(r.dir, 0o700) == nil && os.Rename(old, r.path) == nil {
		return
	}
	r.path = old // the move failed: resume from the old file in place
}

// phaseScopeID names wave n's phase proxy: the path-keyed state dir name, so same-named plans never collide.
func phaseScopeID(dir string, n int) string {
	suffix := "-w" + strconv.Itoa(n)
	base := strings.TrimLeft(filepath.Base(dir), "._-")
	return base[:min(len(base), 64-len(suffix))] + suffix
}

// planSlug names a plan's state dir, reports and notices.
func planSlug(plan string) string {
	return paths.Slug(strings.TrimSuffix(filepath.Base(plan), filepath.Ext(plan)), "._-", 50, "plan")
}

func (r *runner) selected(n int) bool {
	return (r.o.From == 0 || n >= r.o.From) && (r.o.To == 0 || n <= r.o.To)
}

func (r *runner) validate(p plans.WavePlan) error {
	if r.o.From < 0 || r.o.To < 0 || (r.o.To != 0 && r.o.From > r.o.To) || r.o.Timeout < 0 {
		return errors.New("invalid wave range or timeout")
	}
	found := false
	for _, w := range p.Waves {
		if r.selected(w.Number) {
			found = true
		}
		if err := GateRefusal(r.gate(w)); err != nil {
			return err
		}
	}
	if !found {
		return errors.New("no waves in requested range")
	}
	return nil
}

func (r *runner) gate(w plans.Wave) string {
	if r.o.Gate != "" {
		return r.o.Gate
	}
	return w.Gate
}

func (r *runner) load() error {
	if !r.o.Fresh {
		s, err := StateLoad(r.path)
		if err == nil && s.Plan != r.o.Plan {
			return fmt.Errorf("%s belongs to plan %s, not %s; --fresh starts over", r.path, s.Plan, r.o.Plan)
		}
		if err == nil {
			r.state = s
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	base, dirty, err := StateGitHead(r.o.Dir)
	if err != nil {
		return err
	}
	r.state, err = StateStart(base, dirty, FingerprintGit(r.o.Dir))
	r.state.Plan = r.o.Plan
	if err != nil {
		return err
	}
	return r.state.Save(r.path)
}

func (r *runner) specs(w plans.Wave) ([]Spec, []string) {
	var specs []Spec
	var manual []string
	for _, t := range w.Tasks {
		if t.Manual {
			manual = append(manual, t.ID)
			continue
		}
		if t.Done { // ticked or struck: the work is settled, so no leaf runs it again
			continue
		}
		owns := make([]string, len(t.Owns))
		for i, own := range t.Owns {
			owns[i] = filepath.Join(r.o.Dir, own)
		}
		specs = append(specs, Spec{ID: strings.TrimPrefix(t.ID, "Phase "), Agent: t.Agent, Profile: t.Profile,
			Task: t.Task, Owns: owns, Workdir: r.o.Dir, Verify: t.Verify})
	}
	return specs, manual
}

// lane is one task's worktree and the commit its owned-file check diffs against.
type lane struct{ dir, base string }

// laneSet maps leaf ids to their lanes; a path or leaf with none belongs to the live checkout.
type laneSet struct {
	byID   map[string]lane
	failed map[string]string // leaf id -> why its lane could not stack on its blockers
}

// dirFor is the checkout holding path: the lane it sits in, else live.
func (ls laneSet) dirFor(path, live string) string {
	for _, l := range ls.byID {
		if paths.Within(path, l.dir) {
			return l.dir
		}
	}
	return live
}

// leafDir is the checkout leaf id works in.
func (ls laneSet) leafDir(id, live string) string {
	if l, ok := ls.byID[id]; ok {
		return l.dir
	}
	return live
}

// open creates (or resumes) lane name for leaf id; blockers that ran in lanes give it their tips as its fork point.
func (ls *laneSet) open(repo *worktree.Repo, name, id, head string, blockers []string, log io.Writer) (lane, error) {
	if l, ok := ls.byID[id]; ok {
		return l, nil
	}
	if ls.byID == nil {
		ls.byID = map[string]lane{}
	}
	tips, err := ls.tips(blockers)
	if err != nil {
		return lane{}, fmt.Errorf("lane for task %s: %w", id, err)
	}
	in := adapter.CreateInput{Name: name, CWD: repo.Main, SessionID: "waves"}
	if len(tips) > 0 {
		in.BaseRef = tips[0]
	}
	ctx := context.Background()
	out, err := adapter.HandleCreate(ctx, in, log)
	if err != nil {
		return lane{}, fmt.Errorf("lane for task %s: %w", id, err)
	}
	base, err := ls.stackBase(ctx, out.Path, id, head, out.Meta.Base, tips)
	if err != nil {
		return lane{}, fmt.Errorf("lane for task %s: %w", id, err)
	}
	if err := ls.recordParents(ctx, repo.Main, out.Meta.Name, blockers, tips); err != nil {
		return lane{}, fmt.Errorf("lane for task %s: %w", id, err)
	}
	ls.byID[id] = lane{dir: out.Path, base: base}
	return ls.byID[id], nil
}

func (ls *laneSet) stackBase(ctx context.Context, dir, id, head, fork string, tips []string) (string, error) {
	g := gitx.New(dir)
	start, err := g.RevParse(ctx, "HEAD")
	if err != nil {
		return "", err
	}
	args := []string{"merge-base", "HEAD", head} // the fork point, also on a resumed lane
	merged := true
	if len(tips) > 0 {
		if err := mergeTips(dir, tips); err != nil { // a conflict fails this task only
			ls.fail(id, err)
			merged = false
		}
		args = []string{"rev-parse", "HEAD"}
	}
	raw, err := g.Read(ctx, args...)
	if err != nil {
		return "", err
	}
	base := strings.TrimSpace(string(raw))
	if len(tips) > 1 && merged {
		// On resume, moving the base past existing task commits would silently omit them from landing.
		if fork != "" && start != fork {
			return fork, nil
		}
		if _, err := g.Write(ctx, "update-ref", refs.WorktreeBaseRef, base); err != nil {
			return "", fmt.Errorf("record stacked base: %w", err)
		}
	}
	return base, nil
}

func (ls laneSet) recordParents(ctx context.Context, mainDir, name string, blockers, tips []string) error {
	var parents []string
	tipIdx := 0
	for _, blocker := range blockers {
		if l, ok := ls.byID[blocker]; ok {
			entry := filepath.Base(l.dir)
			if tipIdx < len(tips) && tips[tipIdx] != "" {
				entry += " " + tips[tipIdx]
			}
			tipIdx++
			parents = append(parents, entry)
		}
	}
	if len(parents) == 0 {
		return refs.UpdateDirect(ctx, mainDir, refs.Update{Op: refs.OpDelete, Ref: refs.ParentRef(name)})
	}
	cmd := gitx.New(mainDir).Command(ctx, false, "hash-object", "-w", "--stdin")
	cmd.Stdin = strings.NewReader(strings.Join(parents, "\n") + "\n")
	raw, err := proc.OutputCapped(cmd)
	if err != nil {
		return fmt.Errorf("record blocker lanes: %w", err)
	}
	return refs.UpdateDirect(ctx, mainDir, refs.Update{
		Op: refs.OpUpdate, Ref: refs.ParentRef(name), NewOID: strings.TrimSpace(string(raw)),
	})
}

func (ls *laneSet) fail(id string, err error) {
	if ls.failed == nil {
		ls.failed = map[string]string{}
	}
	ls.failed[id] = "lane stack failed: " + err.Error()
}

// tips is the HEAD of each blocker's lane; a blocker with no lane in this run has none.
func (ls laneSet) tips(blockers []string) ([]string, error) {
	var out []string
	for _, b := range blockers {
		l, ok := ls.byID[b]
		if !ok {
			continue
		}
		tip, err := proc.RunGit(context.Background(), l.dir, "rev-parse", "HEAD")
		if err != nil {
			return nil, err
		}
		out = append(out, strings.TrimSpace(tip))
	}
	return out, nil
}

// mergeTips merges each tip into the lane at dir; a conflict is aborted so the lane stays clean.
func mergeTips(dir string, tips []string) error {
	for _, tip := range tips {
		if _, err := proc.RunGit(context.Background(), dir, "merge", "--no-edit", tip); err != nil {
			_, _ = proc.RunGit(context.Background(), dir, "merge", "--abort")
			return fmt.Errorf("merge %s: %w", tip, err)
		}
	}
	return nil
}

// place gives each spec its own lane <slug>-<id> (on stack[id]'s blocker lanes) and moves its workdir and owns in.
func (ls *laneSet) place(specs []Spec, live, slug string, stack map[string][]string, log io.Writer) error {
	repo, err := worktree.ResolveRepo(live)
	if err != nil {
		return err
	}
	head, err := proc.RunGit(context.Background(), live, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	for i, s := range specs {
		l, err := ls.open(repo, slug+"-"+s.ID, s.ID, head, stack[s.ID], log)
		if err != nil {
			return err
		}
		for j, own := range s.Owns {
			if specs[i].Owns[j], err = intoLane(own, live, l.dir); err != nil {
				return err
			}
		}
		specs[i].Workdir = l.dir
	}
	return nil
}

// intoLane is own, a path under live, at the same place under dir.
func intoLane(own, live, dir string) (string, error) {
	rel, err := filepath.Rel(live, own)
	return filepath.Join(dir, rel), err
}

func (r *runner) wave(ctx context.Context, w plans.Wave) (int, error) {
	specs, ws, launch, skip, err := r.planWave(w)
	if err != nil {
		return 1, err
	}
	if skip {
		return 0, nil
	}
	defer r.notify(w.Number)
	group, closeProxy := "", func() {}
	if len(launch) > 0 {
		group, closeProxy = agent.HostPhaseProxy(ctx, phaseScopeID(r.dir, w.Number))
	}
	defer closeProxy()
	r.group = group
	defer func() { r.group = "" }()
	_, launchErr := r.launchRounds(ctx, launch, specs, r.waits(w), func(envelopes []Envelope) error {
		ws, err = r.record(ws, envelopes)
		return err
	})
	if err != nil {
		return 1, err
	}
	if ctx.Err() != nil {
		ws.Status, ws.Reason = "stopped", "stopped, same command resumes"
		return 4, r.finish(ws)
	}
	code, err := r.verify(ctx, w, ws, specs, launchErr)
	if err != nil {
		ws, _ = r.state.Wave(w.Number)
		ws.Status, ws.Reason = WaveStateFailed, err.Error()
		if ctx.Err() != nil {
			code, ws.Status = 4, "stopped"
		}
		return code, errors.Join(err, r.finish(ws))
	}
	return code, nil
}

// notify writes wave n's report and hands it to the notice hook; foreground runs have no hook.
func (r *runner) notify(n int) {
	ws, ok := r.state.Wave(n)
	if r.o.notify == nil || !ok {
		return
	}
	var buf bytes.Buffer
	_ = renderWave(&buf, ws, r.state.Base)
	report := filepath.Join(r.reports, dateFirst(r.slug+"-wave-"+strconv.Itoa(n), r.day)+".md")
	err := os.MkdirAll(r.reports, 0o700)
	if err == nil {
		err = os.WriteFile(report, buf.Bytes(), 0o600)
	}
	if err != nil { // the state file still holds the whole wave
		report = r.path
	}
	r.o.notify(ws, report)
}

func (r *runner) save(w WaveState) error {
	r.state = r.state.WithWave(w)
	return r.state.Save(r.path)
}

func (r *runner) finish(w WaveState) error {
	if w.Status != WaveStatePassed {
		r.state.Next = r.rerun(w.N)
	}
	return r.save(w)
}

func (r *runner) launch(ctx context.Context, specs, wave []Spec) ([]Envelope, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	waveNumber, _, _ := strings.Cut(specs[0].ID, ".")
	n, _ := strconv.Atoi(waveNumber)
	return r.h.launch(ctx, r.o.Executable, specs, LaunchOptions{Slug: r.slug, ReportsDir: r.reports, Day: r.day,
		Provider: r.o.Provider, Profiles: r.o.Profiles, Route: r.o.Route, Timeout: r.o.Timeout, Wave: wave,
		Fingerprint: r.fingerprint, Group: r.group, SubtreeIndex: earlierIndex(r.state, n)})
}

// earlierIndex merges waves before n in order; each leaf keeps only its latest return, so a rerun replaces it.
func earlierIndex(s State, n int) wire.SubtreeIndex {
	var idx wire.SubtreeIndex
	waves := slices.Clone(s.Waves)
	slices.SortFunc(waves, func(a, b WaveState) int { return cmp.Compare(a.N, b.N) })
	for _, w := range waves {
		if w.N >= n {
			continue
		}
		for _, l := range w.Leaves {
			idx = idx.Merge(l.SubtreeIndex)
		}
	}
	return idx
}

// decideWave plans wave w's leaves, moves them into lanes and takes the resume decision over their owned files.
func decideWave(r *runner, w plans.Wave) ([]Spec, []string, DecideResult, error) {
	specs, manual := r.specs(w)
	if r.o.Lanes && !r.o.DryRun && !r.o.Status && len(specs) > 0 {
		stack := map[string][]string{}
		for id, wt := range r.waits(w) {
			stack[id] = wt.earlier // ticked entries carry a suffix and match no lane
		}
		if err := r.lanes.place(specs, r.o.Dir, r.slug, stack, r.o.Err); err != nil {
			return nil, nil, DecideResult{}, err
		}
	}
	ids := make([]string, len(specs))
	for i, s := range specs {
		ids[i] = s.ID
	}
	decision, err := Decide(r.state, w.Number, ids, r.fingerprint)
	return specs, manual, decision, err
}

func (r *runner) planWave(w plans.Wave) ([]Spec, WaveState, []Spec, bool, error) {
	specs, manual, decision, err := decideWave(r, w)
	if err != nil {
		return nil, WaveState{}, nil, false, err
	}
	if decision.Wave == DecideSkip {
		return nil, WaveState{}, nil, true, nil
	}
	ws, _ := r.state.Wave(w.Number)
	ws.N, ws.Status, ws.Manual = w.Number, WaveStateRunning, manual
	ws.Reason, ws.Outside, ws.Unattributed, ws.Gates, ws.Verifier, ws.Violations = "", nil, nil, nil, nil, nil
	ws.Fallback = nil
	ws.NoVerify = nil
	var launch []Spec
	for i, d := range r.staleKeeps(w, decision.Leaves) {
		if specs[i].Verify == "" {
			ws.NoVerify = append(ws.NoVerify, specs[i].ID)
		}
		if d.Action == DecideKeep {
			continue
		}
		if specs[i].Profile == "" && len(r.o.Profiles) > 0 {
			specs[i].Profile = r.o.Profiles[i%len(r.o.Profiles)] // by plan position: a resume keeps each leaf's profile
		}
		launch = append(launch, specs[i])
		ws = ws.WithLeaf(LeafState{ID: specs[i].ID, Agent: specs[i].Agent, Profile: specs[i].Profile,
			Owns: specs[i].Owns, Status: WaveStateRunning})
	}
	if err = r.snapshotDirty(len(launch) > 0, ws); err != nil {
		return nil, WaveState{}, nil, false, err
	}
	return specs, ws, launch, false, nil
}

// snapshotDirty adds the files dirty before a launch to the snapshot, so a leaf answers only for its own run's writes.
func (r *runner) snapshotDirty(launching bool, ws WaveState) error {
	if !launching || r.o.Lanes { // a lane starts clean: the live checkout's dirt is not its leaf's to answer for
		return r.save(ws)
	}
	_, dirty, err := StateGitHead(r.o.Dir)
	if err != nil {
		return err
	}
	now, err := FingerprintAll(FingerprintGit(r.o.Dir), dirty)
	if err != nil {
		return err
	}
	merged := maps.Clone(r.state.Dirty)
	if merged == nil {
		merged = map[string]string{}
	}
	maps.Copy(merged, now)
	r.state.Dirty = merged
	return r.save(ws)
}

// staleKeeps relaunches a kept leaf whose blocker launches in this run, transitively, so it reruns on new work.
func (r *runner) staleKeeps(w plans.Wave, leaves []DecideLeaf) []DecideLeaf {
	if r.launched == nil {
		r.launched = map[string]bool{}
	}
	blockedBy := map[string][]string{}
	for _, t := range w.Tasks {
		for _, b := range t.BlockedBy {
			blockedBy[specID(t.ID)] = append(blockedBy[specID(t.ID)], specID(b))
		}
	}
	out := slices.Clone(leaves)
	for _, d := range out { // seeded first: a dependent may precede its blocker in the wave
		if d.Action != DecideKeep {
			r.launched[d.ID] = true
		}
	}
	for changed := true; changed; {
		changed = false
		for i, d := range out {
			if d.Action != DecideKeep {
				continue
			}
			if j := slices.IndexFunc(blockedBy[d.ID], func(id string) bool { return r.launched[id] }); j >= 0 {
				out[i] = DecideLeaf{ID: d.ID, Action: DecideRelaunch, Why: "blocker relaunched: " + blockedBy[d.ID][j]}
				r.launched[d.ID], changed = true, true
			}
		}
	}
	return out
}

func (r *runner) rerun(n int) string {
	args := []string{"claude-code", "agents", "dispatch", "--waves", r.o.Plan, "--wave", strconv.Itoa(n)}
	for _, pair := range [][2]string{{"--gate", r.o.Gate}, {"--provider", r.o.Provider}, {"--profiles", strings.Join(r.o.Profiles, ",")}} {
		if pair[1] != "" {
			args = append(args, pair[:]...)
		}
	}
	args = append(args, r.o.Route...)
	for i, arg := range args {
		args[i] = "'" + strings.ReplaceAll(arg, "'", "'\"'\"'") + "'"
	}
	return strings.Join(args, " ")
}
