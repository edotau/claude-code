// Package pki manages corporate and local CA certificate bundles and builds egress TLS configurations.
package pki

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// ErrNoCertificates is returned when a PEM bundle contains no CERTIFICATE blocks.
var ErrNoCertificates = errors.New("no PEM certificates found in bundle")

// BundleInfo summarizes the certificates, modification time, and expiration window of a PEM bundle.
type BundleInfo struct {
	Path           string    `json:"path"`
	CertCount      int       `json:"cert_count"`
	EarliestExpiry time.Time `json:"earliest_expiry,omitempty"`
	ModTime        time.Time `json:"mod_time,omitempty"`
	Expired        int       `json:"expired"`
}

// InspectBundle parses PEM CERTIFICATE blocks in pemPath and computes certificate counts and expiry metrics.
func InspectBundle(pemPath string) (BundleInfo, error) {
	trimmed := strings.TrimSpace(pemPath)
	if trimmed == "" {
		return BundleInfo{}, errors.New("pem bundle path cannot be empty")
	}
	stat, err := os.Stat(trimmed)
	if err != nil {
		return BundleInfo{Path: trimmed}, fmt.Errorf("stat pem bundle %q: %w", trimmed, err)
	}
	data, err := os.ReadFile(trimmed)
	if err != nil {
		return BundleInfo{Path: trimmed, ModTime: stat.ModTime()}, fmt.Errorf("read pem bundle %q: %w", trimmed, err)
	}
	return parseBundleBytes(trimmed, stat.ModTime(), data, time.Now())
}

func parseBundleBytes(path string, modTime time.Time, data []byte, now time.Time) (BundleInfo, error) {
	info := BundleInfo{
		Path:    path,
		ModTime: modTime,
	}
	rest := data
	for len(rest) > 0 {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return info, fmt.Errorf("parse certificate in %q: %w", path, err)
		}
		info.CertCount++
		if info.EarliestExpiry.IsZero() || cert.NotAfter.Before(info.EarliestExpiry) {
			info.EarliestExpiry = cert.NotAfter
		}
		if now.After(cert.NotAfter) {
			info.Expired++
		}
	}
	if info.CertCount == 0 {
		return info, fmt.Errorf("%w: %q", ErrNoCertificates, path)
	}
	return info, nil
}

// ExportEnv returns the standard CA bundle environment variables pointing to bundlePath.
func ExportEnv(bundlePath string) map[string]string {
	trimmed := strings.TrimSpace(bundlePath)
	if trimmed == "" {
		return map[string]string{}
	}
	return map[string]string{
		"SSL_CERT_FILE":       trimmed,
		"REQUESTS_CA_BUNDLE":  trimmed,
		"NODE_EXTRA_CA_CERTS": trimmed,
		"CURL_CA_BUNDLE":      trimmed,
	}
}
