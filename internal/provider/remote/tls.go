package remote

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// DefaultClientCertValidity is the historical client-certificate lifetime.
const DefaultClientCertValidity = 10 * 365 * 24 * time.Hour

// ClientCertOptions controls client certificate generation (issue #74).
type ClientCertOptions struct {
	// Dir is the directory the pair is written to (created 0700).
	Dir string
	// BaseName is the file stem: <BaseName>.crt / <BaseName>.key.
	BaseName string
	// Validity is the certificate lifetime; zero means
	// DefaultClientCertValidity. Bounded to [1 day, 3650 days].
	Validity time.Duration
	// Overwrite replaces an existing pair (used by rotate-cert, which writes
	// to fresh temporary paths and renames afterwards).
	Overwrite bool
	// CommonName overrides the certificate CN (default "lxm-<hostname>").
	CommonName string
}

// ParseCertValidity parses a human validity value: a Go duration ("720h") or a
// day-suffixed value ("365d"). The result is bounded to [1d, 3650d].
func ParseCertValidity(raw string) (time.Duration, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return DefaultClientCertValidity, nil
	}
	var validity time.Duration
	if days, ok := strings.CutSuffix(value, "d"); ok {
		n, err := strconv.Atoi(days)
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("invalid certificate validity %q (expected e.g. 365d or 8760h)", raw)
		}
		if n > 3650 {
			return 0, fmt.Errorf("certificate validity %q is too long (maximum 3650d)", raw)
		}
		validity = time.Duration(n) * 24 * time.Hour
	} else {
		parsed, err := time.ParseDuration(value)
		if err != nil || parsed <= 0 {
			return 0, fmt.Errorf("invalid certificate validity %q (expected e.g. 365d or 8760h)", raw)
		}
		validity = parsed
	}
	if validity < 24*time.Hour {
		return 0, fmt.Errorf("certificate validity %q is too short (minimum 1d)", raw)
	}
	if validity > 3650*24*time.Hour {
		return 0, fmt.Errorf("certificate validity %q is too long (maximum 3650d)", raw)
	}
	return validity, nil
}

// ValidateRemoteCertName rejects remote names that cannot safely be used as a
// certificate file stem (path separators, traversal, control characters).
func ValidateRemoteCertName(name string) error {
	if name == "" {
		return fmt.Errorf("remote name is required")
	}
	if len(name) > 64 {
		return fmt.Errorf("remote name %q is too long (max 64 characters)", name)
	}
	for i, c := range name {
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '_' || c == '-' || c == '.'
		if !ok || (i == 0 && c == '.') {
			return fmt.Errorf("remote name %q cannot be used for a per-remote certificate (allowed: letters, digits, '_', '-', '.', not starting with '.')", name)
		}
	}
	return nil
}

// GenerateClientCertificate creates an ECDSA P-384 self-signed client
// certificate pair under opts.Dir (issue #74). The private key is written 0600.
func GenerateClientCertificate(opts ClientCertOptions) (certPath, keyPath string, err error) {
	if opts.Dir == "" {
		if opts.Dir, err = DefaultConfigDir(); err != nil {
			return "", "", err
		}
	}
	base := opts.BaseName
	if base == "" {
		base = "client"
	}
	if err := os.MkdirAll(opts.Dir, 0700); err != nil {
		return "", "", fmt.Errorf("creating certificate dir %q: %w", opts.Dir, err)
	}
	certPath = filepath.Join(opts.Dir, base+".crt")
	keyPath = filepath.Join(opts.Dir, base+".key")
	validity := opts.Validity
	if validity <= 0 {
		validity = DefaultClientCertValidity
	}

	// Generate ECDSA P-384 private key
	privKey, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		return "", "", fmt.Errorf("generating private key: %w", err)
	}

	commonName := opts.CommonName
	if commonName == "" {
		hostname, _ := os.Hostname()
		if hostname == "" {
			hostname = "lxm-client"
		}
		commonName = "lxm-" + hostname
	}

	template := x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject: pkix.Name{
			CommonName:   commonName,
			Organization: []string{"lxm"},
		},
		NotBefore:             time.Now().Add(-5 * time.Minute),
		NotAfter:              time.Now().Add(validity),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  false,
	}

	certDER, err := x509.CreateCertificate(rand.Reader, &template, &template, &privKey.PublicKey, privKey)
	if err != nil {
		return "", "", fmt.Errorf("creating x509 certificate: %w", err)
	}

	// Encode certificate PEM
	if err := writeFileAtomic(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER}), 0644, opts.Overwrite); err != nil {
		return "", "", fmt.Errorf("writing cert file: %w", err)
	}

	// Encode private key PEM
	keyBytes, err := x509.MarshalECPrivateKey(privKey)
	if err != nil {
		return "", "", fmt.Errorf("marshaling EC private key: %w", err)
	}
	if err := writeFileAtomic(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes}), 0600, opts.Overwrite); err != nil {
		return "", "", fmt.Errorf("writing key file: %w", err)
	}

	return certPath, keyPath, nil
}

