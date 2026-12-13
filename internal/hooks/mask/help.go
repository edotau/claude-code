package mask

import (
	"fmt"
	"maps"
	"strings"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/platform/shell"
)

const (
	defaultHelpMaxLines = 40
	defaultHelpMaxBytes = 2048
)

// helpSubcommandCLIs lists CLIs where `<cmd> help [topic]` is a help subcommand rather than a filename argument.
var helpSubcommandCLIs = map[string]bool{
	"go": true, "git": true, "gh": true, "cargo": true, "npm": true, "pnpm": true, "yarn": true,
	"docker": true, "kubectl": true, "helm": true, "terraform": true, "uv": true, "pip": true,
	"brew": true, "mise": true, "claude": true, "claude-code": true, "codex": true, "copilot": true,
	"gemini": true, "opencode": true, "rtk": true, "tailscale": true, "databricks": true,
}

// nonHelpH lists commands whose -h flag means human-readable, no-filename, dereference, or host rather than help.
var nonHelpH = map[string]bool{
	"ls": true, "du": true, "df": true, "free": true, "sort": true, "lsblk": true,
	"tar": true, "grep": true, "egrep": true, "fgrep": true, "chown": true, "chgrp": true, "chmod": true,
	"psql": true, "mysql": true, "redis-cli": true, "rsync": true,
}

// trimHelpOutput trims oversized Bash help/usage output after secret scrubbing, preserving response structure.
func trimHelpOutput(in event.HookInput, out any, maxLines, maxBytes int, scrub func(string) string) (any, bool) {
	if (in.Event != "" && in.Event != event.PostToolUse) || !in.IsBash() || out == nil {
		return out, false
	}
	cmd, _ := in.ToolCommand()
	hintCmd, ok := helpCommand(cmd)
	if !ok {
		return out, false
	}
	if scrub != nil {
		hintCmd = scrub(hintCmd)
	}
	switch v := out.(type) {
	case string:
		return trimHelpText(v, hintCmd, maxLines, maxBytes)
	case []byte:
		trimmed, changed := trimHelpText(string(v), hintCmd, maxLines, maxBytes)
		if !changed {
			return out, false
		}
		return trimmed, true
	case map[string]any:
		return trimHelpMap(v, hintCmd, maxLines, maxBytes)
	default:
		return out, false
	}
}

func trimHelpMap(in map[string]any, hintCmd string, maxLines, maxBytes int) (map[string]any, bool) {
	var cloned map[string]any
	for _, key := range []string{"stdout", "stderr", "output", "content"} {
		text, ok := in[key].(string)
		if !ok || text == "" {
			continue
		}
		trimmed, changed := trimHelpText(text, hintCmd, maxLines, maxBytes)
		if !changed {
			continue
		}
		if cloned == nil {
			cloned = maps.Clone(in)
		}
		cloned[key] = trimmed
		if key == "output" {
			syncContentTextParts(cloned, text, trimmed)
		}
	}
	if cloned == nil {
		return in, false
	}
	return cloned, true
}

// syncContentTextParts updates OpenCode-style content text entries that mirror an updated output string.
func syncContentTextParts(cloned map[string]any, oldText, newText string) {
	parts, ok := cloned["content"].([]any)
	if !ok || oldText == "" {
		return
	}
	var updated []any
	for i, item := range parts {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if cur, _ := m["text"].(string); cur != oldText {
			continue
		}
		if updated == nil {
			updated = append([]any(nil), parts...)
		}
		cp := maps.Clone(m)
		cp["text"] = newText
		updated[i] = cp
	}
	if updated != nil {
		cloned["content"] = updated
	}
}

