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
	}
	if cloned == nil {
		return in, false
	}
	return cloned, true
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
	if len(u.Args) > 0 && u.Args[0] == "help" {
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

func matchHelpFlag(base string, args []string) (string, bool) {
	var sub []string
	seenFlag := false
	for i, a := range args {
		if a == "--" {
			return "", false
		}
		if a == "--help" {
			return joinHint(base, sub, a), true
		}
		// Require -h to be the sole flag and final token so commands like `tar -h -tf` or `psql -h host` stay untouched.
		if a == "-h" && !seenFlag && i == len(args)-1 && !nonHelpH[base] {
			return joinHint(base, sub, a), true
		}
		if strings.HasPrefix(a, "-") {
			seenFlag = true
			continue
		}
		// Keep only leading plain subcommand words; never echo flag arguments (which may carry credentials).
		if !seenFlag && len(sub) < 3 && isSubcommandWord(a) {
			sub = append(sub, a)
		}
	}
	return "", false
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
	if s == "" || len(s) > 32 {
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
