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
)

// Ages past which an untouched file counts as left behind; a writer finishes a temp file in seconds.
const (
	cleanTempAge    = time.Hour
	cleanCacheAge   = 7 * 24 * time.Hour
	cleanDialWait   = 300 * time.Millisecond
	cleanUsageShort = "claude-code clean [--dry-run] [--format text|json]"
)

// cleanKeep lists suffixes never swept: databases, ledgers and lock files (flock holders leave mtime old).
var cleanKeep = []string{".db", ".db-wal", ".db-shm", ".jsonl", ".lock"}

// NewCleanVerb returns the top-level "clean" verb that sweeps stale temporary state.
func NewCleanVerb() Verb {
	return Verb{
		Name:    "clean",
		Summary: "sweep stale temp, socket, pid and cache state",
		Run:     runClean,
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

func printCleanUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: "+cleanUsageShort)
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Sweeps under the state directory: temp files older than 1h, sockets with")
	fmt.Fprintln(w, "no listener, pid files of dead processes, cache files older than 7 days.")
	fmt.Fprintln(w, "Databases, ledgers and lock files are never removed.")
	fmt.Fprintln(w, "--dry-run lists candidates and byte totals without deleting.")
}

func runClean(_ context.Context, args []string, streams IO) int {
	flags := flag.NewFlagSet("clean", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	dryRun := flags.Bool("dry-run", false, "list candidates without deleting")
	format := flags.String("format", "text", "output format (text|json)")
	pos, code := parseFlags(flags, args, streams, printCleanUsage)
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "clean", pos, *format); code != -1 {
		return code
	}
	stateDir := paths.StateDir()
	found, err := cleanCandidates(stateDir, time.Now())
	if err != nil {
		return failRuntime(streams, "clean", err)
	}
	report, exit := sweepCandidates(stateDir, found, *dryRun)
	if *format == "json" {
		if jsonCode := writeJSONExit(streams, report); jsonCode != ExitOK {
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
	exit := ExitOK
	for _, c := range found {
		report.Bytes += c.Bytes
		if !dryRun {
			err := os.Remove(filepath.Join(stateDir, c.Path))
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				c.Error, exit = err.Error(), ExitRuntime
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
	return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}
