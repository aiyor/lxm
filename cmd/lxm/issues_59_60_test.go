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

type issueEnvelope struct {
	Schema   string `json:"schema"`
	OK       bool   `json:"ok"`
	ExitCode int    `json:"exit_code"`
	Plan     struct {
		Summary map[string]int `json:"summary"`
		Steps   []struct {
			Container     string                          `json:"container"`
			Action        string                          `json:"action"`
			InstancesPost *provider.InstanceCreateRequest `json:"instances_post"`
			InstancePut   *provider.InstanceUpdateRequest `json:"instance_put"`
		} `json:"steps"`
	} `json:"plan"`
	Warnings []string `json:"warnings"`
}

func runJSON(t *testing.T, driver *fake.FakeDriver, args ...string) (issueEnvelope, int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(args, &stdout, &stderr, driver)
	var env issueEnvelope
	if stdout.Len() > 0 && strings.Contains(strings.Join(args, " "), "--format json") {
		if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
			t.Fatalf("unmarshal envelope (%s): %v\n%s", strings.Join(args, " "), err, stdout.String())
		}
	}
	return env, code, stdout.String(), stderr.String()
}

func TestIssue59_DevicePlanCreateAndIdempotence(t *testing.T) {
	dir := writeFleet(t, map[string]string{
		"builder.yaml": `schema: lxm/config/v2
name: android-builder
image: ubuntu:24.04
config:
  security.nesting: "true"
devices:
  - name: kvm
    type: unix-char
    path: /dev/kvm
    uid: 0
`,
	})
	driver := fake.New()
	env, code, _, stderr := runJSON(t, driver, "plan", dir, "--format", "json")
	if code != 0 {
		t.Fatalf("plan returned %d: %s", code, stderr)
	}
	if len(env.Plan.Steps) != 1 || env.Plan.Steps[0].Action != "create" {
		t.Fatalf("steps = %+v", env.Plan.Steps)
	}
	dev := env.Plan.Steps[0].InstancesPost.Devices["device-kvm"]
	if dev["type"] != "unix-char" || dev["path"] != "/dev/kvm" || dev["uid"] != "0" {
		t.Fatalf("device create payload = %+v", dev)
	}
	if env.Plan.Steps[0].InstancesPost.Config["security.nesting"] != "true" {
		t.Fatalf("config passthrough missing from create payload: %+v", env.Plan.Steps[0].InstancesPost.Config)
	}

	// Apply, then re-plan: the device must be idempotent.
	var applyOut, applyErr bytes.Buffer
	if code := run([]string{"apply", dir}, &applyOut, &applyErr, driver); code != 0 {
		t.Fatalf("apply returned %d: %s", code, applyErr.String())
	}
	inst, _, err := driver.GetInstance(t.Context(), "android-builder")
	if err != nil {
		t.Fatalf("GetInstance: %v", err)
	}
	if inst.Devices["device-kvm"]["path"] != "/dev/kvm" {
		t.Fatalf("applied devices = %+v", inst.Devices)
	}
	if inst.Config["security.nesting"] != "true" || inst.Config["user.lxm.config.keys"] != "security.nesting" {
		t.Fatalf("applied config passthrough = %+v", inst.Config)
	}
	env, code, _, stderr = runJSON(t, driver, "plan", dir, "--format", "json")
	if code != 0 {
		t.Fatalf("re-plan returned %d: %s", code, stderr)
	}
	if env.Plan.Steps[0].Action != "noop" {
		t.Errorf("re-plan action = %q, want noop; diff=%+v", env.Plan.Steps[0].Action, env.Plan.Steps[0])
	}
}

