package bench

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path"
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

// loopOpts are the improvement-loop modes of `review bench`: --queue, --decide and --record.
type loopOpts struct {
	queue, decide, record, status     bool
	verdicts, loop                    bool
	audit                             string
	maxItems                          int
	pending                           bool
	lane                              string
	benchmark, epoch, kind            string
	oldEpoch, productionPath, subject string
	top                               int
	before, after                     string
	pkg, what, verdict                string
	agent, model, sha                 string
	dispatch                          string
	tokensIn, tokensOut               int
	tokensCache, attempts             int
	durationS, savingMSDay            float64
}

// reads reports a mode runLoop serves: the queue, a record, the verdicts, the status or audit mode.
func (l loopOpts) reads() bool {
	return l.queue || l.record || l.verdicts || l.status || l.audit != ""
}

// statusMixed reports --status or --audit combined with another mode or an output file.
func (l loopOpts) statusMixed(out string) bool {
	other := l.queue || l.decide || l.record || l.verdicts || out != ""
	return l.status && (other || l.audit != "") || l.audit != "" && (other || l.status)
}

func loopFlags(fs *flag.FlagSet, l *loopOpts) {
	fs.BoolFunc("pending", "list pending lane baselines; optionally filter with --lane and --pkg", func(value string) error {
		var err error
		l.pending, err = strconv.ParseBool(value)
		l.record = l.record || l.pending // Route pending through the existing loop entry point.
		return err
	})
	fs.BoolFunc("loop", "run the fix loop over the queue's top items", func(value string) error {
		var err error
		l.loop, err = strconv.ParseBool(value)
		l.record = l.record || l.loop // Route the loop through the existing loop entry point.
		return err
	})
	fs.IntVar(&l.maxItems, "max", 3, "with --loop: most queue items to try")
	fs.StringVar(&l.lane, "lane", "", "lane slug required for a kept --after")
	fs.BoolVar(&l.verdicts, "verdicts", false, "report benchmark verdicts from history; never delete")
	fs.StringVar(&l.benchmark, "benchmark", "", "exact benchmark name for a scorecard row")
	fs.StringVar(&l.epoch, "epoch", "", "benchmark file SHA-256 for --benchmark")
	fs.StringVar(&l.oldEpoch, "old-epoch", "", "previous file SHA-256 for bench-change")
	fs.StringVar(&l.productionPath, "production-path", "", "record observed production path: on|off")
	fs.StringVar(&l.subject, "subject", "", "record observed subject state: present|gone")
	fs.BoolVar(&l.queue, "queue", false, "rank the next fix candidates from the queue, results and seeds")
	fs.BoolVar(&l.status, "status", false, "show today's budget, automatic lanes, queue and loop")
	fs.StringVar(&l.audit, "audit", "", "performance audit mode: on|auto|off|status")
	fs.StringVar(&reservedSHA, "reserved", "", "internal: the commit whose loop slot the post-commit worker reserved")
	fs.BoolVar(&l.decide, "decide", false, "--before vs --after: KEEP 0, REVERT 1, no overlap 3")
	fs.BoolFunc("record", "add a scorecard row; a kept --after waits for its lane to merge", func(value string) error {
		record, err := strconv.ParseBool(value)
		l.record = record || l.pending
		return err
	})
	fs.StringVar(&l.kind, "kind", "", "with --queue: only items of this kind, fix|weak|benchmark")
	fs.IntVar(&l.top, "top", 5, "queue items to print")
	fs.StringVar(&l.before, "before", "", "benchmark file before the fix")
	fs.StringVar(&l.after, "after", "", "benchmark file after the fix")
	fs.StringVar(&l.pkg, "pkg", "", "package dir; filters --queue, --loop, --pending")
	fs.StringVar(&l.what, "what", "", "the candidate the fix addressed")
	fs.StringVar(&l.verdict, "verdict", "", "kept|reverted|bench-change")
	fs.StringVar(&l.agent, "agent", "", "fix leaf agent")
	fs.StringVar(&l.model, "model", "", "fix leaf model")
	fs.StringVar(&l.sha, "sha", "", "commit of the fix; default HEAD")
	fs.StringVar(&l.dispatch, "dispatch", "", "fill tokens, duration, model from a dispatch id")
	fs.IntVar(&l.tokensIn, "tokens-in", 0, "fix leaf input tokens")
	fs.IntVar(&l.tokensOut, "tokens-out", 0, "fix leaf output tokens")
	fs.IntVar(&l.tokensCache, "tokens-cache", 0, "fix leaf cache tokens")
	fs.IntVar(&l.attempts, "attempts", 1, "fix attempts")
	fs.Float64Var(&l.durationS, "duration-s", 0, "fix leaf duration in seconds")
	fs.Float64Var(&l.savingMSDay, "saving-ms-day", 0, "measured saving, ms per day")
}

