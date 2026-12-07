// Package memo defines memory bank entries, notes, scopes, code links, operations and recall contracts.
package memo

import "time"

// EntryID uniquely identifies one structured memory entry across documents.
type EntryID string

// IsValid reports whether the entry id is non-empty.
func (id EntryID) IsValid() bool { return id != "" }

// DocID identifies a Markdown document by its memory-relative slash path.
type DocID string

// IsValid reports whether the document id is non-empty.
func (id DocID) IsValid() bool { return id != "" }

// NoteType is the Claude Code native frontmatter metadata.type value for a note.
type NoteType string

// Claude Code native note types.
const (
	NoteUser      NoteType = "user"
	NoteFeedback  NoteType = "feedback"
	NoteProject   NoteType = "project"
	NoteReference NoteType = "reference"
	NotePrinciple NoteType = "principle"
	NoteTopic     NoteType = "topic"
	NoteReport    NoteType = "report"
)

// IsValid reports whether t is one of the seven defined note types.
func (t NoteType) IsValid() bool {
	switch t {
	case NoteUser, NoteFeedback, NoteProject, NoteReference, NotePrinciple, NoteTopic, NoteReport:
		return true
	}
	return false
}

// EntryKind classifies a structured memory entry or captured learning.
type EntryKind string

// Memory entry kinds.
const (
	EntryDecision  EntryKind = "decision"
	EntryBug       EntryKind = "bug"
	EntryGotcha    EntryKind = "gotcha"
	EntryPrinciple EntryKind = "principle"
	EntryFact      EntryKind = "fact"
	EntryNext      EntryKind = "next"
	EntryNote      EntryKind = "note"
)

// IsValid reports whether k is one of the seven defined entry kinds.
func (k EntryKind) IsValid() bool {
	switch k {
	case EntryDecision, EntryBug, EntryGotcha, EntryPrinciple, EntryFact, EntryNext, EntryNote:
		return true
	}
	return false
}

// Entry is one addressable unit of structured memory within a document.
type Entry struct {
	ID        EntryID   `json:"id"`
	DocID     DocID     `json:"doc_id"`
	Path      string    `json:"path"`
	Kind      EntryKind `json:"kind"`
	Title     string    `json:"title,omitempty"`
	Body      string    `json:"body"`
	Tags      []string  `json:"tags,omitempty"`
	Links     []LinkRef `json:"links,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	Hash      string    `json:"hash,omitempty"`
}

// IsValid reports whether the entry has a valid id, document id, kind and body.
func (e Entry) IsValid() bool {
	return e.ID.IsValid() && e.DocID.IsValid() && e.Kind.IsValid() && e.Body != ""
}
