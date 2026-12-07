package vendorcfg

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"
)

func TestSpliceJSONPreservesForeignKeys(t *testing.T) {
	src := []byte(`{
  // foreign formatting and comments belong to the user
  "foreign": { "precision": 1.00, "enabled": false, "empty": null },
  "managed": {"foreignSibling": [1, "//literal"], "setting": "old"},
}`)
	original := bytes.Clone(src)
	for _, tc := range []struct {
		name string
		path []string
	}{
		{"replace nested value", []string{"managed", "setting"}},
		{"insert nested key", []string{"managed", "newKey"}},
		{"create parents", []string{"created", "child", "setting"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := SpliceJSON(src, tc.path, "new")
			if err != nil {
				t.Fatal(err)
			}
			got, want := decodeJSONC(t, out), decodeJSONC(t, src)
			switch tc.name {
			case "create parents":
				want["created"] = map[string]any{"child": map[string]any{"setting": "new"}}
			default:
				want["managed"].(map[string]any)[tc.path[1]] = "new"
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("splice changed unrelated values: %#v; want %#v", got, want)
			}
			for _, kept := range [][]byte{
				[]byte(`// foreign formatting and comments belong to the user`),
				[]byte(`"foreign": { "precision": 1.00, "enabled": false, "empty": null }`),
				[]byte(`"foreignSibling": [1, "//literal"]`),
			} {
				if !bytes.Contains(out, kept) {
					t.Errorf("foreign bytes rewritten: %s", out)
				}
			}
		})
	}
	if !bytes.Equal(src, original) {
		t.Fatal("splice mutated the caller's document")
	}
}

func decodeJSONC(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var tree map[string]any
	if err := json.Unmarshal(StripJSONC(raw), &tree); err != nil {
		t.Fatal(err)
	}
	return tree
}

func TestSpliceJSONRejectsInvalidInput(t *testing.T) {
	for _, tc := range []struct {
		doc  string
		path []string
	}{
		{`{"valid": true}`, nil},
		{`{"broken":`, []string{"key"}},
	} {
		if _, err := SpliceJSON([]byte(tc.doc), tc.path, true); err == nil {
			t.Errorf("SpliceJSON(%q, %v) must fail", tc.doc, tc.path)
		}
	}
}
