package pki

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func selfSignedCertPEM(t *testing.T, serial int64, notAfter time.Time) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(serial),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             notAfter.Add(-time.Hour),
		NotAfter:              notAfter,
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestInspectBundle(t *testing.T) {
	dir := t.TempDir()
	expiredAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	validAt := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Second)

	nonCert := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("ignored")})
	bundle := append(nonCert, selfSignedCertPEM(t, 1, expiredAt)...)
	bundle = append(bundle, selfSignedCertPEM(t, 2, validAt)...)
	bundlePath := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(bundlePath, bundle, 0o600); err != nil {
		t.Fatal(err)
	}

	info, err := InspectBundle(bundlePath)
	if err != nil {
		t.Fatalf("InspectBundle() error = %v", err)
	}
	if info.CertCount != 2 || info.Expired != 1 || !info.EarliestExpiry.Equal(expiredAt) {
		t.Fatalf("unexpected BundleInfo: %+v", info)
	}

	emptyPath := filepath.Join(dir, "empty.pem")
	if err := os.WriteFile(emptyPath, nonCert, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectBundle(emptyPath); !errors.Is(err, ErrNoCertificates) {
		t.Fatalf("InspectBundle(empty) err = %v, want ErrNoCertificates", err)
	}
	if _, err := InspectBundle("   "); err == nil {
		t.Fatal("InspectBundle(blank) = nil, want error")
	}
}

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
