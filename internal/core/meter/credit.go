package meter

import "time"

// CreditSchema versions the CreditBook document.
const CreditSchema = 1

// Credit is one prepaid grant on a login: spend since SetAt draws it down until Expires (zero: no expiry).
type Credit struct {
	Login   string    `json:"login"`
	Granted MicroUSD  `json:"granted"`
	SetAt   time.Time `json:"set_at"`
	Expires time.Time `json:"expires,omitzero"`
}

// CreditBook is the stored set of grants, one per login.
type CreditBook struct {
	Schema int               `json:"schema"`
	Grants map[string]Credit `json:"grants,omitempty"`
}

// With returns a copy of the book holding c under its login, replacing any earlier grant there.
func (b CreditBook) With(c Credit) CreditBook {
	out := CreditBook{Schema: CreditSchema, Grants: make(map[string]Credit, len(b.Grants)+1)}
	for login, grant := range b.Grants {
		out.Grants[login] = grant
	}
	out.Grants[c.Login] = c
	return out
}

// Without returns a copy of the book with login's grant removed.
func (b CreditBook) Without(login string) CreditBook {
	out := CreditBook{Schema: CreditSchema, Grants: make(map[string]Credit, len(b.Grants))}
	for l, grant := range b.Grants {
		if l != login {
			out.Grants[l] = grant
		}
	}
	return out
}
