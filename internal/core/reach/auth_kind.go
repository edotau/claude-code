// Package reach describes credential health and the closed inventory; it never reads or refreshes credentials.
package reach

// AuthKind describes how a login authenticates, independently of its credential source.
type AuthKind string

// Authentication kinds; a command is a source of a key, not another auth kind.
const (
	AuthOAuth AuthKind = "oauth"
	AuthM2M   AuthKind = "m2m"
	AuthPAT   AuthKind = "pat"
	AuthKey   AuthKind = "key"
	AuthCLI   AuthKind = "cli"
	AuthNone  AuthKind = "none"
)

// Valid reports one of the six persisted authentication kinds.
func (a AuthKind) Valid() bool {
	switch a {
	case AuthOAuth, AuthM2M, AuthPAT, AuthKey, AuthCLI, AuthNone:
		return true
	}
	return false
}

// LoginHealth describes observed login health; an absent record is not proof of success.
type LoginHealth string

// Login health values; unknown is explicit rather than the string type's zero value.
const (
	HealthOK           LoginHealth = "ok"
	HealthNeedsLogin   LoginHealth = "needs_login"
	HealthExpired      LoginHealth = "expired"
	HealthError        LoginHealth = "error"
	HealthUnconfigured LoginHealth = "unconfigured"
	HealthUnknown      LoginHealth = "unknown"
)

// Valid reports a known login health value.
func (h LoginHealth) Valid() bool {
	switch h {
	case HealthOK, HealthNeedsLogin, HealthExpired, HealthError, HealthUnconfigured, HealthUnknown:
		return true
	}
	return false
}

// Exposure labels what a child can read; it is descriptive and never restricts direct routes.
type Exposure string

// Exposure labels; real_credential applies to direct routes, not credentials retained by the proxy.
const (
	ExposureProxy          Exposure = "proxy"
	ExposureRealCredential Exposure = "real_credential"
	ExposureNone           Exposure = "none"
)

// Valid reports a known exposure label.
func (e Exposure) Valid() bool {
	return e == ExposureProxy || e == ExposureRealCredential || e == ExposureNone
}
