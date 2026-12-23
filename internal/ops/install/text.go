package install

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/vendorcfg"
)

// installRow is one printed line: steps of a kind that ended the same way in one directory share it.
type installRow struct {
	step  Step
	Label string
}

func SummarizeSteps(steps []Step) string {
	var changed, unchanged, kept, skipped, failed int
	var total time.Duration
	for _, s := range steps {
		total += s.Duration
		switch s.Status {
		case Installed, Replaced, Install, Replace:
			changed++
		case Unchanged:
			unchanged++
		case Kept, Keep:
			kept++
		case Skipped:
			skipped++
		case Failed:
			failed++
		}
	}
	var parts []string
	for _, kv := range []struct {
		n int
		k string
	}{{changed, "changed"}, {unchanged, "unchanged"}, {kept, "kept"}, {skipped, "skipped"}, {failed, "failed"}} {
		if kv.n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", kv.n, kv.k))
		}
	}
	if total >= time.Millisecond {
		parts = append(parts, total.Round(time.Millisecond).String())
	}
	verdict := "ok"
	if failed > 0 {
		verdict = "FAILED"
	}
	return fmt.Sprintf("%s (%s)", verdict, strings.Join(parts, ", "))
}

func FilterActiveRows(rows []installRow) []installRow {
	var out []installRow
	for _, r := range rows {
		switch r.step.Status {
		case Unchanged, Kept, Keep, Skipped:
			if len(r.step.Open) > 0 {
				out = append(out, r)
			}
			continue
		default:
			out = append(out, r)
		}
	}
	return out
}

func WriteRow(w io.Writer, r installRow, base string, width int) {
	line := fmt.Sprintf("  %-9s  %-*s", r.step.Status, width, r.Label)
	if r.step.Duration >= time.Millisecond {
		line += "  " + r.step.Duration.Round(time.Millisecond).String()
	}
	line = strings.TrimRight(line, " ")
	note := strings.ReplaceAll(r.step.Reason, base+string(filepath.Separator), "")
	switch {
	case note == "":
	case len(line)+2+len(note) <= 80:
		line += "  " + note
	default:
		line += "\n             " + note
	}
	fmt.Fprintln(w, line)
}

// Rows folds neighbours that say the same thing (kind, outcome, note, directory) into one row of names.
func Rows(steps []Step, base string) []installRow {
	var rows []installRow
	for _, s := range steps {
		if n := len(rows) - 1; n >= 0 && sameOutcome(rows[n].step, s) {
			rows[n].Label += " " + filepath.Base(s.Path)
			rows[n].step.Duration += s.Duration
			continue
		}
		rows = append(rows, installRow{step: s, Label: installLabel(s, base)})
	}
	return rows
}

func sameOutcome(a, b Step) bool {
	return a.Kind == b.Kind && a.Kind != KindLink && a.Kind != KindPlugin && a.Kind != KindMods && a.Status == b.Status && a.Status != Failed &&
		a.Reason == b.Reason && filepath.Dir(a.Path) == filepath.Dir(b.Path)
}

// Base is the deepest directory holding every step's path, so rows need not repeat it.
func Base(steps []Step) string {
	base := ""
	for _, s := range steps {
		if s.Path == "" {
			continue
		}
		dir := filepath.Dir(s.Path)
		if base == "" {
			base = dir
		}
		for base != dir && !strings.HasPrefix(dir, base+string(filepath.Separator)) {
			parent := filepath.Dir(base)
			if parent == base {
				break
			}
			base = parent
		}
	}
	return base
}

// installLabel names a step by its path below base; signing and links say what they are.
func installLabel(s Step, base string) string {
	label := s.Path
	if rel, err := filepath.Rel(base, s.Path); err == nil && base != "" && s.Path != "" {
		label = rel
	}
	switch s.Kind {
	case KindCodesign:
		return label + " (signature)"
	case KindLink:
		return label + " -> " + s.Target
	case KindIndex:
		return s.Name + " index"
	case KindPlugin:
		return s.Name + " plugin"
	case KindMods:
		if label != "" {
			return label + " (harness-mods)"
		}
		return "harness-mods"
	}
	if label == "" {
		return s.Name
	}
	return label
}

