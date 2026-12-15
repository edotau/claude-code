package analyze

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/platform/proc"
)

// ProfileMode selects how much runtime, compiler, and AI profiling analyze.bench collects.
type ProfileMode string

const (
	ProfileOff  ProfileMode = "off"
	ProfileAuto ProfileMode = "auto"
	ProfileDeep ProfileMode = "deep"
	ProfileAI   ProfileMode = "ai"
)

// ProfileDigest holds distilled CPU, allocation, compiler-escape, contention, and tactic cards for LLM optimizers.
type ProfileDigest struct {
	Mode             string           `json:"mode"`
	BottleneckClass  string           `json:"bottleneck_class,omitempty"`
	TailJitterRatio  float64          `json:"tail_jitter_ratio,omitempty"`
	CPUHotspots      []string         `json:"cpu_hotspots,omitempty"`
	AllocHotspots    []string         `json:"alloc_hotspots,omitempty"`
	DiffHotspots     []string         `json:"diff_hotspots,omitempty"`
	MutexHotspots    []string         `json:"mutex_hotspots,omitempty"`
	CompilerHints    []string         `json:"compiler_hints,omitempty"`
	TelemetryWeights map[string]int   `json:"telemetry_weights,omitempty"`
	Runtime          *RuntimeSnapshot `json:"runtime,omitempty"`
	TailTracePath    string           `json:"tail_trace_path,omitempty"`
	SuggestedTactics []string         `json:"suggested_tactics,omitempty"`
}

func normalizeProfileMode(raw string) ProfileMode {
	switch ProfileMode(strings.ToLower(strings.TrimSpace(raw))) {
	case ProfileAuto:
		return ProfileAuto
	case ProfileDeep:
		return ProfileDeep
	case ProfileAI:
		return ProfileAI
	default:
		return ProfileOff
	}
}

func applyBenchProfile(
	ctx context.Context, rep *BenchReport, run BenchRun, opts BenchOptions, lang BenchLang, recorder *FlightTailRecorder,
) {
	mode := normalizeProfileMode(opts.Profile)
	if mode == ProfileOff {
		return
	}
	rep.AIProfile = analyzeAIProfile(rep, run, opts)
	if mode != ProfileAI {
		dig := buildProfileDigest(ctx, mode, rep, run, opts, lang, recorder)
		rep.Profile = dig
	}
	rep.ProfileCards = buildProfileCards(rep.Profile, rep.AIProfile, rep.CherryPick)
}

func buildProfileDigest(
	ctx context.Context, mode ProfileMode, rep *BenchReport, run BenchRun, opts BenchOptions, lang BenchLang,
	recorder *FlightTailRecorder,
) *ProfileDigest {
	dig := &ProfileDigest{
		Mode:            string(mode),
		TailJitterRatio: maxSampleJitterRatio(rep.Metrics),
	}
	if weights := readTelemetryWeights(opts.StateDir); len(weights) > 0 {
		dig.TelemetryWeights = weights
	}
	if mode == ProfileDeep {
		snap := CaptureRuntimeSnapshot()
		dig.Runtime = &snap
	}
	if dig.TailJitterRatio > 2.2 && recorder != nil {
		tracePath := filepath.Join(opts.StateDir, "benchmarks", rep.Suite, "tail-trace.out")
		if written, err := recorder.SnapshotTo(tracePath); err == nil && written != "" {
			dig.TailTracePath = written
		}
	}
	runHeavy := lang == LangGo && (mode == ProfileDeep || (mode == ProfileAuto && opts.Count >= 2))
	if runHeavy && len(rep.Metrics) > 0 {
		collectGoPprofAndEscape(ctx, mode, dig, rep, opts)
	}
	dig.BottleneckClass = classifyBottleneck(rep.Metrics, dig)
	dig.SuggestedTactics = synthesizeTactics(dig, rep.AIProfile)
	return dig
}

func collectGoPprofAndEscape(
	ctx context.Context, mode ProfileMode, dig *ProfileDigest, rep *BenchReport, opts BenchOptions,
) {
	top, benchExpr := pickProfileTargetExpr(rep.Metrics)
	if top.Name == "" || top.Target == "" {
		return
	}
	profDir := filepath.Join(benchBinDir(opts), "profiles")
	if err := os.MkdirAll(profDir, 0o700); err != nil {
		return
	}
	headCPU := filepath.Join(profDir, "head-cpu.pprof")
	headMem := filepath.Join(profDir, "head-mem.pprof")
	headMutex := filepath.Join(profDir, "head-mutex.pprof")
	prevCPU := filepath.Join(profDir, "base-cpu.pprof")
	if runGoProfileSample(ctx, opts, top.Target, benchExpr, headCPU, headMem, headMutex, mode == ProfileDeep) == nil {
		dig.CPUHotspots = parsePprofTop(ctx, opts.Root, headCPU, "", 5)
		dig.AllocHotspots = parsePprofTop(ctx, opts.Root, headMem, "", 5)
		if mode == ProfileDeep {
			dig.MutexHotspots = parsePprofTop(ctx, opts.Root, headMutex, "", 5)
		}
		if opts.buildsBase() {
			copyFileQuiet(headCPU, prevCPU)
		} else if _, err := os.Stat(prevCPU); err == nil {
			dig.DiffHotspots = parsePprofTop(ctx, opts.Root, headCPU, prevCPU, 5)
		}
	}
	dig.CompilerHints = collectCompilerEscapeHints(ctx, opts.Root, top.Target, 8)
}

