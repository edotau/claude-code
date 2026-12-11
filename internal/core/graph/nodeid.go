// Package graph defines the code graph's types and query interfaces (standard library only).
package graph

import "strings"

// NodeID is "<prefix>:<value>" with prefixes mod, pkg, ext, file, sym.
type NodeID string

// LayerName is a lower-case layer word from layers.toml.
type LayerName string

// PartID is "w<wave>.<n>".
type PartID string

// ChunkID is "<PartID>.c<order>".
type ChunkID string

// SplitID is 12 hex of sha256 over the split key, parts and owns.
type SplitID string

// Prefix returns the text before the first colon, or "" when there is none.
func (id NodeID) Prefix() string {
	p, _, ok := strings.Cut(string(id), ":")
	if !ok {
		return ""
	}
	return p
}

// Value returns the text after the first colon; the whole id when there is no colon.
func (id NodeID) Value() string {
	_, v, ok := strings.Cut(string(id), ":")
	if !ok {
		return string(id)
	}
	return v
}

// Kind maps the prefix to a node kind; ext ids are packages. Unknown prefixes give "".
func (id NodeID) Kind() NodeKind {
	switch id.Prefix() {
	case "mod":
		return NodeModule
	case "pkg", "ext":
		return NodePackage
	case "file":
		return NodeFile
	case "sym":
		return NodeSymbol
	}
	return ""
}

// IsValid reports a known prefix with a non-empty value.
func (id NodeID) IsValid() bool {
	p, v, ok := strings.Cut(string(id), ":")
	if !ok || v == "" {
		return false
	}
	switch p {
	case "mod", "pkg", "ext", "file", "sym":
		return true
	}
	return false
}
