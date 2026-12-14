package copilot

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// SignIn reports the GitHub logins the native copilot CLI records in <copilot home>/config.json; only login names
// are read, never the credentials the CLI keeps elsewhere.
func (d *Driver) SignIn(_ context.Context) (subagents.SignIn, error) {
	out := subagents.SignIn{Schema: subagents.SignInSchema, Agent: route.AgentCopilot}
	bin := paths.NativeBinary("copilot")
	if bin == "" {
		out.Status = subagents.Missing
		return out, nil
	}
	out.Binary = bin
	raw, err := os.ReadFile(filepath.Join(paths.CopilotHome(), "config.json"))
	if os.IsNotExist(err) {
		out.Status = subagents.SignedOut
		return out, nil
	}
	if err != nil {
		out.Status, out.Detail = subagents.Unknown, "config.json unreadable"
		return out, nil
	}
	var cfg struct {
		LoggedInUsers []struct {
			Login string `json:"login"`
		} `json:"loggedInUsers"`
		LastLoggedInUser struct {
			Login string `json:"login"`
		} `json:"lastLoggedInUser"`
	}
	if err := json.Unmarshal(stripLineComments(raw), &cfg); err != nil {
		out.Status, out.Detail = subagents.Unknown, "config.json is not valid JSON"
		return out, nil
	}
	out.Account = cfg.LastLoggedInUser.Login
	if out.Account == "" && len(cfg.LoggedInUsers) > 0 {
		out.Account = cfg.LoggedInUsers[0].Login
	}
	out.Status = subagents.SignedOut
	if out.Account != "" {
		out.Status, out.Method = subagents.SignedIn, "github"
	}
	return out, nil
}

// stripLineComments drops the leading // header lines the CLI writes above the JSON object.
func stripLineComments(raw []byte) []byte {
	for bytes.HasPrefix(bytes.TrimLeft(raw, " \t\r\n"), []byte("//")) {
		raw = bytes.TrimLeft(raw, " \t\r\n")
		_, rest, _ := bytes.Cut(raw, []byte("\n"))
		raw = rest
	}
	return raw
}

// LoginArgv is the native copilot interactive login command.
func (d *Driver) LoginArgv() []string {
	bin := paths.NativeBinary("copilot")
	if bin == "" {
		bin = "copilot"
	}
	return []string{bin, "login"}
}
