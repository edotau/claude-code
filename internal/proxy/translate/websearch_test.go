package translate

import "testing"

func TestWebSearchOfEscapedNameAndType(t *testing.T) {
	t.Parallel()
	const bs = "\\" // a literal backslash, so the JSON body carries a real \u escape
	cases := []struct {
		body string
		want bool
	}{
		{`{"tools":[{"type":"web_search_20250305","name":"web_search","max_uses":2}]}`, true},
		{`{"tools":[{"type":"web_search_20250305","name":"web_` + bs + `u0073earch","max_uses":2}]}`, true},
		{`{"tools":[{"type":"web_` + bs + `u0073earch_20250305","name":"web_search","max_uses":2}]}`, true},
		{`{"tools":[{"type":"custom","name":"other"}],"system":"caf` + bs + `u00e9"}`, false},
		{`{"tools":[{"type":"custom","name":"other"}]}`, false},
	}
	for _, c := range cases {
		if got := WebSearchOf([]byte(c.body)) != nil; got != c.want {
			t.Errorf("WebSearchOf(%s) = %v, want %v", c.body, got, c.want)
		}
	}
}
