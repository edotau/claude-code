package pki

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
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
