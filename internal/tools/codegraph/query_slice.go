package codegraph

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/tools/codegraph/extract"
)

const (
	defaultSliceMaxLines = 160
	defaultSliceCallers  = 5
	defaultSliceContext  = 15
	defaultGrepSliceCap  = 12
)

type sliceKind int

const (
	sliceInvalid sliceKind = iota
	sliceFileRange
	sliceFileSymbol
	sliceFileOutline
	sliceSymbol
)

type sliceSpec struct {
	kind       sliceKind
	raw        string
	rel        string
	abs        string
	start, end int
	symbol     string
}

type fileStatus int

const (
	fileMissing fileStatus = iota
	fileEscape
	fileOK
)

type parsedSliceFile struct {
	rel     string
	abs     string
	lang    graph.Lang
	lines   []string
	symbols []graph.Node
}

type sliceKey struct {
	path       string
	start, end int
}

// IsFileSliceTargets reports whether every target names an existing regular file confined inside root.
func IsFileSliceTargets(root string, targets []string) bool {
	if len(targets) == 0 || root == "" {
		return false
	}
	canonRoot, err := fsx.Canonical(root)
	if err != nil {
		return false
	}
	for _, target := range targets {
		spec := parseSliceTarget(canonRoot, target)
		if spec.kind != sliceFileRange && spec.kind != sliceFileSymbol && spec.kind != sliceFileOutline {
			return false
		}
	}
	return true
}

// IsDirectSliceQuery reports whether an OpSlice query can run directly from disk without syncing SQLite first.
func IsDirectSliceQuery(root string, q graph.Query) bool {
	return strings.TrimSpace(q.Grep) != "" || IsFileSliceTargets(root, q.Targets)
}

func (idx *Index) opSlice(ctx context.Context, q graph.Query, res *graph.Result) error {
	s := newSliceSession(idx, q)
	if strings.TrimSpace(q.Grep) != "" {
		if err := s.handleGrep(ctx, res); err != nil {
			return err
		}
		res.Slices = s.out
		res.Unresolved = s.unresolved
		return nil
	}
	s.preloadTargets(ctx, q.Targets)
	for _, target := range q.Targets {
		if err := ctx.Err(); err != nil {
			return err
		}
		s.handleTarget(ctx, target)
	}
	res.Slices, res.More = limitRows(s.out, q.Limit, res.More)
	res.Unresolved = s.unresolved
	return nil
}

type resolvedRootEntry struct {
	rel string
	abs string
	st  fileStatus
}

type rootResolver func(candidate string) (string, string, fileStatus)

type sliceSession struct {
	idx        *Index
	canonRoot  string
	q          graph.Query
	maxLines   int
	callersCap int
	ctxLines   int
	extractors []extract.Extractor
	resolved   map[string]resolvedRootEntry
	files      map[string]*parsedSliceFile
	seen       map[sliceKey]bool
	out        []graph.CodeSlice
	unresolved []string
}

func newSliceSession(idx *Index, q graph.Query) *sliceSession {
	maxLines := q.MaxLines
	if maxLines == 0 {
		maxLines = defaultSliceMaxLines
	}
	callersCap := q.Callers
	if q.NoCallers {
		callersCap = 0
	} else if callersCap == 0 {
		callersCap = defaultSliceCallers
	}
	ctxLines := q.ContextLines
	if ctxLines <= 0 {
		ctxLines = defaultSliceContext
	}
	canonRoot, err := fsx.Canonical(idx.root)
	if err != nil {
		canonRoot = idx.root
	}
	return &sliceSession{
		idx: idx, canonRoot: canonRoot, q: q, maxLines: maxLines, callersCap: callersCap, ctxLines: ctxLines,
		extractors: extract.DefaultExtractors(),
		resolved:   make(map[string]resolvedRootEntry),
		files:      make(map[string]*parsedSliceFile),
		seen:       make(map[sliceKey]bool),
	}
}

func (s *sliceSession) resolveFile(candidate string) (string, string, fileStatus) {
	if entry, ok := s.resolved[candidate]; ok {
		return entry.rel, entry.abs, entry.st
	}
	rel, abs, st := resolveRootFile(s.canonRoot, candidate)
	s.resolved[candidate] = resolvedRootEntry{rel: rel, abs: abs, st: st}
	return rel, abs, st
}

func (s *sliceSession) handleTarget(ctx context.Context, raw string) {
	spec := parseSliceTargetWith(raw, s.resolveFile)
	switch spec.kind {
	case sliceInvalid:
		s.unresolved = append(s.unresolved, raw)
	case sliceFileRange:
		s.handleFileRange(ctx, spec)
	case sliceFileSymbol:
		s.handleFileSymbol(ctx, spec)
	case sliceFileOutline:
		s.handleFileOutline(ctx, spec)
	case sliceSymbol:
		s.handleSymbol(ctx, spec.raw, spec.symbol)
	}
}

