package providers

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/edotau/claude-code/internal/platform/diag"
)

// IdentityUser is --user; IdentitySP is the internal SP-only mint and the served-identity label.
const (
	IdentityUser = "user"
	IdentitySP   = "sp"
)

type identityKey struct{}

// WithIdentity carries a launch's --user (or the internal SP-only) identity on the credential request's context.
func WithIdentity(ctx context.Context, as string) context.Context {
	return context.WithValue(ctx, identityKey{}, as)
}

// IdentityFrom is the identity WithIdentity put on ctx, "" when none.
func IdentityFrom(ctx context.Context) string {
	as, _ := ctx.Value(identityKey{}).(string)
	return as
}

type notesKey struct{}

// WithNotes routes ctx's credential notes (the service-principal fallback line) to sink instead of stderr.
func WithNotes(ctx context.Context, sink func(string)) context.Context {
	return context.WithValue(ctx, notesKey{}, sink)
}

// note prints msg to ctx's WithNotes sink, else to spNoteOut.
func note(ctx context.Context, msg string) {
	if sink, ok := ctx.Value(notesKey{}).(func(string)); ok {
		sink(msg)
		return
	}
	fmt.Fprintln(spNoteOut, msg)
}

// debugNote is note, but stays quiet on the default stderr unless verbose.
func debugNote(ctx context.Context, msg string) {
	if sink, ok := ctx.Value(notesKey{}).(func(string)); ok {
		sink(msg)
		return
	}
	if spNoteOut == os.Stderr && !diag.Verbose() {
		return
	}
	fmt.Fprintln(spNoteOut, msg)
}

// UserIdentity is IdentityUser when v forces the user login, else "": stored auto, sp and headless read as the default.
func UserIdentity(v string) string {
	if v == IdentityUser {
		return IdentityUser
	}
	return ""
}

// CredentialKind is the credential a request on p uses: the paired SP unless ctx forces the user login.
func CredentialKind(ctx context.Context, p *Provider) string {
	switch IdentityFrom(ctx) {
	case IdentityUser:
		return IdentityUser
	case IdentitySP:
		return IdentitySP
	}
	if p.Auth.Type == AuthOAuth && SPPresent(p) && !spSkipped(p) {
		return IdentitySP
	}
	return IdentityUser
}

// TakeUser removes --user (or --user=true|false) from args; it stops at a bare "--".
func TakeUser(args []string) (bool, []string, error) {
	user := false
	var rest []string
	for i := range args {
		name, val, hasVal := strings.Cut(args[i], "=")
		switch {
		case args[i] == "--":
			return user, append(rest, args[i:]...), nil
		case name != "--user":
			rest = append(rest, args[i])
		case !hasVal:
			user = true
		default:
			return false, nil, fmt.Errorf("--user takes no value (got --user=%s)", val)
		}
	}
	return user, rest, nil
}
