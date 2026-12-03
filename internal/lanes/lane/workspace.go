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
	folders := buildWorkspaceFolders(mainDir, lanesRoot, metas, custom)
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

func customWorkspaceFolders(raw json.RawMessage, mainDir, lanesRoot string) []workspaceFolder {
	if len(raw) == 0 {
		return nil
	}
	var existing []workspaceFolder
	if err := json.Unmarshal(raw, &existing); err != nil {
		return nil
	}
	rootCanon := paths.CanonDeep(lanesRoot)
	var keep []workspaceFolder
	for _, f := range existing {
		if f.Path == "" {
			continue
		}
		// VS Code resolves relative folder paths against the workspace file's dir, which is lanesRoot.
		abs := f.Path
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(lanesRoot, abs)
		}
		if paths.SamePath(abs, mainDir) {
			continue
		}
		if paths.Within(paths.CanonDeep(abs), rootCanon) {
			continue
		}
		keep = append(keep, f)
	}
	return keep
}

func buildWorkspaceFolders(mainDir, lanesRoot string, metas []Meta, custom []workspaceFolder) []workspaceFolder {
	repoLabel := cmp.Or(filepath.Base(filepath.Clean(lanesRoot)), filepath.Base(filepath.Clean(mainDir)))
	folders := make([]workspaceFolder, 0, 1+len(metas)+len(custom))
	folders = append(folders, workspaceFolder{Name: repoLabel + " (main)", Path: mainDir})
	sorted := slices.Clone(metas)
	slices.SortFunc(sorted, func(a, b Meta) int { return cmp.Compare(a.Name, b.Name) })
	for _, m := range sorted {
		if m.Path == "" {
			continue
		}
		folders = append(folders, workspaceFolder{Name: "lane: " + m.Name, Path: m.Path})
	}
	return append(folders, custom...)
}
