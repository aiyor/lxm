package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/provider"
	"github.com/aiyor/lxm/internal/provider/fake"
)

// writePlainManifest writes a minimal container manifest.
func writePlainManifest(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "box.yaml")
	if err := os.WriteFile(path, []byte("name: plan-box\nschema: lxm/config/v2\ntype: container\nimage: local:ubuntu/24.04\nstate: running\n"), 0o644); err != nil {
		t.Fatalf("writing manifest: %v", err)
	}
	return path
}

// TestRun_PlanLiveStateFailure_Exit4 pins issue #71's fail-closed rule: once a
// provider connection exists, a failure to read the live inventory must abort
// with PROVIDER_ERROR instead of planning every existing instance as "create".
func TestRun_PlanLiveStateFailure_Exit4(t *testing.T) {
	driver := fake.New()
	driver.ListInstancesFunc = func() ([]provider.Instance, error) {
		return nil, errors.New("inventory probe failed")
	}
	manifest := writePlainManifest(t)

	var stdout, stderr bytes.Buffer
	code := run([]string{"plan", manifest, "--format", "json"}, &stdout, &stderr, driver)
	if code != 4 {
		t.Fatalf("plan with live-state failure returned %d, want 4. stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	var doc struct {
		OK     bool `json:"ok"`
		Errors []struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
		t.Fatalf("decoding error envelope: %v\n%s", err, stdout.String())
	}
	if doc.OK {
		t.Fatalf("expected ok=false for a fail-closed plan")
	}
	if len(doc.Errors) == 0 || doc.Errors[0].Code != "PROVIDER_ERROR" || !strings.Contains(doc.Errors[0].Message, "inventory probe failed") {
		t.Fatalf("expected a structured PROVIDER_ERROR naming the probe failure, got %+v", doc.Errors)
	}
}

// TestRun_PlanOffline_SignalsOffline pins the unambiguous offline marker:
// with the explicit --offline opt-in, neither a text nor a JSON daemon-less
// preview may look like a live plan.
func TestRun_PlanOffline_SignalsOffline(t *testing.T) {
	t.Setenv("LXD_SOCKET", "/nonexistent/lxd.sock")
	t.Setenv("LXM_CONFIG_DIR", t.TempDir())
	manifest := writePlainManifest(t)

	var stdout, stderr bytes.Buffer
	if code := run([]string{"plan", manifest, "--offline"}, &stdout, &stderr, nil); code != 0 {
		t.Fatalf("offline plan returned %d, want 0. stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Offline plan: live provider state was not read") {
		t.Fatalf("expected an offline banner in text output, got:\n%s", stdout.String())
	}
	if !strings.Contains(stderr.String(), "offline plan: live provider state was not read") {
		t.Fatalf("expected an offline warning, got:\n%s", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"plan", manifest, "--offline", "--format", "json"}, &stdout, &stderr, nil); code != 0 {
		t.Fatalf("offline json plan returned %d, want 0. stderr=%s", code, stderr.String())
	}
	var doc struct {
		Plan struct {
			Offline bool   `json:"offline"`
			SHA256  string `json:"sha256"`
		} `json:"plan"`
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
		t.Fatalf("decoding offline plan JSON: %v\n%s", err, stdout.String())
	}
	if !doc.Plan.Offline {
		t.Fatalf("expected plan.offline=true")
	}
	if len(doc.Plan.SHA256) != 64 {
		t.Fatalf("expected a 64-hex plan digest, got %q", doc.Plan.SHA256)
	}
	found := false
	for _, w := range doc.Warnings {
		if strings.Contains(w, "offline plan") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected an offline warning in JSON warnings, got %v", doc.Warnings)
	}
}

// TestRun_PlanExplicitOffline_SkipsProvider asserts --offline never contacts the
// provider, even when a working one is injected (issue #71).
func TestRun_PlanExplicitOffline_SkipsProvider(t *testing.T) {
	calls := 0
	driver := fake.New()
	driver.ListInstancesFunc = func() ([]provider.Instance, error) {
		calls++
		return nil, nil
	}
	manifest := writePlainManifest(t)

	var stdout, stderr bytes.Buffer
	if code := run([]string{"plan", manifest, "--offline", "--format", "json"}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("offline plan returned %d, want 0. stderr=%s", code, stderr.String())
	}
	if calls != 0 {
		t.Fatalf("--offline must not read live state, ListInstances called %d time(s)", calls)
	}
	if !strings.Contains(stdout.String(), `"offline": true`) {
		t.Fatalf("expected plan.offline=true, got %s", stdout.String())
	}
}

// TestRun_ApplyExpectPlanSHA256_MismatchAbortsBeforeMutation pins issue #71's
// binding: a reviewed digest that no longer matches aborts before any provider
// mutation.
func TestRun_ApplyExpectPlanSHA256_MismatchAbortsBeforeMutation(t *testing.T) {
	driver := fake.New()
	manifest := writePlainManifest(t)

	var stdout, stderr bytes.Buffer
	code := run([]string{"apply", manifest, "--yes", "--expect-plan-sha256",
		"0000000000000000000000000000000000000000000000000000000000000000"}, &stdout, &stderr, driver)
	if code != 4 {
		t.Fatalf("apply with stale digest returned %d, want 4. stderr=%s", code, stderr.String())
	}
	if len(driver.Instances) != 0 {
		t.Fatalf("apply mutated the provider (%d instance(s)) despite a digest mismatch", len(driver.Instances))
	}
	if !strings.Contains(stderr.String(), "plan digest mismatch") {
		t.Fatalf("expected a digest-mismatch error, got %s", stderr.String())
	}

	// Malformed digest is a usage error (exit 2).
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"apply", manifest, "--yes", "--expect-plan-sha256", "xyz"}, &stdout, &stderr, driver)
	if code != 2 {
		t.Fatalf("apply with malformed digest returned %d, want 2", code)
	}

	// The digest printed by plan is accepted by apply (round trip).
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"plan", manifest, "--format", "json"}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("plan failed: exit %d stderr=%s", code, stderr.String())
	}
	var doc struct {
		Plan struct {
			SHA256 string `json:"sha256"`
		} `json:"plan"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
		t.Fatalf("decoding plan JSON: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"apply", manifest, "--yes", "--expect-plan-sha256", doc.Plan.SHA256}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("apply with the reviewed digest returned %d, want 0 (stderr=%s)", code, stderr.String())
	}
}

// TestRun_PlanUnreachableProvider_FailsClosed pins the issue #71 default: a
// plan without --offline and without a reachable provider is a hard
// PROVIDER_ERROR that names the opt-in, never a silent offline plan.
func TestRun_PlanUnreachableProvider_FailsClosed(t *testing.T) {
	t.Setenv("LXD_SOCKET", "/nonexistent/lxd.sock")
	t.Setenv("LXM_CONFIG_DIR", t.TempDir())
	manifest := writePlainManifest(t)

	var stdout, stderr bytes.Buffer
	code := run([]string{"plan", manifest}, &stdout, &stderr, nil)
	if code != 4 {
		t.Fatalf("plan with unreachable provider returned %d, want 4. stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "--offline") {
		t.Fatalf("expected the error to name --offline, got %s", stderr.String())
	}
}

// TestRun_ApplyExpectPlanSHA256_ForceBinding pins the issue #71 review P1: the
// reviewed digest must not authorize a --force apply (which runs recipes the
// reviewed plan said were skipped), and --no-start cannot be bound at all.
func TestRun_ApplyExpectPlanSHA256_ForceBinding(t *testing.T) {
	driver := fake.New()
	manifest := writePlainManifest(t)

	// Digest from a plain plan.
	var stdout, stderr bytes.Buffer
	if code := run([]string{"plan", manifest, "--format", "json"}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("plan failed: %s", stderr.String())
	}
	var doc struct {
		Plan struct {
			SHA256 string `json:"sha256"`
		} `json:"plan"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	plainDigest := doc.Plan.SHA256

	// Same digest + --force must not apply: force changes the executable plan
	// context, so the digests differ and the binding refuses before mutation.
	stdout.Reset()
	stderr.Reset()
	code := run([]string{"apply", manifest, "--yes", "--force", "--expect-plan-sha256", plainDigest}, &stdout, &stderr, driver)
	if code != 4 {
		t.Fatalf("apply --force with a non-force digest returned %d, want 4. stderr=%s", code, stderr.String())
	}
	if len(driver.Instances) != 0 {
		t.Fatalf("apply mutated instances despite the digest mismatch")
	}

	// A plan computed with --force is accepted by apply --force.
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"plan", manifest, "--force", "--format", "json"}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("plan --force failed: %s", stderr.String())
	}
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"apply", manifest, "--yes", "--force", "--expect-plan-sha256", doc.Plan.SHA256}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("apply --force with the forced digest returned %d: %s", code, stderr.String())
	}

	// --no-start cannot be expressed by a reviewed plan: refuse it.
	driver2 := fake.New()
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"apply", manifest, "--yes", "--no-start", "--expect-plan-sha256", strings.Repeat("a", 64)}, &stdout, &stderr, driver2)
	if code != 2 {
		t.Fatalf("apply --no-start with --expect-plan-sha256 returned %d, want 2. stderr=%s", code, stderr.String())
	}
	if len(driver2.Instances) != 0 {
		t.Fatalf("refused combination must not mutate")
	}
}

