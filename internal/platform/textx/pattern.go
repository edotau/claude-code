package textx

import (
	"regexp"
	"sync"
)

// Pattern returns a shared, immutable compiled expression on first use.
type Pattern func() *regexp.Regexp

// LazyRegexp defers compilation of a constant expression until a command needs it.
func LazyRegexp(expr string) Pattern {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}
