// The rtk hook routes eligible Bash commands through the rtk output compressor.
package safety

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/hooks/docs"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/rtkwrap"
	"github.com/edotau/claude-code/internal/platform/settings"
	"github.com/edotau/claude-code/internal/platform/shell"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// RTKRewrite rewrites Bash via `rtk rewrite`; absent rtk, a veto or an unchanged command says nothing.
func RTKRewrite(in *core.Input) core.Result {
	if in.ToolName != "" && in.ToolName != "Bash" || in.Invalid != "" {
		return core.Result{}
	}
	if in.Agent() != core.AgentClaude {
		return rtkAgentRewrite(in)
	}
	res := rtkRewrite(in)
	if claudePrintRun(in.ToolCommand()) {
		res.Context = strings.TrimSpace(res.Context + "\n" + assets.ClaudePrintHint())
	}
	return res
}

// rtkAgentRewrite offers a pure-Go rewrite to Codex/OpenCode only when both forms pass the gates.
func rtkAgentRewrite(in *core.Input) core.Result {
	bin, cmd := paths.RTKBinary(), in.ToolCommand()
	pinned := rtkAgentPinnedCommand(in, bin, cmd)
	if pinned == "" {
		return core.Result{}
	}
	if judged := rtkWithCommand(in, pinned); judged == nil || !rtkGatesAllow(judged) || rtkCodexFilesDiffer(in, cmd, pinned) {
		return core.Result{}
	}
	updated := rtkAgentInput(in, pinned)
	if updated == nil {
		return core.Result{}
	}
	return core.Result{UpdatedInput: updated, Verdict: core.VerdictRewrite}
}

// rtkAgentPinnedCommand chooses a safe executable form for a Codex/OpenCode FastPath rewrite.
func rtkAgentPinnedCommand(in *core.Input, bin, cmd string) string {
	agent := in.Agent()
	if agent != core.AgentCodex && agent != core.AgentOpencode || !rtkAgentEligible(in, bin, cmd) {
		return ""
	}
	_, onPath := paths.RTKOnPath(bin)
	return rtkwrap.PinnedFastPath(cmd, rtkWord(bin, os.Getenv("HOME"), onPath))
}

// rtkAgentEligible gates before the rewrite; a code-mode run's scripts stay raw.
func rtkAgentEligible(in *core.Input, bin, cmd string) bool {
	call := rtkwrap.Call{Cmd: cmd, CWD: in.CWD, Bin: bin, Session: in.SessionID}
	return rtkwrap.Exception(rtkwrap.AgentHook, call) == "" && !core.GitCommitCmd().MatchString(cmd) &&
		in.Agent() != core.AgentCopilot && rtkMayRewrite(cmd) && rtkGatesAllow(in) && !rtkOpencodeEnvHit(in)
}

// rtkOpencodeEnvHit: opencode's env layers (rtk reads only its files) hold a bash rule other than allow-all.
func rtkOpencodeEnvHit(in *core.Input) bool {
	if in.Agent() != core.AgentOpencode {
		return false
	}
	var perms []any
	if raw := os.Getenv("OPENCODE_PERMISSION"); raw != "" {
		var perm any
		if json.Unmarshal([]byte(raw), &perm) != nil {
			return true
		}
		perms = append(perms, perm)
	}
	if raw := os.Getenv("OPENCODE_CONFIG_CONTENT"); raw != "" {
		var cfg struct {
			Permission  any
			Permissions any
			Agent       map[string]struct{ Permission any }
			Agents      map[string]struct{ Permissions any }
		}
		if json.Unmarshal([]byte(raw), &cfg) != nil {
			return true
		}
		perms = append(perms, cfg.Permission, cfg.Permissions)
		for _, a := range cfg.Agent {
			perms = append(perms, a.Permission)
		}
		for _, a := range cfg.Agents {
			perms = append(perms, a.Permissions)
		}
	}
	return slices.ContainsFunc(perms, func(perm any) bool { return !rtkOpencodeBashAllowsAll(perm) })
}

