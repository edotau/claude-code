package bench

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// abOptions is an interleaved run: A is the parent worktree, B the fix; rounds alternate A, B, A, B, ...
type abOptions struct {
	A, B   string // worktree dirs, both clean and at different commits
	Pkg    string // package dir relative to a worktree, e.g. internal/hooks/safety
	Bench  string // -bench regexp; "" is "."
	Rounds int    // A/B pairs; at least 1
	Count  int    // samples per benchmark per round; at least 1
	Work   string // dir for the round files and the merged before.txt and after.txt; "" makes a temp dir
}

// abResult names both commits, the merged run files, and the verdict decided on them.
type abResult struct {
	CommitA, CommitB string
	Before, After    string
	Decision         decision
}

// abSeam is what an interleaved run touches outside the process; tests stub it.
type abSeam struct {
	commit func(dir string) (string, error)
	dirty  func(dir string) (bool, error)
	bench  func(ctx context.Context, dir string, o abOptions, out string) error
	decide func(before, after string) (decision, error)
}

var abBusy sync.Mutex // one benchmark process at a time in this process

// interleave runs the A/B benchmarks one process at a time, merges each side's rounds, and decides.
func interleave(ctx context.Context, o abOptions, s abSeam, log io.Writer) (abResult, error) {
	if !abBusy.TryLock() {
		return abResult{}, errors.New("interleave: another interleaved run is active")
	}
	defer abBusy.Unlock()
	o, err := o.normalized()
	if err != nil {
		return abResult{}, err
	}
	res, err := preflight(o, s)
	if err != nil {
		return res, err
	}
	fmt.Fprintf(log, "interleave: A %s (%s) vs B %s (%s), %d rounds x count %d\n",
		res.CommitA, o.A, res.CommitB, o.B, o.Rounds, o.Count)
	as, bs, err := runRounds(ctx, o, s, res, log)
	if err != nil {
		return res, err
	}
	res.Before, res.After = filepath.Join(o.Work, "before.txt"), filepath.Join(o.Work, "after.txt")
	if err := errors.Join(mergeRuns(res.Before, as), mergeRuns(res.After, bs)); err != nil {
		return res, err
	}
	res.Decision, err = s.decide(res.Before, res.After)
	return res, err
}

// normalized resolves the worktree dirs (the repo top is symlink-resolved) and defaults the rest.
func (o abOptions) normalized() (abOptions, error) {
	if o.Pkg == "" || filepath.IsAbs(o.Pkg) || o.Rounds < 1 || o.Count < 1 {
		return o, errors.New("interleave: need a relative Pkg, Rounds >= 1 and Count >= 1")
	}
	for _, dir := range []*string{&o.A, &o.B} {
		abs, err := canonicalWorktree(*dir)
		if err != nil {
			return o, err
		}
		*dir = abs
	}
	if o.A == o.B {
		return o, errors.New("interleave: A and B are the same worktree")
	}
	if o.Bench == "" {
		o.Bench = "."
	}
	var err error
	o.Work, err = ensureWorkDir(o.Work)
	return o, err
}

func ensureWorkDir(work string) (string, error) {
	if work == "" {
		w, err := os.MkdirTemp("", "bench-ab-")
		if err != nil {
			return "", err
		}
		work = w
	}
	work, err := filepath.Abs(work) // children run in other dirs, so a relative Work would split
	if err != nil {
		return "", err
	}
	return work, os.MkdirAll(work, 0o755)
}

func canonicalWorktree(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err == nil {
		abs, err = filepath.EvalSymlinks(abs)
	}
	if err != nil {
		return "", fmt.Errorf("interleave: worktree: %w", err)
	}
	return abs, nil
}

// preflight refuses a dirty worktree, or two worktrees at one commit, before any benchmark starts.
func preflight(o abOptions, s abSeam) (abResult, error) {
	var res abResult
	for i, d := range []string{o.A, o.B} {
		dirty, err := s.dirty(d)
		if err != nil {
			return res, fmt.Errorf("interleave: %s: %w", d, err)
		}
		if dirty {
			return res, fmt.Errorf("interleave: worktree %s is dirty; commit the fix first", d)
		}
		sha, err := s.commit(d)
		if err != nil {
			return res, fmt.Errorf("interleave: %s: %w", d, err)
		}
		if i == 0 {
			res.CommitA = sha
		} else {
			res.CommitB = sha
		}
	}
	if res.CommitA == res.CommitB {
		return res, fmt.Errorf("interleave: A and B are both at %s; nothing to compare", res.CommitA)
	}
	return res, nil
}

