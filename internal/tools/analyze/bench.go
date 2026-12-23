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
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/store/statefile"
)

// Bench ledger glob and writer package; the default convergence band is +/-1.50% and the regression alert +3.00%.
const (
	BenchLedgerPattern = "benchmarks/*/*.json"
	BenchWriterPackage = "github.com/edotau/claude-code/internal/tools/analyze"

	defaultDeltaBPS      = 150
	defaultMaxRegressBPS = 300
	maxBenchCount        = 10
	defaultBenchCount    = 6
	significanceAlpha    = 0.05
	maxBenchHotspots     = 6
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
	LangCLI        BenchLang = "cli"
)

// BenchDriver adapts one language or command runner to the shared benchmark and verify engine.
type BenchDriver interface {
	Lang() BenchLang
	Detect(root string, targets []string) bool
	RunBench(ctx context.Context, root string, opts BenchOptions) (BenchRun, error)
	RunVerify(ctx context.Context, root string, opts VerifyOptions) (VerifyReport, error)
}

// BenchMetric holds one averaged benchmark measurement across count repetitions.
type BenchMetric struct {
	Target             string             `json:"target"`
	Name               string             `json:"name"`
	Iterations         int64              `json:"iterations"`
	NsPerOp            float64            `json:"ns_per_op"`
	BytesPerOp         int64              `json:"bytes_per_op"`
	AllocsPerOp        int64              `json:"allocs_per_op"`
	TokensPerOp        float64            `json:"tokens_per_op,omitempty"`
	InputTokensOp      float64            `json:"input_tokens_op,omitempty"`
	OutputTokensOp     float64            `json:"output_tokens_op,omitempty"`
	CacheReadTokensOp  float64            `json:"cache_read_tokens_op,omitempty"`
	CacheWriteTokensOp float64            `json:"cache_write_tokens_op,omitempty"`
	ReasoningTokensOp  float64            `json:"reasoning_tokens_op,omitempty"`
	TTFTMsOp           float64            `json:"ttft_ms_op,omitempty"`
	DecodeMsOp         float64            `json:"decode_ms_op,omitempty"`
	ToolWaitMsOp       float64            `json:"tool_wait_ms_op,omitempty"`
	ParallelismOp      float64            `json:"parallelism_op,omitempty"`
	StageDurationsMS   map[string]float64 `json:"stage_durations_ms,omitempty"`
	SamplesNs          []float64          `json:"samples_ns,omitempty"`
	SamplesBytes       []float64          `json:"samples_bytes,omitempty"`
	SamplesTokens      []float64          `json:"samples_tokens,omitempty"`
	SamplesCacheRead   []float64          `json:"samples_cache_read,omitempty"`
	MedianNsOp         float64            `json:"median_ns_op,omitempty"`
}

// BenchRun is one driver measurement: head rows, and base rows when base and head samples were interleaved.
type BenchRun struct {
	Targets        []string
	Head           []BenchMetric
	Base           []BenchMetric
	Interleaved    bool
	BaseBinDir     string
	PromptPrefixes []string
	Skipped        []string
}

// BenchComparison is one matched base/head benchmark pair with its deltas, p-value and class.
type BenchComparison struct {
	Target         string   `json:"target"`
	Name           string   `json:"name"`
	BaseNsOp       float64  `json:"base_ns_op"`
	HeadNsOp       float64  `json:"head_ns_op"`
	NsDeltaBPS     int      `json:"ns_delta_bps"`
	BytesDeltaBPS  int      `json:"bytes_delta_bps"`
	AllocsDeltaBPS int      `json:"allocs_delta_bps"`
	BaseTokensOp   float64  `json:"base_tokens_op,omitempty"`
	HeadTokensOp   float64  `json:"head_tokens_op,omitempty"`
	TokensDeltaBPS int      `json:"tokens_delta_bps,omitempty"`
	ImprovedAxes   []string `json:"improved_axes,omitempty"`
	DraggedAxes    []string `json:"dragged_axes,omitempty"`
	PValue         float64  `json:"p_value"`
	Touched        bool     `json:"touched"`
	Class          string   `json:"class"`
}