// rtkOpencodeBashAllowsAll: one V1 or V2 opencode permission value leaves bash/shell unset or allow-all.
func rtkOpencodeBashAllowsAll(perm any) bool {
	switch p := perm.(type) {
	case nil:
		return true
	case string:
		return p == "allow"
	case map[string]any:
		for _, key := range []string{"bash", "shell"} {
			v, ok := p[key]
			if !ok {
				continue
			}
			all, _ := v.(map[string]any)
			if v != "allow" && (len(all) != 1 || all["*"] != "allow") {
				return false
			}
		}
		return true
	case []any:
		return rtkOpencodeV2RulesAllowShell(p)
	}
	return false
}

// rtkOpencodeV2RulesAllowShell is true when no V2 permission rule restricts shell/bash.
func rtkOpencodeV2RulesAllowShell(rules []any) bool {
	for _, item := range rules {
		rule, ok := item.(map[string]any)
		if !ok {
			return false
		}
		act, _ := rule["action"].(string)
		if (act == "*" || act == "bash" || act == "shell") && rule["effect"] != "allow" {
			return false
		}
	}
	return true
}

// rtkGatesAllow: every Bash PreToolUse module the agent runs allows in.
func rtkGatesAllow(in *core.Input) bool {
	surface := "native"
	if in.Agent() == core.AgentOpencode {
		surface = "plugin"
	}
	for _, s := range settings.SpecsFor(in.Agent(), surface) {
		if s.Event != settings.EventPreToolUse || s.Name == "rtk-rewrite" || !rtkMatchesBash(s.Matcher) {
			continue
		}
		if judge, ok := rtkJudges[s.Name]; !ok || !judge(in) {
			return false
		}
	}
	return true
}

var rtkBashMatchers sync.Map

func rtkMatchesBash(matcher string) bool {
	if v, ok := rtkBashMatchers.Load(matcher); ok {
		return v.(bool)
	}
	re, err := regexp.Compile("^(?:" + matcher + ")$")
	hit := err == nil && re.MatchString("Bash")
	rtkBashMatchers.Store(matcher, hit)
	return hit
}

// rtkJudges are side-effect-free stand-ins for the Bash PreToolUse modules; a module missing here stops the rewrite.
var rtkJudges = map[string]func(*core.Input) bool{
	"safety-scan":   func(in *core.Input) bool { return Verdict(in) == core.Allow },
	"bash-timeout":  func(*core.Input) bool { return true }, // only sets a timeout; never refuses
	"guidance-path": func(*core.Input) bool { return true }, // only adds context for a triggered command; never refuses
	// Placement never refuses; only its own command rewrite stops this one. Its Bash path only reads git state.
	"docs-placement":       func(in *core.Input) bool { return docs.Placement(in).UpdatedInput == nil },
	"worktree-claim-check": func(*core.Input) bool { return true }, // only adds notices; never refuses
}

// rtkWithCommand is in's real payload with only the command replaced, parsed as the gate entries do; nil on error.
func rtkWithCommand(in *core.Input, cmd string) *core.Input {
	var doc map[string]any
	if json.Unmarshal(in.Raw, &doc) != nil || doc == nil {
		return nil
	}
	input, _ := doc["tool_input"].(map[string]any)
	if input == nil {
		return nil
	}
	input["command"] = cmd
	payload, err := json.Marshal(doc)
	if err != nil {
		return nil
	}
	judged := core.ParseInputFor(bytes.NewReader(payload), in.Agent())
	if judged.Invalid != "" || judged.ToolCommand() != cmd {
		return nil
	}
	return judged
}