func pickProfileTargetExpr(metrics []BenchMetric) (BenchMetric, string) {
	top := pickTopMetric(metrics)
	if top.Name == "" {
		return top, ""
	}
	names := []string{regexp.QuoteMeta(top.Name)}
	var topMem BenchMetric
	for _, m := range metrics {
		if m.Target == top.Target && (m.BytesPerOp > topMem.BytesPerOp || (m.BytesPerOp == topMem.BytesPerOp && m.AllocsPerOp > topMem.AllocsPerOp)) {
			topMem = m
		}
	}
	if topMem.Name != "" && topMem.Name != top.Name && (topMem.BytesPerOp > 0 || topMem.AllocsPerOp > 0) {
		names = append(names, regexp.QuoteMeta(topMem.Name))
	}
	return top, "^(" + strings.Join(names, "|") + ")$"
}

func runGoProfileSample(
	ctx context.Context, opts BenchOptions, target, benchExpr, cpuPath, memPath, mutexPath string, deep bool,
) error {
	bt := cmp.Or(strings.TrimSpace(opts.BenchTime), "100ms")
	if binPath := findExistingHeadBinary(opts, target); binPath != "" {
		args := []string{
			"-test.run=^$", "-test.bench=" + benchExpr, "-test.benchtime=" + bt, "-test.count=1",
			"-test.cpuprofile=" + cpuPath, "-test.memprofile=" + memPath,
		}
		if deep {
			args = append(args, "-test.mutexprofile="+mutexPath)
		}
		_, err := proc.Run(ctx, proc.Spec{Dir: filepath.Join(opts.Root, relPkgDir(target)), Name: binPath, Args: args})
		return err
	}
	args := []string{
		"test", "-run=^$", "-bench=" + benchExpr, "-benchtime=" + bt, "-count=1",
		"-cpuprofile=" + cpuPath, "-memprofile=" + memPath,
	}
	if deep {
		args = append(args, "-mutexprofile="+mutexPath)
	}
	args = append(args, "./"+relPkgDir(target))
	_, err := proc.Run(ctx, proc.Spec{Dir: opts.Root, Name: "go", Args: args})
	return err
}

func findExistingHeadBinary(opts BenchOptions, target string) string {
	dir := benchBinDir(opts)
	for _, sub := range []string{"head", "base"} {
		cand := binaryPath(filepath.Join(dir, sub), target)
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	return ""
}

func relPkgDir(target string) string {
	clean := strings.TrimPrefix(strings.TrimSpace(target), "github.com/edotau/claude-code/")
	return strings.TrimPrefix(clean, "./")
}

func parsePprofTop(ctx context.Context, root, profPath, diffBase string, limit int) []string {
	if _, err := os.Stat(profPath); err != nil {
		return nil
	}
	args := []string{"tool", "pprof", "-top", "-lines", fmt.Sprintf("-nodecount=%d", limit)}
	if diffBase != "" {
		args = append(args, "-diff_base="+diffBase)
	}
	args = append(args, profPath)
	res, err := proc.Run(ctx, proc.Spec{Dir: root, Name: "go", Args: args})
	if err != nil {
		return nil
	}
	var out []string
	started := false
	for line := range strings.SplitSeq(string(res.Stdout), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "flat") && strings.Contains(trimmed, "cum") {
			started = true
			continue
		}
		if !started || trimmed == "" || isProfilerNoiseFrame(trimmed) {
			continue
		}
		out = append(out, collapseSpaces(trimmed))
		if len(out) >= limit {
			break
		}
	}
	return out
}

func isProfilerNoiseFrame(line string) bool {
	return strings.Contains(line, "runtime/pprof.") ||
		strings.Contains(line, "compress/flate.") ||
		strings.Contains(line, "compress/gzip.") ||
		strings.HasPrefix(line, "0 0%")
}