func (s *sliceSession) handleFileRange(ctx context.Context, spec sliceSpec) {
	pf, err := s.loadFile(ctx, spec.rel, spec.abs)
	if err != nil || len(pf.lines) == 0 {
		s.unresolved = append(s.unresolved, spec.raw)
		return
	}
	start := max(1, min(spec.start, len(pf.lines)))
	end := max(start, min(spec.end, len(pf.lines)))
	inner, outer := enclosingSymbol(pf.symbols, start, end)
	if inner != nil {
		s.appendSymbolSlice(ctx, pf, spec.raw, *inner, outer, (start+end)/2, 0)
		return
	}
	wStart := max(1, start-s.ctxLines)
	wEnd := min(len(pf.lines), end+s.ctxLines)
	span := graph.Span{Path: pf.rel, StartLine: wStart, EndLine: wEnd}
	s.appendSlice(graph.CodeSlice{
		Target: spec.raw, Path: pf.rel, Lang: pf.lang, Name: "window",
		DeclSpan: span, SliceSpan: span, Body: formatLineBlock(pf.lines, wStart, wEnd),
	})
}

func (s *sliceSession) handleFileSymbol(ctx context.Context, spec sliceSpec) {
	pf, err := s.loadFile(ctx, spec.rel, spec.abs)
	if err != nil || len(pf.lines) == 0 {
		s.unresolved = append(s.unresolved, spec.raw)
		return
	}
	matched := 0
	for _, sym := range pf.symbols {
		if !symbolMatches(sym, spec.symbol) {
			continue
		}
		matched++
		_, outer := enclosingSymbol(pf.symbols, sym.Line, max(sym.EndLine, sym.Line))
		if outer != nil && outer.ID == sym.ID {
			outer = nil
		}
		s.appendSymbolSlice(ctx, pf, spec.raw, sym, outer, sym.Line, 0)
	}
	if matched == 0 {
		s.unresolved = append(s.unresolved, spec.raw)
	}
}

func (s *sliceSession) handleFileOutline(ctx context.Context, spec sliceSpec) {
	pf, err := s.loadFile(ctx, spec.rel, spec.abs)
	if err != nil || len(pf.lines) == 0 {
		s.unresolved = append(s.unresolved, spec.raw)
		return
	}
	whole := graph.Span{Path: pf.rel, StartLine: 1, EndLine: len(pf.lines)}
	if len(pf.symbols) == 0 {
		end := len(pf.lines)
		trunc := false
		if s.maxLines > 0 && end > s.maxLines {
			end, trunc = s.maxLines, true
		}
		s.appendSlice(graph.CodeSlice{
			Target: spec.raw, Path: pf.rel, Lang: pf.lang, Name: "file",
			DeclSpan: whole, SliceSpan: graph.Span{Path: pf.rel, StartLine: 1, EndLine: end},
			Truncated: trunc, Body: formatLineBlock(pf.lines, 1, end),
		})
		return
	}
	body, trunc := formatOutline(pf, s.maxLines)
	s.appendSlice(graph.CodeSlice{
		Target: spec.raw, Path: pf.rel, Lang: pf.lang, Name: "outline",
		DeclSpan: whole, SliceSpan: whole, Truncated: trunc, Body: body,
	})
}

func (s *sliceSession) handleSymbol(ctx context.Context, raw, ref string) {
	rows := s.idx.resolveAll(ctx, ref)
	var syms []nodeRow
	for _, row := range rows {
		if row.node.Kind == graph.NodeSymbol {
			syms = append(syms, row)
		}
	}
	if kept := withoutTests(syms, s.q.Tests); len(kept) > 0 {
		syms = kept
	}
	if len(syms) == 0 {
		s.unresolved = append(s.unresolved, s.idx.unresolvedNote(ctx, raw))
		return
	}
	for _, row := range syms {
		s.sliceResolvedNode(ctx, raw, row)
	}
}

func (s *sliceSession) sliceResolvedNode(ctx context.Context, raw string, row nodeRow) {
	rel, abs, st := s.resolveFile(row.node.File)
	if st != fileOK {
		s.unresolved = append(s.unresolved, raw)
		return
	}
	pf, err := s.loadFile(ctx, rel, abs)
	if err != nil || len(pf.lines) == 0 {
		s.unresolved = append(s.unresolved, raw)
		return
	}
	sym := matchLiveSymbol(pf.symbols, row.node)
	outer := outerContainer(pf.symbols, sym)
	s.appendSymbolSlice(ctx, pf, raw, sym, outer, sym.Line, row.id)
}