const geminiRulesHeader = "Paths below are relative to `~/.claude`. Read deeper rules on demand from `~/.claude/rules/`\n" +
	"(`principles.md`, `quality.md`, `tools.md`, `standing-requirements.md`, `testing-guidelines.md`).\n\n" +
	"- **Peer messages:** unread messages arrive automatically; collaborate via MCP `chatroom_send`/`chatroom_read` or\n" +
	"  `claude-code chatroom [@to|#room] \"<text>\" --from <agent>`.\n" +
	"- **Code search & reading:** prefer one-shot `claude-code graph slice --grep \"<pattern>\" [path...]` or\n" +
	"  `claude-code graph slice <file:line|sym>...` via shell (avoids lazy-MCP schema-read turns and sequential\n" +
	"  line-window guesses), and issue independent `read_file` calls in parallel in one turn.\n" +
	"- **Shell output (`rtk`):** prefix model-read shell commands (`git`, `gh`, `go`, `rg`, `find`, `ls`, `make`,\n" +
	"  `curl`, `stat`, `jq`) with `rtk`; keep `claude-code`, `git grep`, and `gofmt -l` bare.\n" +
	"- **Shell (`bash` / `sh`):** run shell commands under `bash` or POSIX `sh` (never `zsh`); when a host tool\n" +
	"  hardcodes `zsh` (e.g. Antigravity `run_command`), wrap commands in `bash -c '...'` / `sh -c '...'` or use\n" +
	"  MCP `run_script` / `ctx_execute` (`language: \"bash\"`).\n" +
	"- **Goroutines, single agent (`run_goroutines`):** run 2+ independent reads, searches, codegraph slices or checks\n" +
	"  together through `harness` MCP `run_goroutines`, with no subagent.\n\n"

// SkillLinks names one link per skill directory (a directory holding SKILL.md) under root/skills.
func SkillLinks(root string) ([]Link, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	skills := filepath.Join(root, "skills")
	entries, err := os.ReadDir(skills)
	if err != nil {
		return nil, err
	}
	var links []Link
	for _, e := range entries {
		dir := filepath.Join(skills, e.Name())
		if _, err := os.Stat(filepath.Join(dir, "SKILL.md")); err != nil {
			continue
		}
		links = append(links, Link{Path: filepath.Join(home, ".agents", "skills", e.Name()), Target: dir})
	}
	return links, nil
}

// SyncAgentHarness reconciles instructions, skills.json, Antigravity rules, subagents, MCP, and shims.
func SyncAgentHarness(root, binDir, backupDir string, dryRun bool) []Step {
	return SyncAgentHarnessWith(root, binDir, backupDir, "all", dryRun)
}

func syncAntigravityMCP(o Options, home, bin string, dryRun bool) *Step {
	cfgDir := paths.AntigravityConfigDir()
	if info, err := os.Stat(cfgDir); err != nil || !info.IsDir() {
		return nil
	}
	path := filepath.Join(cfgDir, "mcp_config.json")
	have, readErr := os.ReadFile(path)
	if readErr != nil && !os.IsNotExist(readErr) {
		return &Step{Name: "antigravity-mcp", Path: path, Status: Failed, Reason: readErr.Error()}
	}
	if os.IsNotExist(readErr) {
		have = []byte("{}\n")
	}
	srv := map[string]any{"command": bin, "args": []string{"agents", "codemode", "--mcp"}}
	want, err := vendorcfg.SpliceJSON(have, []string{"mcpServers", "harness"}, srv)
	if err != nil {
		return &Step{Name: "antigravity-mcp", Path: path, Status: Failed, Reason: err.Error()}
	}
	return applyHarnessConfigStep(o, "antigravity-mcp", path, have, want, readErr != nil, 0o600, dryRun)
}

func syncCodexMCP(o Options, home, bin string, dryRun bool) *Step {
	dir := paths.CodexHome()
	if !fsx.DirExists(dir) {
		return nil
	}
	path := filepath.Join(dir, "config.toml")
	have, readErr := os.ReadFile(path)
	if readErr != nil && !os.IsNotExist(readErr) {
		return &Step{Name: "codex-mcp", Path: path, Status: Failed, Reason: readErr.Error()}
	}
	want, err := syncCodexMCPBlock(have, bin)
	if err != nil {
		return &Step{Name: "codex-mcp", Path: path, Status: Failed, Reason: err.Error()}
	}
	return applyHarnessConfigStep(o, "codex-mcp", path, have, want, os.IsNotExist(readErr), 0o644, dryRun)
}

