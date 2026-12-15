package scan

import (
	"path/filepath"
	"regexp"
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
	kindURL   = "url"
	kindMCP   = "mcp"
)

// maxShellDepth bounds how far `sh -c` scripts are followed; a deeper script is judged as one opaque command.
const maxShellDepth = 3

// call is one tool call in the form rows are matched against.
type call struct {
	kind      string         // a tool family, or "" for a tool matched by name
	tool      string         // the tool name as the agent sent it
	commands  []string       // Bash: every command the line runs, with wrappers peeled
	paths     []string       // file tools: absolute, cleaned paths
	urls      []string       // web/URL tools: target URLs or domains
	mcpTarget string         // MCP tools: normalized "<server>/<tool>"
	input     map[string]any // the call's input as sent, for `key:value` rows on a tool matched by name
	cwd       string
	home      string
	configDir string
}

func callOf(in event.HookInput, home, configDir string) call {
	c := call{tool: in.ToolName, input: in.ToolInput, cwd: in.CWD, home: home, configDir: configDir}
	switch {
	case in.IsBash():
		c.kind = kindBash
		cmd, _ := in.ToolCommand()
		c.commands = commandsIn(cmd, 0)
	case in.IsWrite():
		c.kind = kindWrite
	case in.IsRead():
		c.kind = kindRead
	case isURLTool(in.ToolName):
		c.kind = kindURL
		c.urls = urlsOf(in)
	default:
		if target := mcpTargetOf(in); target != "" {
			c.kind = kindMCP
			c.mcpTarget = target
		}
	}
	for _, script := range in.CodeModeShell() {
		c.commands = append(c.commands, commandsIn(script, 0)...)
	}
	if c.kind == kindWrite || c.kind == kindRead {
		for _, p := range in.ToolPaths() {
			c.paths = append(c.paths, absolute(p, c.cwd, home))
		}
	}
	return c
}

func isURLTool(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "webfetch", "read_url", "execute_url", "search_web":
		return true
	}
	return false
}

func urlsOf(in event.HookInput) []string {
	var out []string
	for _, key := range []string{"url", "URL", "Url", "domain", "Uri"} {
		if s, ok := in.ToolInput[key].(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, strings.TrimSpace(s))
		}
	}
	return out
}

func mcpTargetOf(in event.HookInput) string {
	name := strings.TrimSpace(in.ToolName)
	if strings.EqualFold(name, "call_mcp_tool") {
		srv, _ := in.ToolInput["ServerName"].(string)
		tool, _ := in.ToolInput["ToolName"].(string)
		if srv != "" && tool != "" {
			return srv + "/" + tool
		}
		return ""
	}
	if rest, ok := strings.CutPrefix(name, "mcp__"); ok {
		if srv, tool, ok := strings.Cut(rest, "__"); ok && srv != "" && tool != "" {
			return srv + "/" + tool
		}
	}
	if srv, tool, ok := strings.Cut(name, "/"); ok && srv != "" && tool != "" {
		return srv + "/" + tool
	}
	return ""
}

// firstFor matches rules with Antigravity's implicit cross-kind rules for deny (read->write) and allow (write->read).
func (c call) firstFor(v event.PermissionVerdict, rules []Rule) (Rule, bool) {
	for _, r := range rules {
		if c.coveredFor(v, r) {
			return r, true
		}
	}
	return Rule{}, false
}

func (c call) coveredFor(v event.PermissionVerdict, r Rule) bool {
	if r.Tool == "opencode_any" {
		return c.kind != "" && (r.Arg == "" || r.Arg == "*")
	}
	if c.kind == kindMCP && strings.HasPrefix(strings.ToLower(r.Tool), "mcp__") {
		return mcpRuleMatches(r, c.mcpTarget)
	}
	kind := ruleKind(r.Tool)
	if kind == "" {
		if c.kind == kindMCP && r.Tool != "" {
			return mcpServerRuleMatches(r.Tool, r.Arg, c.mcpTarget)
		}
		// Of an unknown tool's arguments only `key:value` can be judged, against the call's own input field.
		return strings.EqualFold(r.Tool, c.tool) && (r.Arg == "" || c.inputMatches(r.Arg))
	}
	if !kindMatches(v, kind, c.kindFor(v, kind), r.Tool) {
		return false
	}
	if r.Arg == "" || r.Arg == "*" {
		return true
	}
	return c.argMatches(kind, r)
}

// kindFor is the call kind for a rule of ruleK; code-mode shell is judged by Bash deny and ask rows only.
func (c call) kindFor(v event.PermissionVerdict, ruleK string) string {
	if ruleK == kindBash && v != event.VerdictAllow && c.kind != kindBash && len(c.commands) > 0 {
		return kindBash
	}
	return c.kind
}

// inputMatches judges a `key:value` argument against the call's input field key; `key:*` is any string value.
func (c call) inputMatches(arg string) bool {
	key, want, ok := strings.Cut(arg, ":")
	have, isString := c.input[key].(string)
	return ok && isString && (want == "*" || want == have)
}