// rtkCodexFilesDiffer: under codex's rules a raw and rewritten segment differ, one prompts or forbids, or checks fail.
func rtkCodexFilesDiffer(in *core.Input, cmd, rewritten string) bool {
	if in.Agent() != core.AgentCodex {
		return false
	}
	files, err := rtkCodexRuleFiles(in.CWD)
	if err != nil || len(files) == 0 {
		return err != nil
	}
	bin, err := exec.LookPath("codex")
	if err != nil {
		return true
	}
	empty := func(seg string) bool { return len(shell.Tokens(seg)) == 0 }
	raw, out := slices.DeleteFunc(shell.Segments(cmd), empty), slices.DeleteFunc(shell.Segments(rewritten), empty)
	if len(raw) != len(out) {
		return true
	}
	verdicts, err := rtkExecpolicy(bin, files, slices.Concat(raw, out))
	if err != nil {
		return true
	}
	return slices.ContainsFunc(verdicts[:len(raw)], func(v string) bool { return v != "" && v != "allow" }) ||
		!slices.Equal(verdicts[:len(raw)], verdicts[len(raw):])
}

// rtkExecpolicy is `codex execpolicy check`'s decision per segment ("" = no rule), 8 at a time within the budget.
func rtkExecpolicy(bin string, files, segs []string) ([]string, error) {
	args := []string{"execpolicy", "check"}
	for _, f := range files {
		args = append(args, "--rules", f)
	}
	ctx, cancel := core.HookContext("rtk-rewrite")
	defer cancel()
	verdicts, errs := make([]string, len(segs)), make([]error, len(segs))
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i, seg := range segs {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			c := exec.CommandContext(ctx, bin, slices.Concat(args, []string{"--"}, shell.Tokens(seg))...)
			c.WaitDelay = 200 * time.Millisecond
			out, err := c.Output()
			var reply struct{ Decision string }
			if err == nil {
				err = json.Unmarshal(out, &reply)
			}
			verdicts[i], errs[i] = reply.Decision, err
		})
	}
	wg.Wait()
	return verdicts, errors.Join(append(errs, ctx.Err())...)
}

// rtkCodexRuleDirs is every rules dir codex may load: $CODEX_HOME, /etc/codex, each absolute cwd ancestor's .codex.
func rtkCodexRuleDirs(cwd string) ([]string, error) {
	home, err := paths.CodexHome()
	if err != nil {
		return nil, err
	}
	if cwd == "" {
		return nil, errors.New("rtk: no cwd")
	}
	if cwd, err = filepath.Abs(cwd); err != nil {
		return nil, err
	}
	dirs := []string{filepath.Join(home, "rules"), filepath.Join("/etc", "codex", "rules")}
	for d := cwd; ; d = filepath.Dir(d) {
		dirs = append(dirs, filepath.Join(d, ".codex", "rules"))
		if filepath.Dir(d) == d {
			return dirs, nil
		}
	}
}

// rtkCodexRuleFiles is every regular *.rules file in rtkCodexRuleDirs; a dir or file it cannot read is an error.
func rtkCodexRuleFiles(cwd string) ([]string, error) {
	dirs, err := rtkCodexRuleDirs(cwd)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		for _, e := range entries {
			f := filepath.Join(dir, e.Name())
			if !strings.HasSuffix(e.Name(), ".rules") || slices.Contains(files, f) {
				continue
			}
			if fi, err := os.Stat(f); err != nil {
				return nil, err
			} else if fi.Mode().IsRegular() {
				files = append(files, f)
			}
		}
	}
	return files, nil
}

func rtkAgentInput(in *core.Input, pinned string) map[string]any {
	updated := in.CloneToolInput()
	if updated != nil {
		updated["command"] = pinned
	}
	return updated
}

