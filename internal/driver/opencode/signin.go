package opencode

import (
	"context"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// signInTimeout bounds the status command; its output is parsed and never echoed.
const signInTimeout = 5 * time.Second

var (
	ansiRE   = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)
	columnRE = regexp.MustCompile(`\s{2,}`)
)

// SignIn reports the credentials the native opencode CLI stores, via `auth list`.
func (d *Driver) SignIn(ctx context.Context) (subagents.SignIn, error) {
	out := subagents.SignIn{Schema: subagents.SignInSchema, Agent: route.AgentOpencode}
	bin := paths.NativeBinary("opencode")
	if bin == "" {
		out.Status = subagents.Missing
		return out, nil
	}
	out.Binary = bin
	ctx, cancel := context.WithTimeout(ctx, signInTimeout)
	defer cancel()
	res, err := proc.Run(ctx, proc.Spec{Name: bin, Args: []string{"auth", "list"}})
	if err != nil || res.ExitCode != 0 {
		out.Status, out.Detail = subagents.Unknown, "auth list failed"
		return out, nil
	}
	methods, stored := storedCredentials(string(res.Stdout))
	out.Status = subagents.SignedOut
	if stored > 0 {
		out.Status, out.Method = subagents.SignedIn, strings.Join(methods, ",")
		out.Detail = strconv.Itoa(stored) + " stored"
	}
	return out, nil
}

// storedCredentials counts `provider  method  stored` rows of `auth list` and returns their distinct methods.
func storedCredentials(text string) (methods []string, stored int) {
	for _, line := range strings.Split(ansiRE.ReplaceAllString(text, ""), "\n") {
		cols := columnRE.Split(strings.TrimSpace(line), -1)
		if len(cols) != 3 || cols[2] != "stored" {
			continue
		}
		stored++
		if m := strings.ToLower(strings.ReplaceAll(cols[1], " ", "_")); !slices.Contains(methods, m) {
			methods = append(methods, m)
		}
	}
	return methods, stored
}

// LoginArgv is the native opencode interactive login command.
func (d *Driver) LoginArgv() []string {
	bin := paths.NativeBinary("opencode")
	if bin == "" {
		bin = "opencode"
	}
	return []string{bin, "auth", "login"}
}
