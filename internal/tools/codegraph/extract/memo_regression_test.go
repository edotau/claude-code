//go:build regression

package extract

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// fillValue sets every field to a distinct non-zero value, so a field the codec skips shows up as a difference.
func fillValue(v reflect.Value, n *int) {
	*n++
	switch v.Kind() {
	case reflect.Struct:
		for i := range v.NumField() {
			fillValue(v.Field(i), n)
		}
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fillValue(v.Elem(), n)
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 2, 2))
		fillValue(v.Index(0), n)
		fillValue(v.Index(1), n)
	case reflect.String:
		v.SetString(string(rune('a'+*n%26)) + time.Duration(*n).String())
	case reflect.Int:
		v.SetInt(int64(*n))
	case reflect.Bool:
		v.SetBool(true)
	}
}

func TestMemoCodecKeepsEveryFieldRegression(t *testing.T) {
	var facts FileFacts
	n := 0
	fillValue(reflect.ValueOf(&facts).Elem(), &n)
	facts.DroppedCalls, facts.Unparsed = 0, false
	for i := range facts.Edges {
		facts.Edges[i].Kind = "imports"
	}
	payload := encodeFacts(facts, true)
	got, included, ok := decodeFacts(payload)
	if !ok || !included || !reflect.DeepEqual(got, facts) {
		t.Fatalf("round trip changed the facts (ok=%v included=%v):\n got %+v\nwant %+v", ok, included, got, facts)
	}
	for cut := range len(payload) {
		if _, _, ok := decodeFacts(payload[:cut]); ok {
			t.Fatalf("a payload cut at %d of %d bytes decoded", cut, len(payload))
		}
	}
}

// memoRun scans a.go through the cache and reports whether an entry was reused and whether one was stored.
func memoRun(t *testing.T, root string, cache ImportCache, module string) (reused, stored bool) {
	t.Helper()
	opts := ImportOptions{}
	m := loadMemo(cache, module)
	f := m.scan(t.Context(), root, "a.go", module, opts)
	if f.err != nil {
		t.Fatal(f.err)
	}
	_, had := m.entries[memoKey("a.go", opts)]
	m.save([]string{"a.go"}, []scannedFile{f})
	return had && f.key == "", f.entry != nil
}

func TestMemoReuseRulesRegression(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "a.go")
	cache := ImportCache{Path: filepath.Join(root, "c.imports"), Version: "1"}
	if err := os.WriteFile(file, []byte("package a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if reused, stored := memoRun(t, root, cache, "m"); reused || stored {
		t.Fatalf("a file changed moments ago: reused=%v stored=%v", reused, stored)
	}
	m := loadMemo(cache, "m")
	m.racyFrom = time.Now().Add(time.Hour).UnixNano()
	m.save([]string{"a.go"}, []scannedFile{m.scan(t.Context(), root, "a.go", "m", ImportOptions{})})
	if reused, _ := memoRun(t, root, cache, "m"); !reused {
		t.Fatal("an unchanged file was scanned again")
	}
	if n := len(loadMemo(cache, "other").entries) + len(loadMemo(ImportCache{cache.Path, "2"}, "m").entries); n != 0 {
		t.Fatalf("%d entries survived a change of module or extractor version", n)
	}
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("package b\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(file, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if reused, _ := memoRun(t, root, cache, "m"); reused {
		t.Fatal("a same-size edit with its old mtime restored was missed")
	}
	if n := len(loadMemo(cache, "m").entries); n != 0 {
		t.Fatalf("%d entries kept for a file whose facts are out of date", n)
	}
}