func TestIssue59_DeviceUpdateInPlaceAndRemoval(t *testing.T) {
	dir := writeFleet(t, map[string]string{
		"builder.yaml": `schema: lxm/config/v2
name: android-builder
image: ubuntu:24.04
devices:
  - {name: kvm, type: unix-char, path: /dev/kvm}
`,
	})
	driver := fake.New()
	var out, errb bytes.Buffer
	if code := run([]string{"apply", dir}, &out, &errb, driver); code != 0 {
		t.Fatalf("first apply returned %d: %s", code, errb.String())
	}
	// Change the device in place; plan must be update (not recreate).
	path := filepath.Join(dir, "builder.yaml")
	if err := os.WriteFile(path, []byte(`schema: lxm/config/v2
name: android-builder
image: ubuntu:24.04
devices:
  - {name: kvm, type: unix-char, path: /dev/kvm, mode: "0660"}
`), 0o644); err != nil {
		t.Fatalf("rewrite manifest: %v", err)
	}
	env, code, _, stderr := runJSON(t, driver, "plan", dir, "--format", "json")
	if code != 0 {
		t.Fatalf("plan returned %d: %s", code, stderr)
	}
	step := env.Plan.Steps[0]
	if step.Action != "update" {
		t.Fatalf("device update action = %q, want update (no recreate)", step.Action)
	}
	if step.InstancePut == nil || step.InstancePut.Devices["device-kvm"]["mode"] != "0660" {
		t.Fatalf("update payload = %+v", step.InstancePut)
	}
	var textOut, textErr bytes.Buffer
	if code := run([]string{"diff", filepath.Join(dir, "builder.yaml"), "android-builder"}, &textOut, &textErr, driver); code != 0 {
		t.Fatalf("diff returned %d: %s", code, textErr.String())
	}
	if !strings.Contains(textOut.String(), "devices[kvm]") ||
		strings.Contains(textOut.String(), "0xc0") || strings.Contains(textOut.String(), "0xc000") {
		t.Errorf("text device diff missing/pointer-y:\n%s", textOut.String())
	}

	// Remove the device; apply must retire the managed key.
	if err := os.WriteFile(path, []byte(`schema: lxm/config/v2
name: android-builder
image: ubuntu:24.04
`), 0o644); err != nil {
		t.Fatalf("rewrite manifest: %v", err)
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"apply", dir}, &out, &errb, driver); code != 0 {
		t.Fatalf("removal apply returned %d: %s", code, errb.String())
	}
	inst, _, err := driver.GetInstance(t.Context(), "android-builder")
	if err != nil {
		t.Fatalf("GetInstance: %v", err)
	}
	if _, ok := inst.Devices["device-kvm"]; ok {
		t.Errorf("retired device still live: %+v", inst.Devices)
	}
}

func TestIssue60_VolumePlanResolvesAndWarnsSharedWritable(t *testing.T) {
	dir := writeFleet(t, map[string]string{
		"_base.yaml": `schema: lxm/config/v2
base: true
volumes:
  acme-secrets:
    source: /srv/clients/acme/secrets
    readonly: true
    scope: acme
`,
		"a.yaml": `schema: lxm/config/v2
name: acme-a
image: ubuntu:24.04
groups: [acme]
include: [_base.yaml]
mounts:
  - {volume: acme-secrets, path: /run/secrets}
  - {source: /srv/shared/work, path: /work}
`,
		"b.yaml": `schema: lxm/config/v2
name: acme-b
image: ubuntu:24.04
groups: [acme]
include: [_base.yaml]
mounts:
  - {source: /srv/shared/work, path: /work}
`,
	})
	driver := remoteFake()
	env, code, _, stderr := runJSON(t, driver, "plan", dir, "--format", "json")
	if code != 0 {
		t.Fatalf("plan returned %d: %s", code, stderr)
	}
	found := false
	for _, warning := range env.Warnings {
		if strings.Contains(warning, `instances acme-a, acme-b mount "/srv/shared/work" read-write`) {
			found = true
		}
	}
	if !found {
		t.Errorf("shared-writable warning missing: %v", env.Warnings)
	}
	var applyOut, applyErr bytes.Buffer
	if code := run([]string{"apply", dir}, &applyOut, &applyErr, driver); code != 0 {
		t.Fatalf("apply returned %d: %s", code, applyErr.String())
	}
	if !strings.Contains(applyErr.String(), "concurrent writes are not coordinated") {
		t.Errorf("apply did not print shared-writable warning: %s", applyErr.String())
	}
	a, _, err := driver.GetInstance(t.Context(), "acme-a")
	if err != nil {
		t.Fatalf("GetInstance: %v", err)
	}
	if a.Devices["mount0"]["source"] != "/srv/clients/acme/secrets" || a.Devices["mount0"]["readonly"] != "true" {
		t.Errorf("applied volume mount = %+v", a.Devices["mount0"])
	}
	for _, step := range env.Plan.Steps {
		if step.Container != "acme-a" || step.InstancesPost == nil {
			continue
		}
		dev := step.InstancesPost.Devices["mount0"]
		if dev["source"] != "/srv/clients/acme/secrets" || dev["readonly"] != "true" {
			t.Errorf("volume mount not resolved into create payload: %+v", dev)
		}
	}
}

