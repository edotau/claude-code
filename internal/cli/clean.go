package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/verb"
)

// Ages past which an untouched file counts as left behind; a writer finishes a temp file in seconds.
const (
	cleanTempAge  = time.Hour
	cleanCacheAge = 7 * 24 * time.Hour
	cleanDialWait = 300 * time.Millisecond
)

// cleanKeep lists suffixes never swept: databases, ledgers and lock files (flock holders leave mtime old).
var cleanKeep = []string{".db", ".db-wal", ".db-shm", ".jsonl", ".lock"}

// NewCleanVerb returns the top-level "clean" verb that sweeps stale temporary state or runs --doc-sweep.
func NewCleanVerb() verb.Verb {
	return NewCleanVerbWithGraph(nil)
}

// NewCleanVerbWithGraph returns "clean" bound to gb so --doc-sweep reuses the caller's codegraph backend.
func NewCleanVerbWithGraph(gb GraphBackend) verb.Verb {
	return verb.Verb{
		Name:    "clean",
		Summary: "sweep stale temp, socket, pid and cache state, or comments with --doc-sweep",
		Run: func(ctx context.Context, args []string, streams verb.IO) int {
			return runCleanWith(ctx, gb, args, streams)
		},
	}
}

type cleanCandidate struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
	Bytes  int64  `json:"bytes"`
	Error  string `json:"error,omitempty"`
}

type cleanReport struct {
	StateDir   string           `json:"state_dir"`
	DryRun     bool             `json:"dry_run"`
	Candidates []cleanCandidate `json:"candidates"`
	Bytes      int64            `json:"bytes"`
	Removed    int              `json:"removed"`
}

func cleanUsage(fs *flag.FlagSet) func(io.Writer) {
	return func(w io.Writer) {
		verb.WriteHelpPage(w, "clean", []string{"[flags]", "--doc-sweep [--scan|--dry-run] [subtree...] [flags]"}, verb.FlagItems(verb.FlagRows(fs)), []string{
			"Sweeps under the state directory: temp files older than 1h, sockets with",
			"no listener, pid files of dead processes, cache files older than 7 days.",
			"Pass --doc-sweep to scan or clean comments/docstrings via codegraph lanes.",
		})
	}
}

func runCleanWith(ctx context.Context, gb GraphBackend, args []string, streams verb.IO) int {
	flags := flag.NewFlagSet("clean", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	dryRun := flags.Bool("dry-run", false, "list candidates without deleting (or scan only with --doc-sweep)")
	format := flags.String("format", "text", "output format (text|json; tree|stream with --doc-sweep)")
	docSweep := flags.Bool("doc-sweep", false, "sweep comments/docstrings via codegraph lanes instead of state files")
	scanOnly := flags.Bool("scan", false, "read-only comment scan when --doc-sweep is set")
	subtree := flags.String("subtree", "", "comma-separated subtree targets for --doc-sweep")
	diffRef := flags.String("diff", "", "git diff range for --doc-sweep (e.g. main..HEAD)")
	depth := flags.Int("depth", 1, "codegraph impact depth for --doc-sweep")
	maxLanes := flags.Int("max-lanes", 4, "max concurrent lanes for --doc-sweep")
	tag := flags.String("tag", "DOC_SWEEP", "custom [TAG] label for --doc-sweep memory reports")
	slug := flags.String("slug", "", "optional collector slug for --doc-sweep")
	target := flags.String("target", "", "target branch for --doc-sweep")
	land := flags.Bool("land", false, "fast-forward verified --doc-sweep collector onto target")
	evalSkills := flags.String("eval-skills", "codegraph,problem-solving", "scenario eval suites for --doc-sweep")
	workdir := flags.String("workdir", "", "working directory for --doc-sweep")
	poolProfile := flags.String("pool-profile", "", "agent pool profile for --doc-sweep")
	agentType := flags.String("agent-type", "", "default worker agent type for --doc-sweep")
	pos, code := verb.ParseFlags(flags, args, streams, cleanUsage(flags))
	if code != -1 {
		return code
	}
	if *docSweep {
		return dispatchCleanDocSweep(ctx, gb, cleanDocSweepArgs{
			scan: *scanOnly || *dryRun, dryRun: *dryRun, subtree: *subtree, diffRef: *diffRef,
			depth: *depth, maxLanes: *maxLanes, tag: *tag, slug: *slug, target: *target,
			land: *land, evalSkills: *evalSkills, format: *format, workdir: *workdir,
			poolProfile: *poolProfile, agentType: *agentType, pos: pos,
		}, streams)
	}
	if code := verb.CheckTextJSON(streams, "clean", pos, *format); code != -1 {
		return code
	}
	return runStateClean(*dryRun, *format, streams)
}

type cleanDocSweepArgs struct {
	scan        bool
	dryRun      bool
	subtree     string
	diffRef     string
	depth       int
	maxLanes    int
	tag         string
	slug        string
	target      string
	land        bool
	evalSkills  string
	format      string
	workdir     string
	poolProfile string
	agentType   string
	pos         []string
}

func dispatchCleanDocSweep(ctx context.Context, gb GraphBackend, a cleanDocSweepArgs, streams verb.IO) int {
	if a.scan {
		scanArgs := []string{"--depth", strconv.Itoa(a.depth), "--format", a.format}
		if a.subtree != "" {
			scanArgs = append(scanArgs, "--subtree", a.subtree)
		}
		if a.diffRef != "" {
			scanArgs = append(scanArgs, "--diff", a.diffRef)
		}
		if a.workdir != "" {
			scanArgs = append(scanArgs, "--workdir", a.workdir)
		}
		return runDocSweepScan(ctx, gb, append(scanArgs, a.pos...), streams)
	}
	runArgs := []string{
		"--depth", strconv.Itoa(a.depth), "--max-lanes", strconv.Itoa(a.maxLanes),
		"--tag", a.tag, "--eval-skills", a.evalSkills, "--format", a.format,
	}
	for _, kv := range [][2]string{
		{"--subtree", a.subtree}, {"--diff", a.diffRef}, {"--slug", a.slug},
		{"--target", a.target}, {"--workdir", a.workdir},
		{"--pool-profile", a.poolProfile}, {"--agent-type", a.agentType},
	} {
		if kv[1] != "" {
			runArgs = append(runArgs, kv[0], kv[1])
		}
	}
	if a.land {
		runArgs = append(runArgs, "--land")
	}
	return runDocSweepWorkflow(ctx, gb, append(runArgs, a.pos...), streams)
}

func runStateClean(dryRun bool, format string, streams verb.IO) int {
	stateDir := paths.StateDir()
	found, err := cleanCandidates(stateDir, time.Now())
	if err != nil {
		return verb.FailRuntime(streams, "clean", err)
	}
	report, exit := sweepCandidates(stateDir, found, dryRun)
	if format == "json" {
		if jsonCode := verb.WriteJSONExit(streams, report); jsonCode != verb.ExitOK {
			return jsonCode
		}
		return exit
	}
	printCleanReport(streams.Out, report)
	return exit
}

// sweepCandidates totals the candidates and, unless dryRun, removes each; one failed removal exits runtime.
func sweepCandidates(stateDir string, found []cleanCandidate, dryRun bool) (cleanReport, int) {
	report := cleanReport{StateDir: stateDir, DryRun: dryRun, Candidates: make([]cleanCandidate, 0, len(found))}
	exit := verb.ExitOK
	for _, c := range found {
		report.Bytes += c.Bytes
		if !dryRun {
			err := os.Remove(filepath.Join(stateDir, c.Path))
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				c.Error, exit = err.Error(), verb.ExitRuntime
			} else {
				report.Removed++
			}
		}
		report.Candidates = append(report.Candidates, c)
	}
	return report, exit
}

