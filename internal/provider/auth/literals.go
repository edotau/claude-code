package auth

import "encoding/json"

// CredentialLiterals includes the raw secret and tokens from OAuth or cached M2M envelopes, never binding metadata.
func CredentialLiterals(value string) []string {
	values := []string{value}
	var sealed SealedOAuth
	if json.Unmarshal([]byte(value), &sealed) != nil {
		return values
	}
	for _, token := range []string{sealed.Access, sealed.Refresh} {
		if token != "" {
			values = append(values, token)
		}
	}
	return values
}
