package codemode

import (
	"cmp"
	"testing"

	"github.com/edotau/claude-code/internal/platform/paths"
)

func TestMCPHandshakeNamesRunningBuild(t *testing.T) {
	cs := connectTestCodemodeMCP(t, t.Context(), nil)
	got := cs.InitializeResult().ServerInfo
	want := MCPVersion + "+" + cmp.Or(paths.BuildStamp, "dev")
	if got.Name != MCPName || got.Version != want {
		t.Fatalf("server identity=%+v want %s %s", got, MCPName, want)
	}
}