type abSide struct {
	name, dir, sha string
	files          *[]string
}

// runRounds runs ABBA order, one at a time, so linear drift hits both sides alike; returns each side's files.
func runRounds(ctx context.Context, o abOptions, s abSeam, res abResult, log io.Writer) (as, bs []string, err error) {
	rdir, err := os.MkdirTemp(o.Work, "rounds-") // private per run, so concurrent runs cannot share files
	if err != nil {
		return nil, nil, err
	}
	a, b := abSide{"a", o.A, res.CommitA, &as}, abSide{"b", o.B, res.CommitB, &bs}
	for r := 1; r <= o.Rounds; r++ {
		order := []abSide{a, b}
		if r%2 == 0 {
			order = []abSide{b, a}
		}
		for _, side := range order {
			out := filepath.Join(rdir, fmt.Sprintf("%s-%d.txt", side.name, r))
			fmt.Fprintf(log, "interleave: round %d/%d %s %s\n", r, o.Rounds, strings.ToUpper(side.name), side.sha)
			if err := s.bench(ctx, side.dir, o, out); err != nil {
				return nil, nil, err
			}
			if err := checkRound(out, side.sha); err != nil {
				return nil, nil, err
			}
			if dirty, err := s.dirty(side.dir); err != nil || dirty {
				return nil, nil, fmt.Errorf("interleave: worktree %s changed during its round (err %v)", side.dir, err)
			}
			*side.files = append(*side.files, out)
		}
	}
	return as, bs, nil
}

// checkRound confirms a round came from the expected clean commit on a quiet machine; noise aborts at once.
func checkRound(file, sha string) error {
	b, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	text := string(b)
	if !strings.Contains(text, "\n# commit: "+sha+"\n") && !strings.HasPrefix(text, "# commit: "+sha+"\n") {
		return fmt.Errorf("interleave: %s is not a run of commit %s", file, sha)
	}
	if strings.Contains(text, "\n# dirty: true\n") {
		return fmt.Errorf("interleave: %s ran on a dirty tree", file)
	}
	if loadNoisy(text) {
		return fmt.Errorf("interleave: load rose above half the CPUs during %s; re-run on a quiet machine", file)
	}
	return nil
}

// mergeRuns writes dst: the first round whole, then every later round's samples and load lines.
func mergeRuns(dst string, files []string) error {
	var sb strings.Builder
	var first string
	for i, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		if i == 0 {
			first = string(b)
			sb.WriteString(strings.TrimSuffix(first, "\n"))
			sb.WriteByte('\n')
			continue
		}
		if !sameEpochs(first, string(b)) {
			return fmt.Errorf("interleave: benchmark epochs changed between rounds (%s)", f)
		}
		for line := range strings.SplitSeq(string(b), "\n") {
			if strings.HasPrefix(line, "Benchmark") || headerNum().MatchString(line) {
				sb.WriteString(line)
				sb.WriteByte('\n')
			}
		}
	}
	return paths.AtomicWriteNoSync(dst, []byte(sb.String()), 0o644)
}

// execBench runs `review bench --out` of this binary in dir, so one side's run is its own process.
func execBench(ctx context.Context, dir string, o abOptions, out string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "review", "bench", "--path", o.Pkg, "--count", strconv.Itoa(o.Count),
		"--bench", o.Bench, "--out", out)
	cmd.Dir = dir
	ownGroup(cmd)
	cmd.WaitDelay = waitDelay
	var errb bytes.Buffer
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("interleave: review bench in %s: %w\n%s", dir, err, errb.String())
	}
	return nil
}

// gitSeam is the real seam: git for commit and dirtiness, `review bench` for rounds, decideFiles for the verdict.
func gitSeam() abSeam {
	return abSeam{
		commit: func(dir string) (string, error) { return proc.GitInheritTimeout(dir, "rev-parse", "--short", "HEAD") },
		dirty: func(dir string) (bool, error) {
			out, err := proc.GitInheritTimeout(dir, "status", "--porcelain")
			return out != "", err
		},
		bench: execBench, decide: decideFiles,
	}
}

