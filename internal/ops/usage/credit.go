package usage

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/observe/budget"
	"github.com/edotau/claude-code/internal/store/ledger"
)

// CreditOverlay is the vault overlay that holds the meter.CreditBook.
const CreditOverlay = "credit"

// OverlayStore is the subset of *vault.Store the credit book is read and written through.
type OverlayStore interface {
	GetOverlay(name string) ([]byte, bool, error)
	SetOverlay(name string, rawJSON []byte) error
}

// LoadCredits reads the credit book; a vault without one gives an empty book.
func LoadCredits(store OverlayStore) (meter.CreditBook, error) {
	book := meter.CreditBook{Schema: meter.CreditSchema}
	raw, found, err := store.GetOverlay(CreditOverlay)
	if err != nil || !found {
		return book, err
	}
	if err := json.Unmarshal(raw, &book); err != nil {
		return book, fmt.Errorf("credit overlay: %w", err)
	}
	if book.Schema != meter.CreditSchema {
		return book, fmt.Errorf("credit overlay: unsupported schema %d", book.Schema)
	}
	return book, nil
}

// SaveCredits writes the credit book to the vault.
func SaveCredits(store OverlayStore, book meter.CreditBook) error {
	raw, err := json.Marshal(book)
	if err != nil {
		return err
	}
	return store.SetOverlay(CreditOverlay, raw)
}

// ParseUSD reads a dollar amount such as 150 or 149.50 into micro-USD; it must be positive.
func ParseUSD(s string) (meter.MicroUSD, error) {
	usd, err := strconv.ParseFloat(strings.TrimPrefix(strings.TrimSpace(s), "$"), 64)
	if err != nil || !(usd > 0 && usd <= 1e9) { // the negated form also refuses NaN
		return 0, fmt.Errorf("invalid dollar amount %q", s)
	}
	micro := meter.MicroUSD(math.Round(usd * float64(meter.MicrosPerUSD)))
	if micro <= 0 {
		return 0, fmt.Errorf("dollar amount %q rounds to zero; the smallest accepted amount is $%.6f", s, 1/float64(meter.MicrosPerUSD))
	}
	return micro, nil
}

// CreditSource joins the stored grants with the usage ledger; it satisfies budget.CreditSource.
type CreditSource struct {
	Ledger *ledger.Store
	Book   meter.CreditBook
}

// Totals sums the ledger over [since, until) for one provider and profile.
func (s CreditSource) Totals(ctx context.Context, since, until time.Time, provider, profile string) (meter.Usage, meter.Spend, error) {
	return s.Ledger.Totals(ctx, ledger.Filter{Since: since, Until: until, Provider: provider, Profile: profile})
}

// Credit returns the login's grant when one is set.
func (s CreditSource) Credit(_ context.Context, login route.LoginID) (meter.Credit, bool, error) {
	grant, ok := s.Book.Grants[string(login)]
	return grant, ok, nil
}

// CreditStatus is one grant and what is left of it.
type CreditStatus struct {
	Login   string         `json:"login"`
	Granted meter.MicroUSD `json:"granted"`
	Spent   meter.MicroUSD `json:"spent"`
	Left    meter.MicroUSD `json:"left"`
	SetAt   time.Time      `json:"set_at"`
	Expires time.Time      `json:"expires,omitzero"`
}

// CreditReport lists every grant with its remaining credit, ordered by login.
func CreditReport(ctx context.Context, src CreditSource, now time.Time) ([]CreditStatus, error) {
	out := make([]CreditStatus, 0, len(src.Book.Grants))
	for login, grant := range src.Book.Grants {
		left, _, _, err := budget.CreditLeft(ctx, route.LoginID(login), src, now)
		if err != nil {
			return nil, err
		}
		out = append(out, CreditStatus{
			Login: login, Granted: grant.Granted, Spent: grant.Granted - left, Left: left, SetAt: grant.SetAt, Expires: grant.Expires,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Login < out[j].Login })
	return out, nil
}

// FormatCredits renders the report as plain lines; spent on an expired grant reads as the whole grant.
func FormatCredits(rows []CreditStatus) string {
	if len(rows) == 0 {
		return "no credit grant is set; add one with claude-code usage credit --set <usd> --provider P --profile P"
	}
	var b strings.Builder
	for _, r := range rows {
		expires := "no expiry"
		if !r.Expires.IsZero() {
			expires = "expires " + r.Expires.Local().Format("2006-01-02 15:04")
		}
		fmt.Fprintf(&b, "%s  granted %s  spent %s  left %s  set %s  %s\n", r.Login, r.Granted.FormatUSD(),
			r.Spent.FormatUSD(), r.Left.FormatUSD(), r.SetAt.Local().Format("2006-01-02 15:04"), expires)
	}
	return strings.TrimRight(b.String(), "\n")
}
