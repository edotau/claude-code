package vscode

import "bytes"

// Removed members and replaced arrays can contain comments; retain those as trailing standalone comments.
func retainComments(before, after []byte) []byte {
	remaining := make(map[string]int)
	for _, text := range comments(after) {
		remaining[text]++
	}
	for _, text := range comments(before) {
		if remaining[text] > 0 {
			remaining[text]--
			continue
		}
		after = append(after, '\n')
		after = append(after, text...)
		after = append(after, '\n')
	}
	return after
}

func comments(raw []byte) []string {
	var out []string
	for i := 0; i < len(raw); i++ {
		switch {
		case raw[i] == '"':
			i = quotedEnd(raw, i)
		case bytes.HasPrefix(raw[i:], []byte("//")):
			end := bytes.IndexByte(raw[i:], '\n')
			if end < 0 {
				end = len(raw) - i
			}
			out = append(out, string(raw[i:i+end]))
			i += end - 1
		case bytes.HasPrefix(raw[i:], []byte("/*")):
			end := bytes.Index(raw[i+2:], []byte("*/"))
			if end < 0 {
				end = len(raw) - i - 4
			}
			end += i + 4
			out = append(out, string(raw[i:end]))
			i = end - 1
		}
	}
	return out
}

func quotedEnd(raw []byte, start int) int {
	for i := start + 1; i < len(raw); i++ {
		if raw[i] == '\\' {
			i++
			continue
		}
		if raw[i] == '"' {
			return i
		}
	}
	return len(raw) - 1
}
