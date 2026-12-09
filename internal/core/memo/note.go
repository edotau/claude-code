package memo

import "time"

// Frontmatter holds the parsed YAML header of a memory note in Claude Code native layout.
type Frontmatter struct {
	Name        string            `json:"name"`
	Description string            `json:"description"`
	Type        NoteType          `json:"type"`
	Category    FeedbackCategory  `json:"category,omitempty"`
	Tags        []string          `json:"tags,omitempty"`
	Repo        string            `json:"repo,omitempty"`
	Project     string            `json:"project,omitempty"`
	Keywords    []string          `json:"keywords,omitempty"`
	Scope       string            `json:"scope,omitempty"` // "global" keeps a note in every repo's recall
	Extra       map[string]string `json:"extra,omitempty"`
}

// IsValid reports whether the frontmatter has a name, description and valid note type.
func (f Frontmatter) IsValid() bool {
	return f.Name != "" && f.Description != "" && f.Type.IsValid()
}

// Note represents one whole-topic Markdown file under memory/ without length splitting.
type Note struct {
	ID          DocID       `json:"id"`
	Path        string      `json:"path"`
	Frontmatter Frontmatter `json:"frontmatter"`
	Body        string      `json:"body"`
	WikiLinks   []string    `json:"wiki_links,omitempty"`
	CodeLinks   []LinkRef   `json:"code_links,omitempty"`
	Scopes      []DocScope  `json:"scopes,omitempty"`
	Hash        string      `json:"hash,omitempty"`
	ModTime     time.Time   `json:"mod_time"`
	Size        int64       `json:"size"`
}

// IndexRow builds the one-line pointer entry for this note in MEMORY.md.
func (n Note) IndexRow() IndexRow {
	return IndexRow{
		Name:        n.Frontmatter.Name,
		Path:        n.Path,
		Description: n.Frontmatter.Description,
		Type:        n.Frontmatter.Type,
		Repo:        n.Frontmatter.Repo,
		Project:     n.Frontmatter.Project,
	}
}

// IndexRow is a one-line pointer in the generated repo-sectioned MEMORY.md index.
type IndexRow struct {
	Name        string   `json:"name"`
	Path        string   `json:"path"`
	Description string   `json:"description"`
	Type        NoteType `json:"type"`
	Repo        string   `json:"repo,omitempty"`
	Project     string   `json:"project,omitempty"`
	Links       []string `json:"links,omitempty"`
}

// IndexSection groups MEMORY.md pointer rows under one scope heading.
type IndexSection struct {
	Title      string     `json:"title"`
	ScopeKind  ScopeKind  `json:"scope_kind"`
	ScopeValue string     `json:"scope_value,omitempty"`
	Rows       []IndexRow `json:"rows,omitempty"`
}

// NoteIndex represents the complete generated MEMORY.md index across all sections.
type NoteIndex struct {
	GeneratedAt time.Time      `json:"generated_at"`
	Sections    []IndexSection `json:"sections,omitempty"`
}
