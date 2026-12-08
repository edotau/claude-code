package migrate

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/platform/fsx"
)

// Discover scans all present vendor directories and returns names/counts without exposing secret values.
func Discover(env Env, opts Options) (Inventory, error) {
	var inv Inventory
	for _, v := range AllVendors() {
		dir := env.vendorDir(v)
		if !dirExists(dir) && (v != VendorVSCode || env.WorkspaceDir == "") {
			continue
		}
		b, _, err := ReadVendor(env, v, opts)
		if err != nil {
			return Inventory{}, fmt.Errorf("discover %s: %w", v, err)
		}
		vi := VendorInventory{Vendor: v, Root: dir}
		for _, m := range b.MCPServers {
			vi.MCPServers = append(vi.MCPServers, m.Server.Name)
		}
		for _, s := range b.Skills {
			vi.Skills = append(vi.Skills, s.Name)
		}
		for _, c := range b.Commands {
			vi.Commands = append(vi.Commands, c.Name)
		}
		for _, a := range b.Subagents {
			vi.Subagents = append(vi.Subagents, a.Name)
		}
		for _, r := range b.Rules {
			vi.Rules = append(vi.Rules, r.Name)
		}
		if len(vi.MCPServers)+len(vi.Skills)+len(vi.Commands)+len(vi.Subagents)+len(vi.Rules) > 0 {
			inv.Vendors = append(inv.Vendors, vi)
		}
	}
	return inv, nil
}

// Plan reads opts.From vendors, merges them into a neutral Bundle, and plans writes for opts.To vendors.
func Plan(env Env, opts Options) (PlanResult, error) {
	if len(opts.From) == 0 || len(opts.To) == 0 {
		return PlanResult{}, fmt.Errorf("migrate: both From and To vendors are required")
	}
	merged := Bundle{}
	var rep loss.Report
	var warnings []string
	for _, src := range uniqueVendors(opts.From) {
		if !ValidVendor(src) {
			return PlanResult{}, fmt.Errorf("migrate: unknown source vendor %q", src)
		}
		b, r, err := ReadVendor(env, src, opts)
		if err != nil {
			return PlanResult{}, err
		}
		merged.Sources = append(merged.Sources, src)
		merged.MCPServers = append(merged.MCPServers, b.MCPServers...)
		merged.Skills = append(merged.Skills, b.Skills...)
		merged.Commands = append(merged.Commands, b.Commands...)
		merged.Subagents = append(merged.Subagents, b.Subagents...)
		merged.Rules = append(merged.Rules, b.Rules...)
		if b.Config != nil && merged.Config == nil {
			merged.Config = b.Config
		}
		rep = rep.With(r.Items...)
	}
	if opts.effectiveScope() != ScopeUser {
		for _, m := range merged.MCPServers {
			if m.Scope == ScopeWorkspace {
				warnings = append(warnings, "workspace MCP server "+m.Server.Name+" will apply globally if written to user scope")
			}
		}
	}
	var allOps []FileOp
	for _, dst := range uniqueVendors(opts.To) {
		if !ValidVendor(dst) {
			return PlanResult{}, fmt.Errorf("migrate: unknown target vendor %q", dst)
		}
		ops, r, err := PlanVendorWrites(env, dst, merged, opts)
		if err != nil {
			return PlanResult{}, err
		}
		allOps = append(allOps, ops...)
		rep = rep.With(r.Items...)
	}
	return PlanResult{From: opts.From, To: opts.To, Ops: allOps, Loss: rep, Warnings: warnings}, nil
}

type rollbackEntry struct {
	Target  string      `json:"target"`
	Backup  string      `json:"backup,omitempty"` // empty means Target was newly created and should be removed
	Created bool        `json:"created"`
	Mode    os.FileMode `json:"mode,omitempty"` // the replaced file's permission bits, restored with it
	Link    string      `json:"link,omitempty"` // where a replaced symlink pointed
	Dirs    []string    `json:"dirs,omitempty"` // parent directories this run created, deepest first
}

type rollbackManifest struct {
	RunID   string          `json:"run_id"`
	Created string          `json:"created"`
	Entries []rollbackEntry `json:"entries"`
}