// rtkRewrite is RTKRewrite for a Claude Bash call: rewritten in place in every mode.
func rtkRewrite(in *core.Input) core.Result {
	if rtkwrap.CodeModeFor(in.SessionID) {
		return core.Result{}
	}
	if suiteVerdict(in).UpdatedInput != nil { // the suite gate rewrites this command; a second rewrite would race it
		return core.Result{}
	}
	// no permissionDecision is set, so auto mode's classifier still judges the rewritten call
	bin := paths.RTKBinary()
	f := rtkPinnedForm(bin, in.CWD, in.ToolCommand())
	// updatedInput REPLACES the whole tool_input, so every original key (description, timeout…) must be echoed back.
	updated := in.CloneToolInput()
	if f.cmd == "" || updated == nil {
		return core.Result{}
	}
	notes := rtkNotes(in.SessionID, f.word, f.found, bin, f.onPath)
	if words := missWords(in.ToolCommand(), f.cmd, f.word); len(words) > 0 { // name what the rewrite put behind rtk
		const maxMiss = 5
		more := 0
		if len(words) > maxMiss {
			more, words = len(words)-maxMiss, words[:maxMiss]
		}
		notes = strings.TrimSpace(assets.RtkMiss(words, more) + "\n" + notes)
	}
	updated["command"] = f.cmd
	return core.Result{Context: notes, UpdatedInput: updated}
}

// rtkForm is a command's rtk form with its command word, and where PATH's rtk is; cmd "" means it runs as typed.
type rtkForm struct {
	cmd, word, found string
	onPath           bool
}

// rtkPinnedForm is the Go port's rtk form of cmd with every rtk pinned to bin; empty on a veto, no change or undecided.
func rtkPinnedForm(bin, cwd, cmd string) rtkForm {
	gated := rtkwrap.Exception(rtkwrap.ClaudeHook, rtkwrap.Call{Cmd: cmd, CWD: cwd, Bin: bin}) != ""
	if gated || !rtkMayRewrite(cmd) || core.GitCommitCmd().MatchString(cmd) {
		return rtkForm{}
	}
	rewritten, decided := rtkwrap.FastPath(cmd) // no fork: a command the Go port cannot decide runs as typed
	if !decided || rewritten == "" || rewritten == cmd {
		return rtkForm{}
	}
	found, onPath := paths.RTKOnPath(bin)
	word := textutil.QuoteSH(bin) // the command moves PATH or HOME, so bare rtk or "$HOME/…" could run another rtk
	if !rtkwrap.EnvAltered(cmd) {
		word = rtkWord(bin, os.Getenv("HOME"), onPath)
	}
	pinned := rtkwrap.PinRTK(rewritten, word)
	if word != "rtk" && rtkwrap.BareCount(pinned) > rtkwrap.BareCount(cmd) { // rtk put a bare rtk where PATH may not find it
		return rtkForm{}
	}
	return rtkForm{cmd: pinned, word: word, found: found, onPath: onPath}
}

// missWords are the command words the rewrite put behind rtk (more often than in orig); names only, never a command.
func missWords(orig, rewritten, word string) []string {
	if word != "" && word != "rtk" {
		orig, rewritten = strings.ReplaceAll(orig, word, "rtk"), strings.ReplaceAll(rewritten, word, "rtk") // a pinned path, even with spaces, becomes the bare word
	}
	before, after := rtkNames(orig), rtkNames(rewritten)
	var out []string
	for _, name := range after {
		if !slices.Contains(out, name) && countOf(after, name) > countOf(before, name) {
			out = append(out, name)
		}
	}
	return out
}

// rtkNames: per simple command (split on ; | & ( ) newline), the word after a command-position rtk.
func rtkNames(cmd string) []string {
	var out []string
	for seg := range strings.FieldsFuncSeq(cmd, func(r rune) bool { return strings.ContainsRune(";|&()\n", r) }) {
		toks := strings.Fields(seg)
		for len(toks) > 0 && strings.Contains(toks[0], "=") && !strings.HasPrefix(toks[0], "=") {
			toks = toks[1:]
		}
		if len(toks) > 1 && toks[0] == "rtk" {
			out = append(out, toks[1])
		}
	}
	return out
}

