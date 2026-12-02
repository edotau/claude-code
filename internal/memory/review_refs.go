package memory

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/platform/paths"
)

// repoRefRE matches a whole backticked harness path, ~/.claude/-rooted or not, with an optional :line or #anchor.
var repoRefRE = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile("`(?:~/\\.claude/)?((?:internal|rules|skills|docs|cmd|agents|commands|container|mods)/[A-Za-z0-9_./-]+)(?::[0-9][0-9,-]*|#[^`\\s]*)?`")
})

// deadRefs is the backticked harness paths in body, outside code fences, that are missing or unreadable under root.
func deadRefs(root, body string) []string {
	var dead []string
	open := "" // the open fence's marker run, as nextFence tracks it
	for line := range strings.SplitSeq(body, "\n") {
		was := open
		if open = nextFence(open, line); was != "" || open != "" {
			continue
		}
		if strings.Contains(line, "``") { // a longer code span may quote a backticked path as an example
			continue
		}
		for _, m := range repoRefRE().FindAllStringSubmatch(line, -1) {
			ref := m[1]
			if strings.Contains(ref, "..") { // a Go package wildcard (pkg/...) or a parent hop: not one checkable path
				continue
			}
			if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(ref))); err == nil {
				continue
			} else if !os.IsNotExist(err) {
				ref += " (not checked: " + err.Error() + ")"
			}
			if !slices.Contains(dead, ref) {
				dead = append(dead, ref)
			}
		}
	}
	return dead
}

// writeDeadRefs lists each bank file and native note that names a harness path that no longer exists; report only.
func writeDeadRefs(w io.Writer) {
	files := topicFiles()
	for _, name := range bankFiles {
		files = append(files, Path(name))
	}
	root, store := paths.ConfigDir(), paths.MemoryStoreDir()
	var rows []string
	for _, f := range files {
		rel, err := filepath.Rel(store, f)
		if err != nil {
			rel = f
		}
		data, err := readFile(f)
		if os.IsNotExist(err) {
			continue
		}
		dead := []string{"not read: " + fmt.Sprint(err)}
		if err == nil {
			dead = deadRefs(root, string(data))
		}
		if len(dead) > 0 {
			rows = append(rows, fmt.Sprintf("  %s: %s", filepath.ToSlash(rel), strings.Join(dead, ", ")))
		}
	}
	if len(rows) == 0 {
		return
	}
	fmt.Fprintf(w, "notes naming harness paths that no longer exist (%d; update or delete the claim):\n", len(rows))
	for _, r := range rows {
		fmt.Fprintln(w, r)
	}
}
