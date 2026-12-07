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

// stopwords are conversational and structural words too common to rank notes or guidance by.
var stopwords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "this": true, "that": true, "from": true, "into": true,
	"are": true, "was": true, "were": true, "you": true, "your": true, "can": true, "should": true, "would": true,
	"could": true, "please": true, "what": true, "when": true, "where": true, "which": true, "how": true, "why": true,
	"have": true, "has": true, "not": true, "but": true, "all": true, "any": true, "use": true, "make": true,
	"let": true, "its": true, "our": true, "out": true, "now": true, "then": true, "there": true, "here": true,
	"also": true, "just": true, "like": true, "want": true, "need": true, "does": true, "did": true,
	"thanks": true, "thank": true, "looks": true, "good": true, "great": true, "nice": true, "sure": true,
	"okay": true, "yep": true, "yeah": true, "nope": true, "done": true, "cool": true, "fine": true,
	"sounds": true, "alright": true,
}

// Keywords lowercases text and keeps distinct non-stopword tokens of at least 3 runes, in order of appearance.
func Keywords(text string, limit int) []string {
	seen := map[string]bool{}
	var out []string
	for _, w := range Tokenize(text) {
		if len(w) < 3 || stopwords[w] || seen[w] {
			continue
		}
		seen[w] = true
		out = append(out, w)
		if limit > 0 && len(out) == limit {
			break
		}
	}
	return out
}