func countOf(names []string, name string) int {
	n := 0
	for _, s := range names {
		if s == name {
			n++
		}
	}
	return n
}

// rtkMayRewrite is false only when no word of cmd is one rtk rewrites, so skipping the ~10 ms exec loses nothing.
func rtkMayRewrite(cmd string) bool { return rtkwrap.MayRewrite(cmd) }

// rtkNotes is the once-per-session context: the bypass hint, plus the shadow notice when PATH lacks the pinned rtk.
func rtkNotes(sessionID, word, found, bin string, onPath bool) string {
	var notes []string
	if first, err := rtkSeen("hooks/rtk-note", sessionID, "note"); err != nil || first {
		notes = append(notes, assets.RtkNote(word))
	}
	if !onPath {
		if first, err := rtkSeen("hooks/rtk-shadow", sessionID, "shadow"); err == nil && first {
			notes = append(notes, rtkShadowNotice(found, bin))
		}
	}
	return strings.Join(notes, "\n")
}

// rtkSeen is core.SeenAdd, but no session id records nothing and counts as first: there is nothing to dedupe against.
func rtkSeen(kind, sessionID, key string) (bool, error) {
	if sessionID == "" {
		return true, nil
	}
	if seen, err := core.SeenHas(kind, sessionID, key); err == nil && seen {
		return false, nil // read-first: the lock and append are paid only when a note is due
	}
	return core.SeenAdd(kind, sessionID, key)
}

// rtkShadowNotice names PATH's rtk (untrusted: by path, never executed) and the fix; found "" means PATH has none.
func rtkShadowNotice(found, bin string) string {
	if found == "" {
		return assets.RtkShadowNone(bin)
	}
	return assets.RtkShadowFound(found)
}

// rtkWord spells bin so allow rules stay machine-independent: bare rtk on PATH, else `"$HOME/<rest>"`, else quoted.
func rtkWord(bin, home string, onPath bool) string {
	if onPath {
		return "rtk"
	}
	home = strings.TrimRight(home, "/")
	rest, ok := strings.CutPrefix(bin, home+"/")
	if home == "" || !ok {
		return textutil.QuoteSH(bin)
	}
	return `"$HOME/` + rtkDoubleQuoteEscaper.Replace(rest) + `"`
}

// rtkDoubleQuoteEscaper backslashes the four characters still special inside POSIX double quotes.
var rtkDoubleQuoteEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", `\$`, "`", "\\`")

// claudePrintRun reports whether a chain segment launches a headless claude print run (-p/--print).
func claudePrintRun(cmd string) bool {
	if clean := shellQuoteStripper.Replace(cmd); !strings.Contains(clean, "-p") ||
		!textutil.ContainsAny(clean, "claude", paths.HookBinaryName) {
		return false
	}
	for _, seg := range shell.Segments(cmd) {
		if w := unwrapAll(shell.Tokens(seg)); len(w) > 0 && claudePrintArgs(filepath.Base(w[0]), w[1:]) {
			return true
		}
	}
	return false
}

// claudePrintArgs: claude-code takes -p only before its subcommand; claude takes it anywhere.
func claudePrintArgs(prog string, args []string) bool {
	if prog != "claude" && !shell.IsHarnessName(prog) { // .hookd hands -p to claude-code
		return false
	}
	i := slices.IndexFunc(args, func(a string) bool { return a == "-p" || a == "--print" })
	if i < 0 || slices.ContainsFunc(args, claudeInfoFlag) {
		return false
	}
	if end := slices.Index(args, "--"); end >= 0 && end < i {
		return false
	}
	return prog == "claude" || !slices.ContainsFunc(args[:i], claudeWord)
}

func claudeInfoFlag(a string) bool {
	return a == "-h" || a == "--help" || a == "--version" || a == "-v"
}

func claudeWord(a string) bool { return !strings.HasPrefix(a, "-") }
