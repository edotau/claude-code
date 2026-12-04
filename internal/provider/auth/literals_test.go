package auth

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestCredentialLiterals(t *testing.T) {
	const (
		plain   = "opaque-plain-fixture-778899"
		access  = "opaque-access-fixture-112233"
		refresh = "opaque-refresh-fixture-445566"
	)
	seal := func(sealed SealedOAuth) string {
		t.Helper()
		raw, err := json.Marshal(sealed)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	oauth := seal(SealedOAuth{Refresh: refresh, Access: access, Sealed: 1700000000, Exp: 1700003600})
	m2m := seal(SealedOAuth{Access: access, Exp: 1700003600})
	refreshOnly := seal(SealedOAuth{Refresh: refresh})
	bound := `{"access":"` + access + `","client_id":"binding-client-fixture","host":"devhost","exp":1700003600}`
	tests := []struct {
		name  string
		value string
		want  []string
	}{
		{"plain secret", plain, []string{plain}},
		{"oauth envelope yields access and refresh", oauth, []string{oauth, access, refresh}},
		{"cached m2m envelope yields access", m2m, []string{m2m, access}},
		{"refresh without access", refreshOnly, []string{refreshOnly, refresh}},
		{"binding metadata is never a literal", bound, []string{bound, access}},
		{"envelope without tokens", `{"sealed":1,"exp":2}`, []string{`{"sealed":1,"exp":2}`}},
		{"token field of the wrong type", `{"access":123}`, []string{`{"access":123}`}},
		{"truncated envelope", `{"access":"opaque-acc`, []string{`{"access":"opaque-acc`}},
		{"JSON string is not an envelope", `"` + plain + `"`, []string{`"` + plain + `"`}},
		{"empty value", "", []string{""}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := CredentialLiterals(tc.value); !slices.Equal(got, tc.want) {
				t.Fatalf("CredentialLiterals = %q, want %q", got, tc.want)
			}
		})
	}
}
