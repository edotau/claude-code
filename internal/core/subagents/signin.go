package subagents

import (
	"context"

	"github.com/edotau/claude-code/internal/core/route"
)

// SignInSchema is the version of the SignIn shape.
const SignInSchema = 1

// SignInStatus is whether an agent's own CLI holds a login.
type SignInStatus string

// The SignInStatus values.
const (
	SignedIn  SignInStatus = "signed_in"
	SignedOut SignInStatus = "signed_out"
	Missing   SignInStatus = "missing"
	Unknown   SignInStatus = "unknown"
)

// SignIn is one agent's first-party login state; Account is a login name or email, never a token.
type SignIn struct {
	Schema  int           `json:"schema"`
	Agent   route.AgentID `json:"agent"`
	Binary  string        `json:"binary,omitempty"`
	Status  SignInStatus  `json:"status"`
	Method  string        `json:"method,omitempty"`
	Account string        `json:"account,omitempty"`
	Detail  string        `json:"detail,omitempty"`
}

// SignInDriver is the optional Driver interface to report and start a login; LoginArgv runs on the terminal.
type SignInDriver interface {
	SignIn(ctx context.Context) (SignIn, error)
	LoginArgv() []string
}
