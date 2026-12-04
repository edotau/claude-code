package shell

import (
	"path/filepath"
	"strings"
)

type Unwrapped struct {
	Env      []string
	Wrappers []string
	Program  string
	Args     []string
	Base     string
}

var (
	envArgFlags     = ParseWordFile("-u\n--unset\n-C\n--chdir\n-S\n--split-string")
	sudoArgFlags    = ParseWordFile("-u\n--user\n-g\n--group\n-C\n--close-from\n-D\n--chdir\n-h\n--host\n-p\n--prompt\n-r\n--role\n-t\n--type\n-T\n--command-timeout\n-U\n--other-user")
	timeArgFlags    = ParseWordFile("-f\n--format\n-o\n--output")
	niceArgFlags    = ParseWordFile("-n\n--adjustment")
	timeoutArgFlags = ParseWordFile("-k\n--kill-after\n-s\n--signal")
	ioniceArgFlags  = ParseWordFile("-c\n--class\n-n\n--classdata")
	stdbufArgFlags  = ParseWordFile("-i\n--input\n-o\n--output\n-e\n--error")
)

// Unwrap peels leading KEY=VAL assignments and transparent execution wrappers to expose the target command.
func Unwrap(words []string) Unwrapped {
	var out Unwrapped
	for len(words) > 0 {
		if isEnvAssign(words[0]) {
			out.Env = append(out.Env, words[0])
			words = words[1:]
			continue
		}
		next, ok := stepWrapper(words, &out)
		if !ok {
			break
		}
		words = next
	}
	if len(words) > 0 {
		out.Program = words[0]
		out.Base = filepath.Base(words[0])
		if len(words) > 1 {
			out.Args = words[1:]
		}
	}
	return out
}

func stepWrapper(words []string, out *Unwrapped) ([]string, bool) {
	base := filepath.Base(words[0])
	rest := words[1:]
	switch base {
	case "env":
		out.Wrappers = append(out.Wrappers, words[0])
		return unwrapEnv(rest, out), true
	case "sudo":
		out.Wrappers = append(out.Wrappers, words[0])
		return unwrapFlags(rest, sudoArgFlags), true
	case "time":
		out.Wrappers = append(out.Wrappers, words[0])
		return unwrapFlags(rest, timeArgFlags), true
	case "command", "builtin", "nohup":
		out.Wrappers = append(out.Wrappers, words[0])
		return unwrapFlags(rest, nil), true
	case "nice":
		out.Wrappers = append(out.Wrappers, words[0])
		return unwrapFlags(rest, niceArgFlags), true
	case "timeout":
		out.Wrappers = append(out.Wrappers, words[0])
		return unwrapTimeout(rest), true
	case "ionice":
		out.Wrappers = append(out.Wrappers, words[0])
		return unwrapFlags(rest, ioniceArgFlags), true
	case "stdbuf":
		out.Wrappers = append(out.Wrappers, words[0])
		return unwrapFlags(rest, stdbufArgFlags), true
	default:
		return words, false
	}
}

func unwrapEnv(words []string, out *Unwrapped) []string {
	for len(words) > 0 {
		w := words[0]
		if w == "--" {
			return words[1:]
		}
		if envArgFlags.Has(w) {
			words = advanceN(words, 2)
			continue
		}
		if strings.HasPrefix(w, "-") {
			words = words[1:]
			continue
		}
		if isEnvAssign(w) {
			out.Env = append(out.Env, w)
			words = words[1:]
			continue
		}
		break
	}
	return words
}

func unwrapFlags(words []string, argFlags WordSet) []string {
	for len(words) > 0 {
		w := words[0]
		if w == "--" {
			return words[1:]
		}
		if !strings.HasPrefix(w, "-") || w == "-" {
			break
		}
		if argFlags.Has(w) {
			words = advanceN(words, 2)
			continue
		}
		words = words[1:]
	}
	return words
}

func unwrapTimeout(words []string) []string {
	words = unwrapFlags(words, timeoutArgFlags)
	if len(words) > 0 {
		words = words[1:]
	}
	return words
}

func advanceN(words []string, n int) []string {
	if len(words) <= n {
		return nil
	}
	return words[n:]
}

func isEnvAssign(word string) bool {
	eq := strings.IndexByte(word, '=')
	if eq <= 0 {
		return false
	}
	for i := 0; i < eq; i++ {
		c := word[i]
		if i == 0 && !isIdentStart(c) {
			return false
		}
		if i > 0 && !isIdentCont(c) {
			return false
		}
	}
	return true
}

func isIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isIdentCont(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9')
}
