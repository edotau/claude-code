package gemini

import (
	"context"
	"os"
	"path/filepath"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// SignIn reports whether agy holds a login. agy has no status verb, so the OAuth token file's existence stands in;
// the file is only stat-ed, never opened.
func (d *Driver) SignIn(_ context.Context) (subagents.SignIn, error) {
	out := subagents.SignIn{Schema: subagents.SignInSchema, Agent: route.AgentGemini}
	bin := agyBinary()
	if bin == "" {
		out.Status = subagents.Missing
		return out, nil
	}
	out.Binary = bin
	info, err := os.Stat(filepath.Join(paths.GeminiDir(), "antigravity-cli", "antigravity-oauth-token"))
	switch {
	case err == nil && info.Mode().IsRegular():
		out.Status, out.Method = subagents.SignedIn, "oauth"
	case os.IsNotExist(err):
		out.Status = subagents.SignedOut
	default:
		out.Status, out.Detail = subagents.Unknown, "token file not statable"
	}
	return out, nil
}

// LoginArgv runs agy interactively with no arguments; agy prompts for sign-in itself.
func (d *Driver) LoginArgv() []string {
	if bin := agyBinary(); bin != "" {
		return []string{bin}
	}
	return []string{"agy"}
}

// agyBinary resolves the vendor agy, never the harness shim.
func agyBinary() string {
	return NativeBinary(filepath.Dir(paths.GeminiDir()))
}