func runLoop(o options, stdout, stderr io.Writer) int {
	l := o.loop
	var err error
	switch {
	case l.audit != "":
		err = runAudit(l.audit, o.json, stdout)
	case l.status:
		err = runStatus(o.json, stdout)
	case l.loop:
		return runDriver(l, stdout, stderr)
	case l.pending:
		err = runPending(l, o.json, stdout)
	case l.verdicts:
		err = runVerdicts(l, o.json, stdout)
	case l.queue:
		err = runQueue(l, o.json, stdout)
	case l.decide:
		return runDecide(l, stdout, stderr)
	default:
		err = recordRow(l)
	}
	if err != nil {
		fmt.Fprintln(stderr, "review bench:", err)
		return 1
	}
	return 0
}

// Item is one queue entry; a weak item (a noisy or slow benchmark) ranks just above its package's fix candidates.
type Item struct {
	Kind        string  `json:"kind"`
	Pkg         string  `json:"pkg"`
	What        string  `json:"what"`
	CallsPerDay float64 `json:"calls_per_day"`
	EstSavingMS float64 `json:"est_saving_ms"`
	Source      string  `json:"source"`
}

func (i Item) score() float64 { return i.CallsPerDay * i.EstSavingMS }

type queueLine struct {
	Source   string  `json:"source"`
	Module   string  `json:"module"`
	Pkg      string  `json:"pkg"`
	BeforeMS float64 `json:"before_ms"`
	AfterMS  float64 `json:"after_ms"`
}

// scorecardRow is one scorecard line.
type scorecardRow struct {
	At          time.Time `json:"at"`
	Pkg         string    `json:"pkg"`
	What        string    `json:"what"`
	Verdict     string    `json:"verdict"`
	Agent       string    `json:"agent"`
	Model       string    `json:"model"`
	TokensIn    int       `json:"tokens_in"`
	TokensOut   int       `json:"tokens_out"`
	TokensCache int       `json:"tokens_cache,omitempty"`
	DurationS   float64   `json:"duration_s"`
	Attempts    int       `json:"attempts"`
	SavingMSDay float64   `json:"saving_ms_day"`
	Sha         string    `json:"sha,omitempty"`
	Benchmark   string    `json:"benchmark,omitempty"`
	Epoch       string    `json:"epoch,omitempty"`
	OldEpoch    string    `json:"old_epoch,omitempty"`
}

func benchRoot() string { return filepath.Join(paths.StateDir(), "bench") }

func PkgDirName(pkg string) string {
	if filepath.Clean(pkg) == "." {
		return "root"
	}
	return strings.ReplaceAll(strings.TrimPrefix(pkg, "internal/"), "/", "-")
}

// AdoptBaseline returns pkg's baseline dir name; a package moved in git history inherits its old dir by rename.
func AdoptBaseline(top, pkg string) string {
	name := PkgDirName(pkg)
	dst := filepath.Join(benchRoot(), name)
	if ents, err := os.ReadDir(dst); err != nil && !errors.Is(err, os.ErrNotExist) || len(ents) > 0 {
		return name // a populated baseline stands; an old one is never merged into it or deleted
	}
	for _, old := range movedFrom(top, pkg) {
		src := filepath.Join(benchRoot(), PkgDirName(old))
		if _, err := os.Stat(src); err == nil && os.Rename(src, dst) == nil {
			fmt.Fprintf(os.Stderr, "bench: adopted baseline %s -> %s\n", filepath.Base(src), name)
			break
		}
	}
	return name
}

