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

// repoRefRE matches a backticked harness path under a tracked top folder; a :line or #anchor suffix is not captured.
var repoRefRE = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile("`((?:internal|rules|skills|docs|cmd|agents|commands)/[A-Za-z0-9_./-]+)")
})

// deadRefs is the harness paths body names in backticks, outside code fences, that are missing under root.
func deadRefs(root, body string) []string {
	var dead []string
	fenced := false
	for line := range strings.SplitSeq(body, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			fenced = !fenced
			continue
		}
		if fenced {
			continue
		}
		for _, m := range repoRefRE().FindAllStringSubmatch(line, -1) {
			ref := strings.TrimRight(m[1], "./")
			if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(ref))); os.IsNotExist(err) && !slices.Contains(dead, ref) {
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
		data, err := readFile(f)
		if err != nil {
			continue
		}
		if dead := deadRefs(root, string(data)); len(dead) > 0 {
			rel, _ := filepath.Rel(store, f)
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