// Confirmation is one package's interleaved A/B of its regressed benchmarks, stored in the result as "confirm".
type Confirmation struct {
	Base  string   `json:"base"`
	Asked []string `json:"asked"`          // the regressed benchmarks the A/B re-ran
	Load  float64  `json:"load"`           // one-minute load average right after the A/B
	Rows  []string `json:"rows,omitempty"` // the A/B's regressions that count
	Note  string   `json:"note,omitempty"` // why the A/B proved nothing
}

var shaRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[0-9a-f]{7,40}$`) })

// ConfirmRegressions A/B-runs regressed benchmarks, baseline vs result commit; a failed A/B leaves a Note.
func ConfirmRegressions(top, result string, regressed map[string][]string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	raw, err := os.ReadFile(result)
	var doc map[string]json.RawMessage
	var pkgs []map[string]json.RawMessage
	if err != nil || len(regressed) == 0 {
		return err
	}
	if err := errors.Join(json.Unmarshal(raw, &doc), json.Unmarshal(doc["packages"], &pkgs)); err != nil {
		return err
	}
	var sha string
	_ = json.Unmarshal(doc["commit"], &sha)
	var errs []error
	for _, p := range pkgs {
		var pkg string
		var hb struct{ Commit string }
		_ = json.Unmarshal(p["pkg"], &pkg)
		_ = json.Unmarshal(p["hook_baseline"], &hb)
		if len(regressed[pkg]) == 0 {
			continue
		}
		c, err := confirmPackage(ctx, top, result, hb.Commit, sha, pkg, regressed[pkg])
		if err != nil {
			c.Note = err.Error()
			errs = append(errs, fmt.Errorf("%s: %w", pkg, err))
		}
		p["confirm"], _ = json.Marshal(c)
	}
	doc["packages"], _ = json.Marshal(pkgs)
	return errors.Join(append(errs, paths.WriteJSON(result, doc))...)
}

// confirmPackage runs the A/B in detached worktrees under result's .wt. prefix, which the worker's cleanup also sweeps.
func confirmPackage(ctx context.Context, top, result, base, sha, pkg string, names []string) (Confirmation, error) {
	c := Confirmation{Base: base, Asked: names}
	if !shaRe().MatchString(base) {
		return c, errors.New("no baseline commit to compare against")
	}
	root, err := os.MkdirTemp(filepath.Dir(result), filepath.Base(result)+".wt.")
	if err != nil {
		return c, err
	}
	defer dropTrees(top, root)
	a, b := filepath.Join(root, "a"), filepath.Join(root, "b")
	for _, w := range [][2]string{{a, base}, {b, sha}} {
		if _, err := proc.GitInheritTimeout(top, "worktree", "add", "-q", "--detach", w[0], w[1]); err != nil {
			return c, err
		}
	}
	res, err := interleave(ctx, abOptions{A: a, B: b, Pkg: pkg, Bench: benchRegexp(names), Rounds: abRounds, Count: abCount,
		Work: filepath.Join(root, "ab")}, gitSeam(), io.Discard)
	_, c.Load, _ = proc.QuietMachine(ctx, 0)
	if err != nil {
		return c, err
	}
	if res.Decision.NoComparison {
		c.Note = res.Decision.Rule
		return c, nil
	}
	c.Rows = slices.DeleteFunc(slices.Clone(res.Decision.Rows), func(r string) bool { return !strings.HasPrefix(r, "regressed: ") })
	return c, nil
}

func dropTrees(top, root string) {
	for _, d := range []string{"a", "b"} {
		_, _ = proc.GitInheritTimeout(top, "worktree", "remove", "--force", filepath.Join(root, d))
	}
	_ = os.RemoveAll(root)
	_, _ = proc.GitInheritTimeout(top, "worktree", "prune")
}

// benchRegexp matches the top-level benchmarks of names; a sub-benchmark's parent re-runs whole.
func benchRegexp(names []string) string {
	var tops []string
	for _, n := range names {
		top, _, _ := strings.Cut(n, "/")
		top = regexp.QuoteMeta("Benchmark" + strings.TrimPrefix(top, "Benchmark"))
		if !slices.Contains(tops, top) {
			tops = append(tops, top)
		}
	}
	return "^(" + strings.Join(tops, "|") + ")$"
}

// Verdict keeps parts for a benchmark the A/B did not re-run or regressed too; else an inconclusive line, not filed.
func (c *Confirmation) Verdict(name string, parts []string) []string {
	if c == nil || !slices.Contains(c.Asked, name) {
		return parts
	}
	want := "regressed: " + strings.TrimPrefix(name, "Benchmark")
	for _, r := range c.Rows {
		if rest, ok := strings.CutPrefix(r, want); ok && (rest == "" || strings.ContainsRune("-/ ", rune(rest[0]))) {
			return append(parts, fmt.Sprintf("confirmed by interleaved re-run (load %.1f): %s", c.Load, r))
		}
	}
	return []string{"inconclusive (not confirmed by interleaved re-run: " + cmp.Or(c.Note, "no regression in the A/B") + ")"}
}

// cmdAB is one interleaved timing of two binaries on the same args and stdin; times are wall ms.
type cmdAB struct {
	Old, New       string
	Rounds         int
	OldP50, OldP95 float64
	NewP50, NewP95 float64
	Same           bool    // stdout bytes and exit code matched in every round
	Load           float64 // 1-minute load average when the run ended
}

// runCmdAB runs old then new each round, so machine load falls on both sides alike.
func runCmdAB(ctx context.Context, bins [2]string, args []string, stdin []byte, rounds int) (cmdAB, error) {
	res := cmdAB{Old: bins[0], New: bins[1], Rounds: rounds, Same: true}
	var ms [2][]float64
	for range rounds {
		var outs [2]string
		for i, bin := range bins {
			cmd := exec.CommandContext(ctx, bin, args...)
			cmd.Stdin = bytes.NewReader(stdin)
			start := time.Now()
			out, err := cmd.Output()
			ms[i] = append(ms[i], float64(time.Since(start).Microseconds())/1000)
			if _, exited := errors.AsType[*exec.ExitError](err); err != nil && !exited {
				return res, fmt.Errorf("%s: %w", bin, err)
			}
			outs[i] = strconv.Itoa(cmd.ProcessState.ExitCode()) + "\x00" + string(out)
		}
		res.Same = res.Same && outs[0] == outs[1]
	}
	res.OldP50, res.OldP95 = quantiles(ms[0])
	res.NewP50, res.NewP95 = quantiles(ms[1])
	res.Load = loadAverage()
	return res, nil
}

// quantiles is the median and the 95th percentile of v, as the hook telemetry report takes them.
func quantiles(v []float64) (p50, p95 float64) {
	slices.Sort(v)
	return v[len(v)/2], v[len(v)-1-len(v)/20]
}

// abFlags declares the command A/B mode's flags.
func abFlags(fs *flag.FlagSet, o *options) {
	fs.StringVar(&o.ab, "ab", "", "OLD,NEW: time two binaries on the args after --, interleaved, --count rounds")
	fs.StringVar(&o.stdin, "stdin", "", "with --ab: file fed to both binaries on stdin")
}

// runAB is `review bench --ab OLD,NEW [--stdin FILE] -- <args>`: 1 when the two outputs ever differ.
func runAB(o options, stdout, stderr io.Writer) int {
	old, next, ok := strings.Cut(o.ab, ",")
	if !ok || old == "" || next == "" {
		fmt.Fprintln(stderr, "review bench: --ab takes OLD,NEW: two binaries to run on the same arguments")
		return 2
	}
	var stdin []byte
	if o.stdin != "" {
		var err error
		if stdin, err = os.ReadFile(o.stdin); err != nil {
			fmt.Fprintln(stderr, "review bench:", err)
			return 1
		}
	}
	res, err := runCmdAB(context.Background(), [2]string{old, next}, o.args, stdin, o.count)
	if err != nil {
		fmt.Fprintln(stderr, "review bench:", err)
		return 1
	}
	if o.json {
		_ = json.NewEncoder(stdout).Encode(res)
	} else {
		same := map[bool]string{true: "identical", false: "DIFFERS"}[res.Same]
		fmt.Fprintf(stdout, "old  p50 %.1f ms  p95 %.1f ms  %s\nnew  p50 %.1f ms  p95 %.1f ms  %s\nrounds %d  load %.1f  output %s\n",
			res.OldP50, res.OldP95, res.Old, res.NewP50, res.NewP95, res.New, res.Rounds, res.Load, same)
	}
	if !res.Same {
		return 1
	}
	return 0
}