// movedFrom lists pkg's former dirs (git --follow over up to 4 files, most files first) that hold no Go now.
func movedFrom(top, pkg string) []string {
	out, err := proc.GitInheritTimeout(top, "ls-tree", "--name-only", "HEAD", filepath.ToSlash(pkg)+"/")
	if err != nil {
		return nil
	}
	votes := map[string]int{}
	var order []string
	files := slices.DeleteFunc(strings.Fields(out), func(f string) bool {
		return !strings.HasSuffix(f, ".go") || strings.HasSuffix(f, "_test.go")
	})
	for _, f := range files[:min(len(files), 4)] {
		for _, d := range fileDirs(top, f, filepath.ToSlash(pkg)) {
			if votes[d]++; votes[d] == 1 {
				order = append(order, d)
			}
		}
	}
	slices.SortStableFunc(order, func(a, b string) int { return votes[b] - votes[a] })
	return slices.DeleteFunc(order, func(d string) bool {
		left, _ := filepath.Glob(filepath.Join(top, filepath.FromSlash(d), "*.go"))
		return len(left) > 0 || d == "."
	})
}

// fileDirs are the distinct dirs other than pkg that file f lived in, per git's rename-following history.
func fileDirs(top, f, pkg string) []string {
	hist, err := proc.GitInheritTimeout(top, "log", "--follow", "--name-only", "--format=", "--", f)
	if err != nil {
		return nil
	}
	var dirs []string
	for p := range strings.FieldsSeq(hist) {
		if d := path.Dir(p); d != pkg && !slices.Contains(dirs, d) {
			dirs = append(dirs, d)
		}
	}
	return dirs
}

const seedCandidates = `{"pkg":"cmd/claude-code","what":"hook process init: lazy sqlexec, anthropic, jsonschema, models, providers","calls_per_day":13000,"est_saving_ms":0.4,"source":"baseline"}
{"pkg":"internal/hooks/safety","what":"settings/policy cold parse: sized read, one decode","calls_per_day":12800,"est_saving_ms":0.15,"source":"baseline"}
{"pkg":"internal/hooks/safety","what":"PermissionGate foldedGlobs/anchorGlob memo per policy load","calls_per_day":3000,"est_saving_ms":0.15,"source":"baseline"}
{"pkg":"internal/routing/providers","what":"registry JSON decoded three times: decode once, derive both orders","calls_per_day":2000,"est_saving_ms":0.05,"source":"baseline"}
{"pkg":"internal/hooks","what":"dispatch-effort not profiled: profile, then fix the top frame","calls_per_day":500,"est_saving_ms":2.5,"source":"baseline"}
`

func seedFile(file string) error {
	if _, err := os.Stat(file); err == nil {
		return nil
	}
	return paths.AppendLine(file, []byte(seedCandidates))
}

// readJSONL skips undecodable lines; a missing file is empty.
func readJSONL[T any](file string) ([]T, error) {
	f, err := os.Open(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []T
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var v T
		if json.Unmarshal(sc.Bytes(), &v) == nil {
			out = append(out, v)
		}
	}
	if err := sc.Err(); err != nil {
		return out, fmt.Errorf("read %s: %w", file, err)
	}
	return out, nil
}

var procSuffix = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`-\d+$`) })

// collect gathers every candidate from the queue, post-commit results and seeds.
func collect(root string) ([]Item, error) {
	cand := filepath.Join(root, "candidates.jsonl")
	if err := seedFile(cand); err != nil {
		return nil, err
	}
	items, err := readJSONL[Item](cand)
	if err != nil {
		return nil, err
	}
	items = slices.DeleteFunc(items, func(it Item) bool { return it.Pkg == "" || it.What == "" })
	for i := range items {
		items[i].Kind = "fix"
	}
	queue, err := readJSONL[queueLine](filepath.Join(root, "queue.jsonl"))
	if err != nil {
		return nil, err
	}
	for _, q := range queue {
		items = append(items, Item{Kind: "fix", Pkg: q.Pkg, What: q.Module + " p95 rose",
			CallsPerDay: 1, EstSavingMS: q.AfterMS - q.BeforeMS, Source: "queue:" + q.Source})
	}
	perDay, err := callsPerDay(cand)
	if err != nil {
		return nil, err
	}
	return append(items, reportItems(root, perDay)...), nil
}

