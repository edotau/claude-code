package vendorcfg

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"
)

func TestStripJSONCPreservesStringsAndOffsets(t *testing.T) {
	src := []byte(`{
  // a line comment with "quotes"
  "url": "http://devhost/path//segment",
  "literal": "/* not a comment */ ,} ,]",
  "escaped": "quote: \" // still text; slash: \\",
  /* a block
     comment */ "items": [1, true, null,],
}`)
	original := bytes.Clone(src)
	plain := StripJSONC(src)
	if !bytes.Equal(src, original) || len(plain) != len(src) {
		t.Fatal("stripping must not mutate input or shift offsets")
	}
	for i, b := range src {
		if (b == '\n') != (plain[i] == '\n') {
			t.Fatalf("newline moved at offset %d", i)
		}
	}
	var got map[string]any
	if err := json.Unmarshal(plain, &got); err != nil {
		t.Fatalf("stripped document is not JSON: %v\n%s", err, plain)
	}
	want := map[string]any{
		"url": "http://devhost/path//segment", "literal": "/* not a comment */ ,} ,]",
		"escaped": "quote: \" // still text; slash: \\", "items": []any{float64(1), true, nil},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("strings or scalar types corrupted: %#v; want %#v", got, want)
	}
	if !bytes.Equal(StripJSONC(plain), plain) {
		t.Fatal("stripping must be idempotent")
	}
}
