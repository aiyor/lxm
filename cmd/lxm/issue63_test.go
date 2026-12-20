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

func warnCount(warnings []string, substr string) int {
	n := 0
	for _, warning := range warnings {
		if strings.Contains(warning, substr) {
			n++
		}
	}
	return n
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
	if strings.Count(stderr.String(), "shadowed and unreachable") != 1 {
		t.Errorf("shadow warning printed more than once:\n%s", stderr.String())
	}

	env, code, _, stderrText := runJSON(t, driver, "plan", dir, "--format", "json")
	if code != 0 {
		t.Fatalf("JSON plan returned %d: %s", code, stderrText)
	}
	if warnCount(env.Warnings, "shadowed and unreachable") != 1 {
		t.Errorf("JSON warnings must contain exactly one shadow warning: %v", env.Warnings)
	}
}

func TestIssue63_ApplyWarning(t *testing.T) {
	dir := shadowManifest(t, false)
	driver := remoteFake()
	var stdout, stderr bytes.Buffer
	if code := run([]string{"apply", dir}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("apply returned %d: %s", code, stderr.String())
	}
	if strings.Count(stderr.String(), "shadowed and unreachable") != 1 {
		t.Errorf("apply must print exactly one shadow warning:\n%s", stderr.String())
	}
}

func TestIssue63_DiffWarning(t *testing.T) {
	dir := shadowManifest(t, false)
	driver := remoteFake()

	var stdout, stderr bytes.Buffer
	if code := run([]string{"diff", dir + "/shadow.yaml", "shadow-box"}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("diff returned %d: %s", code, stderr.String())
	}
	if strings.Count(stderr.String(), "shadowed and unreachable") != 1 {
		t.Errorf("text diff must print exactly one shadow warning:\n%s", stderr.String())
	}

	env, code, _, stderrText := runJSON(t, driver, "diff", dir+"/shadow.yaml", "shadow-box", "--format", "json")
	if code != 0 {
		t.Fatalf("JSON diff returned %d: %s", code, stderrText)
	}
	if warnCount(env.Warnings, "shadowed and unreachable") != 1 {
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
	env, code, _, errText := runJSON(t, driver, "plan", dir, "--format", "json", "--quiet-warnings")
	if code != 0 {
		t.Fatalf("JSON plan returned %d: %s", code, errText)
	}
	if warnCount(env.Warnings, "shadowed") != 1 {
		t.Errorf("JSON warnings must keep exactly one shadow warning: %v", env.Warnings)
	}
}

func TestIssue63_VolumeResolvedMountWarns(t *testing.T) {
	dir := writeFleet(t, map[string]string{
		"_base.yaml": `schema: lxm/config/v2
base: true
volumes:
  secrets:
    source: /srv/demo/secrets
    readonly: true
`,
		"leaf.yaml": `schema: lxm/config/v2
name: volume-shadow
image: ubuntu:24.04
include: [_base.yaml]
mounts:
  - {volume: secrets, path: /run/keys}
`,
	})
	env, code, _, stderr := runJSON(t, remoteFake(), "plan", dir, "--format", "json")
	if code != 0 {
		t.Fatalf("plan returned %d: %s", code, stderr)
	}
	if warnCount(env.Warnings, "shadowed and unreachable") != 1 {
		t.Errorf("volume-resolved mount warning = %v", env.Warnings)
	}
}

func TestIssue63_ApplyJSONWarningOnce(t *testing.T) {
	dir := shadowManifest(t, false)
	env, code, _, stderr := runJSON(t, remoteFake(), "apply", dir, "--format", "json")
	if code != 0 {
		t.Fatalf("apply JSON returned %d: %s", code, stderr)
	}
	if warnCount(env.Warnings, "shadowed and unreachable") != 1 {
		t.Errorf("apply JSON warnings = %v", env.Warnings)
	}
}