// helpCommand reports whether cmd is a single unpiped CLI help invocation and returns a runnable hint command.
func helpCommand(cmd string) (string, bool) {
	segs, err := shell.SplitSegments(strings.TrimSpace(cmd))
	if err != nil || len(segs) != 1 || segs[0].HasPipe || segs[0].HasHeredoc || len(segs[0].Words) == 0 {
		return "", false
	}
	u := unwrapHelpTarget(segs[0].Words)
	if u.Base == "" {
		return "", false
	}
	if u.Base == "help" {
		return joinHint("help", safeSubcommands(u.Args), ""), true
	}
	if len(u.Args) > 0 && u.Args[0] == "help" && helpSubcommandCLIs[u.Base] {
		return joinHint(u.Base, append([]string{"help"}, safeSubcommands(u.Args[1:])...), ""), true
	}
	return matchHelpFlag(u.Base, u.Args)
}

func unwrapHelpTarget(words []string) shell.Unwrapped {
	u := shell.Unwrap(words)
	if u.Base != "rtk" || len(u.Args) == 0 {
		return u
	}
	if u.Args[0] == "-h" || u.Args[0] == "--help" || u.Args[0] == "help" {
		return u
	}
	rest := u.Args
	for len(rest) > 0 && strings.HasPrefix(rest[0], "-") {
		rest = rest[1:]
	}
	if len(rest) == 0 {
		return u
	}
	return shell.Unwrap(rest)
}

// matchHelpFlag matches `<cmd> [subcmd...] --help|-h` with no prior flags or trailing args to avoid script/data hits.
func matchHelpFlag(base string, args []string) (string, bool) {
	if len(args) == 0 {
		return "", false
	}
	last := args[len(args)-1]
	if last != "--help" && (last != "-h" || nonHelpH[base]) {
		return "", false
	}
	var sub []string
	for _, a := range args[:len(args)-1] {
		if !isSubcommandWord(a) {
			return "", false
		}
		if len(sub) < 3 {
			sub = append(sub, a)
		}
	}
	return joinHint(base, sub, last), true
}

func safeSubcommands(args []string) []string {
	var out []string
	for _, a := range args {
		if strings.HasPrefix(a, "-") || !isSubcommandWord(a) {
			break
		}
		out = append(out, a)
		if len(out) >= 3 {
			break
		}
	}
	return out
}

func joinHint(base string, sub []string, flag string) string {
	parts := make([]string, 0, len(sub)+2)
	parts = append(parts, base)
	parts = append(parts, sub...)
	if flag != "" {
		parts = append(parts, flag)
	}
	return strings.Join(parts, " ")
}

func isSubcommandWord(s string) bool {
	if s == "" || len(s) > 32 || s[0] == '-' {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			continue
		}
		return false
	}
	return true
}

func trimHelpText(text, hintCmd string, maxLines, maxBytes int) (string, bool) {
	if maxLines <= 0 || maxBytes <= 0 || text == "" {
		return text, false
	}
	totalLines := countLines(text)
	if totalLines <= maxLines && len(text) <= maxBytes {
		return text, false
	}
	head := cutHelpHead(text, maxLines, maxBytes)
	keptLines := countLines(head)
	cutLines := max(totalLines-keptLines, 0)
	cutBytes := max(len(text)-len(head), 0)
	note := fmt.Sprintf("\n... [trimmed %d lines (%d bytes) of help output; search with: %s | rg <flag>]",
		cutLines, cutBytes, hintCmd)
	return strings.TrimRight(head, "\n") + note, true
}

func cutHelpHead(text string, maxLines, maxBytes int) string {
	limit := len(text)
	if limit > maxBytes {
		limit = cutToRuneStart(text, maxBytes)
		if nl := strings.LastIndexByte(text[:limit], '\n'); nl >= maxBytes/2 {
			limit = nl
		}
	}
	head := text[:limit]
	lines := 0
	for i := 0; i < len(head); i++ {
		if head[i] != '\n' {
			continue
		}
		lines++
		if lines == maxLines {
			return head[:i]
		}
	}
	return head
}

func cutToRuneStart(s string, limit int) int {
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return limit
}

func countLines(s string) int {
	if s == "" {
		return 0
	}
	n := strings.Count(s, "\n")
	if !strings.HasSuffix(s, "\n") {
		n++
	}
	return n
}
