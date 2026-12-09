package scan

import (
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/platform/shell"
	"github.com/edotau/claude-code/internal/tools/codegraph/layers"
)

// Tool families a row's tool name selects; any other name is compared with the call's own tool name.
const (
	kindBash  = "bash"
	kindWrite = "write"
	kindRead  = "read"
)

// maxShellDepth bounds how far `sh -c` scripts are followed; a deeper script is judged as one opaque command.
const maxShellDepth = 3

// call is one tool call in the form rows are matched against.
type call struct {
	kind      string   // a tool family, or "" for a tool matched by name
	tool      string   // the tool name as the agent sent it
	commands  []string // Bash: every command the line runs, with wrappers peeled
	paths     []string // file tools: absolute, cleaned paths
	cwd       string
	home      string
	configDir string
}

func callOf(in event.HookInput, home, configDir string) call {
	c := call{tool: in.ToolName, cwd: in.CWD, home: home, configDir: configDir}
	switch {
	case in.IsBash():
		c.kind = kindBash
		cmd, _ := in.ToolCommand()
		c.commands = commandsIn(cmd, 0)
	case in.IsWrite():
		c.kind = kindWrite
	case in.IsRead():
		c.kind = kindRead
	}
	if c.kind == kindWrite || c.kind == kindRead {
		for _, p := range in.ToolPaths() {
			c.paths = append(c.paths, absolute(p, c.cwd, home))
		}
	}
	return c
}

// first returns the first rule of the list that covers the call.
func (c call) first(rules []Rule) (Rule, bool) {
	for _, r := range rules {
		if c.covered(r) {
			return r, true
		}
	}
	return Rule{}, false
}

func (c call) covered(r Rule) bool {
	kind := ruleKind(r.Tool)
	if kind == "" {
		return r.Arg == "" && strings.EqualFold(r.Tool, c.tool) // an argument of an unknown tool cannot be judged
	}
	if kind != c.kind {
		return false
	}
	if r.Arg == "" {
		return true
	}
	if kind == kindBash {
		return slices.ContainsFunc(c.commands, func(cmd string) bool { return commandMatches(r.Arg, cmd) })
	}
	pattern := anchor(r.Arg, c.cwd, c.home, c.configDir)
	return slices.ContainsFunc(c.paths, func(p string) bool { return layers.MatchGlob(pattern, p) })
}

func ruleKind(tool string) string {
	switch strings.ToLower(tool) {
	case "bash":
		return kindBash
	case "edit", "write", "multiedit", "notebookedit":
		return kindWrite
	case "read":
		return kindRead
	}
	return ""
}

// commandsIn lists every command a line runs: each segment in every form formsOf gives.
func commandsIn(line string, depth int) []string {
	segments, err := shell.SplitSegments(line)
	if err != nil {
		return []string{strings.TrimSpace(line)} // an unparseable line is still matched as typed
	}
	var out []string
	for _, seg := range segments {
		out = append(out, formsOf(seg.Words, depth)...)
	}
	return out
}

// formsOf is one command as typed, from each wrapper on (`timeout 5 sudo ls` is also `sudo ls`), and unwrapped.
func formsOf(words []string, depth int) []string {
	if len(words) == 0 {
		return nil
	}
	out := []string{strings.Join(words, " ")}
	u := shell.Unwrap(words)
	at := 0
	for _, wrapper := range u.Wrappers {
		for at < len(words) && words[at] != wrapper {
			at++
		}
		if at > 0 && at < len(words) {
			out = append(out, strings.Join(words[at:], " "))
		}
		at++
	}
	if u.Program == "" {
		return out
	}
	if len(u.Env)+len(u.Wrappers) > 0 {
		out = append(out, strings.Join(append([]string{u.Program}, u.Args...), " "))
	}
	if git, ok := shell.ParseGit(words); ok && len(git.GlobalFlags)+len(git.RepoDir) > 0 {
		// `git -C dir commit ...` is also judged as `git commit ...`, the form a row is written in.
		out = append(out, strings.Join(append([]string{"git", git.Subcommand}, git.Args...), " "))
	}
	if inner := afterRtk(u); len(inner) > 0 {
		return append(out, formsOf(inner, depth)...)
	}
	if script, ok := shellScript(u); ok && depth < maxShellDepth {
		out = append(out, commandsIn(script, depth+1)...)
	}
	return out
}

// afterRtk is the command behind the harness's own output wrapper, `rtk <cmd>` or `rtk bypass <cmd>`.
func afterRtk(u shell.Unwrapped) []string {
	if u.Base != "rtk" {
		return nil
	}
	if len(u.Args) > 0 && u.Args[0] == "bypass" {
		return u.Args[1:]
	}
	return u.Args
}

// shellScript is the script text of a `sh -c '<script>'` call.
func shellScript(u shell.Unwrapped) (string, bool) {
	switch u.Base {
	case "sh", "bash", "zsh", "dash":
	default:
		return "", false
	}
	for i, arg := range u.Args {
		if arg == "-c" && i+1 < len(u.Args) {
			return u.Args[i+1], true
		}
	}
	return "", false
}

// commandMatches applies a Bash row: `p:*` and a trailing ` *` are word prefixes, `*` spans any text, else exact.
func commandMatches(arg, cmd string) bool {
	if arg == "*" {
		return true
	}
	prefix, ok := strings.CutSuffix(arg, ":*")
	if !ok {
		prefix, ok = strings.CutSuffix(arg, " *")
	}
	if ok && !strings.Contains(prefix, "*") {
		return cmd == prefix || strings.HasPrefix(cmd, prefix+" ")
	}
	if !strings.Contains(arg, "*") {
		return cmd == arg
	}
	return wildcard(strings.Split(arg, "*"), cmd)
}

// wildcard matches text against literal parts that stood between `*`s: first is a prefix, last a suffix.
func wildcard(parts []string, text string) bool {
	last := len(parts) - 1
	if !strings.HasPrefix(text, parts[0]) {
		return false
	}
	text = text[len(parts[0]):]
	for _, part := range parts[1:last] {
		i := strings.Index(text, part)
		if i < 0 {
			return false
		}
		text = text[i+len(part):]
	}
	return strings.HasSuffix(text, parts[last])
}

// anchor resolves a path row: //abs, ~/home, /config-dir, **/anywhere, a bare name anywhere, else under cwd.
func anchor(glob, cwd, home, configDir string) string {
	switch {
	case strings.HasPrefix(glob, "//"):
		return glob[1:]
	case glob == "~" || strings.HasPrefix(glob, "~/"):
		return filepath.Join(home, glob[1:])
	case strings.HasPrefix(glob, "/"):
		return filepath.Join(configDir, glob)
	case strings.HasPrefix(glob, "**/"):
		return glob
	case !strings.Contains(glob, "/"):
		return "**/" + glob
	}
	return filepath.Join(cwd, glob)
}

func absolute(path, cwd, home string) string {
	if path == "~" || strings.HasPrefix(path, "~/") {
		path = filepath.Join(home, path[1:])
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(cwd, path)
	}
	return filepath.Clean(path)
}
