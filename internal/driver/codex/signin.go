package codex

import (
	"context"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// signInTimeout bounds the status command; its output is parsed and never echoed.
const signInTimeout = 5 * time.Second

// SignIn reports the login held by the native codex CLI, via `login status`.
func (d *Driver) SignIn(ctx context.Context) (subagents.SignIn, error) {
	out := subagents.SignIn{Schema: subagents.SignInSchema, Agent: route.AgentCodex}
	bin := paths.NativeBinary("codex")
	if bin == "" {
		out.Status = subagents.Missing
		return out, nil
	}
	out.Binary = bin
	ctx, cancel := context.WithTimeout(ctx, signInTimeout)
	defer cancel()
	res, err := proc.Run(ctx, proc.Spec{Name: bin, Args: []string{"login", "status"}})
	out.Status, out.Method = parseLoginStatus(string(res.Stdout) + "\n" + string(res.Stderr))
	if out.Status == subagents.Unknown {
		out.Detail = "login status was not recognised"
		if err != nil {
			out.Detail = "login status failed: " + err.Error()
		}
	}
	return out, nil
}

// parseLoginStatus maps the text of `codex login status` to a status and the login method.
func parseLoginStatus(text string) (subagents.SignInStatus, string) {
	low := strings.ToLower(text)
	switch {
	case strings.Contains(low, "not logged in"):
		return subagents.SignedOut, ""
	case strings.Contains(low, "logged in using chatgpt"):
		return subagents.SignedIn, "chatgpt"
	case strings.Contains(low, "logged in using") && strings.Contains(low, "api key"):
		return subagents.SignedIn, "api_key"
	case strings.Contains(low, "logged in"):
		return subagents.SignedIn, ""
	}
	return subagents.Unknown, ""
}

// LoginArgv is the native codex interactive login command.
func (d *Driver) LoginArgv() []string {
	bin := paths.NativeBinary("codex")
	if bin == "" {
		bin = "codex"
	}
	return []string{bin, "login"}
}
