package memo

// ScopeKind names the kind of scope association for a memory document in doc_scopes.
type ScopeKind string

// Document scope kinds in the single shared memory bank (M7).
const (
	ScopeRepo     ScopeKind = "repo"
	ScopeProject  ScopeKind = "project"
	ScopeKeyword  ScopeKind = "keyword"
	ScopeCategory ScopeKind = "category"
	ScopeGlobal   ScopeKind = "global"
)

// IsValid reports whether k is one of the five defined scope kinds.
func (k ScopeKind) IsValid() bool {
	switch k {
	case ScopeRepo, ScopeProject, ScopeKeyword, ScopeCategory, ScopeGlobal:
		return true
	}
	return false
}

// DocScope associates a document with a repo, project, keyword or global scope in memory.db.
type DocScope struct {
	DocID  DocID     `json:"doc_id"`
	Kind   ScopeKind `json:"kind"`
	Value  string    `json:"value"`
	Source string    `json:"source,omitempty"`
	Weight float64   `json:"weight,omitempty"`
}

// IsValid reports whether the document scope has a valid doc id, kind and value (unless global).
func (s DocScope) IsValid() bool {
	if !s.DocID.IsValid() || !s.Kind.IsValid() {
		return false
	}
	return s.Kind == ScopeGlobal || s.Value != ""
}
