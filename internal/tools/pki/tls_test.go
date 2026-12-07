package pki

import (
	"crypto/tls"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadTLSConfigAndExportEnv(t *testing.T) {
	dir := t.TempDir()
	caPath := filepath.Join(dir, "root.pem")
	if err := os.WriteFile(caPath, selfSignedCertPEM(t, 3, time.Now().Add(time.Hour)), 0o600); err != nil {
		t.Fatal(err)
	}
	// Missing env bundles are optional; explicit extra bundles are required.
	t.Setenv("SSL_CERT_FILE", filepath.Join(dir, "missing.pem"))
	t.Setenv("NODE_EXTRA_CA_CERTS", "")

	cfg, err := LoadTLSConfig(caPath, caPath)
	if err != nil {
		t.Fatalf("LoadTLSConfig() error = %v", err)
	}
	if cfg.MinVersion != tls.VersionTLS12 || cfg.RootCAs == nil {
		t.Fatalf("unexpected tls.Config: min=%#x roots=%v", cfg.MinVersion, cfg.RootCAs != nil)
	}

	badPath := filepath.Join(dir, "bad.pem")
	if err := os.WriteFile(badPath, []byte("not a pem"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadTLSConfig(badPath); !errors.Is(err, ErrNoCertificates) {
		t.Fatalf("LoadTLSConfig(bad) err = %v, want ErrNoCertificates", err)
	}

	if got := ExportEnv("  "); len(got) != 0 {
		t.Fatalf("ExportEnv(blank) = %v, want empty map", got)
	}
	env := ExportEnv(" " + caPath + " ")
	for _, key := range []string{"SSL_CERT_FILE", "REQUESTS_CA_BUNDLE", "NODE_EXTRA_CA_CERTS", "CURL_CA_BUNDLE"} {
		if env[key] != caPath {
			t.Fatalf("ExportEnv()[%q] = %q, want %q", key, env[key], caPath)
		}
	}
}