func printCleanReport(w io.Writer, r cleanReport) {
	for _, c := range r.Candidates {
		line := fmt.Sprintf("%-16s %9d  %s", c.Reason, c.Bytes, c.Path)
		if c.Error != "" {
			line += "  (" + c.Error + ")"
		}
		fmt.Fprintln(w, line)
	}
	if r.DryRun {
		fmt.Fprintf(w, "dry-run: %d candidates, %d bytes under %s\n", len(r.Candidates), r.Bytes, r.StateDir)
		return
	}
	fmt.Fprintf(w, "removed %d of %d, %d bytes listed under %s\n", r.Removed, len(r.Candidates), r.Bytes, r.StateDir)
}

// cleanCandidates walks stateDir without following symlinks; a missing state directory has nothing to sweep.
func cleanCandidates(stateDir string, now time.Time) ([]cleanCandidate, error) {
	out := []cleanCandidate{}
	cacheDir := filepath.Join(stateDir, "cache") + string(filepath.Separator)
	err := filepath.WalkDir(stateDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, fs.ErrNotExist) || errors.Is(walkErr, fs.ErrPermission) {
				return nil // a file removed mid-walk or an unreadable directory is not this sweep's to judge
			}
			return walkErr
		}
		if d.IsDir() || d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		reason := staleReason(path, info, strings.HasPrefix(path, cacheDir), now)
		if reason == "" {
			return nil
		}
		rel, err := filepath.Rel(stateDir, path)
		if err != nil {
			return err
		}
		out = append(out, cleanCandidate{Path: rel, Reason: reason, Bytes: info.Size()})
		return nil
	})
	return out, err
}

// staleReason names why a file is safe to remove, or "" to keep it; anything unrecognised is kept.
func staleReason(path string, info fs.FileInfo, inCache bool, now time.Time) string {
	name := info.Name()
	if slices.ContainsFunc(cleanKeep, func(suffix string) bool { return strings.HasSuffix(name, suffix) }) {
		return ""
	}
	if info.Mode()&fs.ModeSocket != 0 {
		return reasonIf(socketDead(path), "dead socket")
	}
	if !info.Mode().IsRegular() {
		return ""
	}
	age := now.Sub(info.ModTime())
	switch {
	case strings.HasSuffix(name, ".tmp") || strings.Contains(name, ".tmp-"):
		return reasonIf(age > cleanTempAge, "stale temp")
	case strings.HasSuffix(name, ".pid"):
		return reasonIf(pidFileDead(path), "dead pid file")
	case inCache:
		return reasonIf(age > cleanCacheAge, "old cache")
	}
	return ""
}

func reasonIf(stale bool, reason string) string {
	if stale {
		return reason
	}
	return ""
}

// socketDead is true only when the kernel refuses the dial; a timeout or other error keeps the socket.
func socketDead(path string) bool {
	conn, err := net.DialTimeout("unix", path, cleanDialWait)
	if err == nil {
		_ = conn.Close()
		return false
	}
	return errors.Is(err, syscall.ECONNREFUSED)
}

// pidFileDead is true only for a readable pid whose process is gone; EPERM means it runs as another user.
func pidFileDead(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return false
	}
	return proc.PIDDead(pid)
}
