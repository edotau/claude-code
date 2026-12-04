// Package loss names what a config codec or a wire translation could not carry (standard library only).
package loss

// Kind says what happened to one value the target could not hold as given.
type Kind string

// Loss kinds.
const (
	Dropped     Kind = "dropped"      // the target has no place for it; it was left out
	Degraded    Kind = "degraded"     // written in a weaker form, named in Detail
	Extra       Kind = "extra"        // a vendor-only key kept under extras, not portable
	NotWritten  Kind = "not_written"  // the target file belongs to the vendor or the user; printed as a patch
	CommentLost Kind = "comment_lost" // comments or formatting did not survive the transcode
	Unsupported Kind = "unsupported"  // no form exists and leaving it out would change the meaning
)

// IsValid reports one of the six values.
func (k Kind) IsValid() bool {
	switch k {
	case Dropped, Degraded, Extra, NotWritten, CommentLost, Unsupported:
		return true
	}
	return false
}

// Loss is one value that did not carry across unchanged.
type Loss struct {
	Vendor string `json:"vendor"` // the agent whose config, or the wire whose message, is the target
	Path   string `json:"path"`   // where in the source it sat, such as hooks[2] or permissions.ask
	Kind   Kind   `json:"kind"`
	Detail string `json:"detail,omitempty"` // what was written or why not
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
