package agents

import (
	"os"
	"path/filepath"

	"github.com/edotau/claude-code/internal/dispatch/lane"
)

// treeFormat formats what the leaves changed and nothing outside the collector, such as the agents' home configs.
const treeFormat = "make format WHAT=go,docs"

// treeGate picks a folded tree's checks from what its repository is: this harness, another Go module, or neither.
func treeGate(dir string) lane.CollectOptions {
	has := func(name string) bool {
		_, err := os.Stat(filepath.Join(dir, filepath.FromSlash(name)))
		return err == nil
	}
	opts := lane.CollectOptions{Dir: dir}
	if has("internal/assets/layers.toml") {
		opts.Format = treeFormat
	}
	if has("go.mod") {
		opts.Lint, opts.Test = "go vet ./...", "go build ./..."
	}
	return opts
}
