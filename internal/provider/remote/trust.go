package remote

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	lxd_client "github.com/canonical/lxd/client"
	lxd_api "github.com/canonical/lxd/shared/api"
	incus_client "github.com/lxc/incus/v7/client"
	incus_api "github.com/lxc/incus/v7/shared/api"

	"github.com/aiyor/lxm/internal/provider"
)

// ServerInfo captures the remote server TLS certificate and fingerprint during discovery.
type ServerInfo struct {
	URL         string
	Fingerprint string
	CertPEM     string
	Provider    provider.ProviderType
}

// FetchServerCertificate connects to the remote HTTPS endpoint and retrieves its TLS server certificate.
// It explicitly disables session caching and uses VerifyConnection to guarantee peer cert extraction without bypass.
func FetchServerCertificate(serverURL string) (*ServerInfo, error) {
	u, err := url.Parse(serverURL)
	if err != nil {
		return nil, fmt.Errorf("invalid server URL %q: %w", serverURL, err)
	}

	host := u.Host
	if !strings.Contains(host, ":") {
		host += ":8443"
	}

	var peerCert *x509.Certificate
	conf := &tls.Config{
		InsecureSkipVerify: true, //nolint:gosec // G402: intentional raw certificate discovery for TOFU pinning
		ClientSessionCache: nil,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) > 0 {
				peerCert = cs.PeerCertificates[0]
			}
			return nil
		},
	}

	tr := &http.Transport{
		TLSClientConfig: conf,
		IdleConnTimeout: 5 * time.Second,
	}
	client := &http.Client{
		Transport: tr,
		Timeout:   10 * time.Second,
		// Discovery pins the certificate of the endpoint it connects to. A
		// redirect would let the original endpoint hand the pin decision to a
		// different server (the transport skips verification), so refuse it.
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return fmt.Errorf("server redirects /1.0 to %s; refusing to follow a redirect during certificate discovery (use the final https:// address explicitly)", req.URL)
		},
	}

	targetURL := fmt.Sprintf("https://%s/1.0", host)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, fmt.Errorf("creating request for %s: %w", targetURL, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("connecting to %s: %w", targetURL, err)
	}
	defer resp.Body.Close()

	if peerCert == nil {
		return nil, fmt.Errorf("no TLS certificate presented by server %s", host)
	}

	certPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: peerCert.Raw,
	})

	fp := FingerprintSHA256(peerCert.Raw)

	return &ServerInfo{
		URL:         fmt.Sprintf("https://%s", host),
		Fingerprint: fp,
		CertPEM:     string(certPEM),
		Provider:    provider.ProviderTypeIncus, // default
	}, nil
}

// EnrollTrustTokenIncus uses a trust token to add the client mTLS certificate to an Incus server.
func EnrollTrustTokenIncus(serverURL, token, certPath, keyPath, serverCert string, insecure bool) error {
	clientCertPEM, err := os.ReadFile(certPath)
	if err != nil {
		return fmt.Errorf("reading client certificate %q: %w", certPath, err)
	}
	clientKeyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return fmt.Errorf("reading client key %q: %w", keyPath, err)
	}

	args := &incus_client.ConnectionArgs{
		TLSClientCert:      string(clientCertPEM),
		TLSClientKey:       string(clientKeyPEM),
		TLSServerCert:      serverCert,
		InsecureSkipVerify: insecure,
	}

	c, err := incus_client.ConnectIncus(serverURL, args)
	if err != nil {
		return fmt.Errorf("connecting to Incus at %s: %w", serverURL, err)
	}

	req := incus_api.CertificatesPost{
		CertificatePut: incus_api.CertificatePut{
			Certificate: string(clientCertPEM),
			Type:        "client",
		},
		TrustToken: token,
	}

	return c.CreateCertificate(req)
}

// EnrollTrustTokenLXD uses a trust token to add the client mTLS certificate to an LXD server.
func EnrollTrustTokenLXD(serverURL, token, certPath, keyPath, serverCert string, insecure bool) error {
	clientCertPEM, err := os.ReadFile(certPath)
	if err != nil {
		return fmt.Errorf("reading client certificate %q: %w", certPath, err)
	}
	clientKeyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return fmt.Errorf("reading client key %q: %w", keyPath, err)
	}

	args := &lxd_client.ConnectionArgs{
		TLSClientCert:      string(clientCertPEM),
		TLSClientKey:       string(clientKeyPEM),
		TLSServerCert:      serverCert,
		InsecureSkipVerify: insecure,
	}

	c, err := lxd_client.ConnectLXD(serverURL, args)
	if err != nil {
		return fmt.Errorf("connecting to LXD at %s: %w", serverURL, err)
	}

	req := lxd_api.CertificatesPost{
		Certificate: string(clientCertPEM),
		Type:        "client",
		TrustToken:  token,
	}

	return c.CreateCertificate(req)
}

