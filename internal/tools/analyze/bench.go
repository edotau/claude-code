package analyze

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/store/statefile"
)

const (
	BenchLedgerPattern = "benchmarks/*/*.json"
	BenchWriterPackage = "github.com/edotau/claude-code/internal/tools/analyze"

	defaultDeltaBPS      = 150 // +/-1.50% convergence band
	defaultMaxRegressBPS = 300 // +3.00% regression alert threshold
	maxBenchCount        = 10
	maxBenchHotspots     = 5
)

// BenchLang identifies the language driver used for benchmarking and verification.
type BenchLang string

const (
	LangAuto       BenchLang = "auto"
	LangGo         BenchLang = "go"
	LangTypeScript BenchLang = "typescript"
	LangPython     BenchLang = "python"
	LangRust       BenchLang = "rust"
	LangCommand    BenchLang = "command"
)

// BenchDriver adapts one language or command runner to the shared benchmark and verify engine.
type BenchDriver interface {
	Lang() BenchLang
	Detect(root string, targets []string) bool
	RunBench(ctx context.Context, root string, opts BenchOptions) ([]string, []BenchMetric, error)
	RunVerify(ctx context.Context, root string, opts VerifyOptions) (VerifyReport, error)
}

// BenchMetric holds one averaged benchmark measurement across count repetitions.
type BenchMetric struct {
	Target      string  `json:"target"`
	Name        string  `json:"name"`
	Iterations  int64   `json:"iterations"`
	NsPerOp     float64 `json:"ns_per_op"`
	BytesPerOp  int64   `json:"bytes_per_op"`
	AllocsPerOp int64   `json:"allocs_per_op"`
}

// BenchOptions configures one RunBench execution and optional baseline comparison.
type BenchOptions struct {
	Root            string
	StateDir        string
	Suite           string
	Lang            BenchLang
	Targets         []string
	Filter          string
	BenchTime       string
	BenchCmd        string
	Count           int
	Short           bool
	ReusePrev       bool
	CompareLatest   bool
	Save            bool
	DeltaBPS        int
	MaxRegressBPS   int
	BaselineMetrics []BenchMetric
	Prev            map[string]any
}

// BenchReport summarizes measured throughput, allocations, hotspots, deltas, and convergence.
type BenchReport struct {
	Schema              int           `json:"schema"`
	Lang                string        `json:"lang"`
	Suite               string        `json:"suite"`
	Targets             []string      `json:"targets"`
	BenchCount          int           `json:"bench_count"`
	ReusedPrev          bool          `json:"reused_prev"`
	DurationMS          float64       `json:"duration_ms"`
	GeomeanNsOp         float64       `json:"geomean_ns_op"`
	TotalBytesOp        int64         `json:"total_bytes_op"`
	TotalAllocsOp       int64         `json:"total_allocs_op"`
	Hotspots            []string      `json:"hotspots"`
	Metrics             []BenchMetric `json:"metrics"`
	Compared            bool          `json:"compared"`
	NsDeltaBPS          int           `json:"ns_delta_bps"`
	BytesDeltaBPS       int           `json:"bytes_delta_bps"`
	AllocsDeltaBPS      int           `json:"allocs_delta_bps"`
	NsDeltaPct          float64       `json:"ns_delta_pct"`
	BytesDeltaPct       float64       `json:"bytes_delta_pct"`
	AllocsDeltaPct      float64       `json:"allocs_delta_pct"`
	Improved            []string      `json:"improved"`
	RegressedBenchmarks []string      `json:"regressed_benchmarks"`
	ImprovedAny         bool          `json:"improved_any"`
	Converged           bool          `json:"converged"`
	Regressed           bool          `json:"regressed"`
	SavedPath           string        `json:"saved_path"`
}

var (
	benchDriversMu sync.RWMutex
	benchDrivers   = []BenchDriver{goBenchDriver{}, commandBenchDriver{}}
)

// RegisterBenchDriver adds or replaces a language driver for RunBench and RunVerify.
func RegisterBenchDriver(d BenchDriver) {
	if d == nil {
		return
	}
	benchDriversMu.Lock()
	defer benchDriversMu.Unlock()
	for i, existing := range benchDrivers {
		if existing.Lang() == d.Lang() {
			benchDrivers[i] = d
			return
		}
	}
	benchDrivers = append(benchDrivers, d)
}