// TestRun_PlanApplyDigest_Selectors pins the targeting P1: plan and apply must
// derive plan.targeting from the SAME (selected) manifest set, so a selector
// invocation can round-trip its digest even when an excluded manifest declares
// targeting hints.
func TestRun_PlanApplyDigest_Selectors(t *testing.T) {
	driver := fake.New()
	dir := t.TempDir()
	alpha := filepath.Join(dir, "alpha.yaml")
	beta := filepath.Join(dir, "beta.yaml")
	if err := os.WriteFile(alpha, []byte("schema: lxm/config/v2\nname: alpha\ntype: container\nimage: local:ubuntu/24.04\ngroups: [alpha]\nstate: stopped\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(beta, []byte("schema: lxm/config/v2\nname: beta\ntype: container\nimage: local:ubuntu/24.04\ngroups: [beta]\nproject: default\nstate: stopped\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if code := run([]string{"plan", dir, "--group", "alpha", "--format", "json"}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("plan --group failed: %s", stderr.String())
	}
	var doc struct {
		Plan struct {
			SHA256    string `json:"sha256"`
			Targeting *struct {
				Project string `json:"project"`
			} `json:"targeting"`
		} `json:"plan"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Plan.SHA256 == "" {
		t.Fatalf("missing plan digest")
	}
	if doc.Plan.Targeting != nil && doc.Plan.Targeting.Project != "" {
		t.Fatalf("selected-set targeting must not inherit the excluded manifest's project hint: %+v", doc.Plan.Targeting)
	}
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"apply", dir, "--group", "alpha", "--yes", "--dry-run", "--expect-plan-sha256", doc.Plan.SHA256}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("apply --group with the reviewed digest returned %d: %s", code, stderr.String())
	}
}
