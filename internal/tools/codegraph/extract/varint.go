package extract

import (
	"encoding/binary"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/status"
)

// wire walks one field list in both directions; decoded strings are substrings of the input, so they do not allocate.
type wire struct {
	out    []byte
	in     string
	decode bool
	bad    bool
}

func (w *wire) uint(v *uint64) {
	if !w.decode {
		w.out = binary.AppendUvarint(w.out, *v)
		return
	}
	var x uint64
	for i := 0; i < len(w.in) && i < binary.MaxVarintLen64; i++ {
		x |= uint64(w.in[i]&0x7f) << (7 * i)
		if w.in[i] < 0x80 {
			*v, w.in = x, w.in[i+1:]
			return
		}
	}
	w.bad, w.in = true, ""
}

func wireInt[T ~int | ~int64](w *wire, v *T) {
	u := uint64(*v)
	w.uint(&u)
	*v = T(u)
}

func wireString[T ~string](w *wire, s *T) {
	n := len(*s)
	wireInt(w, &n)
	if !w.decode {
		w.out = append(w.out, *s...)
		return
	}
	if n < 0 || n > len(w.in) {
		w.bad, w.in = true, ""
		return
	}
	*s, w.in = T(w.in[:n]), w.in[n:]
}

func (w *wire) bool(b *bool) {
	var u uint64
	if *b {
		u = 1
	}
	w.uint(&u)
	*b = u == 1
}

// wireSlice keeps an empty slice nil and rejects a length the remaining input cannot hold.
func wireSlice[T any](w *wire, s *[]T, item func(*wire, *T)) {
	n := len(*s)
	wireInt(w, &n)
	if w.decode {
		if n < 0 || n > len(w.in) {
			w.bad, w.in = true, ""
			return
		}
		if n > 0 {
			*s = make([]T, n)
		}
	}
	for i := range *s {
		item(w, &(*s)[i])
	}
}

// The wireXShape conversions stop the build when a cached type changes, so its field list here is updated with it.
var _ = wireNodeShape(graph.Node{})

type wireNodeShape struct {
	ID            graph.NodeID
	Kind          graph.NodeKind
	Name          string
	Lang          graph.Lang
	Origin        graph.Origin
	ImportPath    string
	Layer         graph.LayerName
	Typed         bool
	Pkg           graph.NodeID
	File, Path    string
	Lines         int
	Generated     bool
	FQN           string
	SymKind       graph.SymbolKind
	Recv          string
	Exported      bool
	Line, EndLine int
	Sig           string
	IsTest        bool
	Weight        int
}

func wireNode(w *wire, n *graph.Node) {
	wireString(w, &n.ID)
	wireString(w, &n.Kind)
	wireString(w, &n.Name)
	wireString(w, &n.Lang)
	wireString(w, &n.Origin)
	wireString(w, &n.ImportPath)
	wireString(w, &n.Layer)
	w.bool(&n.Typed)
	wireString(w, &n.Pkg)
	wireString(w, &n.File)
	wireString(w, &n.Path)
	wireInt(w, &n.Lines)
	w.bool(&n.Generated)
	wireString(w, &n.FQN)
	wireString(w, &n.SymKind)
	wireString(w, &n.Recv)
	w.bool(&n.Exported)
	wireInt(w, &n.Line)
	wireInt(w, &n.EndLine)
	wireString(w, &n.Sig)
	w.bool(&n.IsTest)
	wireInt(w, &n.Weight)
}

var _ = wireEdgeShape(graph.Edge{})

type wireEdgeShape struct {
	From, To graph.NodeID
	Kind     graph.EdgeKind
	Tier     graph.Tier
	File     string
	Line     int
	Count    int
	Via      string
	IsTest   bool
}

func wireEdge(w *wire, e *graph.Edge) {
	wireString(w, &e.From)
	wireString(w, &e.To)
	wireString(w, &e.Kind)
	wireString(w, &e.Tier)
	wireString(w, &e.File)
	wireInt(w, &e.Line)
	wireInt(w, &e.Count)
	wireString(w, &e.Via)
	w.bool(&e.IsTest)
}

var _ = wireQualityShape(graph.QualityFinding{})

type wireQualityShape struct {
	File          string
	Line, EndLine int
	Rule          string
	Severity      status.Severity
	Message       string
}

func wireQuality(w *wire, q *graph.QualityFinding) {
	wireString(w, &q.File)
	wireInt(w, &q.Line)
	wireInt(w, &q.EndLine)
	wireString(w, &q.Rule)
	wireString(w, &q.Severity)
	wireString(w, &q.Message)
}

var _ = wireBlankShape(BlankImport{})

type wireBlankShape struct {
	FromPkg, ToPkg, File string
	Line                 int
	IsTest               bool
}

func wireBlank(w *wire, b *BlankImport) {
	wireString(w, &b.FromPkg)
	wireString(w, &b.ToPkg)
	wireString(w, &b.File)
	wireInt(w, &b.Line)
	w.bool(&b.IsTest)
}

// wireFacts covers the FileFacts fields appendImportFacts reads.
func wireFacts(w *wire, f *FileFacts) {
	wireNode(w, &f.File)
	hasPkg := f.Pkg != nil
	w.bool(&hasPkg)
	if hasPkg {
		if f.Pkg == nil {
			f.Pkg = new(graph.Node)
		}
		wireNode(w, f.Pkg)
	}
	wireSlice(w, &f.ExtPackages, wireNode)
	wireSlice(w, &f.Symbols, wireNode)
	wireSlice(w, &f.Edges, wireEdge)
	wireSlice(w, &f.BlankImports, wireBlank)
	wireSlice(w, &f.Quality, wireQuality)
}