// reportItems are the post-commit runs' items; a fix takes its package's calls/day, as history items do.
func reportItems(root string, perDay map[string]float64) []Item {
	var out []Item
	files, _ := filepath.Glob(filepath.Join(root, "post-commit", "*.json"))
	for _, f := range files {
		var rep Report
		if strings.HasSuffix(f, ".in.json") {
			continue
		} else if b, err := os.ReadFile(f); err != nil || json.Unmarshal(b, &rep) != nil {
			continue
		}
		for _, it := range fromReport(rep, filepath.Base(f)) {
			if it.Kind == "fix" {
				it.CallsPerDay = cmp.Or(perDay[it.Pkg], 1)
			}
			out = append(out, it)
		}
	}
	return out
}

func fromReport(rep Report, src string) []Item {
	var out []Item
	for _, p := range rep.Packages {
		for _, s := range p.Benchmarks {
			name := procSuffix().ReplaceAllString(s.Name, "")
			var weak []string
			for _, fl := range s.Flags {
				if fl == "noisy" || fl == "slow" {
					weak = append(weak, fl)
				}
			}
			if len(weak) > 0 {
				out = append(out, Item{Kind: "weak", Pkg: p.Pkg, What: weakWhat(name, weak), Source: src})
			}
			// Same guard as the history candidates: a noisy, empty or load-held run queues no fix.
			if !usable(observation{Score: &s}) || !isQuiet(s) {
				continue
			}
			if it, ok := regression(Item{Pkg: p.Pkg, Source: src}, name, s); ok {
				out = append(out, it)
			}
		}
	}
	return out
}

const revertedHold = 7 * 24 * time.Hour

func closeKey(pkg, what string) string {
	head, _, _ := strings.Cut(what, ":")
	return pkg + "\x00" + strings.ToLower(strings.TrimSpace(head))
}

// closedUntil maps pkg+what head to when its row stops closing it (zero time = for good).
func closedUntil(rows []scorecardRow) map[string]time.Time {
	closed := map[string]time.Time{}
	for _, r := range rows {
		k := closeKey(r.Pkg, r.What)
		switch r.Verdict {
		case "kept":
			closed[k] = time.Time{}
		case "reverted":
			if until, ok := closed[k]; !ok || (!until.IsZero() && r.At.Add(revertedHold).After(until)) {
				closed[k] = r.At.Add(revertedHold)
			}
		}
	}
	return closed
}

// weakWhat names a weak benchmark once with all its flags, so noisy and slow are one item.
func weakWhat(name string, flags []string) string {
	return name + " is " + strings.Join(slices.Compact(slices.Sorted(slices.Values(flags))), ", ")
}

// mergeWeak unions two weak items' flags for one benchmark, keeping the later item's source.
func mergeWeak(a, b Item) Item {
	name, fa, _ := strings.Cut(a.What, " is ")
	_, fb, _ := strings.Cut(b.What, " is ")
	b.What = weakWhat(name, slices.Concat(strings.Split(fa, ", "), strings.Split(fb, ", ")))
	return b
}

// itemKey dedupes a weak item or one naming a benchmark by kind, package and benchmark, any other by package and text.
func itemKey(it Item) string {
	name, _, _ := strings.Cut(it.What, " ")
	if it.Kind == "weak" || strings.HasPrefix(name, "Benchmark") {
		return it.Kind + "\x00" + it.Pkg + "\x00" + name
	}
	return it.Pkg + "\x00" + it.What
}

// rankScore is a fix item's own score; a weak item takes its package's best fix score, 0 with none.
func rankScore(it Item, pkgFix map[string]float64) float64 {
	if it.Kind == "weak" {
		return pkgFix[it.Pkg]
	}
	return it.score()
}

func cmpItems(a, b Item, pkgFix map[string]float64) int {
	if c := cmp.Compare(rankScore(b, pkgFix), rankScore(a, pkgFix)); c != 0 {
		return c
	}
	if wa, wb := a.Kind == "weak", b.Kind == "weak"; wa != wb {
		if wa {
			return -1
		}
		return 1
	}
	return strings.Compare(a.Pkg+a.What, b.Pkg+b.What)
}

