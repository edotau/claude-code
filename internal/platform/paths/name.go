package paths

import (
	"os"
	"path/filepath"
	"strings"
)

// homeName is the plans folder for work outside any repository.
const homeName = "home"

// maxOriginHops ends a chain of local clones that point at each other.
const maxOriginHops = 8

// RepoName is origin's repository name, followed through local clones, else the main checkout's folder name.
func RepoName(repoRoot string) string { return repoName(repoRoot, maxOriginHops) }

func repoName(repoRoot string, hops int) string {
	if repoRoot == "" {
		return homeName
	}
	main := repoRoot
	if common, err := GitCommonDir(repoRoot); err == nil {
		url := originURL(filepath.Join(common, "config"))
		if local := strings.TrimPrefix(url, "file://"); filepath.IsAbs(local) && hops > 0 {
			if _, err := GitCommonDir(local); err == nil {
				return repoName(local, hops-1)
			}
		}
		if name := nameOf(url); name != "" {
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

// nameOf is the last path segment of a repository URL.
func nameOf(url string) string {
	url = strings.TrimSuffix(strings.TrimRight(url, "/"), ".git")
	if i := strings.LastIndexAny(url, "/:"); i >= 0 {
		url = url[i+1:]
	}
	return strings.TrimLeft(url, ".")
}

// originURL reads origin's URL from a git config file; "" when there is none.
func originURL(configPath string) string {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return ""
	}
	inOrigin := false
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			inOrigin = line == `[remote "origin"]`
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !inOrigin || !ok || strings.TrimSpace(key) != "url" {
			continue
		}
		return strings.TrimSpace(value)
	}
	return ""
}