// HostLoad is a snapshot of other work on the host: proxy in-flight requests, leases and running dispatches.
type HostLoad struct {
	Inflight          int64  `json:"inflight"`
	Leases            int    `json:"leases"`
	ProxyDispatches   int    `json:"proxy_dispatches"`
	RunningDispatches int    `json:"running_dispatches"`
	Err               string `json:"err,omitempty"`
}

// Busy reports whether other processes were running; in-flight model requests wait on the network and do not count.
func (h HostLoad) Busy() bool {
	return h.Leases > 0 || h.ProxyDispatches > 0 || h.RunningDispatches > 0
}

// buildsBase reports a baseline call: base binaries are built only when no baseline rows were handed in.
func (o BenchOptions) buildsBase() bool { return o.BuildBase && len(o.BaselineMetrics) == 0 }

// tracksTokens reports whether token-usage deltas participate in regression and improvement checks.
func (o BenchOptions) tracksTokens() bool { return o.TrackTokens || o.MaxTokenRegressBPS > 0 }

// tokenRegressCap returns the configured token regression cap, falling back to MaxRegressBPS.
func (o BenchOptions) tokenRegressCap() int { return cmp.Or(o.MaxTokenRegressBPS, o.MaxRegressBPS) }

// HostProbe reads the current host load; a nil probe means the host is never seen as busy.
type HostProbe func(ctx context.Context) HostLoad

// BenchOptions configures one RunBench execution and optional baseline comparison.
type BenchOptions struct {
	Root               string
	StateDir           string
	Suite              string
	Lang               BenchLang
	Targets            []string
	Filter             string
	BenchTime          string
	BenchCmd           string
	Count              int
	Short              bool
	CompareLatest      bool
	Save               bool
	DeltaBPS           int
	MaxRegressBPS      int
	TrackTokens        bool
	MaxTokenRegressBPS int
	Profile            string
	BaselineMetrics    []BenchMetric
	Timeout            time.Duration
	BuildBase          bool
	ChangedFiles       []string
	QuiesceWait        time.Duration
	PersistMetrics     []BenchMetric
	Probe              HostProbe
	alpha              float64
}

// BenchReport summarizes measured throughput, allocations, hotspots, deltas, and convergence.
type BenchReport struct {
	Schema              int                `json:"schema"`
	Lang                string             `json:"lang"`
	Suite               string             `json:"suite"`
	Targets             []string           `json:"targets"`
	BenchCount          int                `json:"bench_count"`
	DurationMS          float64            `json:"duration_ms"`
	GeomeanNsOp         float64            `json:"geomean_ns_op"`
	TotalBytesOp        int64              `json:"total_bytes_op"`
	TotalAllocsOp       int64              `json:"total_allocs_op"`
	TrackTokens         bool               `json:"track_tokens,omitempty"`
	TotalTokensOp       float64            `json:"total_tokens_op"`
	Hotspots            []string           `json:"hotspots"`
	Metrics             []BenchMetric      `json:"metrics"`
	Compared            bool               `json:"compared"`
	NsDeltaBPS          int                `json:"ns_delta_bps"`
	BytesDeltaBPS       int                `json:"bytes_delta_bps"`
	AllocsDeltaBPS      int                `json:"allocs_delta_bps"`
	TokensDeltaBPS      int                `json:"tokens_delta_bps"`
	NsDeltaPct          float64            `json:"ns_delta_pct"`
	BytesDeltaPct       float64            `json:"bytes_delta_pct"`
	AllocsDeltaPct      float64            `json:"allocs_delta_pct"`
	TokensDeltaPct      float64            `json:"tokens_delta_pct,omitempty"`
	Improved            []string           `json:"improved"`
	RegressedBenchmarks []string           `json:"regressed_benchmarks"`
	ImprovedAny         bool               `json:"improved_any"`
	Converged           bool               `json:"converged"`
	Regressed           bool               `json:"regressed"`
	SavedPath           string             `json:"saved_path"`
	Interleaved         bool               `json:"interleaved"`
	ChangedFiles        []string           `json:"changed_files"`
	Comparisons         []BenchComparison  `json:"comparisons"`
	UntouchedNoisy      []string           `json:"untouched_noisy"`
	Inconclusive        []string           `json:"inconclusive"`
	Confirmed           bool               `json:"confirmed"`
	Contended           bool               `json:"contended"`
	ContendedReason     string             `json:"contended_reason"`
	HostBefore          HostLoad           `json:"host_before"`
	HostAfter           HostLoad           `json:"host_after"`
	CherryPick          *CherryPickSummary `json:"cherry_pick,omitempty"`
	Profile             *ProfileDigest     `json:"profile,omitempty"`
	AIProfile           *AIProfileSummary  `json:"ai_profile,omitempty"`
	ProfileCards        []string           `json:"profile_cards"`
	Skipped             []string           `json:"skipped,omitempty"`
}

