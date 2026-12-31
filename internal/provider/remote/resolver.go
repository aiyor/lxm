package remote

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/pem"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	lxd_client "github.com/canonical/lxd/client"
	incus_client "github.com/lxc/incus/v7/client"

	"github.com/aiyor/lxm/internal/provider"
	"github.com/aiyor/lxm/internal/provider/incus"
	"github.com/aiyor/lxm/internal/provider/lxd"
)

// ResolveOptions encapsulates inputs for resolving a target provider Driver.
type ResolveOptions struct {
	RemoteName      string
	Provider        provider.ProviderType
	Project         string
	TargetNode      string
	SocketPath      string
	ManifestRemotes map[string]RemoteEntry
}

// DetectLocalProvider probes host sockets to determine if Incus or LXD is running locally.
func DetectLocalProvider() provider.ProviderType {
	if prov := os.Getenv("LXM_PROVIDER"); prov != "" {
		return provider.ProviderType(prov)
	}

	if socket := os.Getenv("INCUS_SOCKET"); socket != "" {
		cleaned := filepath.Clean(socket)
		if _, err := os.Stat(cleaned); err == nil {
			return provider.ProviderTypeIncus
		}
	}
	if dir := os.Getenv("INCUS_DIR"); dir != "" {
		cleaned := filepath.Clean(filepath.Join(dir, "unix.socket"))
		if _, err := os.Stat(cleaned); err == nil {
			return provider.ProviderTypeIncus
		}
	}
	incusCandidates := []string{
		"/run/incus/unix.socket",
		"/var/lib/incus/unix.socket",
	}
	for _, c := range incusCandidates {
		if _, err := os.Stat(c); err == nil {
			return provider.ProviderTypeIncus
		}
	}

	if socket := os.Getenv("LXD_SOCKET"); socket != "" {
		cleaned := filepath.Clean(socket)
		if _, err := os.Stat(cleaned); err == nil {
			return provider.ProviderTypeLXD
		}
	}
	lxdCandidates := []string{
		"/var/snap/lxd/common/lxd/unix.socket",
		"/var/lib/lxd/unix.socket",
	}
	for _, c := range lxdCandidates {
		if _, err := os.Stat(c); err == nil {
			return provider.ProviderTypeLXD
		}
	}

	return provider.ProviderTypeIncus // Default modern preference
}

// unixSocketPath extracts the filesystem socket path from a UNIX-socket remote
// address. remotes.yaml authors it as "unix:///path", as a bare "/path", or as
// a bare path with `protocol: unix`.
func unixSocketPath(address string) string {
	if address == "" {
		return ""
	}
	if strings.HasPrefix(address, "/") {
		return address
	}
	if u, err := url.Parse(address); err == nil && u.Scheme == "unix" {
		if u.Path != "" {
			return u.Path
		}
		return u.Opaque
	}
	if !strings.Contains(address, "://") {
		return address
	}
	return ""
}

// clientCertificatePair resolves the client certificate/key paths for one
// remote (issue #74): a per-remote pair when the entry configures one (both
// paths required), else the shared ~/.config/lxm/client.{crt,key} pair. The
// configured key must not be readable by group/other (it grants root-equivalent
// provider access).
func clientCertificatePair(remoteName string, entry RemoteEntry) (certPath, keyPath string, err error) {
	certSet := entry.ClientCertificate != ""
	keySet := entry.ClientKey != ""
	if !certSet && !keySet {
		certPath, keyPath, err := EnsureClientCertificate()
		if err != nil {
			return "", "", err
		}
		if _, err := ParseClientCertificate(certPath, keyPath); err != nil {
			return "", "", fmt.Errorf("shared client certificate: %w", err)
		}
		return certPath, keyPath, nil
	}
	if certSet != keySet {
		return "", "", fmt.Errorf("remote %q: client_certificate and client_key must be configured together", remoteName)
	}
	certPath, keyPath = entry.ClientCertificate, entry.ClientKey
	if _, err := ParseClientCertificate(certPath, keyPath); err != nil {
		return "", "", fmt.Errorf("remote %q: %w", remoteName, err)
	}
	return certPath, keyPath, nil
}