// writeFileAtomic writes data to path via a temporary file + rename, refusing
// to clobber an existing file unless overwrite is set.
func writeFileAtomic(path string, data []byte, mode os.FileMode, overwrite bool) error {
	if !overwrite {
		if _, err := os.Stat(path); err == nil {
			return fmt.Errorf("%q already exists", path)
		}
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// EnsureClientCertificate guarantees that ~/.config/lxm/client.crt and client.key exist,
// generating a fresh ECDSA P-384 self-signed pair if missing.
func EnsureClientCertificate() (certPath, keyPath string, err error) {
	dir, err := DefaultConfigDir()
	if err != nil {
		return "", "", err
	}
	certPath = filepath.Join(dir, "client.crt")
	keyPath = filepath.Join(dir, "client.key")

	_, certErr := os.Stat(certPath)
	_, keyErr := os.Stat(keyPath)

	if certErr == nil && keyErr == nil {
		return certPath, keyPath, nil
	}

	// Legacy path keeps the historical 10-year validity and shared name.
	return GenerateClientCertificate(ClientCertOptions{Dir: dir, BaseName: "client", Overwrite: true})
}

// ParseClientCertificate reads and parses a PEM certificate pair, returning
// the leaf certificate.
func ParseClientCertificate(certPath, keyPath string) (*x509.Certificate, error) {
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		return nil, fmt.Errorf("reading certificate %q: %w", certPath, err)
	}
	block, _ := pem.Decode(certPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, fmt.Errorf("%q does not contain a PEM certificate", certPath)
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parsing certificate %q: %w", certPath, err)
	}
	if keyPath != "" {
		if _, err := tls.LoadX509KeyPair(certPath, keyPath); err != nil {
			return nil, fmt.Errorf("certificate/key pair %q + %q is invalid: %w", certPath, keyPath, err)
		}
		info, err := os.Stat(keyPath)
		if err != nil {
			return nil, fmt.Errorf("reading key %q: %w", keyPath, err)
		}
		if info.Mode().Perm()&0o077 != 0 {
			return nil, fmt.Errorf("client key %q is accessible by group/other (mode %04o); chmod 600 it", keyPath, info.Mode().Perm())
		}
	}
	return leaf, nil
}

// FingerprintSHA256 returns the SHA-256 hex string of a DER certificate.
func FingerprintSHA256(certDER []byte) string {
	sum := sha256.Sum256(certDER)
	return hex.EncodeToString(sum[:])
}

// FingerprintPEM returns the SHA-256 fingerprint from a PEM byte slice.
func FingerprintPEM(pemBytes []byte) (string, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil || block.Type != "CERTIFICATE" {
		return "", fmt.Errorf("failed to decode PEM certificate block")
	}
	return FingerprintSHA256(block.Bytes), nil
}

// NormalizeFingerprint canonicalizes an operator-supplied SHA-256 fingerprint
// (plain or colon-separated hex, any case) and rejects malformed values.
func NormalizeFingerprint(raw string) (string, error) {
	value := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(raw), ":", ""))
	value = strings.ReplaceAll(value, " ", "")
	if value == "" {
		return "", fmt.Errorf("server fingerprint is required")
	}
	if len(value) != 64 {
		return "", fmt.Errorf("server fingerprint %q has length %d, want 64 hex characters", raw, len(value))
	}
	for _, c := range value {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return "", fmt.Errorf("server fingerprint %q contains a non-hex character", raw)
		}
	}
	return value, nil
}