// Apply executes a PlanResult atomically, recording backups under backupRoot/<run-id>/ for Rollback.
func Apply(plan PlanResult, backupRoot string) (ApplyResult, error) {
	runID := time.Now().UTC().Format("20060102T150405.000Z")
	backupDir := filepath.Join(backupRoot, runID)
	manifest := rollbackManifest{RunID: runID, Created: time.Now().UTC().Format(time.RFC3339)}
	var appliedPaths []string

	for i, op := range plan.Ops {
		entry, err := backupTarget(op.Path, backupDir, i)
		if err != nil {
			return ApplyResult{}, err
		}
		manifest.Entries = append(manifest.Entries, entry)
		if err := applyOneOp(op, entry.Mode); err != nil {
			return ApplyResult{}, err
		}
		appliedPaths = append(appliedPaths, op.Path)
	}
	if err := os.MkdirAll(backupDir, 0o755); err != nil {
		return ApplyResult{}, err
	}
	rawManifest, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return ApplyResult{}, err
	}
	if err := fsx.WriteAtomic(filepath.Join(backupDir, "manifest.json"), append(rawManifest, '\n'), 0o644); err != nil {
		return ApplyResult{}, err
	}
	return ApplyResult{RunID: runID, BackupDir: backupDir, Applied: len(appliedPaths), Paths: appliedPaths}, nil
}

func backupTarget(target, backupDir string, idx int) (rollbackEntry, error) {
	info, err := os.Lstat(target)
	if os.IsNotExist(err) {
		return rollbackEntry{Target: target, Created: true, Dirs: missingParents(target)}, nil
	}
	if err != nil {
		return rollbackEntry{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		link, err := os.Readlink(target)
		return rollbackEntry{Target: target, Link: link}, err
	}
	if info.IsDir() {
		return rollbackEntry{Target: target, Created: false}, nil
	}
	raw, err := os.ReadFile(target)
	if err != nil {
		return rollbackEntry{}, err
	}
	dst := filepath.Join(backupDir, fmt.Sprintf("%03d_%s", idx, filepath.Base(target)))
	// A vendor config may hold literal tokens, so its backup is owner-only whatever the source's mode.
	if err := fsx.WriteAtomic(dst, raw, 0o600); err != nil {
		return rollbackEntry{}, err
	}
	return rollbackEntry{Target: target, Backup: dst, Created: false, Mode: info.Mode().Perm()}, nil
}

// missingParents lists target's parent directories that do not exist yet, deepest first.
func missingParents(target string) []string {
	var dirs []string
	for dir := filepath.Dir(target); ; dir = filepath.Dir(dir) {
		if _, err := os.Lstat(dir); err == nil || dir == filepath.Dir(dir) {
			return dirs
		}
		dirs = append(dirs, dir)
	}
}

// applyOneOp keeps a replaced file's permission bits (existing is zero for a new file).
func applyOneOp(op FileOp, existing os.FileMode) error {
	switch op.Action {
	case OpWrite:
		return fsx.WriteAtomic(op.Path, op.Content, cmp.Or(existing, 0o644))
	case OpSymlink:
		if err := os.MkdirAll(filepath.Dir(op.Path), 0o755); err != nil {
			return err
		}
		_ = os.Remove(op.Path)
		return os.Symlink(op.SourceDir, op.Path)
	case OpCopyDir:
		return copyDirTree(op.SourceDir, op.Path)
	default:
		return fmt.Errorf("migrate: unknown op action %q", op.Action)
	}
}

func copyDirTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer func() { _ = in.Close() }()
		data, err := io.ReadAll(in)
		if err != nil {
			return err
		}
		return fsx.WriteAtomic(target, data, info.Mode().Perm())
	})
}

// Rollback reverses a previous Apply run using its backupDir/manifest.json.
func Rollback(backupDir string) error {
	raw, err := os.ReadFile(filepath.Join(backupDir, "manifest.json"))
	if err != nil {
		return fmt.Errorf("read rollback manifest: %w", err)
	}
	var manifest rollbackManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return fmt.Errorf("parse rollback manifest: %w", err)
	}
	for i := len(manifest.Entries) - 1; i >= 0; i-- {
		if err := rollbackOne(manifest.Entries[i]); err != nil {
			return err
		}
	}
	return nil
}

func rollbackOne(e rollbackEntry) error {
	switch {
	case e.Created:
		if strings.TrimSpace(e.Target) != "" {
			_ = os.RemoveAll(e.Target)
		}
		for _, dir := range e.Dirs {
			_ = os.Remove(dir) // fails on a directory that gained other content, which is then kept
		}
		return nil
	case e.Link != "":
		_ = os.Remove(e.Target)
		return os.Symlink(e.Link, e.Target)
	case e.Backup == "":
		return nil
	}
	data, err := os.ReadFile(e.Backup)
	if err != nil {
		return err
	}
	return fsx.WriteAtomic(e.Target, data, cmp.Or(e.Mode, 0o644))
}
