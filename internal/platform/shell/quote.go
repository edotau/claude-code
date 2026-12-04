package shell

import "strings"

// Quote avoids wrapping safe ASCII tokens so generated command lines stay human-readable.
func Quote(s string) string {
	if s == "" {
		return "''"
	}
	if isSafeBareWord(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Join quotes each element independently so embedded spaces and metacharacters never split argv.
func Join(words []string) string {
	if len(words) == 0 {
		return ""
	}
	quoted := make([]string, len(words))
	for i, w := range words {
		quoted[i] = Quote(w)
	}
	return strings.Join(quoted, " ")
}

func isSafeBareWord(s string) bool {
	for i := 0; i < len(s); i++ {
		if !isSafeBareByte(s[i]) {
			return false
		}
	}
	return true
}

func isSafeBareByte(c byte) bool {
	if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
		return true
	}
	switch c {
	case '_', '@', '%', '+', '=', ':', ',', '.', '/', '-':
		return true
	default:
		return false
	}
}