// rank drops closed items, merges duplicates, and orders by score; a weak item ranks just above its package's fix.
func rank(items []Item, rows []scorecardRow, now time.Time) []Item {
	closed := closedUntil(rows)
	best := map[string]Item{}
	for _, it := range items {
		if until, ok := closed[closeKey(it.Pkg, it.What)]; ok && (until.IsZero() || now.Before(until)) {
			continue
		}
		k := itemKey(it)
		cur, ok := best[k]
		switch {
		case !ok:
			best[k] = it
		case it.Kind == "weak":
			best[k] = mergeWeak(cur, it)
		case it.score() > cur.score():
			best[k] = it
		}
	}
	out := slices.Collect(maps.Values(best))
	pkgFix := map[string]float64{}
	for _, it := range out {
		if it.Kind == "fix" {
			pkgFix[it.Pkg] = max(pkgFix[it.Pkg], it.score())
		}
	}
	slices.SortFunc(out, func(a, b Item) int { return cmpItems(a, b, pkgFix) })
	return out
}

// filterQueue keeps items of kind and of exactly package dir pkg; an empty value keeps all.
func filterQueue(items []Item, kind, pkg string) []Item {
	if pkg != "" {
		pkg = filepath.ToSlash(filepath.Clean(pkg))
	}
	return slices.DeleteFunc(items, func(it Item) bool {
		return (kind != "" && it.Kind != kind) || (pkg != "" && it.Pkg != pkg)
	})
}

func runQueue(l loopOpts, asJSON bool, w io.Writer) error {
	root := benchRoot()
	items, err := collect(root)
	if err != nil {
		return err
	}
	history, err := candidates(time.Now(), nil)
	if err != nil {
		return err
	}
	rows, err := readJSONL[scorecardRow](filepath.Join(root, "scorecard.jsonl"))
	if err != nil {
		return err
	}
	ranked := filterQueue(rank(append(items, history...), rows, time.Now()), l.kind, l.pkg)
	if l.top > 0 && len(ranked) > l.top {
		ranked = ranked[:l.top]
	}
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(ranked)
	}
	for i, it := range ranked {
		fmt.Fprintf(w, "%d. [%s] %s: %s  (%.0f calls/day x %.2f ms = %.1f s/day; %s)\n", i+1, it.Kind, it.Pkg,
			it.What, it.CallsPerDay, it.EstSavingMS, it.score()/1000, it.Source)
	}
	if len(ranked) == 0 {
		fmt.Fprintln(w, "queue empty")
	}
	return nil
}

// decision is the keep/revert verdict and the benchstat rows that decided it.
type decision struct {
	Keep         bool
	NoComparison bool // inconclusive, so neither KEEP nor REVERT: no benchmark in both runs, or timing only on a noisy run
	Rule         string
	Rows         []string
	Faster       []string // benchmarks whose sec/op win on a quiet run backs a KEEP
}

const exitNoComparison = 3

func isQuiet(s Score) bool {
	return !slices.Contains(s.Flags, "noisy") && !slices.Contains(s.Flags, "load")
}

func quietBoth(before, after []Score) map[string]bool {
	quiet := map[string]bool{}
	for _, s := range before {
		quiet[strings.TrimPrefix(s.Name, "Benchmark")] = isQuiet(s)
	}
	for _, s := range after {
		n := strings.TrimPrefix(s.Name, "Benchmark")
		quiet[n] = quiet[n] && isQuiet(s)
	}
	return quiet
}

// minRegressionPct is the flat regression floor, in percent, used when a benchmark has no CV of its own.
const minRegressionPct = 2.0

// familyAlpha is the one-sided error rate shared by all benchmarks of a run (Bonferroni-split by benchmark count).
const familyAlpha = 0.05

