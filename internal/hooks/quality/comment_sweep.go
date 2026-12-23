package quality

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/tools/analyze"
)

// DocSweepEnv toggles the quality hook's doc-sweep comment audit (off|1|scan|auto).
const DocSweepEnv = "CLAUDE_CODE_DOC_SWEEP"

func (h *handler) docSweepMode() string {
	raw := strings.TrimSpace(os.Getenv(DocSweepEnv))
	if raw == "" && h.opts.VaultEnv != nil {
		raw = strings.TrimSpace(h.opts.VaultEnv[DocSweepEnv])
	}
	if raw == "" {
		raw = settingsEnvDocSweep(filepath.Join(filepath.Dir(h.stateRoot()), "settings.json"))
	}
	switch strings.ToLower(raw) {
	case "1", "on", "true", "scan":
		return "scan"
	case "auto", "run":
		return "auto"
	default:
		return ""
	}
}

func settingsEnvDocSweep(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var doc struct {
		Env map[string]string `json:"env"`
	}
	if json.Unmarshal(data, &doc) != nil {
		return ""
	}
	return strings.TrimSpace(doc.Env[DocSweepEnv])
}

func (h *handler) docSweepDir(session string) string {
	return filepath.Join(h.stateRoot(), "quality", sessionSlug(session)+".ds")
}

// checkDocSweepEdit scans edited repo files for comment violations when CLAUDE_CODE_DOC_SWEEP is enabled.
func (h *handler) checkDocSweepEdit(ctx context.Context, session string, files []string) []string {
	if h.docSweepMode() == "" || h.err != nil || h.root == "" {
		return nil
	}
	rels := docSweepTargets(h.root, files)
	if len(rels) == 0 {
		return nil
	}
	rep, err := analyze.CheckComments(ctx, analyze.CommentScanOptions{Root: h.root, Paths: rels})
	if err != nil || len(rep.Violations) == 0 {
		return nil
	}
	for _, dirty := range rep.DirtyFiles {
		h.recordDocSweepTouch(session, dirty)
	}
	limit := min(len(rep.Violations), 5)
	notes := make([]string, 0, limit+1)
	for _, v := range rep.Violations[:limit] {
		notes = append(notes, fmt.Sprintf("doc-sweep: %s:%d [%s] %s", v.File, v.StartLine, v.Violation, v.Text))
	}
	if len(rep.Violations) > limit {
		notes = append(notes, fmt.Sprintf("doc-sweep: ... (%d more; run 'claude-code clean --doc-sweep')", len(rep.Violations)-limit))
	}
	return notes
}

func docSweepTargets(root string, files []string) []string {
	var rels []string
	for _, file := range files {
		rel := repoRel(root, file)
		if rel == "" || strings.HasPrefix(rel, "memory/") || analyze.TestSource(file) {
			continue
		}
		rels = append(rels, rel)
	}
	return rels
}

func (h *handler) recordDocSweepTouch(session, rel string) {
	row, err := json.Marshal(queued{Schema: queueSchema, Path: rel})
	if err != nil {
		return
	}
	dir := h.docSweepDir(session)
	if os.MkdirAll(dir, 0o755) != nil {
		return
	}
	sum := sha256.Sum256([]byte(rel))
	_ = fsx.WriteAtomicNoSync(filepath.Join(dir, hex.EncodeToString(sum[:8])+rowExt), row, 0o644)
}

// drainDocSweepStop checks files recorded during the session and reports or launches a detached lane sweep.
func (h *handler) drainDocSweepStop(ctx context.Context, session string) []string {
	mode := h.docSweepMode()
	if mode == "" {
		return nil
	}
	h.ensureConfig()
	if h.err != nil || h.root == "" {
		return nil
	}
	rels := drainQueued(h.docSweepDir(session))
	if len(rels) == 0 {
		return nil
	}
	rep, err := analyze.CheckComments(ctx, analyze.CommentScanOptions{Root: h.root, Paths: rels})
	if err != nil || len(rep.Violations) == 0 {
		return nil
	}
	if mode == "auto" && os.Getenv(subagents.DispatchIDEnv) == "" && spawnDetachedDocSweep(h.root, rep.DirtyFiles) {
		return []string{fmt.Sprintf("doc-sweep: launched background lane sweep for %d comment violation(s) in %d file(s)",
			len(rep.Violations), len(rep.DirtyFiles))}
	}
	return []string{fmt.Sprintf("doc-sweep: %d comment violation(s) in %d file(s) — run 'claude-code clean --doc-sweep'",
		len(rep.Violations), len(rep.DirtyFiles))}
}

// drainQueued claims and clears the paths queued under dir.
func drainQueued(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return nil
	}
	var rels []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), rowExt) {
			continue
		}
		p := filepath.Join(dir, e.Name())
		data, rerr := os.ReadFile(p)
		_ = os.Remove(p)
		if rerr != nil {
			continue
		}
		var row queued
		if json.Unmarshal(data, &row) == nil && row.Schema == queueSchema && row.Path != "" {
			rels = append(rels, row.Path)
		}
	}
	return rels
}

func spawnDetachedDocSweep(root string, dirtyFiles []string) bool {
	if len(dirtyFiles) == 0 {
		return false
	}
	bin := filepath.Join(paths.ConfigDir(), "bin", "claude-code")
	if _, err := os.Stat(bin); err != nil {
		found, lerr := exec.LookPath("claude-code")
		if lerr != nil {
			return false
		}
		bin = found
	}
	args := append([]string{"clean", "--doc-sweep", "--workdir", root, "--depth", "0"}, dirtyFiles...)
	cmd := exec.Command(bin, args...)
	cmd.Dir = root
	proc.PrepareDetached(cmd)
	if err := cmd.Start(); err != nil {
		return false
	}
	_ = cmd.Process.Release()
	return true
}
