package doctor

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/platform/proc"
)

// Mods checks that <config dir>/mods is a loadable Claude Code plugin and that every mod in it is wired in.
func Mods(configDir string) Check {
	dir := filepath.Join(configDir, "mods")
	return NewCheck("mods", "install", func(ctx context.Context) []Finding {
		if _, err := os.Stat(dir); err != nil {
			return []Finding{finding(StatusSkip, "no mods folder: "+dir, "", "")}
		}
		return append([]Finding{modsManifest(dir)}, modsWired(dir)...)
	})
}

// ModsTools runs the type checker and the engine's own validator apart from Mods, so a slow tool never hides wiring.
func ModsTools(configDir string) Check {
	dir := filepath.Join(configDir, "mods")
	return NewCheck("mods-tools", "install", func(ctx context.Context) []Finding {
		if _, err := os.Stat(dir); err != nil {
			return []Finding{finding(StatusSkip, "no mods folder: "+dir, "", "")}
		}
		typecheck := finding(StatusSkip, "tsc not run: the engine has not written .claude-plugin/types yet", "", "")
		// tsconfig.json covers hooks/register.tsx, which types against the declarations the engine writes on load.
		if _, err := os.Stat(filepath.Join(dir, ".claude-plugin", "types", "claude-code", "index.d.ts")); err == nil {
			typecheck = modsTool(ctx, dir, "tsc", []string{"-p", dir}, "")
		}
		return []Finding{
			typecheck,
			modsTool(ctx, dir, "claude", []string{"plugin", "validate", dir}, "Validating hooks"),
		}
	})
}

func modsManifest(dir string) Finding {
	path := filepath.Join(dir, ".claude-plugin", "plugin.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return finding(StatusFail, "plugin manifest missing: Claude Code cannot load the mods", err.Error(), "")
	}
	var manifest struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil || manifest.Name == "" {
		return finding(StatusFail, "plugin manifest unreadable or unnamed: "+path, "", "")
	}
	return finding(StatusOK, "plugin manifest: "+manifest.Name, "", "")
}

// modsWired reports a mod folder the hooks module does not import: it exists but no session would load it.
func modsWired(dir string) []Finding {
	module := filepath.Join(dir, "hooks", "register.tsx")
	src, err := os.ReadFile(module)
	if err != nil {
		return []Finding{finding(StatusFail, "hooks module missing: "+module, err.Error(), "")}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []Finding{finding(StatusFail, "mods folder unreadable", err.Error(), "")}
	}
	var out []Finding
	for _, e := range entries {
		if _, err := os.Stat(filepath.Join(dir, e.Name(), "index.ts")); err != nil {
			continue // not a mod: shared code, hooks, types
		}
		status, summary := StatusOK, "mod loaded by the plugin: "+e.Name()
		if !modImported(src, e.Name()) {
			status, summary = StatusWarn, "mod not imported by hooks/register.tsx, so no session loads it: "+e.Name()
		}
		out = append(out, finding(status, summary, "", ""))
	}
	return out
}

// blockComment and lineComment are stripped before imports are read, so a commented-out import does not count.
var (
	blockComment = regexp.MustCompile(`(?s)/\*.*?\*/`)
	lineComment  = regexp.MustCompile(`(?m)^\s*//.*$`)
)

// modImported reports a runtime import of the mod's index: default, named, namespace or side-effect, on one line or
// several; `import type` loads nothing.
func modImported(src []byte, name string) bool {
	code := lineComment.ReplaceAllString(blockComment.ReplaceAllString(string(src), ""), "")
	target := `['"]\.\./` + regexp.QuoteMeta(name) + `/index(\.ts)?['"]`
	re := regexp.MustCompile(`(?m)^\s*import\s*(?:([^'";]*?)\s*from\s*)?` + target)
	for _, m := range re.FindAllStringSubmatch(code, -1) {
		// `import type X` and `import type {X}` are erased; `import type from` is a default import named type.
		words := strings.Fields(m[1])
		typeOnly := (len(words) > 1 && words[0] == "type") || (len(words) > 0 && strings.HasPrefix(words[0], "type{"))
		if !typeOnly {
			return true
		}
	}
	return false
}

// modsTool runs one external checker; after is the heading its own findings start under ("" means all output).
func modsTool(ctx context.Context, dir, name string, args []string, after string) Finding {
	bin, err := exec.LookPath(name)
	if err != nil {
		return finding(StatusSkip, name+" not installed; check not run", "", "")
	}
	res, err := proc.Run(ctx, proc.Spec{Dir: dir, Name: bin, Args: args})
	text := string(res.Stdout) + string(res.Stderr)
	label := name + " " + strings.Join(args[:len(args)-1], " ")
	if after != "" {
		section, rest, found := strings.Cut(text, after)
		if !found { // the tool stopped before its findings: a launch failure, a cancel or a crash is not "clean"
			return finding(StatusFail, label+" did not reach "+strconv.Quote(after), firstBad(section+fmt.Sprint(err), true), "")
		}
		text, _, _ = strings.Cut(rest, "Plugin directory checks") // the submission notes below are not load errors
	}
	// Under a heading the exit code also counts the notes cut above, so only a killed or canceled run fails there.
	died := res.ExitCode < 0 || ctx.Err() != nil
	if bad := firstBad(text, after == ""); bad != "" || died || (after == "" && (err != nil || res.ExitCode != 0)) {
		return finding(StatusFail, label+" reports a problem", cmp.Or(bad, fmt.Sprint(err)), "")
	}
	return finding(StatusOK, label+": clean", "", "")
}

// firstBad is the first line that marks a problem: a ✘ row, or with anyLine the first non-blank line at all.
func firstBad(text string, anyLine bool) string {
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(line)
		if line != "" && (anyLine || strings.Contains(line, "✘")) {
			return line
		}
	}
	return ""
}