func (s *sliceSession) appendSymbolSlice(
	ctx context.Context, pf *parsedSliceFile, target string, sym graph.Node, outer *graph.Node, focus int, rowID int64,
) {
	declStart := max(1, min(sym.Line, len(pf.lines)))
	declEnd := max(declStart, min(max(sym.EndLine, sym.Line), len(pf.lines)))
	sliceStart, sliceEnd, trunc, body := sliceBodyWindow(pf.lines, declStart, declEnd, focus, s.maxLines)
	parent := ""
	if outer != nil {
		parent = fmt.Sprintf("%s %s (L%d-%d)", outer.SymKind, outer.Name, outer.Line, outer.EndLine)
	}
	name := sym.Name
	if sym.Recv != "" {
		name = sym.Recv + "." + sym.Name
	}
	callers := s.callersFor(ctx, sym, rowID)
	s.appendSlice(graph.CodeSlice{
		Target: target, Path: pf.rel, Lang: pf.lang, Symbol: sym.ID, Name: name, SymKind: sym.SymKind,
		Parent: parent, DeclSpan: graph.Span{Path: pf.rel, StartLine: declStart, EndLine: declEnd},
		SliceSpan: graph.Span{Path: pf.rel, StartLine: sliceStart, EndLine: sliceEnd},
		Truncated: trunc, Body: body, Callers: callers,
	})
}

func (s *sliceSession) appendSlice(cs graph.CodeSlice) {
	key := sliceKey{path: cs.Path, start: cs.SliceSpan.StartLine, end: cs.SliceSpan.EndLine}
	if s.seen[key] {
		return
	}
	s.seen[key] = true
	s.out = append(s.out, cs)
}

type sliceFilePair struct {
	rel string
	abs string
}

func (s *sliceSession) preloadTargets(ctx context.Context, targets []string) {
	if len(targets) < 4 {
		return
	}
	var pending []sliceFilePair
	seen := make(map[string]bool, len(targets))
	for _, raw := range targets {
		spec := parseSliceTargetWith(raw, s.resolveFile)
		if spec.rel == "" || spec.abs == "" || seen[spec.rel] || s.files[spec.rel] != nil {
			continue
		}
		seen[spec.rel] = true
		pending = append(pending, sliceFilePair{rel: spec.rel, abs: spec.abs})
	}
	s.preloadFilePairs(ctx, pending)
}

func (s *sliceSession) preloadFilePairs(ctx context.Context, pending []sliceFilePair) {
	if len(pending) < 4 {
		return
	}
	parsed, _ := parallel.Map(ctx, min(len(pending), max(1, runtime.GOMAXPROCS(0))), pending,
		func(pctx context.Context, p sliceFilePair) (*parsedSliceFile, error) {
			pf, _ := s.parseFile(pctx, p.rel, p.abs)
			return pf, nil
		})
	for _, pf := range parsed {
		if pf != nil {
			s.files[pf.rel] = pf
		}
	}
}

func (s *sliceSession) loadFile(ctx context.Context, rel, abs string) (*parsedSliceFile, error) {
	if pf, ok := s.files[rel]; ok {
		return pf, nil
	}
	pf, err := s.parseFile(ctx, rel, abs)
	if err != nil {
		return nil, err
	}
	s.files[rel] = pf
	return pf, nil
}

func (s *sliceSession) parseFile(ctx context.Context, rel, abs string) (*parsedSliceFile, error) {
	src, err := os.ReadFile(abs)
	if err != nil {
		return nil, err
	}
	pf := &parsedSliceFile{rel: rel, abs: abs, lines: splitFileLines(src)}
	for _, e := range s.extractors {
		if !e.Supports(rel) {
			continue
		}
		// Pass empty root so GoExtractor parses only this file without scanning package siblings.
		pf.lang = e.Lang()
		if se, ok := e.(extract.SymbolExtractor); ok {
			pf.symbols = sortSliceSymbols(se.Symbols(ctx, rel, s.idx.module, src))
			break
		}
		facts, _ := e.Extract(ctx, "", rel, s.idx.module, src)
		pf.symbols = sortSliceSymbols(facts.Symbols)
		break
	}
	return pf, nil
}

