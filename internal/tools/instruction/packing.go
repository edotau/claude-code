package instruction

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	blockOpen  = "<system-guidance>\n"
	blockClose = "\n</system-guidance>"
	separator  = "\n\n---\n\n"
)

// The envelope, citations and separators share the same byte budget as the bodies.
func pack(hits []Hit, budget Budget) Result {
	result, _ := packWith(hits, budget, nil)
	return result
}

// bodyChunk is the first lazy body read; each later read doubles, so it never fetches more than was used.
const bodyChunk = 8

// packLazy packs head-only hits, reading long bodies in chunks as they fit; a late cancel no longer drops the result.
func packLazy(ctx context.Context, db querier, hits []Hit, budget Budget) (Result, error) {
	if len(hits) == 0 {
		return Result{Budget: budget, Hits: []Hit{}}, nil
	}
	if !slices.ContainsFunc(hits, func(h Hit) bool { return h.long }) {
		return pack(hits, budget), nil
	}
	ctx = context.WithoutCancel(ctx)
	bodies := make([]string, 0, min(bodyChunk, len(hits)))
	return packWith(hits, budget, func(i int) (string, error) {
		if i >= len(bodies) {
			from := len(bodies)
			end := min(i+max(bodyChunk, from), len(hits))
			var err error
			if bodies, err = readBodies(ctx, db, hits[from:end], bodies); err != nil {
				return "", err
			}
		}
		return bodies[i], nil
	})
}

// readBodies appends one body per hit, in hit order, reading only the long ones; a deleted section reads as empty.
func readBodies(ctx context.Context, db querier, hits []Hit, bodies []string) (_ []string, err error) {
	start := len(bodies)
	bodies = append(bodies, make([]string, len(hits))...)
	var args []any
	var slots []int
	var q strings.Builder
	q.WriteString(`SELECT COALESCE(s.body,'') FROM (VALUES `)
	for i, hit := range hits {
		if !hit.long {
			continue
		}
		if len(args) > 0 {
			q.WriteByte(',')
		}
		fmt.Fprintf(&q, "(%d,?)", len(args))
		args = append(args, string(hit.Section.ID))
		slots = append(slots, start+i)
	}
	if len(args) == 0 {
		return bodies, nil
	}
	q.WriteString(`) v LEFT JOIN instruction_sections s ON s.id=v.column2 ORDER BY v.column1`)
	rows, err := db.QueryContext(ctx, q.String(), args...)
	if err != nil {
		return bodies, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for n := 0; rows.Next() && n < len(slots); n++ {
		if err := rows.Scan(&bodies[slots[n]]); err != nil {
			return bodies, err
		}
	}
	return bodies, rows.Err()
}

const headerOverhead = len("[ § ] ()\n")

func packWith(hits []Hit, budget Budget, load func(int) (string, error)) (Result, error) {
	result := Result{Budget: budget}
	remaining := budget.Bytes - len(blockOpen) - len(blockClose)
	result.Hits = make([]Hit, 0, len(hits))
	var block strings.Builder
	for i, hit := range hits {
		headerLen := headerOverhead + len(hit.Section.Source) + len(hit.Section.Title) + len(hit.Reason)
		sepBytes := 0
		if len(result.Hits) > 0 {
			sepBytes = len(separator)
		}
		room := remaining - sepBytes - headerLen
		if room <= 0 {
			continue
		}
		if load != nil && hit.long {
			body, err := load(i)
			if err != nil {
				return Result{Budget: budget}, err
			}
			hit.Section.Body = body
		}
		body := bytePrefix(hit.Section.Body, room)
		if body == "" {
			continue
		}
		hit.long = false
		hit.Cut = len(body) < len(hit.Section.Body)
		hit.Section.Body = body
		hit.Rank = len(result.Hits) + 1
		if len(result.Hits) == 0 {
			if len(hits) > 4 {
				block.Grow(min(budget.Bytes, 4096))
			}
			block.WriteString(blockOpen)
		} else {
			block.WriteString(separator)
		}
		writeHitHeader(&block, hit)
		block.WriteString(body)
		result.Hits = append(result.Hits, hit)
		remaining -= sepBytes + headerLen + len(body)
	}
	if len(result.Hits) > 0 {
		block.WriteString(blockClose)
		result.Block = block.String()
		result.UsedBytes = len(result.Block)
	}
	return result, nil
}

func writeHitHeader(b *strings.Builder, hit Hit) {
	b.WriteByte('[')
	b.WriteString(string(hit.Section.Source))
	b.WriteString(" § ")
	b.WriteString(hit.Section.Title)
	b.WriteString("] (")
	b.WriteString(hit.Reason)
	b.WriteString(")\n")
}

func bytePrefix(s string, size int) string {
	if len(s) <= size {
		return s
	}
	for size > 0 && !utf8.RuneStart(s[size]) {
		size--
	}
	return s[:size]
}
