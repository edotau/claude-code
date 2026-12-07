package statusline

import (
	"strings"
	"testing"
)

func TestDecodeInputAndContextInvariants(t *testing.T) {
	if in, err := DecodeInput(nil); err != nil || in.ModelLabel() != "unknown" {
		t.Fatalf("DecodeInput(nil) = (%+v, %v)", in, err)
	}
	if in, err := ParseInput([]byte("  \n\t ")); err != nil || in.WorkspaceBasename() != "" {
		t.Fatalf("ParseInput blank = (%+v, %v)", in, err)
	}
	if _, err := ParseInput([]byte("{invalid")); err == nil {
		t.Fatal("ParseInput malformed JSON succeeded, want error")
	}

	raw := `{"model":{"id":"m-id","display_name":"Model X"},"workspace":{"project_dir":"/a/b/repo"},` +
		`"context_window":{"context_window_size":1000,"used_percentage":150}}`
	in, err := DecodeInput(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("DecodeInput valid: %v", err)
	}
	if in.ModelLabel() != "Model X" || in.WorkspaceBasename() != "repo" {
		t.Fatalf("ModelLabel=%q WorkspaceBasename=%q", in.ModelLabel(), in.WorkspaceBasename())
	}
	ctx := in.Context()
	if ctx.Pct != 100 || ctx.UsedTokens != 1500 {
		t.Fatalf("Context() = %+v, want Pct=100 and derived UsedTokens=1500", ctx)
	}
}
