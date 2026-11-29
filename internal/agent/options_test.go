package agent

import (
	"encoding/json"
	"strings"
	"testing"
)

// A fresh listing with nothing ready must stay distinguishable from an own-catalog row in JSON.
func TestOptionModelsJSON(t *testing.T) {
	for _, tc := range []struct {
		models []string
		want   string
	}{{nil, `"models":null`}, {[]string{}, `"models":[]`}} {
		b, err := json.Marshal(Option{Agent: "claude", Models: tc.models})
		if err != nil || !strings.Contains(string(b), tc.want) {
			t.Fatalf("Marshal(models=%#v) = %s, %v; want %s", tc.models, b, err, tc.want)
		}
	}
}
