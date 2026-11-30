// provider.go — `configure provider --all`: check every provider's sign-in, log in where needed, recheck.
package menu

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/cli/ui/ansi"
	"github.com/edotau/claude-code/internal/cli/ui/tui"
	"github.com/edotau/claude-code/internal/dev/configure"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/router"
)

// Seams for --all; tests replace the sign-in factory, its cap and the TTY gates.
var (
	allSigninFor    = agent.SigninFor
	allCheckTimeout = 12 * time.Second
	allStdinTTY     = isStdinTTY
	allStderrTTY    = func() bool { return proc.IsTerminal(os.Stderr) }
)

// Row states reported by --all.
const (
	allOK         = "ok"
	allNeedsLogin = "needs login"
	allRejected   = "rejected"
	allTimedOut   = "timed out"
	allError      = "error"
)

// allRowStatus is one row's verdict; Detail is the expiry text or error, never a token.
type allRowStatus struct {
	Row    string `json:"row"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

// allRows lists the provider names (only profile when set), sorted.
func allRows(reg *providers.Registry, profile string) []string {
	var rows []string
	if reg == nil {
		return rows
	}
	for n, p := range reg.Providers {
		if p != nil && (profile == "" || n == profile) {
			rows = append(rows, n)
		}
	}
	slices.Sort(rows)
	return rows
}

// namedProvider returns p with its registry key filled in as Name; nil stays nil (the row was removed).
func namedProvider(name string, p *providers.Provider) *providers.Provider {
	if p == nil || p.Name != "" {
		return p
	}
	cp := *p
	cp.Name = name
	return &cp
}

// allCheckOne runs the sign-in check capped at allCheckTimeout; a timeout is transient, never "needs login".
func allCheckOne(ctx context.Context, p *providers.Provider) allRowStatus {
	st := allRowStatus{Row: p.Name}
	type res struct {
		v      providers.AuthVerdict
		detail string
	}
	// resolved before the worker: a timed-out check must not read the seam later
	si := allSigninFor(p)
	r, err := parallel.Within(ctx, allCheckTimeout, func(ctx context.Context) (res, error) {
		v, d := si.Check(ctx)
		// a verdict that lands after the deadline is the timeout, not a rejection
		return res{v, d}, context.Cause(ctx)
	})
	var pe *parallel.PanicError
	switch {
	case errors.As(err, &pe):
		st.Status, st.Detail = allError, panicLine(pe)
	case err != nil:
		st.Status = allTimedOut
	default:
		st.Detail = r.detail
		st.Status = allVerdictStatus(r.v)
	}
	return st
}

// allVerdictStatus maps a sign-in verdict to its row status.
func allVerdictStatus(v providers.AuthVerdict) string {
	switch v {
	case providers.VerdictOK:
		return allOK
	case providers.VerdictNeedsLogin:
		return allNeedsLogin
	case providers.VerdictRejected:
		return allRejected
	}
	return allError
}

// allCheckAll checks the rows concurrently and returns the verdicts in row order.
func allCheckAll(ctx context.Context, reg *providers.Registry, rows []string) []allRowStatus {
	out := make([]allRowStatus, len(rows))
	var wg sync.WaitGroup
	for i, n := range rows {
		wg.Go(func() {
			out[i] = allCheckOne(ctx, namedProvider(n, reg.Providers[n]))
		})
	}
	wg.Wait()
	return out
}

func allLine(s allRowStatus) string {
	switch {
	case s.Status == allError:
		return fmt.Sprintf("%s: error: %s", s.Row, s.Detail)
	case s.Detail != "":
		return fmt.Sprintf("%s: %s (%s)", s.Row, s.Status, s.Detail)
	}
	return fmt.Sprintf("%s: %s", s.Row, s.Status)
}

// runProviderAll checks every row, offers login to failing rows on a TTY (not in JSON mode); true when all ok.
func runProviderAll(d *dialog) bool {
	rows := allRows(d.reg, d.o.Profile)
	if len(rows) == 0 {
		if d.o.JSON {
			fmt.Fprintln(d.out, "[]")
		} else {
			d.println("no providers configured")
		}
		// nothing configured is not a failure
		return true
	}
	res := allCheckAll(context.Background(), d.reg, rows)
	if d.o.JSON {
		if !printAllJSON(d, res) {
			return false
		}
	} else {
		for _, s := range res {
			d.println(allLine(s))
		}
		if !d.o.Check && !d.o.DryRun && allStdinTTY() && allStderrTTY() {
			offerAllLogins(d, res)
		}
	}
	return slices.IndexFunc(res, func(s allRowStatus) bool { return s.Status != allOK }) < 0
}

// printAllJSON writes res as indented JSON; false when it cannot be encoded.
func printAllJSON(d *dialog, res []allRowStatus) bool {
	b, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		d.printf("provider: encode results: %v\n", err)
		return false
	}
	fmt.Fprintln(d.out, string(b))
	return true
}

// offerAllLogins offers login to each needs-login or rejected row in res, replacing it with the final verdict.
func offerAllLogins(d *dialog, res []allRowStatus) {
	for i, s := range res {
		if s.Status != allNeedsLogin && s.Status != allRejected {
			continue
		}
		if res[i] = allLoginRow(d, s); res[i].Status != s.Status || res[i].Detail != s.Detail {
			d.println(allLine(res[i]))
		}
	}
}

// allLoginRow prompts, logs in and re-checks one failing row; the returned status is the final verdict.
func allLoginRow(d *dialog, s allRowStatus) allRowStatus {
	p := namedProvider(s.Row, d.reg.Providers[s.Row])
	if p == nil {
		return allRowStatus{Row: s.Row, Status: allError, Detail: "provider no longer registered"}
	}
	fmt.Fprintf(os.Stderr, "%s: login required. Log in now? [Y/n] ", s.Row)
	if !yes(d.br) {
		return s
	}
	ctx := context.Background()
	if err := allSigninFor(p).Login(ctx, d.o.In, os.Stderr); err != nil {
		return allRowStatus{Row: s.Row, Status: allError, Detail: "login: " + err.Error()}
	}
	d.changed = true
	d.reload()
	cur := d.reg.Providers[s.Row]
	if cur == nil {
		return s
	}
	st := allCheckOne(ctx, namedProvider(s.Row, cur))
	if st.Status == allOK {
		// only the row a sign-in to its agent means (copilot: the profile of copilot's own login) is pinned
		if name := cur.Auth.Login; name != "" && !agent.VaultAgentIsClaude(name) && signInProfile(d, name) == s.Row {
			pinVerified(d, name, s.Row)
		}
		fmt.Fprintf(os.Stderr, "%s: pick models now? [Y/n] ", s.Row)
		if yes(d.br) {
			offerModels(d, s.Row, false)
		}
	}
	return st
}

// pinVerified pins name to a profile whose login was just verified; an explicit existing pin is never changed.
func pinVerified(d *dialog, name, profile string) {
	// PinLabel also sees an account route pin, which the PROFILE field reads as unset
	if pin := configure.PinLabel(vault.GetAgentRecord(name)); pin != "" {
		d.printf("%s: pin kept on %s\n", name, pin)
		return
	}
	if _, err := writeAgentField(d, name, "PROFILE", profile); err != nil {
		d.printf("%s: %v\n", name, err)
	}
}

// pickProfile is the profiles toggle picker seam; tests replace it.
var pickProfile = tui.PickBack

// profilesRow is the main-menu settings row for enabling/disabling provider profiles while keeping vault keys.
func profilesRow(d *dialog) homeRow {
	active, off := 0, 0
	if d.reg != nil {
		for _, p := range d.reg.Providers {
			if p == nil {
				continue
			}
			if p.Options.Disabled {
				off++
			} else {
				active++
			}
		}
	}
	state := ansi.SpanOK + fmt.Sprintf("%d active", active) + ansi.SpanEnd
	if off > 0 {
		state += ", " + ansi.SpanOff + fmt.Sprintf("%d off", off) + ansi.SpanEnd
	}
	return homeRow{Name: "profiles", State: state, Check: "toggle on/off (vault keys stay stored)", Run: runProfilesMenu}
}

// runProfilesMenu toggles options.disabled on any registry profile without touching stored vault secrets.
func runProfilesMenu(d *dialog) {
	start := 0
	for {
		names, rows := profileToggleRows(d.reg)
		if len(names) == 0 {
			d.println("profiles: no providers configured")
			return
		}
		idx, err := pickProfile("profiles — enter toggles on/off (vault keys stay stored)", rows, start)
		if err != nil || idx < 0 || idx >= len(names) {
			return
		}
		start = idx
		toggleProfileDisabled(d, names[idx])
	}
}

func profileToggleRows(reg *providers.Registry) ([]string, [][2]string) {
	names := make([]string, 0, len(reg.Providers))
	for n := range reg.Providers {
		names = append(names, n)
	}
	slices.SortFunc(names, func(a, b string) int {
		pa, pb := reg.Providers[a], reg.Providers[b]
		if c := cmp.Compare(pa.Provider, pb.Provider); c != 0 {
			return c
		}
		return cmp.Compare(a, b)
	})
	rows := make([][2]string, len(names))
	for i, n := range names {
		p := namedProvider(n, reg.Providers[n])
		state, cred := ansi.SpanOK+"on"+ansi.SpanEnd, "no cred"
		if p.Options.Disabled {
			state = ansi.SpanOff + "off" + ansi.SpanEnd
		}
		if providers.CredentialPresent(p) {
			cred = "cred ok"
		}
		rows[i] = [2]string{n, fmt.Sprintf("%s · %s · %s (%s)", cmp.Or(p.Provider, "custom"), profileBillingLabel(p), state, cred)}
	}
	return names, rows
}

func profileBillingLabel(p *providers.Provider) string {
	switch {
	case p.Preset == providers.PresetDatabricks:
		return "credits"
	case p.Auth.Type == providers.AuthKey:
		return modeAPIKey
	case router.DefaultBilling(p) == router.BillSubscription:
		return "subscription"
	default:
		return "credits"
	}
}

func toggleProfileDisabled(d *dialog, name string) {
	p := d.reg.Providers[name]
	if p == nil {
		return
	}
	opts := p.Options
	opts.Disabled = !opts.Disabled
	if err := providers.SetProviderFields(name, map[string]any{"options": opts}); err != nil {
		d.printf("profiles: %s: %v\n", name, err)
		return
	}
	d.changed = true
	d.reload()
}
