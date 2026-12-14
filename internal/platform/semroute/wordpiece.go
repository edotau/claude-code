// Package semroute routes text by cosine similarity over a static (model2vec-style) embedding table, so a hook or a
// router can decide without a model call and escalate only when the top match is weak or too close to the next one.
package semroute

import (
	"strings"
	"unicode"
)

const (
	maxWordRunes  = 100 // upstream WordPiece max_input_chars_per_word: a longer word is [UNK]
	maxTokens     = 512 // upstream model2vec encode max_length
	subwordPrefix = "##"
)

// tokenize applies the BERT normalizer and pre-tokenizer, then greedy WordPiece; unknown words are dropped, as
// model2vec drops [UNK] before pooling.
func (t *Table) tokenize(text string) []int {
	var ids []int
	for _, word := range preTokenize(normalize(text)) {
		ids = append(ids, t.wordPiece(word)...)
		if len(ids) >= maxTokens {
			return ids[:maxTokens]
		}
	}
	return ids
}

// normalize is BertNormalizer{clean_text, handle_chinese_chars, lowercase} with accents stripped, as lowercase implies.
func normalize(text string) string {
	var b strings.Builder
	b.Grow(len(text))
	for _, r := range text {
		switch {
		case r == 0 || r == unicode.ReplacementChar || isControl(r):
			continue
		case isWhitespace(r):
			b.WriteByte(' ')
		case isCJK(r):
			b.WriteByte(' ')
			b.WriteRune(r)
			b.WriteByte(' ')
		default:
			b.WriteRune(r)
		}
	}
	return stripAccents(strings.ToLower(b.String()))
}

func stripAccents(s string) string {
	ascii := true
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			ascii = false
			break
		}
	}
	if ascii {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		switch folded, ok := accentFold[r]; {
		case ok:
			b.WriteString(folded)
		case unicode.Is(unicode.Mn, r): // an already-decomposed combining mark
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// preTokenize is BertPreTokenizer: split on whitespace and give every punctuation rune its own word.
func preTokenize(text string) []string {
	var words []string
	start := -1
	flush := func(end int) {
		if start >= 0 {
			words = append(words, text[start:end])
			start = -1
		}
	}
	for i, r := range text {
		switch {
		case r == ' ':
			flush(i)
		case isPunct(r):
			flush(i)
			words = append(words, string(r))
		case start < 0:
			start = i
		}
	}
	flush(len(text))
	return words
}

// wordPiece splits one word by greedy longest match; a word with any unmatched piece yields nothing ([UNK]).
func (t *Table) wordPiece(word string) []int {
	if len([]rune(word)) > maxWordRunes {
		return nil
	}
	var ids []int
	for start := 0; start < len(word); {
		end, id := len(word), -1
		for ; end > start; end-- {
			if !isBoundary(word, end) {
				continue
			}
			piece := word[start:end]
			if start > 0 {
				piece = subwordPrefix + piece
			}
			if id = t.lookup(piece); id >= 0 {
				break
			}
		}
		if id < 0 {
			return nil
		}
		ids = append(ids, id)
		start = end
	}
	return ids
}

// isBoundary reports a byte offset that starts a rune, so pieces never split a UTF-8 sequence.
func isBoundary(s string, i int) bool { return i == len(s) || s[i]&0xC0 != 0x80 }

func isWhitespace(r rune) bool {
	return r == ' ' || r == '\t' || r == '\n' || r == '\r' || unicode.Is(unicode.Zs, r)
}

func isControl(r rune) bool {
	if r == '\t' || r == '\n' || r == '\r' {
		return false
	}
	return unicode.In(r, unicode.Cc, unicode.Cf)
}

func isPunct(r rune) bool {
	if (r >= 33 && r <= 47) || (r >= 58 && r <= 64) || (r >= 91 && r <= 96) || (r >= 123 && r <= 126) {
		return true
	}
	return unicode.IsPunct(r)
}

func isCJK(r rune) bool {
	return (r >= 0x4E00 && r <= 0x9FFF) || (r >= 0x3400 && r <= 0x4DBF) || (r >= 0x20000 && r <= 0x2A6DF) ||
		(r >= 0x2A700 && r <= 0x2B73F) || (r >= 0x2B740 && r <= 0x2B81F) || (r >= 0x2B820 && r <= 0x2CEAF) ||
		(r >= 0xF900 && r <= 0xFAFF) || (r >= 0x2F800 && r <= 0x2FA1F)
}
