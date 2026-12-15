package quality

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/tools/codegraph/layers"
)

func (h *handler) surfaceDir(session string) string {
	return filepath.Join(h.stateRoot(), "quality", sessionSlug(session)+".s")
}

// recordSurfaceTouch queues a repo-relative edited path when it matches any declared layers.toml surface.
func (h *handler) recordSurfaceTouch(session, file string) {
	if !h.hasRules {
		return
	}
	rel := repoRel(h.root, file)
	if rel == "" || len(layers.SurfacesFor(h.rules, []string{rel})) == 0 {
		return
	}
	row, err := json.Marshal(queued{Schema: queueSchema, Path: rel})
	if err != nil {
		return
	}
	dir := h.surfaceDir(session)
	if os.MkdirAll(dir, 0o755) != nil {
		return
	}
	sum := sha256.Sum256([]byte(rel))
	_ = fsx.WriteAtomicNoSync(filepath.Join(dir, hex.EncodeToString(sum[:8])+rowExt), row, 0o644)
}

// drainSurfaceReminders claims and clears recorded surface touches for Stop and formats verification reminders.
func (h *handler) drainSurfaceReminders(session string) []string {
	h.ensureConfig()
	if !h.hasRules {
		return nil
	}
	dir := h.surfaceDir(session)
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
	surfaces := layers.SurfacesFor(h.rules, rels)
	if len(surfaces) == 0 {
		return nil
	}
	lines := make([]string, 0, len(surfaces))
	for _, s := range surfaces {
		detail := strings.Join(s.Run, "; ")
		if detail == "" {
			detail = strings.Join(s.Verify, ", ")
		}
		lines = append(lines, "also verify surface "+s.Name+" ("+detail+")")
	}
	return lines
}
