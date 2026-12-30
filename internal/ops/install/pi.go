package install

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/vendorcfg"
)

// piExtEntry is the file Pi discovers; the extension folder mirrors mods/, so its imports resolve unchanged.
const piExtEntry = "export { default } from './shared/pi_standalone'\n"

// piExtUnits are the mods/ sources an interactive Pi session loads.
var piExtUnits = []string{"shared/pi.ts", "shared/pi_dag.ts", "shared/pi_ipc.ts", "shared/pi_net.ts", "shared/pi_tools.ts",
	"shared/pi_turn.ts", "shared/host.ts", "shared/pi_standalone.ts", "autocompact/index.ts"}

// syncPiPlanes gives an interactive Pi session the mods' Pi extension and the harness slash commands.
func syncPiPlanes(o Options, root, bin string, dryRun bool) []Step {
	return append(syncPiExtension(o, root, dryRun), syncPiCommands(o, bin, dryRun)...)
}

// syncPiExtension copies the Pi extension's sources from mods/ and writes the entry that loads them.
func syncPiExtension(o Options, root string, dryRun bool) []Step {
	piDir := paths.PiDir()
	srcDir := filepath.Join(root, "mods")
	if !fsx.DirExists(piDir) || !fsx.DirExists(srcDir) {
		return nil
	}
	dstDir := filepath.Join(piDir, "extensions", "claude-code-harness")
	payloads := make([][]byte, len(piExtUnits))
	for i, unit := range piExtUnits {
		rel := filepath.FromSlash(unit)
		raw, err := os.ReadFile(filepath.Join(srcDir, rel))
		if err != nil {
			return []Step{{Name: "pi-extension", Path: filepath.Join(dstDir, rel), Status: Failed, Reason: err.Error()}}
		}
		payloads[i] = raw
	}
	steps := make([]Step, 0, len(piExtUnits)+1)
	var flat []string
	for i, unit := range piExtUnits {
		dst := filepath.Join(dstDir, filepath.FromSlash(unit))
		steps = append(steps, writeProjectedFile(o, "pi-extension", dst, payloads[i], dryRun))
		if old, ok := strings.CutPrefix(unit, "shared/"); ok {
			flat = append(flat, filepath.Join(dstDir, old))
		}
	}
	steps = append(steps, writeProjectedFile(o, "pi-extension", filepath.Join(dstDir, "index.ts"), []byte(piExtEntry), dryRun))
	return append(steps, retireHarnessFiles(o, "retire-pi-extension", "moved under shared/", flat, dryRun)...)
}

// syncPiCommands writes harness slash commands as Pi prompt templates under $PI_CODING_AGENT_DIR/prompts/<name>.md.
func syncPiCommands(o Options, bin string, dryRun bool) []Step {
	piDir := paths.PiDir()
	if !fsx.DirExists(piDir) {
		return nil
	}
	dstDir := filepath.Join(piDir, "prompts")
	cmds := vendorcfg.ProjectPiCommands(bin)
	steps := make([]Step, 0, len(cmds))
	for _, cmd := range cmds {
		steps = append(steps, writeProjectedFile(o, "pi-command", filepath.Join(dstDir, cmd.File), cmd.Data, dryRun))
	}
	old := retiredUnder(dstDir, vendorcfg.RetiredHarnessCommands, vendorcfg.IsHarnessCommand, func(n string) string { return n + ".md" })
	return append(steps, retireHarnessFiles(o, "retire-pi-command", "command renamed or dropped", old, dryRun)...)
}
