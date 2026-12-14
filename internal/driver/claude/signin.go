package claude

import (
	"context"
	"encoding/json"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// signInTimeout bounds the status command; its output is parsed and never echoed.
const signInTimeout = 5 * time.Second

// SignIn reports the login held by the native claude CLI, via `auth status --json`.
func (d *Driver) SignIn(ctx context.Context) (subagents.SignIn, error) {
	out := subagents.SignIn{Schema: subagents.SignInSchema, Agent: route.AgentClaude}
	bin := paths.NativeBinary("claude")
	if bin == "" {
		out.Status = subagents.Missing
		return out, nil
	}
	out.Binary = bin
	ctx, cancel := context.WithTimeout(ctx, signInTimeout)
	defer cancel()
	res, err := proc.Run(ctx, proc.Spec{Name: bin, Args: []string{"auth", "status", "--json"}})
	var st struct {
		LoggedIn   *bool  `json:"loggedIn"`
		AuthMethod string `json:"authMethod"`
	}
	if jerr := json.Unmarshal(res.Stdout, &st); jerr != nil || st.LoggedIn == nil {
		out.Status, out.Detail = subagents.Unknown, "auth status gave no loggedIn field"
		if err != nil {
			out.Detail = "auth status failed: " + err.Error()
		}
		return out, nil
	}
	out.Status, out.Method = subagents.SignedOut, ""
	if *st.LoggedIn {
		out.Status, out.Method = subagents.SignedIn, st.AuthMethod
	}
	return out, nil
}

// LoginArgv is the native claude interactive login command.
func (d *Driver) LoginArgv() []string {
	bin := paths.NativeBinary("claude")
	if bin == "" {
		bin = "claude"
	}
	return []string{bin, "auth", "login"}
}
