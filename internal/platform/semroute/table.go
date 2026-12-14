package semroute

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"sync"
)

// SEMT1 layout, little-endian: magic[8] | dim u32 | rows u32 | blobLen u32 | reserved u32 | offsets[(rows+1)] u32 |
// blob (tokens sorted by bytes) | scales[rows] f32 | data[rows*dim] i8. Row i belongs to the i-th sorted token, so a
// lookup is one binary search and the file needs no parse step after it is read.
const (
	magic      = "SEMT1\x00\x00\x00"
	headerSize = 24
	// TableFile is the table name under <state>/semroute/; DefaultPath joins it.
	TableFile = "potion-base-8M.semt"
)

// Table is a read-only static embedding table.
type Table struct {
	dim, rows int
	offsets   []byte // (rows+1) u32
	blob      []byte
	scales    []byte // rows f32
	data      []byte // rows*dim i8
}

// DefaultPath is where install writes the table: <stateDir>/semroute/potion-base-8M.semt.
func DefaultPath(stateDir string) string { return filepath.Join(stateDir, "semroute", TableFile) }

// Load reads and validates one SEMT1 file.
func Load(path string) (*Table, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parse(raw)
}

var shared sync.Map // path -> *sharedTable

type sharedTable struct {
	once sync.Once
	t    *Table
	err  error
}

// Shared loads path once per process; concurrent hook modules in one .hookd run share one read.
func Shared(path string) (*Table, error) {
	v, _ := shared.LoadOrStore(path, &sharedTable{})
	st := v.(*sharedTable)
	st.once.Do(func() { st.t, st.err = Load(path) })
	return st.t, st.err
}

func parse(raw []byte) (*Table, error) {
	if len(raw) < headerSize || string(raw[:8]) != magic {
		return nil, errors.New("semroute: not a SEMT1 table")
	}
	dim := int(binary.LittleEndian.Uint32(raw[8:]))
	rows := int(binary.LittleEndian.Uint32(raw[12:]))
	blobLen := int(binary.LittleEndian.Uint32(raw[16:]))
	offEnd := headerSize + 4*(rows+1)
	blobEnd := offEnd + blobLen
	scaleEnd := blobEnd + 4*rows
	if dim <= 0 || rows <= 0 || len(raw) != scaleEnd+rows*dim {
		return nil, fmt.Errorf("semroute: table size %d does not match dim %d rows %d", len(raw), dim, rows)
	}
	return &Table{
		dim: dim, rows: rows, offsets: raw[headerSize:offEnd], blob: raw[offEnd:blobEnd],
		scales: raw[blobEnd:scaleEnd], data: raw[scaleEnd:],
	}, nil
}

// Dim is the vector width.
func (t *Table) Dim() int { return t.dim }

func (t *Table) token(i int) []byte {
	a := binary.LittleEndian.Uint32(t.offsets[4*i:])
	b := binary.LittleEndian.Uint32(t.offsets[4*i+4:])
	return t.blob[a:b]
}

// lookup returns the row of piece, or -1.
func (t *Table) lookup(piece string) int {
	key := []byte(piece)
	i := sort.Search(t.rows, func(i int) bool { return bytes.Compare(t.token(i), key) >= 0 })
	if i < t.rows && bytes.Equal(t.token(i), key) {
		return i
	}
	return -1
}

// Embed is the unit-length mean of the text's token rows (model2vec StaticModel.encode with normalize); nil when the
// text has no known token.
func (t *Table) Embed(text string) []float32 {
	ids := t.tokenize(text)
	if len(ids) == 0 {
		return nil
	}
	sum := make([]float32, t.dim)
	for _, id := range ids {
		scale := math.Float32frombits(binary.LittleEndian.Uint32(t.scales[4*id:]))
		row := t.data[id*t.dim : (id+1)*t.dim]
		for j, q := range row {
			sum[j] += float32(int8(q)) * scale
		}
	}
	var norm float64
	for _, v := range sum {
		norm += float64(v) * float64(v)
	}
	if norm == 0 {
		return nil
	}
	inv := float32(1 / math.Sqrt(norm))
	for j := range sum {
		sum[j] *= inv
	}
	return sum
}
