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

// writeRestartManifest writes a container manifest that sets one provider
// config key and returns its path.
func writeRestartManifest(t *testing.T, key, value string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "box.yaml")
	manifest := "schema: lxm/config/v2\nname: box1\ntype: container\nimage: local:ubuntu/24.04\nstate: running\nconfig:\n  " + key + ": " + value + "\n"
	if err := os.WriteFile(path, []byte(manifest), 0o644); err != nil {
		t.Fatalf("writing manifest: %v", err)
	}
	return path
}

// runningBox returns a fake driver with one running lxm-managed container whose
// live config matches the baseline image identity.
func runningBox(t *testing.T) *fake.FakeDriver {
	t.Helper()
	driver := fake.New()
	if err := driver.CreateInstance(t.Context(), provider.InstanceCreateRequest{
		Name: "box1",
		Type: provider.InstanceTypeContainer,
		Config: map[string]string{
			"image.os":            "ubuntu",
			"image.release":       "24.04",
			"user.lxm.image":      "local:ubuntu/24.04",
			"user.lxm.managed":    "true",
			"user.lxm.user":       "ubuntu",
			"volatile.base_image": "deadbeef",
		},
	}); err != nil {
		t.Fatalf("creating fake instance: %v", err)
	}
	driver.Instances["box1"].Status = "Running"
	driver.Instances["box1"].StatusCode = 103
	return driver
}

// TestRun_Plan_RestartRequiredConfigTextAndJSON asserts the #69 contract end to
// end through the CLI: a restart-required container config change schedules a
// restart, shows it in the text Transitions block, carries the warning, and
// exposes power_transition in the JSON plan.
func TestRun_Plan_RestartRequiredConfigTextAndJSON(t *testing.T) {
	driver := runningBox(t)
	manifest := writeRestartManifest(t, "raw.lxc", "lxc.cap.drop = sys_admin")

	var stdout, stderr bytes.Buffer
	if code := run([]string{"plan", manifest}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("plan exit %d, stderr: %s", code, stderr.String())
	}
	text := stdout.String()
	if !strings.Contains(text, "Transitions: 1 step(s)") || !strings.Contains(text, "restart box1") {
		t.Fatalf("expected a restart transition line in text plan, got:\n%s", text)
	}
	if !strings.Contains(stderr.String(), "raw.lxc") || !strings.Contains(stderr.String(), "requires a container restart") {
		t.Fatalf("expected restart warning naming raw.lxc, got:\n%s", stderr.String())
	}

	// JSON: plan.steps[0].power_transition = restart and warnings carry the key.
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"plan", manifest, "--format", "json"}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("json plan exit %d, stderr: %s", code, stderr.String())
	}
	var doc struct {
		Plan struct {
			Steps []struct {
				Container       string `json:"container"`
				Action          string `json:"action"`
				PowerTransition string `json:"power_transition"`
			} `json:"steps"`
		} `json:"plan"`
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil {
		t.Fatalf("decoding JSON plan: %v\n%s", err, stdout.String())
	}
	if len(doc.Plan.Steps) != 1 {
		t.Fatalf("expected 1 plan step, got %d", len(doc.Plan.Steps))
	}
	if doc.Plan.Steps[0].PowerTransition != "restart" {
		t.Fatalf("JSON power_transition = %q, want restart", doc.Plan.Steps[0].PowerTransition)
	}
	found := false
	for _, w := range doc.Warnings {
		if strings.Contains(w, "raw.lxc") && strings.Contains(w, "requires a container restart") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected JSON warning naming raw.lxc, got %v", doc.Warnings)
	}
}

// TestRun_Plan_HotAppliedConfigNoRestart pins the corrected premise: a
// raw.apparmor change is hot-applied and must not schedule a restart.
func TestRun_Plan_HotAppliedConfigNoRestart(t *testing.T) {
	driver := runningBox(t)
	manifest := writeRestartManifest(t, "raw.apparmor", "deny /tmp/blocked w,")

	var stdout, stderr bytes.Buffer
	if code := run([]string{"plan", manifest}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("plan exit %d, stderr: %s", code, stderr.String())
	}
	if strings.Contains(stdout.String(), "Transitions:") && strings.Contains(stdout.String(), "restart box1") {
		t.Fatalf("raw.apparmor is hot-applied and must not restart, got:\n%s", stdout.String())
	}
	if strings.Contains(stderr.String(), "requires a container restart") {
		t.Fatalf("raw.apparmor must not warn about a required restart, got:\n%s", stderr.String())
	}
}