func (s *sliceSession) callersFor(ctx context.Context, sym graph.Node, knownID int64) []graph.SliceCaller {
	if s.callersCap <= 0 {
		return nil
	}
	symID := knownID
	if symID == 0 && sym.ID != "" {
		if row, ok := s.idx.resolveKey(ctx, string(sym.ID)); ok {
			symID = row.id
		}
	}
	if symID == 0 {
		return nil
	}
	edges, err := s.idx.edgesAt(ctx, symID, true, []graph.EdgeKind{graph.EdgeCalls})
	if err != nil || len(edges) == 0 {
		return nil
	}
	return s.buildSliceCallers(ctx, edges)
}

func (s *sliceSession) buildSliceCallers(ctx context.Context, edges []edgeRow) []graph.SliceCaller {
	var kept []edgeRow
	seenSrc := make(map[int64]bool)
	for _, e := range edges {
		if !e.tier.AtLeast(s.q.MinTier) || (e.isTest && !s.q.Tests) || seenSrc[e.src] {
			continue
		}
		seenSrc[e.src] = true
		kept = append(kept, e)
		if len(kept) >= s.callersCap {
			break
		}
	}
	if len(kept) == 0 {
		return nil
	}
	ids := make([]int64, len(kept))
	for i, e := range kept {
		ids[i] = e.src
	}
	nodes, err := s.idx.nodesByID(ctx, ids)
	if err != nil {
		return nil
	}
	out := make([]graph.SliceCaller, 0, len(kept))
	for _, e := range kept {
		row, ok := nodes[e.src]
		if !ok || (row.node.IsTest && !s.q.Tests) {
			continue
		}
		caller := row.node
		file := e.file
		if file == "" {
			file = caller.File
		}
		out = append(out, graph.SliceCaller{
			Symbol:   caller.ID,
			File:     file,
			Line:     e.line,
			DeclSpan: graph.Span{Path: caller.File, StartLine: caller.Line, EndLine: max(caller.EndLine, caller.Line)},
			Tier:     e.tier,
			Snippet:  s.lineSnippet(ctx, file, e.line),
		})
	}
	return out
}

func (s *sliceSession) lineSnippet(ctx context.Context, rel string, line int) string {
	if rel == "" || line <= 0 {
		return ""
	}
	cleanRel, abs, st := s.resolveFile(rel)
	if st != fileOK {
		return ""
	}
	pf, err := s.loadFile(ctx, cleanRel, abs)
	if err != nil || line > len(pf.lines) {
		return ""
	}
	return strings.TrimSpace(pf.lines[line-1])
}

func parseSliceTarget(canonRoot, raw string) sliceSpec {
	return parseSliceTargetWith(raw, func(candidate string) (string, string, fileStatus) {
		return resolveRootFile(canonRoot, candidate)
	})
}

func parseSliceTargetWith(raw string, resolve rootResolver) sliceSpec {
	s := strings.TrimSpace(raw)
	if s == "" {
		return sliceSpec{kind: sliceInvalid, raw: raw}
	}
	if strings.HasPrefix(s, "sym:") || strings.HasPrefix(s, "pkg:") || strings.HasPrefix(s, "ext:") {
		return sliceSpec{kind: sliceSymbol, raw: raw, symbol: s}
	}
	hasFilePrefix := strings.HasPrefix(s, "file:")
	s = strings.TrimPrefix(s, "file:")
	if spec, done := parseHashTarget(raw, s, resolve); done {
		return spec
	}
	if spec, done := parseColonTarget(raw, s, resolve); done {
		return spec
	}
	if rel, abs, st := resolve(s); st == fileOK {
		return sliceSpec{kind: sliceFileOutline, raw: raw, rel: rel, abs: abs}
	} else if st == fileEscape || hasFilePrefix {
		return sliceSpec{kind: sliceInvalid, raw: raw}
	}
	return sliceSpec{kind: sliceSymbol, raw: raw, symbol: s}
}

func parseHashTarget(raw, s string, resolve rootResolver) (sliceSpec, bool) {
	base, anchor, hasHash := strings.Cut(s, "#")
	if !hasHash {
		return sliceSpec{}, false
	}
	rel, abs, st := resolve(base)
	if st != fileOK {
		return sliceSpec{kind: sliceInvalid, raw: raw}, true
	}
	if start, end, ok := parseLineAnchor(anchor); ok {
		return sliceSpec{kind: sliceFileRange, raw: raw, rel: rel, abs: abs, start: start, end: end}, true
	}
	if anchor == "" {
		return sliceSpec{kind: sliceFileOutline, raw: raw, rel: rel, abs: abs}, true
	}
	return sliceSpec{kind: sliceFileSymbol, raw: raw, rel: rel, abs: abs, symbol: anchor}, true
}

