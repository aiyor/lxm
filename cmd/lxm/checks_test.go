package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/provider"
	"github.com/aiyor/lxm/internal/provider/fake"
)

// writeFleet writes a set of manifests (name -> content) into a fresh temp dir
// and returns the directory.
func writeFleet(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0644); err != nil {
			t.Fatalf("writing %s: %v", name, err)
		}
	}
	return dir
}

// routingFleet returns a small fleet whose topology the static checks can
// analyse: one route reflector and two clients that peer with it.
func routingFleet(t *testing.T) string {
	t.Helper()
	return writeFleet(t, map[string]string{
		"_base.yaml": `schema: lxm/config/v2
base: true
routing:
  daemon: frr
  role: speaker
  local_as: 65000
  peers:
    - address: 10.30.4.1
      remote_as: 65000
      role: reflector
`,
		"r1.yaml": `schema: lxm/config/v2
name: r1
image: ubuntu:24.04
include:
  - _base.yaml
networks:
  - {name: eth0, ipv4: 10.30.4.11, parent: lxdbr0}
`,
		"r2.yaml": `schema: lxm/config/v2
name: r2
image: ubuntu:24.04
include:
  - _base.yaml
networks:
  - {name: eth0, ipv4: 10.30.4.21, parent: lxdbr0}
`,
		"rr.yaml": `schema: lxm/config/v2
name: rr
image: ubuntu:24.04
routing:
  daemon: frr
  role: reflector
  local_as: 65000
  router_id: 10.30.4.1
networks:
  - {name: eth0, ipv4: 10.30.4.1, parent: lxdbr0}
`,
	})
}

// TestRun_Plan_StaticChecksSurface proves `lxm plan` surfaces the static
// routing topology checks (ROUTING-SPEC §5.1) in both text and JSON output.
func TestRun_Plan_StaticChecksSurface(t *testing.T) {
	dir := routingFleet(t)
	driver := fake.New()

	var stdout, stderr bytes.Buffer
	code := run([]string{"plan", dir}, &stdout, &stderr, driver)
	if code != 0 {
		t.Fatalf("plan returned %d, want 0. Stderr: %s", code, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "Checks:") {
		t.Fatalf("expected a Checks section in plan output:\n%s", out)
	}
	if !strings.Contains(out, "single-reflector") {
		t.Errorf("expected the single-reflector SPOF check to be reported:\n%s", out)
	}

	// JSON: checks are part of the plan block in the result envelope.
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"plan", dir, "--format", "json"}, &stdout, &stderr, driver)
	if code != 0 {
		t.Fatalf("plan --format json returned %d, want 0. Stderr: %s", code, stderr.String())
	}
	var env struct {
		Plan struct {
			Checks []struct {
				Name   string `json:"name"`
				Status string `json:"status"`
				Static bool   `json:"static"`
			} `json:"checks"`
		} `json:"plan"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("decoding envelope: %v\n%s", err, stdout.String())
	}
	found := false
	for _, c := range env.Plan.Checks {
		if c.Name == "routing/single-reflector" && c.Status == "warn" && c.Static {
			found = true
		}
	}
	if !found {
		t.Errorf("expected routing/single-reflector in plan JSON checks: %+v", env.Plan.Checks)
	}
}

// TestRun_Apply_LiveChecks runs the declared live assertions after a successful
// apply (ROUTING-SPEC §5.2): a passing probe keeps exit 0, a failing one fails
// the command with exit 1 while leaving the applied fleet in place.
func TestRun_Apply_LiveChecks(t *testing.T) {
	dir := writeFleet(t, map[string]string{
		"_base.yaml": `schema: lxm/config/v2
base: true
assertions:
  - name: r1-reaches-r2
    from: r1
    to: 10.30.32.1
`,
		"r1.yaml": `schema: lxm/config/v2
name: r1
image: ubuntu:24.04
include:
  - _base.yaml
networks:
  - {name: eth0, ipv4: 10.30.16.1, parent: lxdbr0}
`,
	})

	t.Run("passing probe", func(t *testing.T) {
		driver := fake.New()
		driver.ExecInstanceFunc = func(name string, cmd []string, uid uint32, env map[string]string) (provider.ExecResult, error) {
			return provider.ExecResult{ExitCode: 0, Stdout: "2 packets transmitted, 2 received"}, nil
		}
		var stdout, stderr bytes.Buffer
		code := run([]string{"apply", dir}, &stdout, &stderr, driver)
		if code != 0 {
			t.Fatalf("apply returned %d, want 0. Stderr: %s", code, stderr.String())
		}
		out := stdout.String()
		if !strings.Contains(out, "Data-plane checks:") {
			t.Errorf("expected the live-check report after apply:\n%s", out)
		}
		if !strings.Contains(out, "r1-reaches-r2") {
			t.Errorf("expected the declared assertion name in the report:\n%s", out)
		}
		if !strings.Contains(out, "OK") {
			t.Errorf("expected an OK check line:\n%s", out)
		}
	})

	t.Run("failing probe fails the command but not the apply", func(t *testing.T) {
		driver := fake.New()
		driver.ExecInstanceFunc = func(name string, cmd []string, uid uint32, env map[string]string) (provider.ExecResult, error) {
			if len(cmd) > 0 && cmd[0] == "ping" {
				return provider.ExecResult{ExitCode: 1, Stderr: "100% packet loss"}, nil
			}
			// Keep the readiness gates happy (network wait polls hostname -I).
			return provider.ExecResult{ExitCode: 0, Stdout: "10.30.16.1"}, nil
		}
		var stdout, stderr bytes.Buffer
		code := run([]string{"apply", dir}, &stdout, &stderr, driver)
		if code != 8 {
			t.Fatalf("expected exit 8 (ASSERTION_FAILED) for a failed data-plane assertion, got %d. Stderr: %s", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "data-plane assertion") {
			t.Errorf("expected the failure summary on stderr, got: %s", stderr.String())
		}
		// The apply itself must have happened (no rollback).
		if _, _, err := driver.GetInstance(t.Context(), "r1"); err != nil {
			t.Errorf("r1 should have been created despite the assertion failure: %v", err)
		}
	})
}