// RegisterBench registers the benchmark ledger glob for R42 state writer tracking.
func RegisterBench(registry *statefile.Registry, writers *statefile.WriterManifest) error {
	if err := registry.Register(statefile.Format{
		Name: "benchmark-suite", Owner: BenchWriterPackage, Kind: statefile.KindRecord,
		Glob: BenchLedgerPattern, Version: 1,
	}); err != nil {
		return err
	}
	writers.Register(BenchWriterPackage, BenchLedgerPattern)
	return nil
}

// DetectBenchLang infers the target language from command overrides, target paths, or repo markers.
func DetectBenchLang(root string, targets []string, cmdOverride string) BenchLang {
	if strings.TrimSpace(cmdOverride) != "" {
		return LangCommand
	}
	if lang := langFromTargets(targets); lang != "" {
		return lang
	}
	if lang := langFromRootMarkers(root); lang != "" {
		return lang
	}
	return LangGo
}

func langFromTargets(targets []string) BenchLang {
	for _, t := range targets {
		low := strings.ToLower(strings.TrimSpace(t))
		switch {
		case strings.HasSuffix(low, ".go"):
			return LangGo
		case strings.HasSuffix(low, ".ts"), strings.HasSuffix(low, ".tsx"),
			strings.HasSuffix(low, ".js"), strings.HasSuffix(low, ".mjs"):
			return LangTypeScript
		case strings.HasSuffix(low, ".py"):
			return LangPython
		case strings.HasSuffix(low, ".rs"):
			return LangRust
		}
	}
	return ""
}

func langFromRootMarkers(root string) BenchLang {
	if root == "" {
		return ""
	}
	markers := []struct {
		file string
		lang BenchLang
	}{
		{"go.mod", LangGo},
		{"tsconfig.json", LangTypeScript},
		{"package.json", LangTypeScript},
		{"pyproject.toml", LangPython},
		{"pytest.ini", LangPython},
		{"Cargo.toml", LangRust},
	}
	for _, m := range markers {
		if _, err := os.Stat(filepath.Join(root, m.file)); err == nil {
			return m.lang
		}
	}
	return ""
}

// ResolveBenchDriver chooses a registered BenchDriver for lang, root, targets, and optional command override.
func ResolveBenchDriver(lang BenchLang, root string, targets []string, cmdOverride string) (BenchDriver, BenchLang, error) {
	chosen := BenchLang(strings.ToLower(strings.TrimSpace(string(lang))))
	if strings.TrimSpace(cmdOverride) != "" {
		chosen = LangCommand
	} else if chosen == "" || chosen == LangAuto {
		chosen = DetectBenchLang(root, targets, cmdOverride)
	}
	benchDriversMu.RLock()
	defer benchDriversMu.RUnlock()
	for _, d := range benchDrivers {
		if d.Lang() == chosen {
			return d, chosen, nil
		}
	}
	return nil, chosen, fmt.Errorf(
		"analyze.bench: language %q detected; pass bench_cmd (and verify_cmd) until the native %s driver lands",
		chosen, chosen,
	)
}

// RunBench executes the resolved benchmark driver, aggregates hotspots, compares deltas, and saves baselines.
func RunBench(ctx context.Context, opts BenchOptions) (BenchReport, error) {
	started := time.Now()
	opts = normalizeBenchOptions(opts)
	if opts.ReusePrev && len(opts.BaselineMetrics) == 0 {
		if reused, ok := reusePrevCompare(opts.Prev); ok {
			return reused, nil
		}
	}
	driver, lang, err := ResolveBenchDriver(opts.Lang, opts.Root, opts.Targets, opts.BenchCmd)
	if err != nil {
		return BenchReport{}, err
	}
	resolvedTargets, metrics, err := driver.RunBench(ctx, opts.Root, opts)
	if err != nil {
		return BenchReport{}, err
	}
	rep := buildBenchReport(lang, opts.Suite, resolvedTargets, metrics, started)
	applyBenchComparison(&rep, opts)
	if opts.Save && !rep.Regressed && len(rep.Metrics) > 0 {
		if saved, err := saveBenchReport(opts.StateDir, rep); err == nil {
			rep.SavedPath = saved
		}
	}
	return rep, nil
}

func normalizeBenchOptions(opts BenchOptions) BenchOptions {
	opts.Root = paths.RepoRootOrDir(opts.Root)
	if strings.TrimSpace(opts.StateDir) == "" {
		opts.StateDir = paths.StateDir()
	}
	opts.Targets = splitTargetList(opts.Targets)
	opts.Suite = sanitizeSuiteName(opts.Suite, opts.Targets)
	if opts.Count <= 0 {
		opts.Count = 1
	} else if opts.Count > maxBenchCount {
		opts.Count = maxBenchCount
	}
	if opts.DeltaBPS <= 0 {
		opts.DeltaBPS = defaultDeltaBPS
	}
	if opts.MaxRegressBPS <= 0 {
		opts.MaxRegressBPS = defaultMaxRegressBPS
	}
	return opts
}

