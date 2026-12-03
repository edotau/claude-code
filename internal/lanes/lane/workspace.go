package lane

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/edotau/claude-code/internal/lanes/gitx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

type workspaceFolder struct {
	Name string `json:"name,omitempty"`
	Path string `json:"path"`
}

// WorkspacePath is the repo's multi-root VS Code workspace file inside lanesRoot.
func WorkspacePath(lanesRoot string) string {
	if lanesRoot == "" {
		return ""
	}
	return filepath.Join(lanesRoot, filepath.Base(filepath.Clean(lanesRoot))+".code-workspace")
}

// SyncWorkspace writes the store's .code-workspace listing main plus active lanes, preserving custom keys and folders.
func (s *Store) SyncWorkspace(ctx context.Context) (string, bool, error) {
	return SyncWorkspaceAt(ctx, s.MainDir, s.LanesRoot, false)
}

// SyncWorkspaceAt updates lanesRoot's .code-workspace; onlyIfExists skips creating a brand-new file during sweeps.
func SyncWorkspaceAt(ctx context.Context, mainDir, lanesRoot string, onlyIfExists bool) (string, bool, error) {
	wsPath := WorkspacePath(lanesRoot)
	if wsPath == "" || mainDir == "" {
		return "", false, nil
	}
	raw, err := os.ReadFile(wsPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return wsPath, false, err
		}
		if onlyIfExists {
			return wsPath, false, nil
		}
	}
	store := &Store{MainDir: mainDir, LanesRoot: lanesRoot, Git: gitx.New(mainDir)}
	metas, err := store.List(ctx)
	if err != nil {
		return wsPath, false, err
	}
	data, err := renderWorkspace(raw, mainDir, lanesRoot, metas)
	if err != nil {
		return wsPath, false, err
	}
	if err := os.MkdirAll(lanesRoot, 0o755); err != nil {
		return wsPath, false, err
	}
	changed, err := paths.WriteIfChanged(wsPath, data, 0o644)
	return wsPath, changed, err
}

func renderWorkspace(existing []byte, mainDir, lanesRoot string, metas []Meta) ([]byte, error) {
	doc := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(existing)) > 0 {
		// VS Code workspaces are JSONC; an unparseable file is left untouched rather than reset.
		if err := json.Unmarshal(textutil.StripJSONC(existing), &doc); err != nil {
			return nil, fmt.Errorf("parse workspace file: %w", err)
		}
		if doc == nil {
			return nil, errors.New("parse workspace file: top level is null, want an object")
		}
	}
	custom := customWorkspaceFolders(doc["folders"], mainDir, lanesRoot)
	folders, err := buildWorkspaceFolders(mainDir, lanesRoot, metas, custom)
	if err != nil {
		return nil, err
	}
	encFolders, err := json.Marshal(folders)
	if err != nil {
		return nil, err
	}
	doc["folders"] = encFolders
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

func customWorkspaceFolders(raw json.RawMessage, mainDir, lanesRoot string) []json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var existing []json.RawMessage
	if err := json.Unmarshal(raw, &existing); err != nil {
		return nil
	}
	rootCanon := paths.CanonDeep(lanesRoot)
	var keep []json.RawMessage
	for _, entry := range existing {
		if isManagedWorkspaceFolder(entry, mainDir, lanesRoot, rootCanon) {
			continue
		}
		keep = append(keep, entry)
	}
	return keep
}

// isManagedWorkspaceFolder classifies main and lane path entries; URI and custom path entries stay untouched.
func isManagedWorkspaceFolder(entry json.RawMessage, mainDir, lanesRoot, rootCanon string) bool {
	var f workspaceFolder
	if err := json.Unmarshal(entry, &f); err != nil || f.Path == "" {
		return false
	}
	abs := f.Path
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(lanesRoot, abs)
	}
	return paths.SamePath(abs, mainDir) || paths.Within(paths.CanonDeep(abs), rootCanon)
}

func buildWorkspaceFolders(mainDir, lanesRoot string, metas []Meta, custom []json.RawMessage) ([]json.RawMessage, error) {
	repoLabel := cmp.Or(filepath.Base(filepath.Clean(lanesRoot)), filepath.Base(filepath.Clean(mainDir)))
	managed := make([]workspaceFolder, 0, 1+len(metas))
	managed = append(managed, workspaceFolder{Name: repoLabel + " (main)", Path: mainDir})
	sorted := slices.Clone(metas)
	slices.SortFunc(sorted, func(a, b Meta) int { return cmp.Compare(a.Name, b.Name) })
	for _, m := range sorted {
		if m.Path != "" {
			managed = append(managed, workspaceFolder{Name: "lane: " + m.Name, Path: m.Path})
		}
	}
	out := make([]json.RawMessage, 0, len(managed)+len(custom))
	for _, f := range managed {
		raw, err := json.Marshal(f)
		if err != nil {
			return nil, err
		}
		out = append(out, raw)
	}
	return append(out, custom...), nil
}