// thresholds is each benchmark's smallest counting change in percent: z times its ns/op CV error, Bonferroni-corrected.
func thresholds(deltas map[string]map[string]Delta, before, after []Score) map[string]float64 {
	z := math.Sqrt2 * math.Erfinv(1-2*familyAlpha/float64(max(len(deltas), 1)))
	cv := func(scores []Score) map[string][2]float64 {
		m := map[string][2]float64{}
		for _, s := range scores {
			m[strings.TrimPrefix(s.Name, "Benchmark")] = [2]float64{s.Metrics["ns/op"].CV, float64(s.Samples)}
		}
		return m
	}
	b, a := cv(before), cv(after)
	out := map[string]float64{}
	for name := range deltas {
		cb, ca := b[strings.TrimPrefix(name, "Benchmark")], a[strings.TrimPrefix(name, "Benchmark")]
		if cb[0] <= 0 || ca[0] <= 0 || cb[1] < 2 || ca[1] < 2 {
			out[name] = minRegressionPct
			continue
		}
		out[name] = z * math.Sqrt(cb[0]*cb[0]/cb[1]+ca[0]*ca[0]/ca[1])
	}
	return out
}

func changePct(d Delta) (float64, bool) {
	old, oldErr := strconv.ParseFloat(d.Old, 64)
	next, newErr := strconv.ParseFloat(d.New, 64)
	if oldErr != nil || newErr != nil ||
		!(old >= 0 && old <= math.MaxFloat64 && next >= 0 && next <= math.MaxFloat64) {
		return 0, false
	}
	if old == 0 {
		if next > 0 {
			return math.Inf(1), true
		}
		return 0, true
	}
	return (next - old) / old * 100, true
}

type benchRow struct {
	unit, text, name string
	pct, thr         float64
	worse            bool
}

// sortRows splits significant deltas into wins, regressions and sec/op moves on noisy runs, which prove nothing.
func sortRows(deltas map[string]map[string]Delta, quiet map[string]bool, thr map[string]float64) (win, loss, noisy []benchRow) {
	for name, units := range deltas {
		for _, u := range []string{"sec/op", "B/op", "allocs/op"} {
			d := units[u]
			pct, ok := changePct(d)
			r := benchRow{u, fmt.Sprintf("%s %s %s -> %s %s (%s)", name, u, d.Old, d.New, d.Change, d.P), name,
				math.Abs(pct), thr[name], pct > 0}
			switch {
			case !d.Significant || !ok || pct == 0:
			case u == "sec/op" && !quiet[name]:
				noisy = append(noisy, r)
			case pct > 0:
				loss = append(loss, r)
			default:
				win = append(win, r)
			}
		}
	}
	return win, loss, noisy
}

// inconclusive is true when noisy timing alone could flip the verdict: a regression it may hide, or the only win.
func inconclusive(win, noisy []benchRow, allQuiet bool) bool {
	if len(win) == 0 {
		return len(noisy) > 0 || !allQuiet
	}
	return slices.ContainsFunc(noisy, func(r benchRow) bool { return r.worse && r.pct >= r.thr })
}

// bestSpeedup is the largest sec/op win, or 0 when a sec/op row regresses by its threshold or more.
func bestSpeedup(win, loss []benchRow) float64 {
	for _, r := range loss {
		if r.unit == "sec/op" && r.pct >= r.thr {
			return 0
		}
	}
	best := 0.0
	for _, r := range win {
		if r.unit == "sec/op" {
			best = max(best, r.pct)
		}
	}
	return best
}

// decide keeps on a significant win with no counting regression; under-threshold ones are minor.
func decide(deltas map[string]map[string]Delta, before, after []Score) decision {
	win, loss, noisy := sortRows(deltas, quietBoth(before, after), thresholds(deltas, before, after))
	speed := bestSpeedup(win, loss)
	counted, outweighed, minor := classifyLoss(loss, speed)
	var wins, noisyRows, faster []string
	for _, r := range win {
		wins = append(wins, "improved: "+r.text)
		if r.unit == "sec/op" {
			faster = append(faster, r.name)
		}
	}
	for _, r := range noisy {
		noisyRows = append(noisyRows, "noisy: "+r.text)
	}
	for _, s := range [][]string{counted, outweighed, minor, wins, noisyRows, faster} {
		slices.Sort(s)
	}
	d := decision{Keep: len(wins) > 0 && len(counted) == 0, Rule: decideRule(len(wins), counted, outweighed, minor, speed),
		Rows: slices.Concat(counted, outweighed, minor, wins, noisyRows), Faster: faster}
	allQuiet := !slices.ContainsFunc(slices.Concat(before, after), func(s Score) bool { return !isQuiet(s) })
	if len(counted) == 0 && inconclusive(win, noisy, allQuiet) {
		d.Keep, d.NoComparison, d.Rule = false, true, "no verdict on a noisy run; rerun on a quiet machine"
	}
	return d
}

