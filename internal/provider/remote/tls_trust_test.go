package remote_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aiyor/lxm/internal/provider/remote"
)

func TestNormalizeFingerprint(t *testing.T) {
	hexFP := strings.Repeat("ab", 32)
	tests := []struct {
		name    string
		in      string
		want    string
		wantErr string
	}{
		{"plain", hexFP, hexFP, ""},
		{"uppercase", strings.ToUpper(hexFP), hexFP, ""},
		{"colon separated", strings.Join(chunk(hexFP, 2), ":"), hexFP, ""},
		{"empty", "", "", "required"},
		{"short", "abcd", "", "length"},
		{"non-hex", strings.Repeat("zz", 32), "", "non-hex"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := remote.NormalizeFingerprint(tc.in)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want contains %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("NormalizeFingerprint: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func chunk(s string, n int) []string {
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

func TestParseCertValidity(t *testing.T) {
	if v, err := remote.ParseCertValidity(""); err != nil || v != remote.DefaultClientCertValidity {
		t.Fatalf("default validity = %v, %v", v, err)
	}
	if v, err := remote.ParseCertValidity("365d"); err != nil || v != 365*24*time.Hour {
		t.Fatalf("365d = %v, %v", v, err)
	}
	if v, err := remote.ParseCertValidity("8760h"); err != nil || v != 365*24*time.Hour {
		t.Fatalf("8760h = %v, %v", v, err)
	}
	for _, bad := range []string{"0d", "abc", "1h", "9999d", "-5d"} {
		if _, err := remote.ParseCertValidity(bad); err == nil {
			t.Fatalf("expected %q to be rejected", bad)
		}
	}
}

func TestValidateRemoteCertName(t *testing.T) {
	for _, ok := range []string{"lab", "lab-1", "eu.west_2"} {
		if err := remote.ValidateRemoteCertName(ok); err != nil {
			t.Fatalf("%q should be valid: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "../evil", "a/b", ".hidden", "sp ace", strings.Repeat("a", 65)} {
		if err := remote.ValidateRemoteCertName(bad); err == nil {
			t.Fatalf("%q should be rejected", bad)
		}
	}
}

func TestGenerateClientCertificate_PermsAndValidity(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath, err := remote.GenerateClientCertificate(remote.ClientCertOptions{
		Dir: dir, BaseName: "lab", Validity: 30 * 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("GenerateClientCertificate: %v", err)
	}
	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("key mode %04o is not private", info.Mode().Perm())
	}
	leaf, err := remote.ParseClientCertificate(certPath, keyPath)
	if err != nil {
		t.Fatalf("ParseClientCertificate: %v", err)
	}
	lifetime := leaf.NotAfter.Sub(leaf.NotBefore)
	if lifetime < 30*24*time.Hour || lifetime > 31*24*time.Hour {
		t.Fatalf("validity = %v, want ~30d", lifetime)
	}
	if leaf.Subject.CommonName != "lxm-"+hostnameOrClient() {
		t.Fatalf("unexpected CN %q", leaf.Subject.CommonName)
	}
	// Refuses to clobber without Overwrite.
	if _, _, err := remote.GenerateClientCertificate(remote.ClientCertOptions{Dir: dir, BaseName: "lab"}); err == nil {
		t.Fatalf("expected existing pair to be refused without Overwrite")
	}
}

func hostnameOrClient() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		return "client"
	}
	return h
}

func TestParseClientCertificate_RejectsLooseKey(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath, err := remote.GenerateClientCertificate(remote.ClientCertOptions{Dir: dir, BaseName: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(keyPath, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = remote.ParseClientCertificate(certPath, keyPath)
	if err == nil || !strings.Contains(err.Error(), "accessible by group/other") {
		t.Fatalf("expected loose-key rejection, got %v", err)
	}
}

// tlsTestServer starts an HTTPS server with a self-signed certificate and the
// supplied handler, returning it and its SHA-256 fingerprint.
func tlsTestServer(t *testing.T, handler http.Handler) (*httptest.Server, string) {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	fp := remote.FingerprintSHA256(server.Certificate().Raw)
	return server, fp
}

func TestServerFingerprintMatches(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"type":"sync","status":"Success","status_code":200,"metadata":{}}`))
	})
	server, fp := tlsTestServer(t, handler)
	info, err := remote.ServerFingerprintMatches(server.URL, strings.Join(chunk(fp, 2), ":"))
	if err != nil {
		t.Fatalf("matching fingerprint rejected: %v", err)
	}
	if info.Fingerprint != fp {
		t.Fatalf("fingerprint = %q, want %q", info.Fingerprint, fp)
	}
	wrong := remote.FingerprintSHA256([]byte("not the cert"))
	if _, err := remote.ServerFingerprintMatches(server.URL, wrong); err == nil || !strings.Contains(err.Error(), "mismatch") {
		t.Fatalf("expected fingerprint mismatch error, got %v", err)
	}
	if _, err := remote.ServerFingerprintMatches(server.URL, "short"); err == nil {
		t.Fatalf("expected invalid fingerprint to be rejected")
	}
}

func TestFetchClientCertIdentityAndEnrollment(t *testing.T) {
	dir := t.TempDir()
	oldCert, oldKey, err := remote.GenerateClientCertificate(remote.ClientCertOptions{Dir: dir, BaseName: "old"})
	if err != nil {
		t.Fatal(err)
	}
	oldLeaf, err := remote.ParseClientCertificate(oldCert, oldKey)
	if err != nil {
		t.Fatal(err)
	}
	oldPEM, _ := os.ReadFile(oldCert)
	oldFP, err := remote.FingerprintPEM(oldPEM)
	if err != nil {
		t.Fatal(err)
	}

	var posted map[string]any
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/1.0/certificates"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"type":"sync","status":"Success","status_code":200,"metadata":[{"fingerprint":"` +
				oldFP + `","name":"ci-runner","type":"client","restricted":true,"projects":["dev"]}]}`))
		case r.Method == http.MethodPost && r.URL.Path == "/1.0/certificates":
			var body map[string]any
			_ = decodeJSONBody(r, &body)
			posted = body
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"type":"sync","status":"Success","status_code":200}`))
		default:
			http.NotFound(w, r)
		}
	})
	clientCAs := x509.NewCertPool()
	clientCAs.AddCert(oldLeaf)
	server := httptest.NewUnstartedServer(handler)
	server.TLS = &tls.Config{ClientCAs: clientCAs, ClientAuth: tls.RequireAndVerifyClientCert, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	t.Cleanup(server.Close)
	serverPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})

	ctx := context.Background()
	identity, err := remote.FetchClientCertIdentity(ctx, server.URL, oldCert, oldKey, string(serverPEM), false)
	if err != nil {
		t.Fatalf("FetchClientCertIdentity: %v", err)
	}
	if identity.Fingerprint != oldFP || !identity.Restricted || len(identity.Projects) != 1 || identity.Projects[0] != "dev" {
		t.Fatalf("identity = %+v", identity)
	}

	newCert, newKey, err := remote.GenerateClientCertificate(remote.ClientCertOptions{Dir: dir, BaseName: "new"})
	if err != nil {
		t.Fatal(err)
	}
	_ = newKey
	newPEM, _ := os.ReadFile(newCert)
	if err := remote.EnrollReplacementCertificate(ctx, server.URL, oldCert, oldKey, string(serverPEM), false, string(newPEM), identity); err != nil {
		t.Fatalf("EnrollReplacementCertificate: %v", err)
	}
	if posted["certificate"] != string(newPEM) {
		t.Fatalf("posted certificate mismatch")
	}
	if posted["restricted"] != true {
		t.Fatalf("restricted trust flag was not preserved: %v", posted)
	}
	projects, _ := posted["projects"].([]any)
	if len(projects) != 1 || projects[0] != "dev" {
		t.Fatalf("project restriction was not preserved: %v", posted)
	}
	if posted["name"] != "ci-runner" {
		t.Fatalf("certificate name was not preserved: %v", posted)
	}
}

// decodeJSONBody decodes a small JSON request body in the trust tests.
func decodeJSONBody(r *http.Request, out any) error {
	defer r.Body.Close()
	return json.NewDecoder(r.Body).Decode(out)
}
