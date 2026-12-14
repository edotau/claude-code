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
	n := strings.Count(s, "'")
	if n == 0 {
		return "'" + s + "'"
	}
	var b strings.Builder
	b.Grow(len(s) + 2 + 3*n)
	writeQuoted(&b, s)
	return b.String()
}

// Join quotes each element independently so embedded spaces and metacharacters never split argv.
func Join(words []string) string {
	switch len(words) {
	case 0:
		return ""
	case 1:
		return Quote(words[0])
	}
	// Reserve separators and a pair of quotes per word; embedded apostrophes may need more space.
	size := 3*len(words) - 1
	for _, w := range words {
		size += len(w)
	}
	var b strings.Builder
	b.Grow(size)
	for i, w := range words {
		if i != 0 {
			b.WriteByte(' ')
		}
		if w != "" && isSafeBareWord(w) {
			b.WriteString(w)
		} else {
			writeQuoted(&b, w)
		}
	}
	return b.String()
}

func writeQuoted(b *strings.Builder, s string) {
	b.WriteByte('\'')
	for {
		before, after, found := strings.Cut(s, "'")
		b.WriteString(before)
		if !found {
			break
		}
		b.WriteString(`'\''`)
		s = after
	}
	b.WriteByte('\'')
}

func isSafeBareWord(s string) bool {
	for i := 0; i < len(s); i++ {
		if !safeBare[s[i]] {
			return false
		}
	}
	return true
}

var safeBare = func() [256]bool {
	var safe [256]bool
	for _, c := range "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_@%+=:,./-" {
		safe[c] = true
	}
	return safe
}()