func TestIssue60_ScopeMismatchIsConfigError(t *testing.T) {
	dir := writeFleet(t, map[string]string{
		"_base.yaml": `schema: lxm/config/v2
base: true
volumes:
  beta-secrets:
    source: /srv/clients/beta/secrets
    scope: beta
`,
		"bad.yaml": `schema: lxm/config/v2
name: acme-box
image: ubuntu:24.04
groups: [acme]
include: [_base.yaml]
mounts:
  - {volume: beta-secrets, path: /run/secrets}
`,
		"literal.yaml": `schema: lxm/config/v2
name: acme-literal
image: ubuntu:24.04
groups: [acme]
include: [_base.yaml]
mounts:
  - {source: /srv/clients/beta/secrets/keys, path: /keys}
`,
	})
	for _, name := range []string{"bad.yaml", "literal.yaml"} {
		var stdout, stderr bytes.Buffer
		code := run([]string{"plan", filepath.Join(dir, name)}, &stdout, &stderr, fake.New())
		if code != 3 {
			t.Fatalf("%s: plan returned %d, want 3: %s", name, code, stderr.String())
		}
		if !strings.Contains(stderr.String(), `scope "beta"`) {
			t.Errorf("%s: error lacks scope context: %s", name, stderr.String())
		}
	}
}

func TestIssue60_FleetWideScopedRootFromSibling(t *testing.T) {
	dir := writeFleet(t, map[string]string{
		// Non-underscore so directory discovery loads it; the fleet scope union
		// sees its scoped root even though the leaf has no include chain.
		"registry.yaml": `schema: lxm/config/v2
name: beta-registry
image: ubuntu:24.04
groups: [beta]
volumes:
  beta-secrets:
    source: /srv/clients/beta/secrets
    scope: beta
`,
		// No include: the leaf does not see the registry through its own tree,
		// but the loaded fleet does; the cross-tenant literal must still fail.
		"leaf.yaml": `schema: lxm/config/v2
name: acme-box
image: ubuntu:24.04
groups: [acme]
mounts:
  - {source: /srv/clients/beta/secrets/keys, path: /keys}
`,
	})
	var stdout, stderr bytes.Buffer
	code := run([]string{"plan", dir}, &stdout, &stderr, fake.New())
	if code != 3 {
		t.Fatalf("plan returned %d, want 3: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "declared for scope") || !strings.Contains(stderr.String(), "acme-box") {
		t.Errorf("fleet-wide scope error missing context: %s", stderr.String())
	}
}

func TestIssue60_AbsentInstanceIsNotBlockedByScope(t *testing.T) {
	dir := writeFleet(t, map[string]string{
		"_base.yaml": `schema: lxm/config/v2
base: true
volumes:
  beta-secrets:
    source: /srv/clients/beta/secrets
    scope: beta
`,
		"delete.yaml": `schema: lxm/config/v2
name: acme-box
status: absent
groups: [acme]
include: [_base.yaml]
mounts:
  - {volume: beta-secrets, path: /run/secrets}
`,
	})
	var stdout, stderr bytes.Buffer
	if code := run([]string{"plan", filepath.Join(dir, "delete.yaml")}, &stdout, &stderr, fake.New()); code != 0 {
		t.Fatalf("status: absent plan returned %d (scope must not block deletion): %s", code, stderr.String())
	}
}