func parseColonTarget(raw, s string, resolve rootResolver) (sliceSpec, bool) {
	base, start, end, ok := splitColonLineRange(s)
	if !ok {
		return sliceSpec{}, false
	}
	rel, abs, st := resolve(base)
	if st == fileEscape {
		return sliceSpec{kind: sliceInvalid, raw: raw}, true
	}
	if st != fileOK {
		return sliceSpec{}, false
	}
	return sliceSpec{kind: sliceFileRange, raw: raw, rel: rel, abs: abs, start: start, end: end}, true
}

func parseLineAnchor(anchor string) (int, int, bool) {
	a := strings.TrimPrefix(strings.TrimPrefix(anchor, "L"), "l")
	if a == anchor {
		return 0, 0, false
	}
	if left, right, ok := strings.Cut(a, "-"); ok {
		right = strings.TrimPrefix(strings.TrimPrefix(right, "L"), "l")
		s, err1 := strconv.Atoi(left)
		e, err2 := strconv.Atoi(right)
		if err1 == nil && err2 == nil && s > 0 && e >= s {
			return s, e, true
		}
		return 0, 0, false
	}
	n, err := strconv.Atoi(a)
	if err != nil || n <= 0 {
		return 0, 0, false
	}
	return n, n, true
}

func splitColonLineRange(s string) (string, int, int, bool) {
	idx := strings.LastIndexByte(s, ':')
	if idx <= 0 {
		return "", 0, 0, false
	}
	base, tail := s[:idx], s[idx+1:]
	if left, right, ok := strings.Cut(tail, "-"); ok {
		st, err1 := strconv.Atoi(left)
		en, err2 := strconv.Atoi(right)
		if err1 == nil && err2 == nil && st > 0 && en >= st {
			return base, st, en, true
		}
		return "", 0, 0, false
	}
	n, err := strconv.Atoi(tail)
	if err != nil || n <= 0 {
		return "", 0, 0, false
	}
	// Support rg file:line:col output by peeling one more numeric segment when base ends with :line.
	if idx2 := strings.LastIndexByte(base, ':'); idx2 > 0 {
		if lineNum, err2 := strconv.Atoi(base[idx2+1:]); err2 == nil && lineNum > 0 {
			return base[:idx2], lineNum, lineNum, true
		}
	}
	return base, n, n, true
}

func resolveRootFile(canonRoot, candidate string) (string, string, fileStatus) {
	if candidate == "" || canonRoot == "" {
		return "", "", fileMissing
	}
	p := filepath.FromSlash(candidate)
	if !filepath.IsAbs(p) {
		p = filepath.Join(canonRoot, p)
	}
	clean := filepath.Clean(p)
	if relCheck, err := filepath.Rel(canonRoot, clean); err != nil ||
		relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
		return "", "", fileEscape
	}
	info, err := os.Stat(clean)
	if err != nil || !info.Mode().IsRegular() {
		return "", "", fileMissing
	}
	abs, err := fsx.Canonical(clean)
	if err != nil {
		return "", "", fileMissing
	}
	relOS, err := filepath.Rel(canonRoot, abs)
	if err != nil || relOS == ".." || strings.HasPrefix(relOS, ".."+string(filepath.Separator)) {
		return "", "", fileEscape
	}
	return filepath.ToSlash(relOS), abs, fileOK
}

func splitFileLines(src []byte) []string {
	if len(src) == 0 {
		return nil
	}
	text := string(src)
	lines := make([]string, 0, bytes.Count(src, []byte{'\n'})+1)
	for len(text) > 0 {
		idx := strings.IndexByte(text, '\n')
		if idx < 0 {
			lines = append(lines, strings.TrimSuffix(text, "\r"))
			break
		}
		line := text[:idx]
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		lines = append(lines, line)
		text = text[idx+1:]
	}
	return lines
}

func sortSliceSymbols(syms []graph.Node) []graph.Node {
	out := slices.Clone(syms)
	slices.SortFunc(out, func(a, b graph.Node) int {
		if a.Line != b.Line {
			return a.Line - b.Line
		}
		return b.EndLine - a.EndLine
	})
	return out
}

func enclosingSymbol(syms []graph.Node, start, end int) (*graph.Node, *graph.Node) {
	var best *graph.Node
	bestSpan := 0
	for i := range syms {
		s := &syms[i]
		sEnd := max(s.EndLine, s.Line)
		if s.Line <= 0 || sEnd < start || s.Line > end {
			continue
		}
		width := sEnd - s.Line
		if best == nil || width < bestSpan {
			best, bestSpan = s, width
		}
	}
	if best == nil {
		return nil, nil
	}
	return best, outerContainer(syms, *best)
}

