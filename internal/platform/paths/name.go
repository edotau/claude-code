package paths

import (
	"os"
	"path/filepath"
	"strings"
)

// homeName is the plans folder for work outside any repository.
const homeName = "home"

// RepoName names a repository for per-repo folders: origin's repository name, else the main checkout's folder.
func RepoName(repoRoot string) string {
	if repoRoot == "" {
		return homeName
	}
	main := repoRoot
	if common, err := GitCommonDir(repoRoot); err == nil {
		if name := originName(filepath.Join(common, "config")); name != "" {
			return name
		}
		// A linked worktree shares its main checkout's name, so every lane of one repo files plans together.
		if filepath.Base(common) == ".git" {
			main = filepath.Dir(common)
		}
	}
	if name := strings.TrimLeft(filepath.Base(main), "."); name != "" && name != string(filepath.Separator) {
		return name
	}
	return homeName
}

// originName reads the last path segment of origin's URL from a git config file; "" when there is none.
func originName(configPath string) string {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return ""
	}
	inOrigin := false
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			inOrigin = line == `[remote "origin"]`
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !inOrigin || !ok || strings.TrimSpace(key) != "url" {
			continue
		}
		url := strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(value), "/"), ".git")
		if i := strings.LastIndexAny(url, "/:"); i >= 0 {
			url = url[i+1:]
		}
		return strings.TrimLeft(url, ".")
	}
	return ""
}
