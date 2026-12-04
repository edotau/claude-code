package textx

import (
	"strings"
	"unicode"
)

// Tokenize lowercases text and splits it on every rune that is not a letter or digit, dropping empty tokens.
func Tokenize(text string) []string {
	fields := strings.FieldsFunc(text, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	for i, f := range fields {
		fields[i] = strings.ToLower(f)
	}
	return fields
}