func outerContainer(syms []graph.Node, inner graph.Node) *graph.Node {
	var outer *graph.Node
	outerSpan := 0
	inEnd := max(inner.EndLine, inner.Line)
	for i := range syms {
		s := &syms[i]
		sEnd := max(s.EndLine, s.Line)
		if s.ID == inner.ID || s.Line <= 0 || s.Line > inner.Line || sEnd < inEnd {
			continue
		}
		if s.Line == inner.Line && sEnd == inEnd {
			continue
		}
		width := sEnd - s.Line
		if outer == nil || width < outerSpan {
			outer, outerSpan = s, width
		}
	}
	return outer
}

func symbolMatches(s graph.Node, ref string) bool {
	if s.Name == ref || string(s.ID) == ref {
		return true
	}
	return s.Recv != "" && s.Recv+"."+s.Name == ref
}

func matchLiveSymbol(syms []graph.Node, stored graph.Node) graph.Node {
	bestIdx, bestDist := -1, 0
	for i, s := range syms {
		if s.Name != stored.Name || s.Recv != stored.Recv {
			continue
		}
		dist := s.Line - stored.Line
		if dist < 0 {
			dist = -dist
		}
		if bestIdx < 0 || dist < bestDist {
			bestIdx, bestDist = i, dist
		}
	}
	if bestIdx >= 0 {
		return syms[bestIdx]
	}
	return stored
}

func sliceBodyWindow(lines []string, declStart, declEnd, focus, maxLines int) (int, int, bool, string) {
	if maxLines <= 0 || (declEnd-declStart+1) <= maxLines {
		return declStart, declEnd, false, formatLineBlock(lines, declStart, declEnd)
	}
	focus = max(declStart, min(focus, declEnd))
	half := maxLines / 2
	winStart := max(declStart, focus-half)
	winEnd := winStart + maxLines - 1
	if winEnd > declEnd {
		winEnd = declEnd
		winStart = max(declStart, winEnd-maxLines+1)
	}
	if winStart == declStart {
		return winStart, winEnd, true, formatLineBlock(lines, winStart, winEnd)
	}
	// Keep the declaration signature line visible above a centered slice of a long function.
	width := len(strconv.Itoa(declEnd))
	header := fmt.Sprintf("%*d | %s\n%*s | ...\n", width, declStart, lines[declStart-1], width, "")
	return winStart, winEnd, true, header + formatLineBlockWidth(lines, winStart, winEnd, width)
}

func formatLineBlock(lines []string, start, end int) string {
	return formatLineBlockWidth(lines, start, end, len(strconv.Itoa(end)))
}

func formatLineBlockWidth(lines []string, start, end, width int) string {
	if start > end {
		return ""
	}
	var b strings.Builder
	b.Grow((end - start + 1) * (width + 40))
	var numBuf [20]byte
	for ln := start; ln <= end; ln++ {
		if ln > start {
			b.WriteByte('\n')
		}
		digits := strconv.AppendInt(numBuf[:0], int64(ln), 10)
		for pad := width - len(digits); pad > 0; pad-- {
			b.WriteByte(' ')
		}
		b.Write(digits)
		b.WriteString(" | ")
		b.WriteString(lines[ln-1])
	}
	return b.String()
}

func formatOutline(pf *parsedSliceFile, maxLines int) (string, bool) {
	var b strings.Builder
	count := len(pf.symbols)
	trunc := false
	if maxLines > 0 && count > maxLines {
		count, trunc = maxLines, true
	}
	for i := range count {
		sym := pf.symbols[i]
		if i > 0 {
			b.WriteByte('\n')
		}
		name := sym.Name
		if sym.Recv != "" {
			name = sym.Recv + "." + sym.Name
		}
		head := ""
		if sym.Line > 0 && sym.Line <= len(pf.lines) {
			head = strings.TrimSpace(pf.lines[sym.Line-1])
		}
		fmt.Fprintf(&b, "L%d-%d  %-9s %-28s %s", sym.Line, max(sym.EndLine, sym.Line), sym.SymKind, name, head)
	}
	return b.String(), trunc
}

type grepHit struct {
	rel  string
	line int
}

func (s *sliceSession) handleGrep(ctx context.Context, res *graph.Result) error {
	scopes := s.resolveGrepScopes()
	if len(s.q.Targets) > 0 && len(scopes) == 0 {
		return nil
	}
	var ignore []string
	if rules, ok := s.idx.fileRules(); ok {
		ignore = rules.Ignore
	}
	hits, err := grepFileLines(ctx, s.idx.root, strings.TrimSpace(s.q.Grep), scopes, s.q.FixedStrings, s.q.Tests, ignore)
	if err != nil {
		return err
	}
	sliceCap := grepCapFor(s.q.Limit)
	s.preloadGrepHits(ctx, hits, sliceCap)
	for _, hit := range hits {
		if err := ctx.Err(); err != nil {
			return err
		}
		s.addGrepHit(ctx, hit, sliceCap, res)
	}
	return nil
}

