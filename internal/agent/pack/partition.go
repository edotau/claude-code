package pack

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/dev/plans"
)

// DefaultTargetChunkLines is the chunk size ChunkPlan packs declarations up to.
const DefaultTargetChunkLines = 1500

// PartitionPlan is plans.Partition's split with each partition's source cut into declaration-safe chunks.
type PartitionPlan struct {
	Version     int                   `json:"version"`
	ID          string                `json:"id"`
	Root        string                `json:"root"`
	Strategy    string                `json:"strategy"` // plans.PartitionResult.Mode: direct or swarm
	Counts      plans.PartitionCounts `json:"counts"`
	Workers     int                   `json:"workers"`
	TargetLines int                   `json:"target_lines"`
	Partitions  []Partition           `json:"partitions"`
}

// Partition is one worker: Owns are its disjoint owned paths, Files the chunked source files among them.
type Partition struct {
	ID          string      `json:"id"`
	Root        string      `json:"root"` // a label, never an ownership claim
	Owns        []string    `json:"owns"`
	Files       []string    `json:"files"`
	SourceLines int         `json:"source_lines"`
	Chunks      []CodeChunk `json:"chunks"`
}

// CodeChunk is one ~1,500-line declaration-safe chunk with full file imports and top-level symbols.
type CodeChunk struct {
	ID       string         `json:"id"`
	Order    int            `json:"order"`
	Lines    int            `json:"lines"`
	Oversize bool           `json:"oversize,omitempty"`
	Spans    []FileSpan     `json:"spans"`
	Files    []FileMetadata `json:"files"`
}

// FileSpan is an inclusive 1-based line range within a repo-relative file.
type FileSpan struct {
	Path      string `json:"path"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
}

// FileMetadata holds complete imports and top-level symbols for one file contributing to a chunk.
type FileMetadata struct {
	Path     string      `json:"path"`
	Language string      `json:"language"`
	SHA256   string      `json:"sha256"`
	Imports  []ImportRef `json:"imports,omitempty"`
	Symbols  []SymbolRef `json:"symbols,omitempty"`
}

// ImportRef is one file import entry.
type ImportRef struct {
	Path  string `json:"path"`
	Alias string `json:"alias,omitempty"`
}

// SymbolRef is one top-level declaration in a file.
type SymbolRef struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Receiver  string `json:"receiver,omitempty"`
	Exported  bool   `json:"exported"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
}

type discFile struct {
	rel    string
	dir    string
	lines  int
	isCode bool
	isCfg  bool
}

// ChunkPlan chunks the source files of each partition of res, read under root; targetLines 0 uses the default.
func ChunkPlan(root string, res plans.PartitionResult, targetLines int) (PartitionPlan, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return PartitionPlan{}, err
	}
	target := cmp.Or(targetLines, DefaultTargetChunkLines)
	plan := PartitionPlan{Version: 2, Root: filepath.ToSlash(absRoot), Strategy: res.Mode, Counts: res.Counts,
		Workers: len(res.Partitions), TargetLines: target, Partitions: make([]Partition, 0, len(res.Partitions))}
	owns := res.LeafOwns()
	for i, wp := range res.Partitions {
		p := Partition{ID: fmt.Sprintf("p%d", i+1), Root: wp.Root, Owns: owns[i], Files: []string{}}
		files := sourceFiles(absRoot, wp.Owns)
		for _, f := range files {
			p.Files, p.SourceLines = append(p.Files, f.rel), p.SourceLines+f.lines
		}
		p.Chunks = chunkPartition(absRoot, p.ID, files, target)
		plan.Partitions = append(plan.Partitions, p)
	}
	plan.ID = partitionPlanID(plan)
	return plan, nil
}

// sourceFiles keeps the readable source and config files of owns; a long config is data, not reading.
func sourceFiles(absRoot string, owns []string) []discFile {
	var out []discFile
	codeDirs := map[string]bool{}
	for _, rel := range owns {
		if f, ok := sourceFile(absRoot, rel); ok {
			out = append(out, f)
			codeDirs[f.dir] = codeDirs[f.dir] || f.isCode
		}
	}
	return slices.DeleteFunc(out, func(f discFile) bool {
		capLines := 800
		if codeDirs[f.dir] {
			capLines = 200 // beside code a config is context only
		}
		return f.isCfg && f.lines > capLines
	})
}

// sourceFile reads rel as source or config; tests, binaries, styles and secret-like paths are not chunked.
func sourceFile(absRoot, rel string) (discFile, bool) {
	base := strings.ToLower(path.Base(rel)) // the manifest names in isContractOrManifest are lower-case
	ext := path.Ext(base)
	isCfg := isConfigFile(base, ext)
	isCode := !isCfg && isSourceOrContract(base, ext)
	if !isCode && !isCfg || IsTestPath(rel) || SecretLike(rel) || binaryExtensions[ext] {
		return discFile{}, false
	}
	b, err := os.ReadFile(filepath.Join(absRoot, filepath.FromSlash(rel)))
	if err != nil || bytesHasNUL(b) {
		return discFile{}, false
	}
	return discFile{rel: rel, dir: path.Dir(rel), lines: countLines(b), isCode: isCode, isCfg: isCfg}, true
}

func partitionPlanID(p PartitionPlan) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s:%s:%d:%d", p.Root, p.Strategy, p.Counts.Files, p.TargetLines)
	for _, part := range p.Partitions {
		fmt.Fprintf(h, "|%s:%s:%d", part.ID, strings.Join(part.Owns, ","), len(part.Files))
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}