func collectCompilerEscapeHints(ctx context.Context, root, target string, limit int) []string {
	pkg := "./" + relPkgDir(target)
	res, err := proc.Run(ctx, proc.Spec{Dir: root, Name: "go", Args: []string{"build", "-gcflags=-m=2", pkg}})
	if err != nil && len(res.Stderr) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for line := range strings.SplitSeq(string(res.Stderr), "\n") {
		trimmed := strings.TrimSpace(line)
		if !isActionableCompilerRemark(trimmed) {
			continue
		}
		if !seen[trimmed] {
			seen[trimmed] = true
			out = append(out, trimmed)
			if len(out) >= limit {
				break
			}
		}
	}
	return out
}

func isActionableCompilerRemark(line string) bool {
	if strings.Contains(line, "_test.go:") || !strings.Contains(line, ".go:") {
		return false
	}
	return strings.Contains(line, "escapes to heap") ||
		strings.Contains(line, "moved to heap:") ||
		strings.Contains(line, "leaking param:") ||
		strings.Contains(line, "exceeds budget")
}

func pickTopMetric(metrics []BenchMetric) BenchMetric {
	var best BenchMetric
	for _, m := range metrics {
		if m.NsPerOp > best.NsPerOp {
			best = m
		}
	}
	return best
}

func maxSampleJitterRatio(metrics []BenchMetric) float64 {
	var worst float64
	for _, m := range metrics {
		if len(m.SamplesNs) < 2 {
			continue
		}
		med := medianFloat(m.SamplesNs)
		if med <= 0 {
			continue
		}
		peak := slices.Max(m.SamplesNs)
		if ratio := peak / med; ratio > worst {
			worst = ratio
		}
	}
	return round2(worst)
}

func classifyBottleneck(metrics []BenchMetric, dig *ProfileDigest) string {
	if len(dig.MutexHotspots) > 0 || dig.TailJitterRatio > 2.2 {
		return "lock_wait_bound"
	}
	for _, h := range dig.CPUHotspots {
		if strings.Contains(h, "runtime.mallocgc") || strings.Contains(h, "runtime.scanobject") {
			return "alloc_gc_bound"
		}
	}
	var totalNs float64
	var totalAllocs int64
	for _, m := range metrics {
		totalNs += m.NsPerOp
		totalAllocs += m.AllocsPerOp
	}
	if totalAllocs > 0 && totalNs > 0 && float64(totalAllocs)/(totalNs/1000) > 1.5 {
		return "alloc_gc_bound"
	}
	if len(dig.CompilerHints) > 0 && totalAllocs > 0 {
		return "alloc_gc_bound"
	}
	if totalAllocs == 0 && totalNs > 5000 {
		return "compute_branch_bound"
	}
	return "cache_memory_bound"
}

func readTelemetryWeights(stateDir string) map[string]int {
	if strings.TrimSpace(stateDir) == "" {
		return nil
	}
	matches, err := filepath.Glob(filepath.Join(stateDir, "telemetry", "*.jsonl"))
	if err != nil || len(matches) == 0 {
		return nil
	}
	slices.Sort(matches)
	raw := readFileTail(matches[len(matches)-1], 64<<10)
	if len(raw) == 0 {
		return nil
	}
	counts := map[string]int{}
	for line := range strings.SplitSeq(string(raw), "\n") {
		var row struct {
			Module string `json:"module"`
		}
		if json.Unmarshal([]byte(line), &row) == nil && row.Module != "" {
			counts[row.Module]++
		}
	}
	if len(counts) == 0 {
		return nil
	}
	return counts
}

func readFileTail(path string, maxBytes int64) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || info.Size() == 0 {
		return nil
	}
	if info.Size() > maxBytes {
		_, _ = f.Seek(info.Size()-maxBytes, io.SeekStart)
	}
	raw, _ := io.ReadAll(f)
	return raw
}

func synthesizeTactics(dig *ProfileDigest, ai *AIProfileSummary) []string {
	var out []string
	switch dig.BottleneckClass {
	case "alloc_gc_bound":
		out = append(out, "pre-size slices/maps, reuse scratch buffers [:0] with hysteresis, or write into caller buffer to stop heap escape")
	case "lock_wait_bound":
		out = append(out, "steal drained slices under lock and process outside, or publish immutable snapshots via atomic.Pointer")
	case "cache_memory_bound":
		out = append(out, "flatten pointer graphs into contiguous slices or uint32 handles and keep hot struct fields together")
	case "compute_branch_bound":
		out = append(out, "hoist loop invariants, add ASCII byte lookup tables, or outline cold error branches with //go:noinline")
	}
	for _, h := range dig.CompilerHints {
		if strings.Contains(h, "exceeds budget") {
			out = append(out, "outline cold branch into //go:noinline helper so hot caller fits Go's 80-node inline budget")
			break
		}
	}
	if ai != nil {
		out = append(out, ai.Insights...)
	}
	return out
}

func collapseSpaces(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func copyFileQuiet(src, dst string) {
	raw, err := os.ReadFile(src)
	if err == nil {
		_ = os.WriteFile(dst, raw, 0o600)
	}
}