func (s *sliceSession) preloadGrepHits(ctx context.Context, hits []grepHit, sliceCap int) {
	maxFiles := len(hits)
	if sliceCap > 0 && sliceCap*2 < maxFiles {
		maxFiles = sliceCap * 2
	}
	var pending []sliceFilePair
	seen := make(map[string]bool, min(maxFiles, 32))
	for _, h := range hits {
		if len(pending) >= maxFiles {
			break
		}
		rel, abs, st := s.resolveFile(h.rel)
		if st != fileOK || seen[rel] || s.files[rel] != nil {
			continue
		}
		seen[rel] = true
		pending = append(pending, sliceFilePair{rel: rel, abs: abs})
	}
	s.preloadFilePairs(ctx, pending)
}

func (s *sliceSession) resolveGrepScopes() []string {
	var scopes []string
	for _, raw := range s.q.Targets {
		rel, ok := resolveSearchScope(s.canonRoot, raw)
		if !ok {
			s.unresolved = append(s.unresolved, raw)
			continue
		}
		scopes = append(scopes, rel)
	}
	return scopes
}

func (s *sliceSession) addGrepHit(ctx context.Context, hit grepHit, sliceCap int, res *graph.Result) {
	rel, abs, st := s.resolveFile(hit.rel)
	if st != fileOK {
		return
	}
	pf, err := s.loadFile(ctx, rel, abs)
	if err != nil || len(pf.lines) == 0 {
		return
	}
	lineNo := max(1, min(hit.line, len(pf.lines)))
	inner, outer := enclosingSymbol(pf.symbols, lineNo, lineNo)
	key := grepSliceKey(pf, inner, lineNo, s.ctxLines)
	if s.seen[key] {
		return
	}
	if sliceCap > 0 && len(s.out) >= sliceCap {
		s.seen[key] = true
		res.More++
		return
	}
	target := fmt.Sprintf("%s:%d", rel, lineNo)
	if inner != nil {
		s.appendSymbolSlice(ctx, pf, target, *inner, outer, lineNo, 0)
		s.seen[key] = true
		return
	}
	wStart := max(1, lineNo-s.ctxLines)
	wEnd := min(len(pf.lines), lineNo+s.ctxLines)
	span := graph.Span{Path: pf.rel, StartLine: wStart, EndLine: wEnd}
	s.appendSlice(graph.CodeSlice{
		Target: target, Path: pf.rel, Lang: pf.lang, Name: "window",
		DeclSpan: span, SliceSpan: span, Body: formatLineBlock(pf.lines, wStart, wEnd),
	})
}

func grepSliceKey(pf *parsedSliceFile, inner *graph.Node, lineNo, ctxLines int) sliceKey {
	if inner != nil {
		return sliceKey{path: pf.rel, start: inner.Line, end: max(inner.EndLine, inner.Line)}
	}
	return sliceKey{path: pf.rel, start: max(1, lineNo-ctxLines), end: min(len(pf.lines), lineNo+ctxLines)}
}

func grepCapFor(limit int) int {
	switch {
	case limit < 0:
		return 0
	case limit == 0 || limit == 200:
		return defaultGrepSliceCap
	default:
		return limit
	}
}

func resolveSearchScope(canonRoot, raw string) (string, bool) {
	s := strings.TrimPrefix(strings.TrimSpace(raw), "file:")
	if s == "" || canonRoot == "" {
		return "", false
	}
	p := filepath.FromSlash(s)
	if !filepath.IsAbs(p) {
		p = filepath.Join(canonRoot, p)
	}
	clean := filepath.Clean(p)
	relCheck, err := filepath.Rel(canonRoot, clean)
	if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
		return "", false
	}
	if _, err := os.Stat(clean); err != nil {
		return "", false
	}
	abs, err := fsx.Canonical(clean)
	if err != nil {
		return "", false
	}
	relOS, err := filepath.Rel(canonRoot, abs)
	if err != nil || relOS == ".." || strings.HasPrefix(relOS, ".."+string(filepath.Separator)) {
		return "", false
	}
	return filepath.ToSlash(relOS), true
}

func grepFileLines(
	ctx context.Context, root, pattern string, scopes []string, fixed, tests bool, ignore []string,
) ([]grepHit, error) {
	if rgBin, err := exec.LookPath("rg"); err == nil {
		return grepWithRG(ctx, rgBin, root, pattern, scopes, fixed, tests, ignore)
	}
	return grepInGo(ctx, root, pattern, scopes, fixed, tests, ignore)
}

