package pki

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"strings"
)

// LoadTLSConfig builds a TLS 1.2+ config combining the system root pool with extra and environment CA bundles.
func LoadTLSConfig(extraBundlePaths ...string) (*tls.Config, error) {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	seen := make(map[string]bool, len(extraBundlePaths)+2)
	for _, rawPath := range extraBundlePaths {
		path := strings.TrimSpace(rawPath)
		if path == "" || seen[path] {
			continue
		}
		seen[path] = true
		if err := appendBundleFile(pool, path, true); err != nil {
			return nil, err
		}
	}
	for _, envKey := range []string{"SSL_CERT_FILE", "NODE_EXTRA_CA_CERTS"} {
		path := strings.TrimSpace(os.Getenv(envKey))
		if path == "" || seen[path] {
			continue
		}
		seen[path] = true
		if err := appendBundleFile(pool, path, false); err != nil {
			return nil, err
		}
	}
	return &tls.Config{
		RootCAs:    pool,
		MinVersion: tls.VersionTLS12,
	}, nil
}

func appendBundleFile(pool *x509.CertPool, path string, required bool) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if !required && errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read ca bundle %q: %w", path, err)
	}
	if !pool.AppendCertsFromPEM(data) && required {
		return fmt.Errorf("%w: %q", ErrNoCertificates, path)
	}
	return nil
}