func applyHarnessConfigStep(
	o Options, name, path string, have, want []byte, created bool, defMode os.FileMode, dryRun bool,
) *Step {
	if !created && bytes.Equal(have, want) {
		return &Step{Name: name, Path: path, Status: Unchanged}
	}
	status := Replace
	if created {
		status = Install
	}
	if dryRun {
		return &Step{Name: name, Path: path, Status: status, Reason: "update harness MCP to agents codemode --mcp"}
	}
	mode := defMode
	if !created {
		if info, err := os.Stat(path); err == nil {
			mode = info.Mode().Perm()
		}
		if _, err := backupFile(o, path, name+"-"+filepath.Base(path)); err != nil && o.BackupDir != "" {
			return &Step{Name: name, Path: path, Status: Failed, Reason: err.Error()}
		}
	}
	if err := fsx.WriteAtomic(path, want, mode); err != nil {
		return &Step{Name: name, Path: path, Status: Failed, Reason: err.Error()}
	}
	done := Replaced
	if created {
		done = Installed
	}
	return &Step{Name: name, Path: path, Status: done, Bytes: int64(len(want)), Reason: "harness -> agents codemode --mcp"}
}

func retireCoworkerFiles(o Options, home string, dryRun bool) []Step {
	targets := []string{
		filepath.Join(paths.CodexHome(), "agents", "coworker.toml"),
		filepath.Join(paths.CopilotHome(), "agents", "coworker.md"),
		filepath.Join(paths.GeminiDir(), "agents", "coworker.md"),
		filepath.Join(paths.OpencodeConfigDir(), "agents", "coworker.md"),
	}
	var steps []Step
	for _, p := range targets {
		if _, err := os.Lstat(p); err != nil {
			continue
		}
		if dryRun {
			steps = append(steps, Step{Name: "retire-coworker", Path: p, Status: Replace, Reason: "remove retired coworker subagent"})
			continue
		}
		if o.BackupDir != "" {
			if _, err := backupFile(o, p, "coworker-"+filepath.Base(filepath.Dir(filepath.Dir(p)))+"-"+filepath.Base(p)); err != nil {
				steps = append(steps, Step{Name: "retire-coworker", Path: p, Status: Failed, Reason: err.Error()})
				continue
			}
		}
		if err := os.Remove(p); err != nil {
			steps = append(steps, Step{Name: "retire-coworker", Path: p, Status: Failed, Reason: err.Error()})
			continue
		}
		steps = append(steps, Step{Name: "retire-coworker", Path: p, Status: Replaced, Reason: "removed retired coworker subagent"})
	}
	return steps
}

// syncLocalHarnessLinks deduplicates stale ~/.local/bin harness binary and shim copies or broken links onto binDir.
func syncLocalHarnessLinks(home, binDir string, dryRun bool) []Step {
	localBin := filepath.Join(home, ".local", "bin")
	if filepath.Clean(binDir) == filepath.Clean(localBin) {
		return nil
	}
	var steps []Step
	for _, name := range []string{"claude-code", ".hookd", ".rtkwrap"} {
		if s := syncOneLocalHarnessLink(localBin, filepath.Join(binDir, name), name, dryRun); s != nil {
			steps = append(steps, *s)
		}
	}
	for _, name := range []string{"codex", "opencode", "databricks", "pi", "desktop"} {
		if s := syncOneLocalShimLink(localBin, filepath.Join(binDir, name), name, name == "pi", dryRun); s != nil {
			steps = append(steps, *s)
		}
	}
	return steps
}

func syncOneLocalShimLink(localBin, target, name string, createMissing, dryRun bool) *Step {
	srcInfo, err := os.Stat(target)
	if err != nil || srcInfo.IsDir() || !fsx.DirExists(localBin) {
		return nil
	}
	linkPath := filepath.Join(localBin, name)
	info, lerr := os.Lstat(linkPath)
	if os.IsNotExist(lerr) {
		if !createMissing {
			return nil
		}
		if dryRun {
			return &Step{Kind: KindLink, Name: "local-bin-link", Path: linkPath, Target: target, Status: Install, Reason: "symlink to " + target}
		}
		return replaceWithSymlink("local-bin-link", linkPath, target, target, "symlinked to "+target, true)
	}
	if lerr != nil {
		return nil
	}
	if info.Mode()&os.ModeSymlink != 0 {
		dstInfo, serr := os.Stat(linkPath)
		if serr == nil && os.SameFile(srcInfo, dstInfo) {
			return &Step{Kind: KindLink, Name: "local-bin-link", Path: linkPath, Target: target, Status: Unchanged}
		}
		if serr == nil {
			return nil
		}
		if dryRun {
			return &Step{Kind: KindLink, Name: "local-bin-link", Path: linkPath, Target: target, Status: Replace, Reason: "repoint broken symlink"}
		}
		return replaceWithSymlink("local-bin-link", linkPath, target, target, "repointed broken symlink", false)
	}
	if _, foreign, rerr := readShim(linkPath); rerr != nil || foreign {
		return nil
	}
	reason := "deduplicated stale harness shim to " + target
	if dryRun {
		return &Step{Kind: KindLink, Name: "local-bin-link", Path: linkPath, Target: target, Status: Replace, Reason: reason}
	}
	return replaceWithSymlink("local-bin-link", linkPath, target, target, reason, false)
}