// classifyLoss splits regressions into those that count, those a speedup outweighs and minor ones.
func classifyLoss(loss []benchRow, speed float64) (counted, outweighed, minor []string) {
	for _, r := range loss {
		switch {
		case r.pct < r.thr:
			minor = append(minor, "minor: "+r.text)
		case r.unit != "sec/op" && r.pct <= speed:
			outweighed = append(outweighed, "outweighed: "+r.text)
		default:
			counted = append(counted, "regressed: "+r.text)
		}
	}
	return counted, outweighed, minor
}

// decideRule names the rule that decided the verdict.
func decideRule(wins int, counted, outweighed, minor []string, speed float64) string {
	switch {
	case len(counted) > 0:
		return "a significant regression above its benchmark's noise threshold reverts"
	case wins == 0:
		return "no significant improvement"
	case len(outweighed) > 0:
		return fmt.Sprintf("time-weighted: the -%.2f%% sec/op win outweighs smaller B/op and allocs/op regressions", speed)
	case len(minor) > 0:
		return "regressions under their noise threshold are minor and do not count"
	}
	return "significant improvement, no regression"
}

var headerNum = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?m)^# (cpus|load-before|load-after): ([0-9.]+)`)
})

// loadNoisy reports whether a stored run's header shows load above half the CPUs.
func loadNoisy(text string) bool {
	var cpus, load float64
	for _, m := range headerNum().FindAllStringSubmatch(text, -1) {
		v, _ := strconv.ParseFloat(m[2], 64)
		if m[1] == "cpus" {
			cpus = v
		} else {
			load = max(load, v)
		}
	}
	return cpus > 0 && load > cpus/2
}

// benchNames are a run text's benchmark names as benchstat keys them (no "Benchmark" prefix).
func benchNames(text string) map[string]bool {
	names, _ := parseSamples(text)
	out := map[string]bool{}
	for _, n := range names {
		out[strings.TrimPrefix(n, "Benchmark")] = true
	}
	return out
}

// decideFiles decides on benchmarks both runs hold; one-sided ones are listed, and none in common is NoComparison.
func decideFiles(before, after string) (decision, error) {
	bt, err := os.ReadFile(before)
	if err != nil {
		return decision{}, err
	}
	at, err := os.ReadFile(after)
	if err != nil {
		return decision{}, err
	}
	if !sameEpochs(string(bt), string(at)) {
		return decision{NoComparison: true, Rule: "benchmark epochs differ; rebaseline before comparing"}, nil
	}
	miss := missingBench(string(bt), string(at))
	bn, an := benchNames(string(bt)), benchNames(string(at))
	common := false
	for n := range bn {
		common = common || an[n]
	}
	if !common {
		return decision{NoComparison: true, Rule: "no benchmark is in both runs", Rows: miss}, nil
	}
	deltas, err := compare(before, after)
	if err != nil {
		return decision{}, err
	}
	maps.DeleteFunc(deltas, func(n string, _ map[string]Delta) bool { return !bn[n] || !an[n] })
	d := decide(deltas, scoreAll(string(bt), loadNoisy(string(bt))), scoreAll(string(at), loadNoisy(string(at))))
	d.Rows = append(d.Rows, miss...)
	return d, nil
}

func runDecide(l loopOpts, stdout, stderr io.Writer) int {
	if l.before == "" || l.after == "" {
		fmt.Fprintln(stderr, "review bench: --decide needs --before and --after")
		return 2
	}
	d, err := decideFiles(l.before, l.after)
	if err != nil {
		fmt.Fprintln(stderr, "review bench:", err)
		return 1
	}
	verdict, code := "REVERT", 1
	switch {
	case d.NoComparison:
		verdict, code = "NO COMPARISON", exitNoComparison
	case d.Keep:
		verdict, code = "KEEP", 0
	}
	fmt.Fprintln(stdout, verdict)
	if d.Rule != "" {
		fmt.Fprintln(stdout, "  rule: "+d.Rule)
	}
	for _, r := range d.Rows {
		fmt.Fprintln(stdout, "  "+r)
	}
	return code
}

