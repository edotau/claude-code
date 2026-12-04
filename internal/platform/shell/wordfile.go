package shell

import (
	"slices"
	"strings"
)

type WordSet map[string]struct{}

func (w WordSet) Has(word string) bool {
	if len(w) == 0 {
		return false
	}
	_, ok := w[word]
	return ok
}

// Sorted returns a deterministic lexicographic slice so callers never depend on map iteration order.
func (w WordSet) Sorted() []string {
	if len(w) == 0 {
		return nil
	}
	out := make([]string, 0, len(w))
	for word := range w {
		out = append(out, word)
	}
	slices.Sort(out)
	return out
}

// ParseWordFile strips inline '#' comments before trimming so trailing annotations do not pollute entries.
func ParseWordFile(raw string) WordSet {
	set := make(WordSet)
	for _, line := range strings.Split(raw, "\n") {
		if idx := strings.IndexByte(line, '#'); idx >= 0 {
			line = line[:idx]
		}
		word := strings.TrimSpace(line)
		if word != "" {
			set[word] = struct{}{}
		}
	}
	return set
}
