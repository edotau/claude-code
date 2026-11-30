package providers

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// Identity modes for a paired Databricks profile: which credential a launch uses.
const (
	IdentityAuto = "auto"
	IdentityUser = "user"
	IdentitySP   = "sp"
	// IdentityHeadless marks a headless dispatch with no --user: on an auto row, the SP first, the user login as fallback.
	IdentityHeadless = "headless"
)

// headlessAs maps IdentityHeadless to no override; other values pass.
func headlessAs(as string) string {
	if as == IdentityHeadless {
		return ""
	}
	return as
}

// ResolveIdentity picks the mode: flagAs (--user, overlay) > the profile's stored identity > auto (user if unpaired).
func ResolveIdentity(profile, flagAs string) (string, error) {
	mode := cmp.Or(flagAs, profile, IdentityAuto)
	switch mode {
	case IdentityAuto, IdentityUser, IdentitySP:
		return mode, nil
	}
	return "", fmt.Errorf("identity %q must be auto, user or sp", mode)
}

type identityKey struct{}

// WithIdentity carries a launch's identity on the credential request's context.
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

// TakeUser removes --user, --user=true and --user=false from args (it stops at a bare "--"); the last one wins.
func TakeUser(args []string) (string, []string, error) {
	var as string
	var rest []string
	for i, a := range args {
		if a == "--" {
			return as, append(rest, args[i:]...), nil
		}
		name, val, hasVal := strings.Cut(a, "=")
		if name != "--user" {
			rest = append(rest, a)
			continue
		}
		on := !hasVal
		if hasVal {
			var err error
			if on, err = strconv.ParseBool(val); err != nil {
				return "", nil, fmt.Errorf("--user: invalid value %q", val)
			}
		}
		as = ""
		if on {
			as = IdentityUser
		}
	}
	return as, rest, nil
}

// IdentityArgs is the typed argv that carries id to `resolve`: --user, --headless, else a route-unit --overlay.
func IdentityArgs(p *Provider, id string) []string {
	switch id {
	case "":
		return nil
	case IdentityUser:
		return []string{"--user"}
	case IdentityHeadless:
		return []string{"--headless"}
	}
	doc, _ := json.Marshal(struct {
		Provider string `json:"provider"`
		Profile  string `json:"profile"`
		Identity string `json:"identity"`
	}{p.Provider, p.Name, id}) // only string fields
	return []string{"--overlay", string(doc)}
}