func grepWithRG(
	ctx context.Context, rgBin, root, pattern string, scopes []string, fixed, tests bool, ignore []string,
) ([]grepHit, error) {
	res, err := runRG(ctx, rgBin, root, pattern, scopes, fixed, tests, ignore)
	if res.ExitCode == 2 && !fixed {
		// Retry invalid regex patterns (such as bare parentheses) as literal strings.
		res, err = runRG(ctx, rgBin, root, pattern, scopes, true, tests, ignore)
	}
	if res.ExitCode == 1 {
		return nil, nil
	}
	if err != nil && res.ExitCode != 0 {
		return nil, fmt.Errorf("rg grep %q: %s", pattern, strings.TrimSpace(string(res.Stderr)))
	}
	return parseRGOutput(string(res.Stdout)), nil
}

func runRG(
	ctx context.Context, rgBin, root, pattern string, scopes []string, fixed, tests bool, ignore []string,
) (proc.Result, error) {
	args := []string{"--with-filename", "--line-number", "--no-heading", "--color=never", "--max-columns=500"}
	if !tests {
		for _, g := range []string{"!*_test.go", "!test_*.py", "!*_test.py", "!*.test.ts", "!*.spec.ts"} {
			args = append(args, "-g", g)
		}
	}
	for _, ig := range ignore {
		if ig != "" {
			args = append(args, "-g", "!"+ig)
		}
	}
	if fixed {
		args = append(args, "-F")
	}
	args = append(args, "-e", pattern)
	if len(scopes) > 0 {
		args = append(args, "--")
		args = append(args, scopes...)
	}
	env := append(os.Environ(), "CODEMODE=on")
	return proc.Run(ctx, proc.Spec{Dir: root, Name: rgBin, Args: args, Env: env})
}

func parseRGOutput(stdout string) []grepHit {
	var hits []grepHit
	for line := range strings.SplitSeq(stdout, "\n") {
		if line == "" {
			continue
		}
		rel, rest, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		lnStr, _, ok := strings.Cut(rest, ":")
		if !ok {
			continue
		}
		ln, err := strconv.Atoi(lnStr)
		if err != nil || ln <= 0 {
			continue
		}
		hits = append(hits, grepHit{rel: filepath.ToSlash(rel), line: ln})
	}
	return hits
}

func grepInGo(
	ctx context.Context, root, pattern string, scopes []string, fixed, tests bool, ignore []string,
) ([]grepHit, error) {
	re := compileGrepRegexp(pattern, fixed)
	files, _, err := extract.ListFiles(ctx, root, ignore, maxIndexFiles)
	if err != nil {
		return nil, err
	}
	scannable := make([]string, 0, len(files))
	for _, rel := range files {
		if matchesScope(rel, scopes) && (tests || !isTestRelPath(rel)) {
			scannable = append(scannable, rel)
		}
	}
	perFile, err := parallel.Map(ctx, max(1, runtime.GOMAXPROCS(0)), scannable,
		func(_ context.Context, rel string) ([]grepHit, error) {
			return grepOneFileInGo(root, rel, re), nil
		})
	if err != nil {
		return nil, err
	}
	var hits []grepHit
	for _, fileHits := range perFile {
		hits = append(hits, fileHits...)
	}
	return hits, nil
}

func grepOneFileInGo(root, rel string, re *regexp.Regexp) []grepHit {
	src, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		return nil
	}
	var hits []grepHit
	for i, line := range splitFileLines(src) {
		if re.MatchString(line) {
			hits = append(hits, grepHit{rel: rel, line: i + 1})
		}
	}
	return hits
}

func compileGrepRegexp(pattern string, fixed bool) *regexp.Regexp {
	if fixed {
		return regexp.MustCompile(regexp.QuoteMeta(pattern))
	}
	if re, err := regexp.Compile(pattern); err == nil {
		return re
	}
	return regexp.MustCompile(regexp.QuoteMeta(pattern))
}

func matchesScope(rel string, scopes []string) bool {
	if len(scopes) == 0 {
		return true
	}
	for _, sc := range scopes {
		if sc == "." || rel == sc || strings.HasPrefix(rel, sc+"/") {
			return true
		}
	}
	return false
}

func isTestRelPath(rel string) bool {
	base := filepath.Base(rel)
	return strings.HasSuffix(base, "_test.go") || strings.HasPrefix(base, "test_") ||
		strings.HasSuffix(base, "_test.py") || strings.HasSuffix(base, ".test.ts") ||
		strings.HasSuffix(base, ".spec.ts")
}