func buildBenchReport(lang BenchLang, suite string, targets []string, metrics []BenchMetric, started time.Time) BenchReport {
	if targets == nil {
		targets = []string{}
	}
	if metrics == nil {
		metrics = []BenchMetric{}
	}
	geo, bytesSum, allocsSum := summarizeBenchMetrics(metrics)
	return BenchReport{
		Schema:              1,
		Lang:                string(lang),
		Suite:               suite,
		Targets:             targets,
		BenchCount:          len(metrics),
		DurationMS:          float64(time.Since(started)) / float64(time.Millisecond),
		GeomeanNsOp:         round2(geo),
		TotalBytesOp:        bytesSum,
		TotalAllocsOp:       allocsSum,
		Hotspots:            topBenchHotspots(metrics, maxBenchHotspots),
		Metrics:             metrics,
		Improved:            []string{},
		RegressedBenchmarks: []string{},
	}
}

func summarizeBenchMetrics(metrics []BenchMetric) (geomean float64, bytesSum, allocsSum int64) {
	var logSum float64
	var pos int
	for _, m := range metrics {
		if m.NsPerOp > 0 {
			logSum += math.Log(m.NsPerOp)
			pos++
		}
		bytesSum += m.BytesPerOp
		allocsSum += m.AllocsPerOp
	}
	if pos > 0 {
		geomean = math.Exp(logSum / float64(pos))
	}
	return geomean, bytesSum, allocsSum
}

func topBenchHotspots(metrics []BenchMetric, limit int) []string {
	if len(metrics) == 0 {
		return []string{}
	}
	ordered := append([]BenchMetric(nil), metrics...)
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].NsPerOp != ordered[j].NsPerOp {
			return ordered[i].NsPerOp > ordered[j].NsPerOp
		}
		return ordered[i].BytesPerOp > ordered[j].BytesPerOp
	})
	if len(ordered) > limit {
		ordered = ordered[:limit]
	}
	out := make([]string, 0, len(ordered))
	for _, m := range ordered {
		out = append(out, fmt.Sprintf("%s:%s (%.1f ns/op, %d B/op, %d allocs/op)",
			shortBenchTarget(m.Target), m.Name, m.NsPerOp, m.BytesPerOp, m.AllocsPerOp))
	}
	return out
}

func applyBenchComparison(rep *BenchReport, opts BenchOptions) {
	base := opts.BaselineMetrics
	if len(base) == 0 && opts.CompareLatest {
		if prev, ok := loadLatestBench(opts.StateDir, rep.Suite); ok {
			base = prev.Metrics
		}
	}
	if len(base) == 0 || len(rep.Metrics) == 0 {
		return
	}
	baseByKey := make(map[string]BenchMetric, len(base))
	for _, m := range base {
		baseByKey[benchKey(m.Target, m.Name)] = m
	}
	var baseMatched, currMatched []BenchMetric
	for _, curr := range rep.Metrics {
		prev, ok := baseByKey[benchKey(curr.Target, curr.Name)]
		if !ok {
			continue
		}
		baseMatched = append(baseMatched, prev)
		currMatched = append(currMatched, curr)
		classifyBenchPair(rep, prev, curr, opts.DeltaBPS, opts.MaxRegressBPS)
	}
	if len(currMatched) == 0 {
		return
	}
	finalizeBenchDelta(rep, baseMatched, currMatched, opts.DeltaBPS, opts.MaxRegressBPS)
}

func classifyBenchPair(rep *BenchReport, prev, curr BenchMetric, deltaBPS, maxRegressBPS int) {
	nsBPS := floatDeltaBPS(prev.NsPerOp, curr.NsPerOp)
	bytesBPS := intDeltaBPS(prev.BytesPerOp, curr.BytesPerOp)
	label := shortBenchTarget(curr.Target) + ":" + curr.Name
	switch {
	case nsBPS > maxRegressBPS || bytesBPS > maxRegressBPS:
		rep.RegressedBenchmarks = append(rep.RegressedBenchmarks, fmt.Sprintf("%s (%+.1f%% ns, %+.1f%% B)",
			label, float64(nsBPS)/100, float64(bytesBPS)/100))
	case nsBPS <= -deltaBPS || bytesBPS <= -deltaBPS:
		rep.Improved = append(rep.Improved, fmt.Sprintf("%s (%+.1f%% ns, %+.1f%% B)",
			label, float64(nsBPS)/100, float64(bytesBPS)/100))
	}
}