// ServerFingerprintMatches reports whether the HTTPS server at serverURL
// presents the expected SHA-256 fingerprint (issue #74). Both values are
// canonicalized through NormalizeFingerprint.
func ServerFingerprintMatches(serverURL, expected string) (*ServerInfo, error) {
	want, err := NormalizeFingerprint(expected)
	if err != nil {
		return nil, err
	}
	info, err := FetchServerCertificate(serverURL)
	if err != nil {
		return nil, err
	}
	got := strings.ToLower(info.Fingerprint)
	if got != want {
		return info, fmt.Errorf("server certificate fingerprint mismatch: expected %s, got %s", want, got)
	}
	return info, nil
}

// ClientCertIdentity is the server-side trust record of a client certificate
// (issue #74). Restricted/Projects are copied on rotation so a restricted
// credential never silently becomes a full-admin one.
type ClientCertIdentity struct {
	Fingerprint string
	Name        string
	Type        string
	Restricted  bool
	Projects    []string
}

// authHTTPClient builds an mTLS HTTP client for the remote daemon using the
// given client certificate pair and optional pinned server certificate.
func authHTTPClient(certPath, keyPath, serverCert string, insecure bool) (*http.Client, error) {
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, fmt.Errorf("loading client certificate pair: %w", err)
	}
	tlsConfig := &tls.Config{
		Certificates:       []tls.Certificate{cert},
		InsecureSkipVerify: insecure, //nolint:gosec // G402: explicit --insecure only
		MinVersion:         tls.VersionTLS12,
	}
	if serverCert != "" && !insecure {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM([]byte(serverCert)) {
			return nil, fmt.Errorf("pinned server certificate is not valid PEM")
		}
		tlsConfig.RootCAs = pool
	}
	return &http.Client{
		Transport: &http.Transport{TLSClientConfig: tlsConfig},
		Timeout:   15 * time.Second,
	}, nil
}

// FetchClientCertIdentity reads this client certificate's trust record from
// the server (issue #74): name/type/restricted/projects, so rotation can copy
// them verbatim. A server that does not recognise the old certificate returns
// an error (the rotation must not proceed blind).
func FetchClientCertIdentity(ctx context.Context, serverURL, certPath, keyPath, serverCert string, insecure bool) (*ClientCertIdentity, error) {
	client, err := authHTTPClient(certPath, keyPath, serverCert, insecure)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(serverURL, "/")+"/1.0/certificates?recursion=1", nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("listing server certificates with the current client certificate: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("server refused the current client certificate (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var payload struct {
		Metadata []struct {
			Fingerprint string   `json:"fingerprint"`
			Name        string   `json:"name"`
			Type        string   `json:"type"`
			Restricted  bool     `json:"restricted"`
			Projects    []string `json:"projects"`
			Certificate string   `json:"certificate"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("parsing server certificate list: %w", err)
	}
	localPEM, err := os.ReadFile(certPath)
	if err != nil {
		return nil, fmt.Errorf("reading client certificate: %w", err)
	}
	localFP, err := FingerprintPEM(localPEM)
	if err != nil {
		return nil, err
	}
	for _, entry := range payload.Metadata {
		if strings.EqualFold(entry.Fingerprint, localFP) {
			return &ClientCertIdentity{
				Fingerprint: entry.Fingerprint,
				Name:        entry.Name,
				Type:        entry.Type,
				Restricted:  entry.Restricted,
				Projects:    entry.Projects,
			}, nil
		}
	}
	return nil, fmt.Errorf("the current client certificate is not trusted by %s; cannot rotate without the old credential", serverURL)
}

// EnrollReplacementCertificate asks the server to trust newCertPEM using the
// still-trusted old certificate pair (issue #74), copying the old trust record
// (restricted/projects/name/type). This is the two-phase basis of
// `lxm remote rotate-cert`: the local pair is only swapped after the server
// accepted the new certificate.
func EnrollReplacementCertificate(ctx context.Context, serverURL, certPath, keyPath, serverCert string, insecure bool, newCertPEM string, old *ClientCertIdentity) error {
	client, err := authHTTPClient(certPath, keyPath, serverCert, insecure)
	if err != nil {
		return err
	}
	payload := map[string]any{
		"type":        "client",
		"certificate": newCertPEM,
	}
	if old != nil {
		payload["name"] = old.Name
		payload["restricted"] = old.Restricted
		if len(old.Projects) > 0 {
			payload["projects"] = old.Projects
		}
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(serverURL, "/")+"/1.0/certificates", strings.NewReader(string(bodyBytes)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("enrolling replacement certificate: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("server rejected the replacement certificate (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return nil
}
