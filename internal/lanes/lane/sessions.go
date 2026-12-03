package lane

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/edotau/claude-code/internal/platform/paths"
)

const maxCWDProbeLines = 64

// RehomeSessions moves a removed lane's Claude transcripts into the main repo's projects dir without clobbering.
func RehomeSessions(configDir, lanePath, mainDir string) (int, error) {
	if configDir == "" || lanePath == "" || mainDir == "" || paths.SamePath(lanePath, mainDir) {
		return 0, nil
	}
	return rehomeDir(projectDir(configDir, lanePath), projectDir(configDir, mainDir))
}

// RehomeSession moves one session's JSONL and sibling directory from srcDir into mainDir's projects dir.
func RehomeSession(configDir, srcDir, mainDir, sessionID string) (bool, error) {
	if configDir == "" || srcDir == "" || mainDir == "" || !paths.SafeName(sessionID) {
		return false, nil
	}
	dstDir := projectDir(configDir, mainDir)
	if paths.SamePath(srcDir, dstDir) || !paths.IsFile(filepath.Join(srcDir, sessionID+".jsonl")) {
		return false, nil
	}
	if err := os.MkdirAll(dstDir, 0o700); err != nil {
		return false, err
	}
	moved, err := moveSessionFiles(srcDir, dstDir, sessionID)
	removeDirIfEmpty(srcDir)
	return moved, err
}

// RehomeOrphanedSessions moves (or counts when dryRun) transcripts from removed lanes proven to belong under lanesRoot.
func RehomeOrphanedSessions(configDir, lanesRoot, mainDir string, livePaths []string, dryRun bool) (int, error) {
	if configDir == "" || lanesRoot == "" || mainDir == "" {
		return 0, nil
	}
	candidates, err := orphanProjectDirs(configDir, lanesRoot, livePaths)
	if err != nil || len(candidates) == 0 {
		return 0, err
	}
	dstDir := projectDir(configDir, mainDir)
	total := 0
	var errs []error
	for _, srcDir := range candidates {
		if dryRun {
			total += countSessionFiles(srcDir)
			continue
		}
		n, rerr := rehomeDir(srcDir, dstDir)
		total += n
		if rerr != nil {
			errs = append(errs, rerr)
		}
	}
	return total, errors.Join(errs...)
}

// FindSession locates sessionID across live sibling worktrees first, then orphaned lane project dirs for lanesRoot.
func FindSession(configDir, lanesRoot, mainDir, sessionID string, live []Meta) (worktreePath, orphanDir string) {
	if configDir == "" || !paths.SafeName(sessionID) {
		return "", ""
	}
	want := sessionID + ".jsonl"
	if wt := findLiveSession(configDir, mainDir, want, live); wt != "" {
		return wt, ""
	}
	return "", findOrphanSession(configDir, lanesRoot, want, live)
}

func findLiveSession(configDir, mainDir, want string, live []Meta) string {
	for _, m := range live {
		if m.Path == "" || paths.SamePath(m.Path, mainDir) || !paths.IsDir(m.Path) {
			continue
		}
		if paths.IsFile(filepath.Join(projectDir(configDir, m.Path), want)) {
			return m.Path
		}
	}
	// Main-checkout sessions, including ones cleanup already re-homed, resume in mainDir.
	if mainDir != "" && paths.IsDir(mainDir) && paths.IsFile(filepath.Join(projectDir(configDir, mainDir), want)) {
		return mainDir
	}
	return ""
}

func findOrphanSession(configDir, lanesRoot, want string, live []Meta) string {
	if lanesRoot == "" {
		return ""
	}
	livePaths := make([]string, 0, len(live))
	for _, m := range live {
		if m.Path != "" {
			livePaths = append(livePaths, m.Path)
		}
	}
	orphans, _ := orphanProjectDirs(configDir, lanesRoot, livePaths)
	for _, dir := range orphans {
		if paths.IsFile(filepath.Join(dir, want)) {
			return dir
		}
	}
	return ""
}

func projectDir(configDir, repoPath string) string {
	return filepath.Join(configDir, "projects", paths.ProjectSlug(repoPath))
}

func rehomeDir(srcDir, dstDir string) (int, error) {
	if paths.SamePath(srcDir, dstDir) {
		return 0, nil
	}
	ids, err := readSessionIDs(srcDir)
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	if err := os.MkdirAll(dstDir, 0o700); err != nil {
		return 0, err
	}
	moved := 0
	var errs []error
	for _, id := range ids {
		ok, merr := moveSessionFiles(srcDir, dstDir, id)
		if ok {
			moved++
		}
		if merr != nil {
			errs = append(errs, merr)
		}
	}
	removeDirIfEmpty(srcDir)
	return moved, errors.Join(errs...)
}

