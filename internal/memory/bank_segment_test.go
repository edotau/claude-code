package memory

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/edotau/claude-code/internal/platform/paths"
)

// frontmatterValue tolerates whitespace on the fence line and never coerces a scalar's YAML type.
func TestFrontmatterValueTolerantFencesAndRawValues(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, raw, key, want string
	}{
		{"trailing-space fence", "---  \nname: a\n---  \nbody", "name", "a"},
		{"indented fence", "  ---\nname: a\n  ---\nbody", "name", "a"},
		{"no final newline", "---\nname: a\n---", "name", "a"},
		{"name: yes stays raw text, not a bool", "---\nname: yes\n---\nbody", "name", "yes"},
		{"description: [draft] stays raw text, not a list", "---\ndescription: [draft]\n---\nbody", "description", "[draft]"},
		{"name: 007 stays raw text, not a number", "---\nname: 007\n---\nbody", "name", "007"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := frontmatterValue(tc.raw, tc.key); got != tc.want {
				t.Errorf("frontmatterValue(%q, %q) = %q, want %q", tc.raw, tc.key, got, tc.want)
			}
		})
	}
}

func fileExists(path string) bool { _, err := os.Stat(path); return err == nil }

func pathsOf(files []corpusFile, label string) []string {
	var out []string
	for _, f := range files {
		if f.bank == label {
			out = append(out, f.path)
		}
	}
	return out
}

func TestCorpusFilesOwnershipInTheBank(t *testing.T) {
	runRoot(t, func(t *testing.T, root string) {
		if _, err := Init(); err != nil {
			t.Fatal(err)
		}
		topic, arc := Path("topic.md"), paths.MemorySub("archive", "old.md")
		for _, p := range []string{topic, arc} {
			write(t, p, "---\nname: x\n---\nzebra\n")
		}
		files := corpusOf()
		native, archive := pathsOf(files, "native"), pathsOf(files, "archive")
		if !slices.Contains(native, topic) {
			t.Errorf("native corpus lacks %s: %v", topic, native)
		}
		for _, p := range native {
			if slices.Contains(bankFiles, filepath.Base(p)) {
				t.Errorf("native corpus holds %s: a typed file", p)
			}
		}
		if !slices.Contains(archive, arc) {
			t.Errorf("archive corpus = %v, want %s", archive, arc)
		}
		if got := pathsOf(files, "home"); len(got) != len(bankFiles) || got[0] != Path(bankFiles[0]) {
			t.Errorf("typed files = %v", got)
		}
	})
}

// The sum and ref a segment stores per document must equal what hashing the text gives, marked or not.
func TestSegmentStoresBlockSumAndRef(t *testing.T) {
	blocks := []string{"## marked entry\nrouter retry <!-- id:0a1b2c3d -->", "- unmarked   rule\twith\n  spacing router"}
	seg := encodeSegment(blocks)
	if !seg.valid() || seg.docs() != len(blocks) {
		t.Fatalf("segment invalid or wrong doc count %d", seg.docs())
	}
	for i, block := range blocks {
		text, _ := seg.doc(i)
		sum, ref := seg.docRef(i)
		if sum != blockSum(text) || ref != blockRef(text, "") {
			t.Errorf("doc %d: stored (%x, %q), hashed (%x, %q)", i, sum, ref, blockSum(text), blockRef(text, ""))
		}
		if hit := (SearchHit{Block: block, sum: sum}); hit.key() != blockKey(block) {
			t.Errorf("doc %d: key from stored sum %q != blockKey %q", i, hit.key(), blockKey(block))
		}
	}
}

// containingOracle is the per-term scan containing replaced.
func containingOracle(s segView, term string) []string {
	termStart := segHeader + s.docs()*docStride
	nterms := int(binary.LittleEndian.Uint32(s[termStart:]))
	postStart := termStart + 4 + nterms*16
	blobStart := postStart + 4 + int(binary.LittleEndian.Uint32(s[postStart:]))*8
	var out []string
	for i := range nterms {
		off := termStart + 4 + i*16
		start := blobStart + int(binary.LittleEndian.Uint32(s[off:]))
		t := s[start : start+int(binary.LittleEndian.Uint32(s[off+4:]))]
		if len(t) > len(term) && bytes.Contains(t, []byte(term)) {
			out = append(out, string(t))
		}
	}
	return out
}

// Reusing an old segment must give the same bytes as a full encode, whatever changed between the two block lists.
func TestEncodeSegmentFromMatchesFullEncode(t *testing.T) {
	blocks := []string{
		"## router retry\nrouter retries a rate limit once",
		"## marked entry <!-- id:0123abcd -->\nproxy keeps the marker",
		"## SUPERSEDED old pin\nthe pin moved to the vault",
		"- worktree lanes land on main",
		"---",
		"## memory index\nsegments copy unchanged blocks",
	}
	edited := slices.Clone(blocks)
	edited[3] = "- worktree lanes land on the working branch"
	reordered := slices.Clone(blocks)
	slices.Reverse(reordered)
	garbage := append(segView{}, encodeSegment(blocks)[:20]...)
	cases := []struct {
		name      string
		old, next []string
		oldSeg    segView
	}{
		{name: "same", old: blocks, next: blocks},
		{name: "append", old: blocks[:4], next: blocks},
		{name: "prepend", old: blocks[1:], next: blocks},
		{name: "removed middle", old: blocks, next: slices.Delete(slices.Clone(blocks), 2, 3)},
		{name: "one edited", old: blocks, next: edited},
		{name: "reordered", old: blocks, next: reordered},
		{name: "duplicated", old: blocks, next: append(slices.Clone(blocks), blocks[0])},
		{name: "nil old", next: blocks},
		{name: "truncated old", next: blocks, oldSeg: garbage},
	}
	for _, c := range cases {
		old := c.oldSeg
		if old == nil && c.old != nil {
			old = encodeSegment(c.old)
		}
		if got, want := encodeSegmentFrom(c.next, old), encodeSegment(c.next); !bytes.Equal(got, want) {
			t.Errorf("%s: reuse encode differs from full encode (%d vs %d bytes)", c.name, len(got), len(want))
		}
	}
	if full := encodeSegment(blocks); !full.docSuperseded(2) {
		t.Fatal("fixture lost its superseded block; the flag copy is not exercised")
	}
}

// The one-pass term scan must return what the per-term scan did, including hits that straddle two stored terms.
func TestContainingMatchesPerTermScan(t *testing.T) {
	seg := encodeSegment([]string{"- agent subagent agents reagent agentic", "- routing router rerouting routed", "- fta gyy class subclass classes"})
	for _, q := range []string{"agent", "agent", "rout", "outer", "class", "zzzz", "tag", "agentic", "gyy", "fta", "a"} {
		got, want := seg.containing(q), containingOracle(seg, q)
		if !slices.Equal(got, want) {
			t.Errorf("containing(%q) = %v, want %v", q, got, want)
		}
	}
	if got := seg.containing("agent"); len(got) != 4 {
		t.Errorf("containing(agent) = %v, want agents, agentic, reagent, subagent", got)
	}
}
