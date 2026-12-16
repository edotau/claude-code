// Package loss names what a config codec or a wire translation could not carry (standard library only).
package loss

// Kind says what happened to one value the target could not hold as given.
type Kind string

// Loss kinds: left out, weakened, kept as extras, printed as a patch, comments lost, or no form exists.
const (
	Dropped     Kind = "dropped"
	Degraded    Kind = "degraded"
	Extra       Kind = "extra"
	NotWritten  Kind = "not_written"
	CommentLost Kind = "comment_lost"
	Unsupported Kind = "unsupported"
)

// IsValid reports one of the six values.
func (k Kind) IsValid() bool {
	switch k {
	case Dropped, Degraded, Extra, NotWritten, CommentLost, Unsupported:
		return true
	}
	return false
}

// Loss is one value that did not carry across unchanged, by target Vendor, source Path (hooks[2]), Kind and Detail.
type Loss struct {
	Vendor string `json:"vendor"`
	Path   string `json:"path"`
	Kind   Kind   `json:"kind"`
	Detail string `json:"detail,omitempty"`
}

// Report lists every loss of one encode or translation; it informs and never refuses.
type Report struct {
	Items []Loss `json:"items,omitempty"`
}

// Empty reports that nothing was lost.
func (r Report) Empty() bool { return len(r.Items) == 0 }

// Count returns how many items have the kind.
func (r Report) Count(kind Kind) int {
	n := 0
	for _, it := range r.Items {
		if it.Kind == kind {
			n++
		}
	}
	return n
}

// With returns a new report holding r's items followed by more; r is not changed.
func (r Report) With(more ...Loss) Report {
	items := make([]Loss, 0, len(r.Items)+len(more))
	items = append(items, r.Items...)
	return Report{Items: append(items, more...)}
}
