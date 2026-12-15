package gemini

import (
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/core/subagents"
)

// poolTree starts the name of every fan-out worktree; a project left for a removed one has no further use.
const poolTree = ".pool-"

// agyProject is the part of a project file that says where its shell starts: the first resource's folder.
type agyProject struct {
	ID        string `json:"id"`
	Resources struct {
		List []struct {
			Folder string `json:"folderUri"`
			Git    struct {
				Folder string `json:"folderUri"`
			} `json:"gitFolder"`
		} `json:"resources"`
	} `json:"projectResources"`
}

// folder is the directory agy starts the project's shell in, or "" when it names none.
func (p agyProject) folder() string {
	if len(p.Resources.List) == 0 {
		return ""
	}
	first := p.Resources.List[0]
	raw := first.Folder
	if raw == "" {
		raw = first.Git.Folder
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "file" {
		return ""
	}
	return filepath.Clean(u.Path)
}

// projectArgs puts the run in its work directory's project; agy's shared default starts the shell in another checkout.
func projectArgs(spec subagents.LaunchSpec) []string {
	if spec.Workdir == "" || spec.SessionID != "" {
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return []string{"--new-project"}
	}
	if id := projectFor(filepath.Join(home, ".gemini", "config", "projects"), spec.Workdir); id != "" {
		return []string{"--project", id}
	}
	return []string{"--new-project"}
}

// projectFor returns the project in dir whose shell starts in workdir, and removes those of fan-out trees now gone.
func projectFor(dir, workdir string) string {
	files, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	want, found := filepath.Clean(workdir), ""
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		var p agyProject
		if json.Unmarshal(raw, &p) != nil || p.ID == "" {
			continue
		}
		folder := p.folder()
		if folder == want {
			found = p.ID
			continue
		}
		if !strings.HasPrefix(filepath.Base(folder), poolTree) {
			continue
		}
		if _, err := os.Stat(folder); errors.Is(err, os.ErrNotExist) {
			_ = os.Remove(file)
		}
	}
	return found
}