func finalizeBenchDelta(rep *BenchReport, base, curr []BenchMetric, deltaBPS, maxRegressBPS int) {
	baseGeo, baseBytes, baseAllocs := summarizeBenchMetrics(base)
	currGeo, currBytes, currAllocs := summarizeBenchMetrics(curr)
	rep.Compared = true
	rep.NsDeltaBPS = floatDeltaBPS(baseGeo, currGeo)
	rep.BytesDeltaBPS = intDeltaBPS(baseBytes, currBytes)
	rep.AllocsDeltaBPS = intDeltaBPS(baseAllocs, currAllocs)
	rep.NsDeltaPct = round2(float64(rep.NsDeltaBPS) / 100)
	rep.BytesDeltaPct = round2(float64(rep.BytesDeltaBPS) / 100)
	rep.AllocsDeltaPct = round2(float64(rep.AllocsDeltaBPS) / 100)
	rep.Regressed = rep.NsDeltaBPS > maxRegressBPS || rep.BytesDeltaBPS > maxRegressBPS
	rep.ImprovedAny = !rep.Regressed &&
		(rep.NsDeltaBPS <= -deltaBPS || rep.BytesDeltaBPS <= -deltaBPS || rep.AllocsDeltaBPS <= -deltaBPS)
	rep.Converged = !rep.ImprovedAny && !rep.Regressed
}

func reusePrevCompare(prev map[string]any) (BenchReport, bool) {
	if len(prev) == 0 || !prevRoundHealthy(prev) {
		return BenchReport{}, false
	}
	raw, err := json.Marshal(prev["compare"])
	if err != nil || string(raw) == "null" {
		return BenchReport{}, false
	}
	var rep BenchReport
	if err := json.Unmarshal(raw, &rep); err != nil || len(rep.Metrics) == 0 {
		return BenchReport{}, false
	}
	rep.ReusedPrev = true
	rep.Compared = false
	rep.SavedPath = ""
	rep.Improved = []string{}
	rep.RegressedBenchmarks = []string{}
	if rep.Targets == nil {
		rep.Targets = []string{}
	}
	if rep.Hotspots == nil {
		rep.Hotspots = []string{}
	}
	return rep, true
}

func prevRoundHealthy(prev map[string]any) bool {
	if v, ok := prev["verify"].(map[string]any); ok {
		if passed, ok := v["passed"].(bool); ok && !passed {
			return false
		}
	}
	if g, ok := prev["gate"].(map[string]any); ok {
		if okRound, ok := g["round_ok"].(bool); ok && !okRound {
			return false
		}
	}
	return true
}

func saveBenchReport(stateDir string, rep BenchReport) (string, error) {
	dir := filepath.Join(stateDir, "benchmarks", rep.Suite)
	raw, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return "", err
	}
	raw = append(raw, '\n')
	stamp := time.Now().UTC().Format("20060102T150405.000") + ".json"
	archive := filepath.Join(dir, stamp)
	if err := fsx.WriteAtomic(archive, raw, 0o600); err != nil {
		return "", err
	}
	if err := fsx.WriteAtomic(filepath.Join(dir, "latest.json"), raw, 0o600); err != nil {
		return "", err
	}
	return archive, nil
}

func loadLatestBench(stateDir, suite string) (BenchReport, bool) {
	raw, err := os.ReadFile(filepath.Join(stateDir, "benchmarks", suite, "latest.json"))
	if err != nil {
		return BenchReport{}, false
	}
	var rep BenchReport
	if json.Unmarshal(raw, &rep) != nil {
		return BenchReport{}, false
	}
	return rep, true
}

// commandBenchDriver executes arbitrary shell commands for any language outside dedicated drivers.
type commandBenchDriver struct{}

func (commandBenchDriver) Lang() BenchLang                  { return LangCommand }
func (commandBenchDriver) Detect(_ string, _ []string) bool { return false }

