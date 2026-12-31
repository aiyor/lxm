package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aiyor/lxm/internal/provider"
	"github.com/aiyor/lxm/internal/provider/fake"
	"github.com/aiyor/lxm/internal/provider/remote"
)

// remoteTLSHandler returns a minimal daemon-looking /1.0 endpoint so
// FetchServerCertificate succeeds.
func remoteTLSHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"type":"sync","status":"Success","status_code":200,"metadata":{}}`))
	})
}

func newRemoteTLS(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	srv := httptest.NewTLSServer(remoteTLSHandler())
	t.Cleanup(srv.Close)
	return srv, remote.FingerprintSHA256(srv.Certificate().Raw)
}

// TestRemoteAdd_NonInteractiveFailClosed pins issue #74's fail-closed rule: a
// non-TTY HTTPS add without an explicit trust decision must not silently TOFU.
func TestRemoteAdd_NonInteractiveFailClosed(t *testing.T) {
	t.Setenv("LXM_CONFIG_DIR", t.TempDir())
	srv, _ := newRemoteTLS(t)

	var stdout, stderr bytes.Buffer
	code := run([]string{"remote", "add", "lab", srv.URL}, &stdout, &stderr, fake.New())
	if code != 2 {
		t.Fatalf("non-interactive add returned %d, want 2. stderr=%s", code, stderr.String())
	}
	for _, want := range []string{"--server-fingerprint", "--accept-certificate", "--insecure"} {
		if !strings.Contains(stderr.String(), want) {
			t.Fatalf("error must name %s, got %s", want, stderr.String())
		}
	}
	cfg, err := remote.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := cfg.Remotes["lab"]; exists {
		t.Fatalf("fail-closed add must not persist a remote")
	}
}

// TestRemoteAdd_ServerFingerprintPinning pins the match/mismatch contract.
func TestRemoteAdd_ServerFingerprintPinning(t *testing.T) {
	t.Setenv("LXM_CONFIG_DIR", t.TempDir())
	srv, fp := newRemoteTLS(t)
	driver := fake.New()

	var stdout, stderr bytes.Buffer
	code := run([]string{"remote", "add", "lab", srv.URL, "--server-fingerprint", strings.Join(chunkString(fp, 2), ":")}, &stdout, &stderr, driver)
	if code != 0 {
		t.Fatalf("pinned add returned %d: %s", code, stderr.String())
	}
	cfg, err := remote.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	entry, ok := cfg.Remotes["lab"]
	if !ok {
		t.Fatalf("expected remote persisted")
	}
	if entry.ServerCertificate == "" || !strings.EqualFold(entry.ServerFingerprint, fp) {
		t.Fatalf("pinned cert/fingerprint not saved: %+v", entry)
	}

	// Mismatch: exit 4 and nothing saved.
	wrong := remote.FingerprintSHA256([]byte("other"))
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"remote", "add", "evil", srv.URL, "--server-fingerprint", wrong}, &stdout, &stderr, driver)
	if code != 4 {
		t.Fatalf("mismatched fingerprint returned %d, want 4. stderr=%s", code, stderr.String())
	}
	cfg, _ = remote.LoadConfig()
	if _, exists := cfg.Remotes["evil"]; exists {
		t.Fatalf("mismatched fingerprint must not persist a remote")
	}

	// Malformed fingerprint is a usage error before any network call.
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"remote", "add", "bad", srv.URL, "--server-fingerprint", "xyz"}, &stdout, &stderr, driver)
	if code != 2 {
		t.Fatalf("malformed fingerprint returned %d, want 2", code)
	}
}

// TestRemoteAdd_InsecureCombinations pins the mutually exclusive security
// flags (a trust token must never travel over unverified TLS).
func TestRemoteAdd_InsecureCombinations(t *testing.T) {
	t.Setenv("LXM_CONFIG_DIR", t.TempDir())
	driver := fake.New()
	cases := [][]string{
		{"remote", "add", "a", "https://127.0.0.1:8443", "--insecure", "--token", "tok"},
		{"remote", "add", "b", "https://127.0.0.1:8443", "--insecure", "--accept-certificate"},
		{"remote", "add", "c", "https://127.0.0.1:8443", "--insecure", "--server-fingerprint", strings.Repeat("ab", 32)},
		{"remote", "add", "d", "unix:///run/incus/unix.socket", "--insecure"},
	}
	for _, args := range cases {
		var stdout, stderr bytes.Buffer
		if code := run(args, &stdout, &stderr, driver); code != 2 {
			t.Fatalf("%v returned %d, want 2. stderr=%s", args, code, stderr.String())
		}
	}
}

// TestRemoteAdd_UnixNonInteractiveStillWorks pins the security-review P1: the
// fail-closed rule only applies to HTTPS endpoints.
func TestRemoteAdd_UnixNonInteractiveStillWorks(t *testing.T) {
	t.Setenv("LXM_CONFIG_DIR", t.TempDir())
	var stdout, stderr bytes.Buffer
	if code := run([]string{"remote", "add", "nodesock", "unix:///run/incus/unix.socket", "--provider", "incus"}, &stdout, &stderr, fake.New()); code != 0 {
		t.Fatalf("non-interactive unix add returned %d: %s", code, stderr.String())
	}
}

// TestRemoteAdd_PerRemoteCertAndCertStatus covers per-remote pair generation
// and the cert-status surface (text + single JSON document).
func TestRemoteAdd_PerRemoteCertAndCertStatus(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("LXM_CONFIG_DIR", cfgDir)
	driver := fake.New()

	var stdout, stderr bytes.Buffer
	code := run([]string{"remote", "add", "lab", "https://127.0.0.1:8443", "--insecure", "--per-remote-cert", "--cert-validity", "30d"}, &stdout, &stderr, driver)
	if code != 0 {
		t.Fatalf("per-remote add returned %d: %s", code, stderr.String())
	}
	cfg, err := remote.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	entry := cfg.Remotes["lab"]
	if entry.ClientCertificate != filepath.Join(cfgDir, "certs", "lab.crt") || entry.ClientKey != filepath.Join(cfgDir, "certs", "lab.key") {
		t.Fatalf("per-remote cert paths not saved: %+v", entry)
	}
	if _, err := remote.ParseClientCertificate(entry.ClientCertificate, entry.ClientKey); err != nil {
		t.Fatalf("generated pair invalid: %v", err)
	}

	// Text status.
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"remote", "cert-status", "lab"}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("cert-status returned %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "REMOTE") || !strings.Contains(stdout.String(), "per-remote") {
		t.Fatalf("unexpected cert-status text:\n%s", stdout.String())
	}

	// JSON status: one document with the expiry facts.
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"--format", "json", "remote", "cert-status", "lab"}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("cert-status json returned %d: %s", code, stderr.String())
	}
	dec := json.NewDecoder(strings.NewReader(stdout.String()))
	var doc struct {
		RemoteCertificates []struct {
			Remote        string `json:"remote"`
			Source        string `json:"source"`
			DaysRemaining int    `json:"days_remaining"`
			Expired       bool   `json:"expired"`
		} `json:"remote_certificates"`
	}
	if err := dec.Decode(&doc); err != nil {
		t.Fatalf("cert-status stdout is not valid JSON: %v\n%s", err, stdout.String())
	}
	if len(doc.RemoteCertificates) != 1 {
		t.Fatalf("expected one certificate row, got %+v", doc.RemoteCertificates)
	}
	row := doc.RemoteCertificates[0]
	if row.Remote != "lab" || row.Source != "per-remote" || row.Expired || row.DaysRemaining < 28 || row.DaysRemaining > 30 {
		t.Fatalf("unexpected certificate row: %+v", row)
	}
}

// TestRemoteRotateCert_RefusesShared pins the safe-rotation decision: the
// shared pair is not rotated because every remote that uses it would break at
// once.
func TestRemoteRotateCert_RefusesShared(t *testing.T) {
	t.Setenv("LXM_CONFIG_DIR", t.TempDir())
	driver := fake.New()
	var stdout, stderr bytes.Buffer
	if code := run([]string{"remote", "add", "lab", "https://127.0.0.1:8443", "--insecure"}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("add returned %d: %s", code, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	code := run([]string{"remote", "rotate-cert", "lab"}, &stdout, &stderr, driver)
	if code != 2 {
		t.Fatalf("rotate-cert shared returned %d, want 2. stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "--per-remote-cert") {
		t.Fatalf("error must explain the opt-in, got: %s", stderr.String())
	}
}

// TestRemoteRotateCert_OnlineReenrollment covers the safe rotation path: the
// replacement is enrolled with the old credential, restricted/projects are
// preserved, and the local pair is swapped with backups only afterwards.
func TestRemoteRotateCert_OnlineReenrollment(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("LXM_CONFIG_DIR", cfgDir)
	driver := fake.New()

	// Old per-remote pair.
	certDir := filepath.Join(cfgDir, "certs")
	oldCert, oldKey, err := remote.GenerateClientCertificate(remote.ClientCertOptions{Dir: certDir, BaseName: "lab"})
	if err != nil {
		t.Fatalf("generating old pair: %v", err)
	}
	oldLeaf, err := remote.ParseClientCertificate(oldCert, oldKey)
	if err != nil {
		t.Fatal(err)
	}
	oldPEM, _ := os.ReadFile(oldCert)
	oldFP, _ := remote.FingerprintPEM(oldPEM)

	var posted map[string]any
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/1.0/certificates"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"type":"sync","status":"Success","status_code":200,"metadata":[{"fingerprint":"` + oldFP + `","name":"lab-runner","type":"client","restricted":true,"projects":["dev"]}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/1.0/certificates":
			_ = json.NewDecoder(r.Body).Decode(&posted)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"type":"sync","status":"Success","status_code":200}`))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"type":"sync","status":"Success","status_code":200,"metadata":{}}`))
		}
	})
	clientCAs := x509.NewCertPool()
	clientCAs.AddCert(oldLeaf)
	server := httptest.NewUnstartedServer(handler)
	server.TLS = &tls.Config{ClientCAs: clientCAs, ClientAuth: tls.RequireAndVerifyClientCert, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	t.Cleanup(server.Close)
	serverPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}))

	cfg, err := remote.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Remotes["lab"] = remote.RemoteEntry{
		Address:           server.URL,
		Provider:          provider.ProviderTypeIncus,
		Project:           "default",
		ServerCertificate: serverPEM,
		ClientCertificate: oldCert,
		ClientKey:         oldKey,
	}
	if err := remote.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if code := run([]string{"remote", "rotate-cert", "lab", "--cert-validity", "30d", "--force"}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("rotate-cert returned %d: %s", code, stderr.String())
	}
	if posted["restricted"] != true {
		t.Fatalf("restricted flag not preserved on rotation: %v", posted)
	}
	projects, _ := posted["projects"].([]any)
	if len(projects) != 1 || projects[0] != "dev" {
		t.Fatalf("project restriction not preserved: %v", posted)
	}

	// New local pair installed; old pair backed up; new cert differs.
	newPEM, _ := os.ReadFile(oldCert)
	newFP, _ := remote.FingerprintPEM(newPEM)
	if strings.EqualFold(newFP, oldFP) {
		t.Fatalf("local pair was not replaced")
	}
	if _, err := remote.ParseClientCertificate(oldCert, oldKey); err != nil {
		t.Fatalf("rotated pair is invalid: %v", err)
	}
	backups, _ := filepath.Glob(oldCert + ".bak.*")
	if len(backups) != 1 {
		t.Fatalf("expected exactly one certificate backup, got %v", backups)
	}
	backedPEM, _ := os.ReadFile(backups[0])
	backedFP, _ := remote.FingerprintPEM(backedPEM)
	if !strings.EqualFold(backedFP, oldFP) {
		t.Fatalf("backup does not contain the previous certificate")
	}
}

func chunkString(s string, n int) []string {
	var out []string
	for len(s) > n {
		out = append(out, s[:n])
		s = s[n:]
	}
	if s != "" {
		out = append(out, s)
	}
	return out
}

var _ = time.Now