func syncOneLocalHarnessLink(localBin, target, name string, dryRun bool) *Step {
	srcInfo, err := os.Stat(target)
	if err != nil || srcInfo.IsDir() {
		return nil
	}
	linkPath := filepath.Join(localBin, name)
	info, lerr := os.Lstat(linkPath)
	if lerr != nil {
		return nil
	}
	if info.Mode()&os.ModeSymlink != 0 {
		if dstInfo, serr := os.Stat(linkPath); serr == nil && os.SameFile(srcInfo, dstInfo) {
			return &Step{Kind: KindLink, Name: "local-bin-link", Path: linkPath, Target: target, Status: Unchanged}
		}
		if dryRun {
			return &Step{Kind: KindLink, Name: "local-bin-link", Path: linkPath, Target: target, Status: Replace, Reason: "repoint broken symlink"}
		}
		return replaceWithSymlink("local-bin-link", linkPath, target, target, "repointed broken symlink", false)
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	reason := fmt.Sprintf("deduplicated %d MiB copy to %s", info.Size()>>20, target)
	if dryRun {
		return &Step{Kind: KindLink, Name: "local-bin-link", Path: linkPath, Target: target, Status: Replace, Reason: reason}
	}
	return replaceWithSymlink("local-bin-link", linkPath, target, target, reason, false)
}

// syncAgyHubLink points ~/.local/bin/agy at ~/.gemini/bin/agy while preserving custom symlinks pointing elsewhere.
func syncAgyHubLink(home string, dryRun bool) *Step {
	hub := filepath.Join(home, ".gemini", "bin", "agy")
	hubInfo, err := os.Stat(hub)
	if err != nil || hubInfo.IsDir() || hubInfo.Mode()&0o111 == 0 {
		return nil
	}
	localBin := filepath.Join(home, ".local", "bin")
	if !fsx.DirExists(localBin) {
		return nil
	}
	linkPath := filepath.Join(localBin, "agy")
	relTarget := filepath.Join("..", "..", ".gemini", "bin", "agy")
	info, lerr := os.Lstat(linkPath)
	if lerr == nil && info.Mode()&os.ModeSymlink != 0 {
		if dstInfo, serr := os.Stat(linkPath); serr == nil {
			if os.SameFile(hubInfo, dstInfo) {
				return &Step{Kind: KindLink, Name: "agy-local-link", Path: linkPath, Target: hub, Status: Unchanged}
			}
			return &Step{Kind: KindLink, Name: "agy-local-link", Path: linkPath, Target: hub, Status: Kept, Reason: "custom agy symlink preserved"}
		}
	} else if lerr == nil && !info.Mode().IsRegular() {
		return nil
	}
	created := os.IsNotExist(lerr)
	reason := "symlinked ~/.local/bin/agy to auto-managed ~/.gemini/bin/agy"
	if !created && lerr == nil && info.Mode().IsRegular() {
		reason = fmt.Sprintf("deduplicated %d MiB copy to auto-managed ~/.gemini/bin/agy", info.Size()>>20)
	}
	if dryRun {
		st := Replace
		if created {
			st = Install
		}
		return &Step{Kind: KindLink, Name: "agy-local-link", Path: linkPath, Target: hub, Status: st, Reason: reason}
	}
	return replaceWithSymlink("agy-local-link", linkPath, relTarget, hub, reason, created)
}

func replaceWithSymlink(name, linkPath, relTarget, displayTarget, reason string, created bool) *Step {
	tmp := linkPath + ".tmp-link"
	_ = os.Remove(tmp)
	if err := os.Symlink(relTarget, tmp); err != nil {
		return &Step{Kind: KindLink, Name: name, Path: linkPath, Target: displayTarget, Status: Failed, Reason: err.Error()}
	}
	if err := os.Rename(tmp, linkPath); err != nil {
		_ = os.Remove(tmp)
		return &Step{Kind: KindLink, Name: name, Path: linkPath, Target: displayTarget, Status: Failed, Reason: err.Error()}
	}
	done := Replaced
	if created {
		done = Installed
	}
	return &Step{Kind: KindLink, Name: name, Path: linkPath, Target: displayTarget, Status: done, Reason: reason}
}