func (commandBenchDriver) RunBench(ctx context.Context, root string, opts BenchOptions) ([]string, []BenchMetric, error) {
	cmdStr := strings.TrimSpace(opts.BenchCmd)
	if cmdStr == "" {
		return nil, nil, errors.New("analyze.bench: lang=command requires bench_cmd")
	}
	var all []BenchMetric
	var wallSum float64
	for range opts.Count {
		started := time.Now()
		res, err := proc.Run(ctx, proc.Spec{Dir: root, Name: "sh", Args: []string{"-c", cmdStr}})
		elapsedNs := float64(time.Since(started).Nanoseconds())
		if err != nil {
			return nil, nil, fmt.Errorf("bench_cmd failed: %s", tailProcOutput(res, err))
		}
		wallSum += elapsedNs
		all = append(all, parseCommandBenchOutput(string(res.Stdout))...)
	}
	targets := opts.Targets
	if len(targets) == 0 {
		targets = []string{"command"}
	}
	if len(all) == 0 {
		return targets, []BenchMetric{{
			Target: targets[0], Name: "command", Iterations: int64(opts.Count), NsPerOp: wallSum / float64(opts.Count),
		}}, nil
	}
	return targets, averageBenchMetrics(all), nil
}

func (commandBenchDriver) RunVerify(ctx context.Context, root string, opts VerifyOptions) (VerifyReport, error) {
	started := time.Now()
	cmdStr := strings.TrimSpace(opts.VerifyCmd)
	targets := opts.Targets
	if len(targets) == 0 {
		targets = []string{"command"}
	}
	if cmdStr == "" {
		return VerifyReport{
			Lang: string(LangCommand), Targets: targets, Passed: true, BuildOK: true, VetOK: true, TestOK: true,
			Summary: "no verify_cmd configured; skipped command verification",
		}, nil
	}
	res, err := proc.Run(ctx, proc.Spec{Dir: root, Name: "sh", Args: []string{"-c", cmdStr}})
	elapsed := float64(time.Since(started)) / float64(time.Millisecond)
	if err != nil {
		return VerifyReport{
			Lang: string(LangCommand), Targets: targets, Passed: false, DurationMS: elapsed,
			Summary: "verify_cmd failed: " + tailProcOutput(res, err),
		}, nil
	}
	return VerifyReport{
		Lang: string(LangCommand), Targets: targets, Passed: true, BuildOK: true, VetOK: true, TestOK: true,
		DurationMS: elapsed, Summary: "verify_cmd passed",
	}, nil
}

func parseCommandBenchOutput(stdout string) []BenchMetric {
	var out []BenchMetric
	for line := range strings.SplitSeq(stdout, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}") {
			var m BenchMetric
			if json.Unmarshal([]byte(trimmed), &m) == nil && m.Name != "" && m.NsPerOp > 0 {
				m.Target = cmp.Or(m.Target, "command")
				out = append(out, m)
				continue
			}
		}
		if m, ok := parseGoBenchLine("command", trimmed); ok {
			out = append(out, m)
		}
	}
	return out
}

func splitTargetList(items []string) []string {
	var out []string
	for _, raw := range items {
		for part := range strings.FieldsFuncSeq(raw, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' }) {
			if p := strings.TrimSpace(part); p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

func sanitizeSuiteName(suite string, targets []string) string {
	raw := strings.TrimSpace(suite)
	if raw == "" && len(targets) > 0 {
		raw = strings.Join(targets, "-")
	}
	if raw == "" {
		return "default"
	}
	var b strings.Builder
	for _, r := range strings.ToLower(raw) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case b.Len() > 0 && b.String()[b.Len()-1] != '-':
			b.WriteByte('-')
		}
	}
	cleaned := strings.Trim(b.String(), "-")
	if cleaned == "" {
		return "default"
	}
	if len(cleaned) > 64 {
		return cleaned[:64]
	}
	return cleaned
}

func benchKey(target, name string) string { return target + "\x00" + name }

func shortBenchTarget(target string) string {
	if i := strings.LastIndex(target, "/"); i >= 0 && i+1 < len(target) {
		return target[i+1:]
	}
	return target
}

func floatDeltaBPS(base, curr float64) int {
	if base <= 0 {
		return 0
	}
	return int(math.Round((curr - base) / base * 10000))
}

func intDeltaBPS(base, curr int64) int {
	if base <= 0 {
		if curr > 0 {
			return 10000
		}
		return 0
	}
	return int(math.Round(float64(curr-base) / float64(base) * 10000))
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }

func tailProcOutput(res proc.Result, err error) string {
	combined := strings.TrimSpace(string(res.Stderr) + "\n" + string(res.Stdout))
	lines := strings.Split(combined, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if s := strings.TrimSpace(lines[i]); s != "" {
			return s
		}
	}
	if err != nil {
		return err.Error()
	}
	return "command failed"
}
