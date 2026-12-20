package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

func shadowManifest(t *testing.T, directory bool) string {
	t.Helper()
	files := map[string]string{
		"shadow.yaml": `schema: lxm/config/v2
name: shadow-box
image: ubuntu:24.04
mounts:
  - {source: /srv/clients/acme/secrets, path: /run/secrets, readonly: true}
`,
	}
	if directory {
		files["ok.yaml"] = `schema: lxm/config/v2
name: ok-box
image: ubuntu:24.04
mounts:
  - {source: /srv/data, path: /srv/data}
`
	}
	return writeFleet(t, files)
}

func TestIssue63_PlanWarningTextAndJSON(t *testing.T) {
	dir := shadowManifest(t, false)
	driver := remoteFake()

	var stdout, stderr bytes.Buffer
	if code := run([]string{"plan", dir}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("plan returned %d: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), `mount path "/run/secrets"`) ||
		!strings.Contains(stderr.String(), "shadowed and unreachable") {
		t.Errorf("text plan missing shadow warning:\n%s", stderr.String())
	}

	env, code, _, stderrText := runJSON(t, driver, "plan", dir, "--format", "json")
	if code != 0 {
		t.Fatalf("JSON plan returned %d: %s", code, stderrText)
	}
	found := false
	for _, warning := range env.Warnings {
		if strings.Contains(warning, "shadowed and unreachable") {
			found = true
		}
	}
	if !found {
		t.Errorf("JSON warnings missing shadow warning: %v", env.Warnings)
	}
}

func TestIssue63_ApplyWarning(t *testing.T) {
	dir := shadowManifest(t, false)
	driver := remoteFake()
	var stdout, stderr bytes.Buffer
	if code := run([]string{"apply", dir}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("apply returned %d: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "shadowed and unreachable") {
		t.Errorf("apply did not print shadow warning:\n%s", stderr.String())
	}
}

func TestIssue63_DiffWarning(t *testing.T) {
	dir := shadowManifest(t, false)
	driver := remoteFake()

	var stdout, stderr bytes.Buffer
	if code := run([]string{"diff", dir + "/shadow.yaml", "shadow-box"}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("diff returned %d: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "shadowed and unreachable") {
		t.Errorf("text diff missing shadow warning:\n%s", stderr.String())
	}

	env, code, _, stderrText := runJSON(t, driver, "diff", dir+"/shadow.yaml", "shadow-box", "--format", "json")
	if code != 0 {
		t.Fatalf("JSON diff returned %d: %s", code, stderrText)
	}
	found := false
	for _, warning := range env.Warnings {
		if strings.Contains(warning, "shadowed and unreachable") {
			found = true
		}
	}
	if !found {
		t.Errorf("JSON diff warnings = %v", env.Warnings)
	}
}

func TestIssue63_NoWarningForSafePathAndAbsent(t *testing.T) {
	files := map[string]string{
		"safe.yaml": `schema: lxm/config/v2
name: safe-box
image: ubuntu:24.04
mounts:
  - {source: /srv/data, path: /srv/data}
`,
		"gone.yaml": `schema: lxm/config/v2
name: gone-box
status: absent
mounts:
  - {source: /srv/old, path: /run/old}
`,
	}
	dir := writeFleet(t, files)
	var stdout, stderr bytes.Buffer
	if code := run([]string{"plan", filepath.Join(dir, "safe.yaml")}, &stdout, &stderr, remoteFake()); code != 0 {
		t.Fatalf("safe plan failed: %s", stderr.String())
	}
	if strings.Contains(stderr.String(), "shadowed") {
		t.Errorf("safe path warned: %s", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"plan", filepath.Join(dir, "gone.yaml")}, &stdout, &stderr, remoteFake()); code != 0 {
		t.Fatalf("absent plan failed: %s", stderr.String())
	}
	if strings.Contains(stderr.String(), "shadowed") {
		t.Errorf("status: absent warned: %s", stderr.String())
	}
}

func TestIssue63_QuietWarnings(t *testing.T) {
	dir := shadowManifest(t, false)
	driver := remoteFake()
	var stdout, stderr bytes.Buffer
	if code := run([]string{"plan", dir, "--quiet-warnings"}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("quiet plan returned %d: %s", code, stderr.String())
	}
	if strings.Contains(stderr.String(), "shadowed") {
		t.Errorf("--quiet-warnings must suppress the text warning: %s", stderr.String())
	}
	env, code, _, errText := runJSON(t, driver, "plan", dir, "--format", "json")
	if code != 0 {
		t.Fatalf("JSON plan returned %d: %s", code, errText)
	}
	found := false
	for _, warning := range env.Warnings {
		if strings.Contains(warning, "shadowed") {
			found = true
		}
	}
	if !found {
		t.Errorf("JSON warnings must keep the shadow warning: %v", env.Warnings)
	}
}
