package bank

import (
	"context"
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/semroute"
)

// vecFile sits beside the database and vecMagic starts it; a process with no snapshot in memory reads it first.
const (
	vecFile  = "recall-vectors.bin"
	vecMagic = "NVEC1\n"
)

// noteVecs holds each bank's snapshot per embedding table and database path for the life of the process.
var noteVecs sync.Map

type vecKey struct {
	tbl *semroute.Table
	db  string
}

// vecSnapshot is the active notes and their unit vectors (zero when a note has no known token) as of one stamp.
type vecSnapshot struct {
	stamp  [4]int64
	table  [2]int64
	dim    int
	paths  []string
	hashes []string
	repos  [][]string
	flat   []float32
	at     map[string]int
}

// vec is note i's vector.
func (v *vecSnapshot) vec(i int) []float32 { return v.flat[i*v.dim : (i+1)*v.dim] }

// dbStamp is the size and mtime of the database and its write-ahead log; any commit changes it.
func dbStamp(path string) (st [4]int64) {
	for i, p := range []string{path, path + "-wal"} {
		if info, err := os.Stat(p); err == nil {
			st[2*i], st[2*i+1] = info.Size(), info.ModTime().UnixNano()
		}
	}
	return st
}

// noteVectors returns the active notes with their vectors: from memory or the file when current, else re-embedded.
func (s *Store) noteVectors(ctx context.Context) (*vecSnapshot, error) {
	key, stamp, file := vecKey{tbl: s.sem, db: s.path}, dbStamp(s.path), filepath.Join(filepath.Dir(s.path), vecFile)
	cached, _ := noteVecs.Load(key)
	prev, _ := cached.(*vecSnapshot)
	if prev == nil && s.path != "" {
		if raw, err := os.ReadFile(file); err == nil {
			prev = decodeVecs(raw, s.sem)
		}
	}
	if prev != nil && prev.stamp == stamp && stamp != ([4]int64{}) {
		noteVecs.Store(key, prev)
		return prev, nil
	}
	snap, err := s.embedNotes(ctx, prev)
	if err != nil {
		return nil, err
	}
	snap.stamp = stamp
	noteVecs.Store(key, snap)
	if stamp != ([4]int64{}) {
		_ = fsx.WriteAtomicNoSync(file, snap.encode(), 0o600)
	}
	return snap, nil
}

// embedNotes builds a snapshot from the index, copying prev's vector for each note whose hash is unchanged.
func (s *Store) embedNotes(ctx context.Context, prev *vecSnapshot) (*vecSnapshot, error) {
	rows, err := s.semanticDocRows(ctx)
	if err != nil {
		return nil, err
	}
	dim := s.sem.Dim()
	snap := &vecSnapshot{table: s.sem.Stamp(), dim: dim, flat: make([]float32, len(rows)*dim), at: make(map[string]int, len(rows))}
	var miss []int
	for i, r := range rows {
		snap.paths, snap.hashes, snap.repos = append(snap.paths, r.path), append(snap.hashes, r.hash), append(snap.repos, r.repos)
		snap.at[r.path] = i
		if prev != nil {
			if j, ok := prev.at[r.path]; ok && prev.hashes[j] == r.hash {
				copy(snap.vec(i), prev.vec(j))
				continue
			}
		}
		miss = append(miss, i)
	}
	vecs, err := parallel.Map(ctx, embedWorkers, miss, func(_ context.Context, i int) ([]float32, error) {
		return s.sem.Embed(rows[i].text), nil
	})
	if err != nil {
		return nil, err
	}
	for k, i := range miss {
		copy(snap.vec(i), vecs[k])
	}
	return snap, nil
}

// encode is the snapshot's file form: magic, stamps, width, count, then each note's strings and all vectors.
func (v *vecSnapshot) encode() []byte {
	le := binary.LittleEndian
	b := make([]byte, 0, len(vecMagic)+64+len(v.paths)*128+len(v.flat)*4)
	b = append(b, vecMagic...)
	for _, x := range append(v.stamp[:], v.table[:]...) {
		b = le.AppendUint64(b, uint64(x))
	}
	b = le.AppendUint32(le.AppendUint32(b, uint32(v.dim)), uint32(len(v.paths)))
	for i, p := range v.paths {
		for _, str := range []string{p, v.hashes[i], strings.Join(v.repos[i], "\n")} {
			b = append(le.AppendUint32(b, uint32(len(str))), str...)
		}
	}
	for _, f := range v.flat {
		b = le.AppendUint32(b, math.Float32bits(f))
	}
	return b
}

// decodeVecs reads a snapshot file made for tbl; a file of another table, width or layout gives nil.
func decodeVecs(raw []byte, tbl *semroute.Table) *vecSnapshot {
	le := binary.LittleEndian
	if len(raw) < len(vecMagic)+56 || string(raw[:len(vecMagic)]) != vecMagic {
		return nil
	}
	raw = raw[len(vecMagic):]
	v := &vecSnapshot{}
	for i := range 6 {
		x := int64(le.Uint64(raw[8*i:]))
		if i < 4 {
			v.stamp[i] = x
		} else {
			v.table[i-4] = x
		}
	}
	v.dim = int(le.Uint32(raw[48:]))
	n := int(le.Uint32(raw[52:]))
	raw = raw[56:]
	if v.table != tbl.Stamp() || v.dim != tbl.Dim() || n < 0 || n > len(raw) {
		return nil
	}
	v.at = make(map[string]int, n)
	for i := range n {
		var fields [3]string
		for f := range fields {
			if len(raw) < 4 || int(le.Uint32(raw)) > len(raw)-4 {
				return nil
			}
			size := int(le.Uint32(raw))
			fields[f], raw = string(raw[4:4+size]), raw[4+size:]
		}
		v.paths, v.hashes = append(v.paths, fields[0]), append(v.hashes, fields[1])
		v.repos = append(v.repos, strings.FieldsFunc(fields[2], func(r rune) bool { return r == '\n' }))
		v.at[fields[0]] = i
	}
	if len(raw) != n*v.dim*4 {
		return nil
	}
	v.flat = make([]float32, n*v.dim)
	for i := range v.flat {
		v.flat[i] = math.Float32frombits(le.Uint32(raw[4*i:]))
	}
	return v
}