// ResolveDriver resolves and connects to the appropriate provider Driver based on options and config.
func ResolveDriver(opts ResolveOptions) (provider.Driver, error) {
	remoteName := opts.RemoteName
	if remoteName == "" {
		remoteName = os.Getenv("LXM_REMOTE")
	}

	cfg, err := LoadConfig()
	if err != nil {
		return nil, fmt.Errorf("loading remotes config: %w", err)
	}

	if remoteName == "" {
		if cfg.DefaultRemote != "" {
			remoteName = cfg.DefaultRemote
		} else {
			remoteName = "local"
		}
	}

	var d provider.Driver
	if remoteName == "local" {
		prov := opts.Provider
		if prov == "" || prov == provider.ProviderTypeAuto {
			prov = DetectLocalProvider()
		}

		switch prov {
		case provider.ProviderTypeIncus:
			d, err = incus.NewUnixDriver(opts.SocketPath)
			if err != nil {
				return nil, fmt.Errorf("connecting to local Incus daemon: %w", err)
			}
		case provider.ProviderTypeLXD:
			d, err = lxd.NewUnixDriver(opts.SocketPath)
			if err != nil {
				return nil, fmt.Errorf("connecting to local LXD daemon: %w", err)
			}
		default:
			return nil, fmt.Errorf("unsupported provider type %q", prov)
		}
	} else {
		entry, ok := cfg.Remotes[remoteName]
		if !ok && opts.ManifestRemotes != nil {
			entry, ok = opts.ManifestRemotes[remoteName]
		}
		if !ok {
			return nil, fmt.Errorf("remote %q not found in remotes configuration", remoteName)
		}

		prov := opts.Provider
		if prov == "" || prov == provider.ProviderTypeAuto {
			prov = entry.Provider
		}
		if prov == "" || prov == provider.ProviderTypeAuto {
			prov = provider.ProviderTypeIncus // default to Incus for remotes
		}

		serverCertPEM := entry.ServerCertificate

		// Validate TLS configuration applicability and consistency
		u, parseErr := url.Parse(entry.Address)
		isUnix := (parseErr == nil && u.Scheme == "unix") || strings.HasPrefix(entry.Address, "/") || entry.Protocol == "unix"
		if isUnix && (entry.ServerCertificate != "" || entry.ServerFingerprint != "") {
			return nil, fmt.Errorf("remote %q: server_certificate and server_fingerprint cannot be used with a UNIX socket endpoint", remoteName)
		}
		if entry.Insecure && (entry.ServerCertificate != "" || entry.ServerFingerprint != "") {
			return nil, fmt.Errorf("remote %q: contradictory configuration: insecure: true cannot be combined with certificate or fingerprint pinning (re-add without pinning or remove server_certificate/server_fingerprint from remotes configuration)", remoteName)
		}

		if isUnix {
			// A named remote with a UNIX-socket address is still a *host-local*
			// endpoint: it speaks to the daemon on this machine. Constructing it
			// as a remote HTTPS driver would both fail and mis-classify
			// IsLocalEndpoint (host-executing features would refuse to resolve
			// the local cluster member, and could run commands on the wrong
			// host). Build the unix driver instead so IsLocalEndpoint is true
			// (R2-P2-2).
			socketPath := unixSocketPath(entry.Address)
			if socketPath == "" {
				return nil, fmt.Errorf("remote %q: unix address %q does not name a socket path", remoteName, entry.Address)
			}
			switch prov {
			case provider.ProviderTypeIncus:
				d, err = incus.NewUnixDriver(socketPath)
				if err != nil {
					return nil, fmt.Errorf("connecting to Incus daemon on UNIX socket %s: %w", socketPath, err)
				}
			case provider.ProviderTypeLXD:
				d, err = lxd.NewUnixDriver(socketPath)
				if err != nil {
					return nil, fmt.Errorf("connecting to LXD daemon on UNIX socket %s: %w", socketPath, err)
				}
			default:
				return nil, fmt.Errorf("unsupported provider type %q for remote %q", prov, remoteName)
			}
			if opts.Project == "" && entry.Project != "" {
				opts.Project = entry.Project
			}
		} else {
			// Certificate and fingerprint validation (N7, R2)
			if entry.ServerCertificate != "" {
				fp, err := FingerprintPEM([]byte(entry.ServerCertificate))
				if err != nil {
					return nil, fmt.Errorf("remote %q: parsing server_certificate: %w", remoteName, err)
				}
				if entry.ServerFingerprint != "" {
					expFP := strings.ToLower(strings.ReplaceAll(entry.ServerFingerprint, ":", ""))
					if strings.ToLower(fp) != expFP {
						return nil, fmt.Errorf("remote %q: server_fingerprint mismatch: declared %s, certificate has %s", remoteName, entry.ServerFingerprint, fp)
					}
				}
			} else if entry.ServerFingerprint != "" {
				// Probe the remote TLS server to verify the presented peer certificate fingerprint
				if parseErr != nil || (u.Scheme != "https" && u.Scheme != "") {
					return nil, fmt.Errorf("remote %q: server_fingerprint requires an HTTPS endpoint, got %q", remoteName, entry.Address)
				}
				host := u.Host
				if host == "" {
					host = entry.Address
				}
				if !strings.Contains(host, ":") {
					host += ":8443"
				}
				tlsDialer := &tls.Dialer{
					NetDialer: &net.Dialer{Timeout: 5 * time.Second},
					Config:    &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // G402: fingerprint probe pins peer cert manually below, matching trust.go TOFU pattern
				}
				conn, err := tlsDialer.DialContext(context.Background(), "tcp", host)
				if err != nil {
					return nil, fmt.Errorf("remote %q: verifying server fingerprint at %s: %w", remoteName, host, err)
				}
				tlsConn, ok := conn.(*tls.Conn)
				if !ok {
					_ = conn.Close()
					return nil, fmt.Errorf("remote %q: unexpected connection type for %s", remoteName, host)
				}
				peerCerts := tlsConn.ConnectionState().PeerCertificates
				_ = tlsConn.Close()
				if len(peerCerts) == 0 {
					return nil, fmt.Errorf("remote %q: no TLS certificates presented by %s", remoteName, host)
				}
				gotFP := FingerprintSHA256(peerCerts[0].Raw)
				expFP := strings.ToLower(strings.ReplaceAll(entry.ServerFingerprint, ":", ""))
				if strings.ToLower(gotFP) != expFP {
					return nil, fmt.Errorf("remote %q: server certificate fingerprint mismatch: expected %s, got %s", remoteName, entry.ServerFingerprint, gotFP)
				}
				// Pin the verified peer certificate into serverCertPEM for the SDK connection (R2)
				var pemBuf bytes.Buffer
				if err := pem.Encode(&pemBuf, &pem.Block{Type: "CERTIFICATE", Bytes: peerCerts[0].Raw}); err != nil {
					return nil, fmt.Errorf("remote %q: encoding pinned server certificate: %w", remoteName, err)
				}
				serverCertPEM = pemBuf.String()
			}

			certPath, keyPath, err := clientCertificatePair(remoteName, entry)
			if err != nil {
				return nil, err
			}

			clientCertPEM, err := os.ReadFile(certPath)
			if err != nil {
				return nil, fmt.Errorf("reading client certificate: %w", err)
			}
			clientKeyPEM, err := os.ReadFile(keyPath)
			if err != nil {
				return nil, fmt.Errorf("reading client key: %w", err)
			}

			switch prov {
			case provider.ProviderTypeIncus:
				args := &incus_client.ConnectionArgs{
					TLSClientCert:      string(clientCertPEM),
					TLSClientKey:       string(clientKeyPEM),
					TLSServerCert:      serverCertPEM,
					InsecureSkipVerify: entry.Insecure,
				}
				d, err = incus.NewRemoteDriver(entry.Address, args)
				if err != nil {
					return nil, fmt.Errorf("connecting to remote Incus at %s: %w", entry.Address, err)
				}
			case provider.ProviderTypeLXD:
				args := &lxd_client.ConnectionArgs{
					TLSClientCert:      string(clientCertPEM),
					TLSClientKey:       string(clientKeyPEM),
					TLSServerCert:      serverCertPEM,
					InsecureSkipVerify: entry.Insecure,
				}
				d, err = lxd.NewRemoteDriver(entry.Address, args)
				if err != nil {
					return nil, fmt.Errorf("connecting to remote LXD at %s: %w", entry.Address, err)
				}
			default:
				return nil, fmt.Errorf("unsupported provider type %q for remote %q", prov, remoteName)
			}

			if opts.Project == "" && entry.Project != "" {
				opts.Project = entry.Project
			}
		}
	}

	if opts.Project != "" && opts.Project != "default" {
		d = d.UseProject(opts.Project)
	}

	if opts.TargetNode != "" {
		d = d.UseTarget(opts.TargetNode)
	}

	return d, nil
}