func moveSessionFiles(srcDir, dstDir, id string) (bool, error) {
	moved, err := moveIfAbsent(filepath.Join(srcDir, id+".jsonl"), filepath.Join(dstDir, id+".jsonl"))
	if err != nil {
		return false, err
	}
	if !moved {
		// The destination already has this transcript; keep the source's subagent data beside its own transcript.
		return false, nil
	}
	if sub := filepath.Join(srcDir, id); paths.IsDir(sub) {
		if _, serr := moveIfAbsent(sub, filepath.Join(dstDir, id)); serr != nil {
			return moved, serr
		}
	}
	return moved, nil
}

func readSessionIDs(dir string) ([]string, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var ids []string
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		if id := strings.TrimSuffix(e.Name(), ".jsonl"); paths.SafeName(id) {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func countSessionFiles(dir string) int {
	ids, _ := readSessionIDs(dir)
	return len(ids)
}

// moveIfAbsent moves src to dst without replacing an existing dst (link+unlink for files); false when dst exists.
func moveIfAbsent(src, dst string) (bool, error) {
	if _, err := os.Lstat(dst); err == nil {
		return false, nil
	}
	info, err := os.Lstat(src)
	if err != nil {
		return false, err
	}
	if info.IsDir() {
		return renameDirIfAbsent(src, dst)
	}
	lerr := os.Link(src, dst)
	if lerr == nil {
		return true, os.Remove(src)
	}
	if errors.Is(lerr, fs.ErrExist) {
		return false, nil
	}
	// Filesystem without hard links: fall back to rename after the Lstat check above.
	if err := os.Rename(src, dst); err != nil {
		return false, err
	}
	return true, nil
}

// renameDirIfAbsent renames a directory; rename(2) refuses a non-empty or non-dir dst, which counts as skipped.
func renameDirIfAbsent(src, dst string) (bool, error) {
	err := os.Rename(src, dst)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, fs.ErrExist) || errors.Is(err, syscall.ENOTDIR) {
		return false, nil
	}
	return false, err
}

func removeDirIfEmpty(dir string) {
	ents, err := os.ReadDir(dir)
	if err == nil && len(ents) == 0 {
		_ = os.Remove(dir)
	}
}

// orphanProjectDirs finds projects/<lanesRootSlug>-* dirs whose JSONL cwd proves they belonged to a gone lane.
func orphanProjectDirs(configDir, lanesRoot string, livePaths []string) ([]string, error) {
	projectsRoot := filepath.Join(configDir, "projects")
	ents, err := os.ReadDir(projectsRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	prefix := paths.ProjectSlug(lanesRoot) + "-"
	rootCanon := paths.CanonDeep(lanesRoot)
	var out []string
	for _, e := range ents {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), prefix) {
			continue
		}
		dir := filepath.Join(projectsRoot, e.Name())
		if isOrphanLaneProject(dir, rootCanon, livePaths) {
			out = append(out, dir)
		}
	}
	return out, nil
}

func isOrphanLaneProject(dir, rootCanon string, livePaths []string) bool {
	cwd := probeDirCWD(dir)
	if cwd == "" || !paths.Within(paths.CanonDeep(cwd), rootCanon) {
		return false
	}
	return !paths.IsDir(cwd) && !isLivePath(cwd, livePaths)
}

func isLivePath(p string, live []string) bool {
	return slices.ContainsFunc(live, func(lp string) bool { return paths.SamePath(p, lp) })
}

func probeDirCWD(dir string) string {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		if cwd := probeFileCWD(filepath.Join(dir, e.Name())); cwd != "" {
			return cwd
		}
	}
	return ""
}

func probeFileCWD(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	r := bufio.NewReader(f)
	for range maxCWDProbeLines {
		line, rerr := r.ReadBytes('\n')
		if len(line) > 0 {
			var rec struct {
				CWD string `json:"cwd"`
			}
			if json.Unmarshal(line, &rec) == nil && strings.TrimSpace(rec.CWD) != "" {
				return rec.CWD
			}
		}
		if errors.Is(rerr, io.EOF) || rerr != nil {
			break
		}
	}
	return ""
}