// writeRolling replaces dir/rolling.txt atomically under the package lock.
func writeRolling(dir string, body []byte) error {
	file := filepath.Join(dir, "rolling.txt")
	return paths.WithFileLockWithin(file, rollingLock, func() error {
		return paths.AtomicWrite(file, body, 0o644)
	})
}

// dispatchRecord is the slice of an `agents ask` record a scorecard row needs; internal/agent imports this package.
type dispatchRecord struct {
	Agent      string `json:"agent"`
	Model      string `json:"model"`
	DurationMs int64  `json:"duration_ms"`
	Usage      *struct {
		In         int `json:"input_tokens"`
		CacheWrite int `json:"cache_creation_tokens"`
		CacheRead  int `json:"cache_read_tokens"`
		Out        int `json:"output_tokens"`
	} `json:"usage"`
}

// fromDispatch fills the row fields left unset from the dispatch record with that exact id.
func fromDispatch(l loopOpts) (loopOpts, error) {
	if l.dispatch == "" {
		return l, nil
	}
	if l.dispatch != filepath.Base(l.dispatch) || strings.Contains(l.dispatch, "..") {
		return l, fmt.Errorf("--dispatch %q: not a dispatch id", l.dispatch)
	}
	b, err := os.ReadFile(filepath.Join(paths.DispatchDir(), l.dispatch+".json"))
	if err != nil {
		return l, fmt.Errorf("--dispatch: %w", err)
	}
	var r dispatchRecord
	if err := json.Unmarshal(b, &r); err != nil {
		return l, fmt.Errorf("--dispatch %s: %w", l.dispatch, err)
	}
	l.agent, l.model = cmp.Or(l.agent, r.Agent), cmp.Or(l.model, r.Model)
	l.durationS = cmp.Or(l.durationS, float64(r.DurationMs)/1e3)
	if u := r.Usage; u != nil {
		l.tokensIn, l.tokensOut = cmp.Or(l.tokensIn, u.In), cmp.Or(l.tokensOut, u.Out)
		l.tokensCache = cmp.Or(l.tokensCache, u.CacheWrite+u.CacheRead)
	}
	return l, nil
}

func recordRow(l loopOpts) error {
	kept := l.verdict == "kept"
	if err := validateEvidence(l); err != nil {
		return err
	}
	if l.sha == "" {
		l.sha, _ = proc.GitInheritTimeout(".", "rev-parse", "--short", "HEAD")
	}
	l, err := fromDispatch(l)
	if err != nil {
		return err
	}
	at := time.Now().UTC()
	data, err := json.Marshal(scorecardRow{At: at, Pkg: l.pkg, What: l.what, Verdict: l.verdict, Agent: l.agent,
		Model: l.model, TokensIn: l.tokensIn, TokensOut: l.tokensOut, TokensCache: l.tokensCache,
		DurationS: l.durationS, Attempts: l.attempts, SavingMSDay: l.savingMSDay, Sha: l.sha,
		Benchmark: l.benchmark, Epoch: l.epoch, OldEpoch: l.oldEpoch})
	if err != nil {
		return err
	}
	pending := kept && l.after != "" // a fix with no benchmark (process init) keeps its baseline as is
	if err := checkPending(l, pending); err != nil {
		return err
	}
	// Scorecard first: a crash after it leaves a verdict with the old baseline, never a baseline with no verdict.
	if err := paths.AppendLine(filepath.Join(benchRoot(), "scorecard.jsonl"), data); err != nil {
		return err
	}
	if pending {
		if err := recordPending(l, at); err != nil {
			return fmt.Errorf("scorecard row written, pending baseline not: %w", err)
		}
	}
	return recordEvidence(l, at)
}

// checkPending rejects a baseline recordPending would refuse, before the scorecard row is written.
func checkPending(l loopOpts, pending bool) error {
	if !pending {
		return nil
	}
	if !paths.SafeName(l.lane) {
		return errors.New("a kept --after needs a --lane slug")
	}
	body, err := os.ReadFile(l.after)
	if err != nil {
		return err
	}
	_, err = pendingEpochs(string(body))
	return err
}