func kindMatches(v event.PermissionVerdict, ruleK, callK, ruleTool string) bool {
	if ruleK == callK {
		return true
	}
	// Antigravity: denying read_file implicitly denies write_file; allowing write_file implicitly allows read_file.
	if v == event.VerdictDeny && strings.EqualFold(ruleTool, "read_file") && callK == kindWrite {
		return true
	}
	if v == event.VerdictAllow && strings.EqualFold(ruleTool, "write_file") && callK == kindRead {
		return true
	}
	return false
}

func (c call) argMatches(kind string, r Rule) bool {
	switch kind {
	case kindBash:
		return slices.ContainsFunc(c.commands, func(cmd string) bool { return commandRuleMatches(r, cmd) })
	case kindWrite, kindRead:
		return slices.ContainsFunc(c.paths, func(p string) bool { return pathRuleMatches(r, p, c) })
	case kindURL:
		return slices.ContainsFunc(c.urls, func(u string) bool { return urlRuleMatches(r.Arg, u) })
	case kindMCP:
		return mcpRuleMatches(r, c.mcpTarget)
	}
	return false
}

func ruleKind(tool string) string {
	switch strings.ToLower(tool) {
	case "bash", "command", "shell", "codex_prefix", "opencode_bash":
		return kindBash
	case "edit", "write", "multiedit", "notebookedit", "write_file", "opencode_edit":
		return kindWrite
	case "read", "read_file", "opencode_read":
		return kindRead
	case "webfetch", "read_url", "execute_url", "url", "opencode_url":
		return kindURL
	case "mcp":
		return kindMCP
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

// commandRuleMatches handles Claude Bash, Antigravity command, Copilot shell, Codex prefix, and OpenCode bash rules.
func commandRuleMatches(r Rule, cmd string) bool {
	switch strings.ToLower(r.Tool) {
	case "command":
		if expr, ok := strings.CutPrefix(r.Arg, "regex:"); ok {
			re, err := regexp.Compile(expr)
			return err == nil && re.MatchString(cmd)
		}
		if strings.Contains(r.Arg, "*") {
			return commandMatches(r.Arg, cmd)
		}
		return cmd == r.Arg || strings.HasPrefix(cmd, r.Arg+" ") ||
			strings.HasPrefix(cmd, r.Arg+"\t") || strings.HasPrefix(cmd, r.Arg+"\n")
	case "codex_prefix":
		return cmd == r.Arg || strings.HasPrefix(cmd, r.Arg+" ")
	case "shell":
		if strings.Contains(r.Arg, "*") {
			return commandMatches(r.Arg, cmd)
		}
		return cmd == r.Arg || strings.HasPrefix(cmd, r.Arg+" ")
	default:
		return commandMatches(r.Arg, cmd)
	}
}

// pathRuleMatches handles Claude glob paths and Antigravity/OpenCode filesystem path rules.
func pathRuleMatches(r Rule, p string, c call) bool {
	switch strings.ToLower(r.Tool) {
	case "write_file", "read_file", "opencode_edit", "opencode_read":
		if !strings.Contains(r.Arg, "*") {
			target := absolute(r.Arg, c.cwd, c.home)
			return p == target || strings.HasPrefix(p, target+string(filepath.Separator))
		}
		if strings.HasPrefix(r.Arg, "/") {
			return layers.MatchGlob(r.Arg, p)
		}
	}
	pattern := anchor(r.Arg, c.cwd, c.home, c.configDir)
	return layers.MatchGlob(pattern, p)
}

func urlRuleMatches(arg, rawURL string) bool {
	lowArg, lowURL := strings.ToLower(arg), strings.ToLower(rawURL)
	if strings.Contains(lowArg, "*") {
		return wildcard(strings.Split(lowArg, "*"), lowURL)
	}
	if strings.Contains(lowArg, "://") {
		return strings.HasPrefix(lowURL, lowArg)
	}
	host := lowURL
	if _, rest, ok := strings.Cut(host, "://"); ok {
		host = rest
	}
	host, _, _ = strings.Cut(host, "/")
	host, _, _ = strings.Cut(host, ":")
	return host == lowArg || strings.HasSuffix(host, "."+lowArg)
}

func mcpRuleMatches(r Rule, target string) bool {
	if target == "" {
		return false
	}
	if rest, ok := strings.CutPrefix(strings.ToLower(r.Tool), "mcp__"); ok {
		if srv, tool, ok := strings.Cut(rest, "__"); ok {
			return strings.EqualFold(srv+"/"+tool, target)
		}
		return false
	}
	if r.Arg == "" || r.Arg == "*" {
		return true
	}
	if srv, ok := strings.CutSuffix(r.Arg, "/*"); ok {
		return strings.HasPrefix(strings.ToLower(target), strings.ToLower(srv)+"/")
	}
	return strings.EqualFold(r.Arg, target)
}

func mcpServerRuleMatches(server, toolArg, target string) bool {
	srv, tool, ok := strings.Cut(target, "/")
	if !ok || !strings.EqualFold(srv, server) {
		return false
	}
	return toolArg == "" || toolArg == "*" || strings.EqualFold(toolArg, tool)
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
