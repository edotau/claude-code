package ask

import (
	"flag"
	"io"
	"strconv"
	"time"

	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/routing/providers"
)

// runConf is a run's settings: the overlay keys typed onto it, a replayed record's, and what the phases resolve.
type runConf struct {
	name, fallback, profile, provider, model, tier, effort, debugFile, systemPrompt, appendSystemPrompt string
	outputSchema, codemode, codemodeReason, runner, googleTools, host                                   string
	agents                                                                                              agentsFlag
	native, tools, noTools, noPersist, direct, autonomous, fleet, enableMemory                          bool
	modelTyped, timeoutTyped                                                                            bool
	timeout                                                                                             time.Duration
	keepEnv, env                                                                                        []string
}

// keySet binds the config flags to c: Set types a key onto the settings and Explicit reports it typed.
func keySet(c *runConf) *flag.FlagSet {
	ks := helptext.NewFlagSet("keys", helptext.Page{Usage: "ask config keys (internal; never printed)"})
	ks.SetOutput(io.Discard)
	registerConfFlags(ks, c) // registering resets c to the defaults: the caller fills it after
	return ks
}

// takeFlags is the one read of the parsed config flags: the line's typed ones become the run's typed keys.
func (r *askRun) takeFlags(fs *flag.FlagSet, f *askFlags) *askRun {
	r.fs, r.f, r.line = fs, f, f.conf
	r.keys = keySet(&r.conf)
	fs.Visit(func(fl *flag.Flag) {
		if r.keys.Lookup(fl.Name) != nil {
			r.lineTyped = append(r.lineTyped, fl.Name)
		}
	})
	r.typeLine()
	return r
}

// typeLine types the line's config flags onto the settings: at the start, and again over a --retry record.
func (r *askRun) typeLine() {
	line := runConf{}
	ls := keySet(&line)
	line = r.line
	for _, name := range r.lineTyped {
		list := r.conf.list(name)
		if list == nil {
			_ = r.keys.Set(name, ls.Lookup(name).Value.String()) // the line parsed this value under the same rule
			continue
		}
		*list = nil // Set appends: the line's elements replace a replayed record's
		for _, v := range *r.line.list(name) {
			_ = r.keys.Set(name, v)
		}
	}
}

// list is the repeatable setting name holds, nil for a single-valued one.
func (c *runConf) list(name string) *[]string {
	switch name {
	case "keep-env":
		return &c.keepEnv
	case "env":
		return &c.env
	}
	return nil
}

// typed reports name typed on this run: a config key in the run's key set, any other flag on the command line.
func (r *askRun) typed(name string) bool {
	if r.keys != nil && r.keys.Lookup(name) != nil {
		return helptext.Explicit(r.keys, name)
	}
	return r.fs != nil && helptext.Explicit(r.fs, name)
}

// userFlag is the boolean --user: it stores the user identity string on *as, which a record or overlay may also set.
type userFlag struct{ as *string }

func (u userFlag) String() string {
	if u.as == nil || *u.as != providers.IdentityUser {
		return ""
	}
	return "true"
}

func (u userFlag) Set(v string) error {
	on, err := strconv.ParseBool(v)
	switch {
	case err != nil:
		return err
	case on:
		*u.as = providers.IdentityUser
	case *u.as == providers.IdentityUser:
		*u.as = ""
	}
	return nil
}

func (userFlag) IsBoolFlag() bool { return true }
