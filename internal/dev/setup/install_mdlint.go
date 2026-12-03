package setup

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/edotau/claude-code/internal/dev/mdlint"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// installMdlintConfig refreshes the .markdownlint.json child config of the memory store and the plans home.
func installMdlintConfig(w io.Writer, dryRun bool) {
	installStoreRules(w, paths.MemoryStoreDir(), "memory", dryRun)
	if fi, err := os.Lstat(filepath.Join(paths.ConfigDir(), "plans")); err == nil && fi.IsDir() { // made on first plan
		installStoreRules(w, filepath.Join(paths.ConfigDir(), "plans"), "plans", dryRun)
	}
}

// installStoreRules writes StoreRules(base) into dir; a missing or symlinked dir skips.
func installStoreRules(w io.Writer, dir, base string, dryRun bool) {
	dest := filepath.Join(dir, mdlint.RulesFile)
	rel := base + "/" + mdlint.RulesFile
	if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
		fmt.Fprintf(w, "mdlint   %s skip  no %s store\n", rel, base)
		return
	}
	if _, err := os.Stat(filepath.Join(paths.ConfigDir(), mdlint.RulesFile)); err != nil {
		fmt.Fprintf(w, "mdlint   %s skip  no parent %s\n", rel, mdlint.RulesFile)
		return
	}
	want := mdlint.StoreRules(base)
	if dryRun {
		status := "would write"
		if have, err := os.ReadFile(dest); err == nil && bytes.Equal(have, want) {
			status = "ok"
		}
		fmt.Fprintf(w, "mdlint   %s %s %s (skipped: --dry-run)\n", rel, status, paths.ShortHome(dest))
		return
	}
	wrote, err := paths.WriteIfChanged(dest, want, 0o644)
	if err != nil {
		fmt.Fprintf(w, "mdlint   %s skip  %v\n", rel, err)
		return
	}
	status := "ok"
	if wrote {
		status = "written"
	}
	fmt.Fprintf(w, "mdlint   %s %s\n", rel, status)
}
