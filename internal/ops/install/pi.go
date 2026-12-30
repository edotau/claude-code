package install

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/vendorcfg"
)

// piExtEntry is the file Pi discovers; the extension folder mirrors mods/, so its imports resolve unchanged.
const piExtEntry = "export { default } from './shared/pi_standalone'\n"

// piExtUnits are the mods/ sources an interactive Pi session loads.
var piExtUnits = []string{"shared/pi.ts", "shared/pi_dag.ts", "shared/pi_ipc.ts", "shared/pi_net.ts", "shared/pi_tools.ts",
	"shared/pi_turn.ts", "shared/host.ts", "shared/pi_standalone.ts", "autocompact/index.ts"}

var projectedReadPool = sync.Pool{
	New: func() any {
		b := make([]byte, 16*1024)
		return &b
	},
}

// fileMatchesBytes reports whether path exists with exact content want, avoiding an EOF read and heap allocation.
func fileMatchesBytes(path string, want []byte) (matched, exists bool, prevLen int, err error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, false, 0, nil
		}
		return false, false, 0, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return false, true, 0, err
	}
	size := info.Size()
	if size != int64(len(want)) {
		return false, true, int(size), nil
	}
	if size == 0 {
		return true, true, 0, nil
	}
	bp := projectedReadPool.Get().(*[]byte)
	buf := *bp
	if cap(buf) < len(want) {
		buf = make([]byte, len(want))
	} else {
		buf = buf[:len(want)]
	}
	_, err = io.ReadFull(f, buf)
	matched = err == nil && bytes.Equal(buf, want)
	if cap(buf) <= 256*1024 {
		*bp = buf
		projectedReadPool.Put(bp)
	}
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		return false, true, int(size), nil
	}
	return matched, true, int(size), err
}

// syncPiPlanes gives an interactive Pi session the mods' Pi extension and the harness slash commands.
func syncPiPlanes(o Options, root, bin string, dryRun bool) []Step {
	piDir := paths.PiDir()
	if !fsx.DirExists(piDir) {
		return nil
	}
	var (
		ext  []Step
		cmds []Step
		wg   sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		cmds = syncPiCommandsIn(o, piDir, bin, dryRun)
	}()
	ext = syncPiExtensionIn(o, piDir, root, dryRun)
	wg.Wait()
	return append(ext, cmds...)
}

func syncPiExtensionIn(o Options, piDir, root string, dryRun bool) []Step {
	srcDir := filepath.Join(root, "mods")
	if !fsx.DirExists(srcDir) {
		return nil
	}
	dstDir := filepath.Join(piDir, "extensions", "claude-code-harness")
	payloads, rels, fail := readPiExtUnits(srcDir, dstDir)
	if fail != nil {
		return []Step{*fail}
	}
	steps := make([]Step, len(piExtUnits)+1)
	var wg sync.WaitGroup
	for i, rel := range rels {
		wg.Add(1)
		go func(idx int, r string, raw []byte) {
			defer wg.Done()
			steps[idx] = writeProjectedFile(o, "pi-extension", filepath.Join(dstDir, r), raw, dryRun)
		}(i, rel, payloads[i])
	}
	steps[len(piExtUnits)] = writeProjectedFile(o, "pi-extension", filepath.Join(dstDir, "index.ts"), []byte(piExtEntry), dryRun)
	wg.Wait()
	if flat := staleFlatPiFiles(dstDir); len(flat) > 0 {
		steps = append(steps, retireHarnessFiles(o, "retire-pi-extension", "moved under shared/", flat, dryRun)...)
	}
	return steps
}

func readPiExtUnits(srcDir, dstDir string) ([][]byte, []string, *Step) {
	n := len(piExtUnits)
	payloads := make([][]byte, n)
	rels := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i, unit := range piExtUnits {
		rel := filepath.FromSlash(unit)
		rels[i] = rel
		wg.Add(1)
		go func(idx int, r string) {
			defer wg.Done()
			payloads[idx], errs[idx] = os.ReadFile(filepath.Join(srcDir, r))
		}(i, rel)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			return nil, nil, &Step{Name: "pi-extension", Path: filepath.Join(dstDir, rels[i]), Status: Failed, Reason: err.Error()}
		}
	}
	return payloads, rels, nil
}

func staleFlatPiFiles(dstDir string) []string {
	entries, err := os.ReadDir(dstDir)
	if err != nil {
		return nil
	}
	var flat []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		for _, unit := range piExtUnits {
			if old, ok := strings.CutPrefix(unit, "shared/"); ok && old == name {
				flat = append(flat, filepath.Join(dstDir, name))
				break
			}
		}
	}
	return flat
}

// syncPiCommands writes harness slash commands as Pi prompt templates under $PI_CODING_AGENT_DIR/prompts/<name>.md.
func syncPiCommands(o Options, bin string, dryRun bool) []Step {
	piDir := paths.PiDir()
	if !fsx.DirExists(piDir) {
		return nil
	}
	return syncPiCommandsIn(o, piDir, bin, dryRun)
}

func syncPiCommandsIn(o Options, piDir, bin string, dryRun bool) []Step {
	dstDir := filepath.Join(piDir, "prompts")
	cmds := vendorcfg.ProjectPiCommands(bin)
	steps := make([]Step, len(cmds))
	var wg sync.WaitGroup
	for i, cmd := range cmds {
		wg.Add(1)
		go func(idx int, c vendorcfg.ProjectedCommand) {
			defer wg.Done()
			steps[idx] = writeProjectedFile(o, "pi-command", filepath.Join(dstDir, c.File), c.Data, dryRun)
		}(i, cmd)
	}
	old := retiredUnder(dstDir, vendorcfg.RetiredHarnessCommands, vendorcfg.IsHarnessCommand, func(n string) string { return n + ".md" })
	retired := retireHarnessFiles(o, "retire-pi-command", "command renamed or dropped", old, dryRun)
	wg.Wait()
	return append(steps, retired...)
}
