package gateway

import (
	"os"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/pki"
)

// caEnv names the machine's CA bundle (paths.CABundle, under state/certs) in the standard variables every TLS stack
// reads: Go on Linux (SSL_CERT_FILE), Node CLIs (NODE_EXTRA_CA_CERTS), Python and curl. Empty when no bundle exists.
func caEnv() map[string]string {
	bundle := paths.CABundle()
	if _, err := os.Stat(bundle); err != nil {
		return nil
	}
	return pki.ExportEnv(bundle)
}

// applyCAEnv sets the CA variables in this process where they are unset, before any TLS client is built; the proxy
// calls it at start so its upstream calls trust the same bundle as the agents it serves.
func applyCAEnv() {
	for k, v := range caEnv() {
		if os.Getenv(k) == "" {
			_ = os.Setenv(k, v)
		}
	}
}
