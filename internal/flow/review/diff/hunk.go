// Package diff assembles review patches and graph context without parsing Go source itself.
package diff

import "github.com/edotau/claude-code/internal/dispatch/gitx"

// Hunk aliases gitx.Hunk so review callers and lane consolidation share one unified diff parser.
type Hunk = gitx.Hunk

// FileDiff aliases gitx.FileDiff so review callers and lane consolidation share one file diff record.
type FileDiff = gitx.FileDiff

// ParsePatch delegates unified git diff parsing to gitx.ParsePatch.
func ParsePatch(raw string) ([]FileDiff, error) {
	return gitx.ParsePatch(raw)
}