var (
	benchDriversMu sync.RWMutex
	benchDrivers   = []BenchDriver{goBenchDriver{}, commandBenchDriver{}, cliBenchDriver{}}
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

// RunBench measures through the resolved driver, compares base and head, and saves only an uncontended clean run.
func RunBench(ctx context.Context, opts BenchOptions) (BenchReport, error) {
	started := time.Now()
	opts = normalizeBenchOptions(opts)
	if len(opts.PersistMetrics) > 0 {
		return persistBenchMetrics(opts, started), nil
	}
	driver, lang, err := ResolveBenchDriver(opts.Lang, opts.Root, opts.Targets, opts.BenchCmd)
	if err != nil {
		return BenchReport{}, err
	}
	changed := opts.ChangedFiles
	if changed == nil {
		changed = worktreeChangedFiles(ctx, opts.Root)
	}
	touched, err := scopeBenchTargets(ctx, &opts, lang, changed)
	if err != nil {
		return BenchReport{}, err
	}
	var recorder *FlightTailRecorder
	if normalizeProfileMode(opts.Profile) == ProfileDeep {
		recorder = StartFlightTailRecorder(2*time.Second, 2<<20)
		defer recorder.Close()
	}
	q, err := runQuiet(ctx, opts.Probe, opts.QuiesceWait, func() (BenchRun, error) {
		return driver.RunBench(ctx, opts.Root, opts)
	})
	if err != nil {
		return BenchReport{}, err
	}
	rep := assembleBenchReport(lang, opts, q.run, touched, started)
	if !q.contended {
		rep = confirmInconclusive(ctx, driver, lang, opts, q.run, touched, rep, started)
	}
	rep.ChangedFiles = append([]string{}, changed...)
	rep.HostBefore, rep.HostAfter = q.before, q.after
	if q.contended {
		markContended(&rep)
	} else {
		applyBenchProfile(ctx, &rep, q.run, opts, lang, recorder)
	}
	if opts.Save && !rep.Regressed && !rep.Contended && len(rep.Metrics) > 0 {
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
	if opts.Lang == LangCLI && len(opts.Targets) == 0 {
		opts.Targets = []string{cliBenchTarget}
	}
	opts.Suite = sanitizeSuiteName(opts.Suite, opts.Targets)
	if opts.Count <= 0 {
		opts.Count = defaultBenchCount
	} else if opts.Count > maxBenchCount {
		opts.Count = maxBenchCount
	}
	if opts.Lang == LangCLI {
		opts.Count = max(opts.Count, defaultBenchCount)
	}
	if opts.DeltaBPS <= 0 {
		opts.DeltaBPS = defaultDeltaBPS
	}
	if opts.MaxRegressBPS <= 0 {
		opts.MaxRegressBPS = defaultMaxRegressBPS
	}
	if opts.QuiesceWait <= 0 {
		opts.QuiesceWait = defaultQuiesceWait
	}
	return opts
}

func persistBenchMetrics(opts BenchOptions, started time.Time) BenchReport {
	lang := BenchLang(strings.ToLower(strings.TrimSpace(string(opts.Lang))))
	if lang == "" || lang == LangAuto {
		lang = LangGo
	}
	rep := buildBenchReport(lang, opts.Suite, opts.Targets, opts.PersistMetrics, started)
	if opts.Save {
		if saved, err := saveBenchReport(opts.StateDir, rep); err == nil {
			rep.SavedPath = saved
		}
	}
	return rep
}

func scopeBenchTargets(ctx context.Context, opts *BenchOptions, lang BenchLang, changed []string) (map[string]bool, error) {
	if lang != LangGo || opts.buildsBase() || len(changed) == 0 {
		return nil, nil
	}
	pkgs := opts.Targets
	discovered := len(pkgs) == 0
	if discovered {
		var err error
		if pkgs, err = discoverGoBenchPkgs(opts.Root); err != nil || len(pkgs) == 0 {
			return nil, err
		}
	}
	touched, args, err := touchedBenchPackages(ctx, opts.Root, pkgs, changed)
	if err != nil {
		return nil, err
	}
	if discovered && len(args) > 0 {
		opts.Targets = args
	}
	return touched, nil
}

func assembleBenchReport(lang BenchLang, opts BenchOptions, run BenchRun, touched map[string]bool, started time.Time) BenchReport {
	rep := buildBenchReport(lang, opts.Suite, run.Targets, run.Head, started)
	rep.TrackTokens = opts.tracksTokens()
	rep.Interleaved, rep.Skipped = run.Interleaved, run.Skipped
	applyBenchComparison(&rep, run, opts, touched)
	return rep
}

func markContended(rep *BenchReport) {
	rep.Contended = true
	rep.ContendedReason = fmt.Sprintf("before: %s; after: %s", rep.HostBefore.describe(), rep.HostAfter.describe())
	rep.Inconclusive = append(rep.Inconclusive, rep.RegressedBenchmarks...)
	rep.RegressedBenchmarks = []string{}
	rep.Regressed, rep.ImprovedAny, rep.Converged = false, false, false
}

func (h HostLoad) describe() string {
	return fmt.Sprintf("inflight=%d leases=%d proxy_dispatches=%d running_dispatches=%d",
		h.Inflight, h.Leases, h.ProxyDispatches, h.RunningDispatches)
}

func buildBenchReport(lang BenchLang, suite string, targets []string, metrics []BenchMetric, started time.Time) BenchReport {
	if targets == nil {
		targets = []string{}
	}
	if metrics == nil {
		metrics = []BenchMetric{}
	}
	geo, bytesSum, allocsSum, tokensSum := summarizeBenchMetrics(metrics)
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
		TotalTokensOp:       round2(tokensSum),
		Hotspots:            topBenchHotspots(metrics, maxBenchHotspots),
		Metrics:             metrics,
		Improved:            []string{},
		RegressedBenchmarks: []string{},
		ChangedFiles:        []string{},
		Comparisons:         []BenchComparison{},
		UntouchedNoisy:      []string{},
		Inconclusive:        []string{},
		ProfileCards:        []string{},
	}
}

func summarizeBenchMetrics(metrics []BenchMetric) (geomean float64, bytesSum, allocsSum int64, tokensSum float64) {
	var logSum float64
	var pos int
	for _, m := range metrics {
		if m.NsPerOp > 0 {
			logSum += math.Log(m.NsPerOp)
			pos++
		}
		bytesSum += m.BytesPerOp
		allocsSum += m.AllocsPerOp
		tokensSum += m.TokensPerOp
	}
	if pos > 0 {
		geomean = math.Exp(logSum / float64(pos))
	}
	return geomean, bytesSum, allocsSum, tokensSum
}

func topBenchHotspots(metrics []BenchMetric, limit int) []string {
	return multiAxisHotspots(metrics, limit)
}

func comparisonBase(run BenchRun, opts BenchOptions, suite string) []BenchMetric {
	if run.Interleaved {
		return run.Base
	}
	if len(opts.BaselineMetrics) > 0 {
		return opts.BaselineMetrics
	}
	if opts.CompareLatest {
		if prev, ok := loadLatestBench(opts.StateDir, suite); ok {
			return prev.Metrics
		}
	}
	return nil
}

func applyBenchComparison(rep *BenchReport, run BenchRun, opts BenchOptions, touched map[string]bool) {
	base := comparisonBase(run, opts, rep.Suite)
	if len(base) == 0 || len(rep.Metrics) == 0 {
		return
	}
	baseByKey := make(map[string]BenchMetric, len(base))
	for _, m := range base {
		baseByKey[benchKey(m.Target, m.Name)] = m
	}
	var pairs []benchPair
	opts.alpha = significanceAlpha
	if rep.Lang == string(LangCLI) {
		opts.alpha /= float64(len(rep.Metrics))
	}
	for _, curr := range rep.Metrics {
		prev, ok := baseByKey[benchKey(curr.Target, curr.Name)]
		if !ok {
			continue
		}
		c := classifyBenchPair(rep, prev, curr, touched == nil || touched[curr.Target], opts)
		rep.Comparisons = append(rep.Comparisons, c)
		if c.Touched {
			pairs = append(pairs, benchPair{base: prev, head: curr})
		}
	}
	if len(rep.Comparisons) == 0 {
		return
	}
	finalizeBenchDelta(rep, pairs, opts)
}

type benchPair struct{ base, head BenchMetric }

func centralNs(m BenchMetric) float64 {
	if m.MedianNsOp > 0 {
		return m.MedianNsOp
	}
	return m.NsPerOp
}

func classifyBenchPair(rep *BenchReport, prev, curr BenchMetric, touched bool, opts BenchOptions) BenchComparison {
	c := BenchComparison{
		Target: curr.Target, Name: curr.Name, BaseNsOp: centralNs(prev), HeadNsOp: centralNs(curr),
		BytesDeltaBPS: intDeltaBPS(prev.BytesPerOp, curr.BytesPerOp), Touched: touched,
		BaseTokensOp: prev.TokensPerOp, HeadTokensOp: curr.TokensPerOp,
		TokensDeltaBPS: tokenDeltaBPS(prev.TokensPerOp, curr.TokensPerOp),
		PValue:         round4(mannWhitneyP(prev.SamplesNs, curr.SamplesNs)),
	}
	c.NsDeltaBPS = floatDeltaBPS(c.BaseNsOp, c.HeadNsOp)
	significant := c.PValue < 0 || c.PValue < opts.alpha
	allocsBPS, improvedAxes, draggedAxes, regressed := evaluatePairAxes(prev, curr, c, significant, opts)
	c.AllocsDeltaBPS, c.ImprovedAxes, c.DraggedAxes = allocsBPS, improvedAxes, draggedAxes
	tokRegressed := opts.tracksTokens() && (prev.TokensPerOp > 0 || curr.TokensPerOp > 0) && c.TokensDeltaBPS > opts.tokenRegressCap()
	desc := formatBenchComparisonDesc(c, opts.tracksTokens())
	switch {
	case (c.NsDeltaBPS > opts.MaxRegressBPS || c.BytesDeltaBPS > opts.MaxRegressBPS || allocsBPS > opts.MaxRegressBPS || tokRegressed) && !touched:
		c.Class = "untouched"
		rep.UntouchedNoisy = append(rep.UntouchedNoisy, desc)
	case regressed:
		c.Class = "regressed"
		rep.RegressedBenchmarks = append(rep.RegressedBenchmarks, desc)
	case c.NsDeltaBPS > opts.MaxRegressBPS || c.BytesDeltaBPS > opts.MaxRegressBPS:
		c.Class = "inconclusive"
		rep.Inconclusive = append(rep.Inconclusive, desc)
	case touched && len(improvedAxes) > 0:
		c.Class = "improved"
		rep.Improved = append(rep.Improved, desc)
	default:
		c.Class = "noise"
	}
	return c
}

func formatBenchComparisonDesc(c BenchComparison, trackTokens bool) string {
	label := shortBenchTarget(c.Target) + ":" + c.Name
	if trackTokens || c.BaseTokensOp > 0 || c.HeadTokensOp > 0 {
		return fmt.Sprintf("%s (%+.1f%% ns, %+.1f%% B, %+.1f%% allocs, %+.1f%% tok, p=%.3f)",
			label, float64(c.NsDeltaBPS)/100, float64(c.BytesDeltaBPS)/100, float64(c.AllocsDeltaBPS)/100, float64(c.TokensDeltaBPS)/100, c.PValue)
	}
	return fmt.Sprintf("%s (%+.1f%% ns, %+.1f%% B, %+.1f%% allocs, p=%.3f)",
		label, float64(c.NsDeltaBPS)/100, float64(c.BytesDeltaBPS)/100, float64(c.AllocsDeltaBPS)/100, c.PValue)
}

// bytesImproved reports a touched benchmark whose B/op drop is significant, whatever its ns/op class.
func bytesImproved(comparisons []BenchComparison) bool {
	return slices.ContainsFunc(comparisons, func(c BenchComparison) bool {
		return c.Touched && slices.Contains(c.ImprovedAxes, "bytes")
	})
}

func finalizeBenchDelta(rep *BenchReport, pairs []benchPair, opts BenchOptions) {
	var baseNs, headNs, baseB, headB, baseA, headA, baseT, headT []float64
	for _, p := range pairs {
		baseNs, headNs = append(baseNs, centralNs(p.base)), append(headNs, centralNs(p.head))
		baseB, headB = append(baseB, float64(p.base.BytesPerOp)), append(headB, float64(p.head.BytesPerOp))
		baseA, headA = append(baseA, float64(p.base.AllocsPerOp)), append(headA, float64(p.head.AllocsPerOp))
		baseT, headT = append(baseT, p.base.TokensPerOp), append(headT, p.head.TokensPerOp)
	}
	rep.Compared = true
	rep.NsDeltaBPS = geomeanRatioBPS(baseNs, headNs)
	rep.BytesDeltaBPS = geomeanRatioBPS(baseB, headB)
	rep.AllocsDeltaBPS = geomeanRatioBPS(baseA, headA)
	rep.TokensDeltaBPS = geomeanRatioBPS(baseT, headT)
	rep.NsDeltaPct = round2(float64(rep.NsDeltaBPS) / 100)
	rep.BytesDeltaPct = round2(float64(rep.BytesDeltaBPS) / 100)
	rep.AllocsDeltaPct = round2(float64(rep.AllocsDeltaBPS) / 100)
	rep.TokensDeltaPct = round2(float64(rep.TokensDeltaBPS) / 100)
	rep.Regressed = len(rep.RegressedBenchmarks) > 0
	tokImproved := opts.tracksTokens() && rep.TokensDeltaBPS <= -opts.DeltaBPS
	rep.ImprovedAny = !rep.Regressed &&
		(len(rep.Improved) > 0 || (rep.BytesDeltaBPS <= -opts.DeltaBPS && bytesImproved(rep.Comparisons)) || rep.AllocsDeltaBPS <= -opts.DeltaBPS || tokImproved)
	rep.Converged = !rep.ImprovedAny && !rep.Regressed
	rep.CherryPick = buildCherryPickSummary(rep.Comparisons)
}

func confirmInconclusive(
	ctx context.Context, driver BenchDriver, lang BenchLang, opts BenchOptions,
	run BenchRun, touched map[string]bool, rep BenchReport, started time.Time,
) BenchReport {
	if !run.Interleaved {
		return rep
	}
	pkgs, names := inconclusiveTargets(rep.Comparisons)
	if len(names) == 0 {
		return rep
	}
	again := opts
	again.Targets = pkgs
	again.Filter = "^(" + strings.Join(names, "|") + ")$"
	extra, err := measureWatched(ctx, opts.Probe, opts.QuiesceWait, func() (BenchRun, error) {
		return driver.RunBench(ctx, opts.Root, again)
	})
	if err != nil || extra.contended || !extra.run.Interleaved {
		return rep
	}
	run.Head = mergeBenchSamples(run.Head, extra.run.Head)
	run.Base = mergeBenchSamples(run.Base, extra.run.Base)
	out := assembleBenchReport(lang, opts, run, touched, started)
	out.Confirmed = true
	return out
}

func inconclusiveTargets(comparisons []BenchComparison) (pkgs, names []string) {
	seenPkg, seenName := map[string]bool{}, map[string]bool{}
	for _, c := range comparisons {
		if c.Class != "inconclusive" || !c.Touched {
			continue
		}
		top, _, _ := strings.Cut(c.Name, "/")
		if !seenPkg[c.Target] {
			seenPkg[c.Target] = true
			pkgs = append(pkgs, c.Target)
		}
		if !seenName[top] {
			seenName[top] = true
			names = append(names, regexp.QuoteMeta(top))
		}
	}
	return pkgs, names
}

// mergeBytes adds confirmation samples; the mean moves only with enough samples for the significance test to apply.
func (m *BenchMetric) mergeBytes(extra []float64) {
	if len(extra) == 0 || len(m.SamplesBytes) == 0 {
		return
	}
	samples := append(append([]float64(nil), m.SamplesBytes...), extra...)
	if limit := 2 * maxBenchCount; len(samples) > limit {
		samples = samples[len(samples)-limit:]
	}
	m.SamplesBytes = samples
	if len(samples) < minSignificanceSamples {
		return
	}
	var sum float64
	for _, v := range samples {
		sum += v
	}
	m.BytesPerOp = int64(sum / float64(len(samples)))
}

func mergeBenchSamples(dst, extra []BenchMetric) []BenchMetric {
	out := append([]BenchMetric(nil), dst...)
	index := make(map[string]int, len(out))
	for i, m := range out {
		index[benchKey(m.Target, m.Name)] = i
	}
	for _, m := range extra {
		i, ok := index[benchKey(m.Target, m.Name)]
		if !ok {
			continue
		}
		samples := append(append([]float64(nil), out[i].SamplesNs...), m.SamplesNs...)
		if limit := 2 * maxBenchCount; len(samples) > limit {
			samples = samples[len(samples)-limit:]
		}
		var sum float64
		for _, v := range samples {
			sum += v
		}
		out[i].SamplesNs = samples
		out[i].NsPerOp = round2(sum / float64(len(samples)))
		out[i].MedianNsOp = round2(medianFloat(samples))
		out[i].mergeBytes(m.SamplesBytes)
		if len(out[i].SamplesTokens) > 0 || len(m.SamplesTokens) > 0 {
			ts := append(append([]float64(nil), out[i].SamplesTokens...), m.SamplesTokens...)
			if limit := 2 * maxBenchCount; len(ts) > limit {
				ts = ts[len(ts)-limit:]
			}
			var tsum float64
			for _, v := range ts {
				tsum += v
			}
			out[i].SamplesTokens = ts
			out[i].TokensPerOp = round2(tsum / float64(len(ts)))
		}
	}
	return out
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

func (commandBenchDriver) RunBench(ctx context.Context, root string, opts BenchOptions) (BenchRun, error) {
	cmdStr := strings.TrimSpace(opts.BenchCmd)
	if cmdStr == "" {
		return BenchRun{}, errors.New("analyze.bench: lang=command requires bench_cmd")
	}
	var all []BenchMetric
	var walls []float64
	var prefixes []string
	for range opts.Count {
		started := time.Now()
		res, err := proc.Run(ctx, proc.Spec{Dir: root, Name: "sh", Args: []string{"-c", cmdStr}})
		elapsedNs := float64(time.Since(started).Nanoseconds())
		if err != nil {
			return BenchRun{}, fmt.Errorf("bench_cmd failed: %s", tailProcOutput(res, err))
		}
		walls = append(walls, elapsedNs)
		stdout := string(res.Stdout)
		if ex := parseAIEnvelopeExtras(strings.TrimSpace(stdout)); ex.PromptPrefix != "" {
			prefixes = append(prefixes, ex.PromptPrefix)
		}
		all = append(all, parseCommandBenchOutput(stdout, elapsedNs)...)
	}
	targets := opts.Targets
	if len(targets) == 0 {
		targets = []string{"command"}
	}
	if len(all) > 0 {
		return BenchRun{Targets: targets, Head: averageBenchMetrics(all), PromptPrefixes: prefixes}, nil
	}
	for i := range walls {
		all = append(all, BenchMetric{Target: targets[0], Name: "command", Iterations: 1, NsPerOp: walls[i]})
	}
	head := averageBenchMetrics(all)
	head[0].Iterations = int64(opts.Count)
	return BenchRun{Targets: targets, Head: head, PromptPrefixes: prefixes}, nil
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

func parseCommandBenchOutput(stdout string, elapsedNs float64) []BenchMetric {
	var out []BenchMetric
	for line := range strings.SplitSeq(stdout, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}") {
			if m, ok := parseCommandJSONMetric(trimmed, elapsedNs); ok {
				out = append(out, m)
				continue
			}
		}
		if m, ok := parseGoBenchLine("command", trimmed); ok {
			out = append(out, m)
		}
	}
	if len(out) == 0 {
		if m, ok := parseCommandJSONMetric(strings.TrimSpace(stdout), elapsedNs); ok {
			out = append(out, m)
		}
	}
	return out
}

func parseCommandJSONMetric(raw string, elapsedNs float64) (BenchMetric, bool) {
	if !strings.HasPrefix(raw, "{") || !strings.HasSuffix(raw, "}") {
		return BenchMetric{}, false
	}
	var m BenchMetric
	if json.Unmarshal([]byte(raw), &m) == nil && m.Name != "" && (m.NsPerOp > 0 || m.TokensPerOp > 0) {
		m.Target = cmp.Or(m.Target, "command")
		if m.NsPerOp <= 0 {
			m.NsPerOp = round2(elapsedNs)
		}
		if m.Iterations <= 0 {
			m.Iterations = 1
		}
		if m.TokensPerOp <= 0 {
			if u, ok := parseUsageEnvelopeJSON(raw, elapsedNs); ok {
				m.TokensPerOp, m.InputTokensOp = u.TokensPerOp, u.InputTokensOp
				m.OutputTokensOp, m.CacheReadTokensOp = u.OutputTokensOp, u.CacheReadTokensOp
			}
		}
		mergeAIEnvelopeIntoMetric(&m, parseAIEnvelopeExtras(raw))
		return m, true
	}
	return parseUsageEnvelopeJSON(raw, elapsedNs)
}

type usageJSON struct {
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	CacheReadTokens  int64 `json:"cache_read_tokens"`
	CacheWriteTokens int64 `json:"cache_creation_tokens"`
}

func (u usageJSON) total() int64 {
	return u.InputTokens + u.OutputTokens + u.CacheReadTokens + u.CacheWriteTokens
}

func parseUsageEnvelopeJSON(raw string, elapsedNs float64) (BenchMetric, bool) {
	var env struct {
		Target      string    `json:"target"`
		Name        string    `json:"name"`
		Skill       string    `json:"skill"`
		ID          string    `json:"id"`
		NsPerOp     float64   `json:"ns_per_op"`
		DurationMS  float64   `json:"duration_ms"`
		TotalTokens int64     `json:"total_tokens"`
		Usage       usageJSON `json:"usage"`
		Report      *struct {
			Skill       string    `json:"skill"`
			DurationMS  float64   `json:"duration_ms"`
			TotalTokens int64     `json:"total_tokens"`
			Usage       usageJSON `json:"usage"`
		} `json:"report"`
	}
	if json.Unmarshal([]byte(raw), &env) != nil {
		return BenchMetric{}, false
	}
	u, total, durMS, name := env.Usage, env.TotalTokens, env.DurationMS, cmp.Or(env.Name, env.Skill, env.ID)
	if u.total() == 0 && total == 0 && env.Report != nil {
		u, total, durMS = env.Report.Usage, env.Report.TotalTokens, cmp.Or(durMS, env.Report.DurationMS)
		name = cmp.Or(name, env.Report.Skill)
	}
	if sum := u.total(); sum > 0 {
		total = sum
	}
	if total <= 0 {
		return BenchMetric{}, false
	}
	nsOp := env.NsPerOp
	if nsOp <= 0 && durMS > 0 {
		nsOp = round2(durMS * 1e6)
	}
	if nsOp <= 0 {
		nsOp = round2(elapsedNs)
	}
	ex := parseAIEnvelopeExtras(raw)
	return BenchMetric{
		Target: cmp.Or(env.Target, "command"), Name: cmp.Or(name, "command"), Iterations: 1, NsPerOp: nsOp,
		TokensPerOp: float64(total), InputTokensOp: float64(u.InputTokens),
		OutputTokensOp: float64(u.OutputTokens), CacheReadTokensOp: float64(u.CacheReadTokens),
		CacheWriteTokensOp: ex.CacheWriteTokens, ReasoningTokensOp: ex.ReasoningTokens,
		TTFTMsOp: ex.TTFTMs, DecodeMsOp: ex.DecodeMs, ToolWaitMsOp: ex.ToolWaitMs,
		ParallelismOp: ex.Parallelism, StageDurationsMS: ex.StageDurations,
	}, true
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

func tokenDeltaBPS(base, curr float64) int {
	if base <= 0 {
		if curr > 0 {
			return 10000
		}
		return 0
	}
	return floatDeltaBPS(base, curr)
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

func round4(v float64) float64 { return math.Round(v*10000) / 10000 }

func tailProcOutput(res proc.Result, err error) string {
	combined := strings.TrimSpace(string(res.Stderr) + "\n" + string(res.Stdout))
	lines := strings.Split(combined, "\n")
	for _, line := range slices.Backward(lines) {
		if s := strings.TrimSpace(line); s != "" {
			return s
		}
	}
	if err != nil {
		return err.Error()
	}
	return "command failed"
}
