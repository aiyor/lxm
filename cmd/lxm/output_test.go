package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/apply"
	"github.com/aiyor/lxm/internal/output"
	"github.com/aiyor/lxm/internal/plan"
	"github.com/aiyor/lxm/internal/provider"
	"github.com/aiyor/lxm/internal/provider/fake"
)

// ----------------------------------------------------------------------------
// Plan summary line (issue #47 D2)
// ----------------------------------------------------------------------------

func TestFormatPlanSummaryLine(t *testing.T) {
	cases := []struct {
		name      string
		summary   plan.PlanSummary
		manifests int
		want      string
	}{
		{
			name:      "network-only update is counted",
			summary:   plan.PlanSummary{Update: 3, Noop: 2},
			manifests: 2,
			want:      "Plan: 0 to create, 3 to update, 0 to recreate, 0 to delete, 2 noop across 2 manifest(s)",
		},
		{
			name:      "start is shown when pending",
			summary:   plan.PlanSummary{Start: 1},
			manifests: 1,
			want:      "Plan: 0 to create, 0 to update, 0 to recreate, 0 to delete, 1 to start, 0 noop across 1 manifest(s)",
		},
		{
			name:      "stop is shown when pending",
			summary:   plan.PlanSummary{Stop: 2, Delete: 1},
			manifests: 3,
			want:      "Plan: 0 to create, 0 to update, 0 to recreate, 1 to delete, 2 to stop, 0 noop across 3 manifest(s)",
		},
		{
			name:      "zero start/stop keeps the legacy line",
			summary:   plan.PlanSummary{Noop: 2},
			manifests: 2,
			want:      "Plan: 0 to create, 0 to update, 0 to recreate, 0 to delete, 2 noop across 2 manifest(s)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := formatPlanSummaryLine(tc.summary, tc.manifests); got != tc.want {
				t.Errorf("formatPlanSummaryLine() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFormatApplySummaryLine(t *testing.T) {
	report := &apply.ApplyReport{
		Results: []apply.ContainerResult{
			{Container: "box-a", Changed: true},
			{Container: "box-b", Changed: false},
		},
	}
	line := formatApplySummaryLine(report, 0, false)
	if !strings.Contains(line, "Applied 1 change(s) across 2 instance(s); 1 unchanged") {
		t.Errorf("apply line = %q", line)
	}
	if strings.Contains(line, "container") {
		t.Errorf("apply line must not call instances containers: %q", line)
	}

	dry := formatApplySummaryLine(report, 2, true)
	if !strings.HasPrefix(dry, "Dry-run:") {
		t.Errorf("dry-run line must be prefixed: %q", dry)
	}
	if strings.Contains(dry, "Applied") {
		t.Errorf("dry-run line must not claim anything was applied: %q", dry)
	}
	if !strings.Contains(dry, "2 network step(s)") {
		t.Errorf("dry-run line should count network steps: %q", dry)
	}

	// R2-P2-5: a dry run has no route_results, so the pending changed route
	// steps must be folded into the change count from the plan (total steps,
	// changed steps), keeping the step-count suffix.
	routeDry := formatApplySummaryLine(nil, 0, true, 3, 2)
	for _, want := range []string{"Dry-run: 2 change(s)", "; 3 host-route step(s)"} {
		if !strings.Contains(routeDry, want) {
			t.Errorf("route dry-run line %q missing %q", routeDry, want)
		}
	}
	// A real apply counts route results exactly once (no double counting).
	realReport := &apply.ApplyReport{RouteResults: []apply.RouteResult{
		{Kind: "create_route", Member: "lab", Destination: "10.99.13.0/24", Changed: true, OK: true},
	}}
	realLine := formatApplySummaryLine(realReport, 0, false, 3, 2)
	if !strings.Contains(realLine, "Applied 1 change(s)") {
		t.Errorf("real apply must count route results once: %q", realLine)
	}
}

// ----------------------------------------------------------------------------
// CLI-level tests
// ----------------------------------------------------------------------------

func writeSummaryManifest(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
	return path
}

func TestRun_Plan_SummaryIncludesNetworkSteps(t *testing.T) {
	driver := fake.New()
	driver.Extensions["network_acl"] = true

	dir := t.TempDir()
	writeSummaryManifest(t, dir, "dev.yaml", `schema: lxm/config/v2
name: dev-box
image: ubuntu:22.04
status: present
vswitches:
  - name: vmbr0
    ipv4: 10.30.0.1/24
`)

	var stdout, stderr bytes.Buffer
	if code := run([]string{"plan", dir}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("plan returned %d: %s", code, stderr.String())
	}
	out := stdout.String()
	// 1 instance create + 1 vswitch create must both be counted.
	if !strings.Contains(out, "Plan: 2 to create, 0 to update, 0 to recreate, 0 to delete, 0 noop across 1 manifest(s)") {
		t.Errorf("plan headline does not fold network steps:\n%s", out)
	}
	if !strings.Contains(out, "Network: 1 step(s)") {
		t.Errorf("plan output missing network section:\n%s", out)
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"plan", dir, "--format", "json"}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("plan --format json returned %d: %s", code, stderr.String())
	}
	var env output.Envelope
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	if env.Plan.Summary["create"] != 2 {
		t.Errorf("envelope summary.create = %d, want 2 (instance + network create)", env.Plan.Summary["create"])
	}
	details, ok := env.Plan.SummaryDetails.(map[string]any)
	if !ok {
		t.Fatalf("summary_details missing or wrong type: %T", env.Plan.SummaryDetails)
	}
	network, ok := details["network"].(map[string]any)
	if !ok || network["create"].(float64) != 1 {
		t.Errorf("summary_details.network = %v", details["network"])
	}
}

func TestRun_Plan_NoSummaryDetailsWithoutNetwork(t *testing.T) {
	driver := fake.New()
	dir := t.TempDir()
	writeSummaryManifest(t, dir, "dev.yaml", "name: dev-box\nimage: ubuntu:22.04\nstatus: present\n")

	var stdout, stderr bytes.Buffer
	if code := run([]string{"plan", dir, "--format", "json"}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("plan returned %d: %s", code, stderr.String())
	}
	if strings.Contains(stdout.String(), "summary_details") {
		t.Errorf("network-free plan must not emit summary_details:\n%s", stdout.String())
	}
}

func TestRun_Apply_TextSummaryCountsChangesAndDryRun(t *testing.T) {
	driver := fake.New()
	dir := t.TempDir()
	writeSummaryManifest(t, dir, "dev.yaml", "name: dev-box\nimage: ubuntu:22.04\nstatus: present\n")

	var stdout, stderr bytes.Buffer
	if code := run([]string{"apply", dir}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("apply returned %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Applied 1 change(s) across 1 instance(s); 0 unchanged") {
		t.Errorf("first apply line = %q", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"apply", dir}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("second apply returned %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Applied 0 change(s) across 1 instance(s); 1 unchanged") {
		t.Errorf("idempotent apply line = %q", stdout.String())
	}

	// Dry run of a not-yet-created fleet must never claim to have applied.
	freshDir := t.TempDir()
	writeSummaryManifest(t, freshDir, "dev2.yaml", "name: dev-box-2\nimage: ubuntu:22.04\nstatus: present\n")
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"apply", freshDir, "--dry-run"}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("dry-run apply returned %d: %s", code, stderr.String())
	}
	if strings.Contains(stdout.String(), "Applied") {
		t.Errorf("dry-run output claims changes were applied: %q", stdout.String())
	}
	if !strings.Contains(stdout.String(), "Dry-run:") {
		t.Errorf("dry-run output missing Dry-run prefix: %q", stdout.String())
	}
}

func TestRun_Plan_QuietWarnings(t *testing.T) {
	driver := fake.New()
	driver.Extensions["network_acl"] = true
	driver.NetworkACLs["lxm-ghost"] = &provider.NetworkACL{
		Name:   "lxm-ghost",
		Config: map[string]string{"user.lxm.managed": "true"},
	}
	driver.Networks["ghostbr"] = &provider.Network{
		Name:   "ghostbr",
		Config: map[string]string{"user.lxm.managed": "true"},
	}

	dir := t.TempDir()
	writeSummaryManifest(t, dir, "dev.yaml", "name: dev-box\nimage: ubuntu:22.04\nstatus: present\n")

	var stdout, stderr bytes.Buffer
	if code := run([]string{"plan", dir}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("plan returned %d: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "Warning:") || !strings.Contains(stderr.String(), "no longer declared") {
		t.Fatalf("expected unmanage warnings, got: %s", stderr.String())
	}
	if !strings.Contains(stderr.String(), "lxm vswitch gc") || !strings.Contains(stderr.String(), "--quiet-warnings") {
		t.Errorf("unmanage warning does not name its remedies: %s", stderr.String())
	}

	// Repeated runs must emit warnings in a stable order.
	first := stderr.String()
	stderr.Reset()
	stdout.Reset()
	if code := run([]string{"plan", dir}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("second plan returned %d: %s", code, stderr.String())
	}
	if stderr.String() != first {
		t.Errorf("warning order is not deterministic:\nfirst:\n%s\nsecond:\n%s", first, stderr.String())
	}

	// --quiet-warnings suppresses text output only.
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"plan", dir, "--quiet-warnings"}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("plan --quiet-warnings returned %d: %s", code, stderr.String())
	}
	if strings.Contains(stderr.String(), "Warning:") {
		t.Errorf("--quiet-warnings did not suppress text warnings: %s", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"plan", dir, "--quiet-warnings", "--format", "json"}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("plan json returned %d: %s", code, stderr.String())
	}
	var env output.Envelope
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	found := false
	for _, warning := range env.Warnings {
		if strings.Contains(warning, "no longer declared") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("--quiet-warnings must not remove warnings from the JSON envelope: %v", env.Warnings)
	}
}

func TestRun_Plan_ConflictingTargets_Exit3(t *testing.T) {
	driver := fake.New()
	dir := t.TempDir()
	writeSummaryManifest(t, dir, "a.yaml", "name: box-a\nimage: ubuntu:22.04\ntarget: node1\n")
	writeSummaryManifest(t, dir, "b.yaml", "name: box-b\nimage: ubuntu:22.04\ntarget: node2\n")

	var stdout, stderr bytes.Buffer
	code := run([]string{"plan", dir}, &stdout, &stderr, driver)
	if code != 3 {
		t.Fatalf("plan with conflicting targets returned %d, want 3 (CONFIG_ERROR): %s", code, stderr.String())
	}
	msg := stderr.String()
	for _, want := range []string{"conflicting cluster target nodes", "one lxm invocation resolves a single target", "one directory per target", "--target"} {
		if !strings.Contains(msg, want) {
			t.Errorf("conflict message missing %q: %s", want, msg)
		}
	}
	if strings.Contains(msg, "specify --target or target individually") {
		t.Errorf("conflict message still suggests the old remedy: %s", msg)
	}
}

func TestRun_ListJSON_InstanceType(t *testing.T) {
	driver := fake.New()
	_ = driver.CreateInstance(t.Context(), provider.InstanceCreateRequest{
		Name: "vm-box", Type: provider.InstanceTypeVirtualMachine,
	})
	_ = driver.CreateInstance(t.Context(), provider.InstanceCreateRequest{
		Name: "ct-box", Type: provider.InstanceTypeContainer,
	})

	var stdout, stderr bytes.Buffer
	if code := run([]string{"list", "--format", "json"}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("list returned %d: %s", code, stderr.String())
	}
	var env output.Envelope
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	types := map[string]string{}
	for _, result := range env.Results {
		types[result.Container] = result.Type
	}
	if types["vm-box"] != "virtual-machine" {
		t.Errorf("vm-box type = %q, want virtual-machine", types["vm-box"])
	}
	if types["ct-box"] != "container" {
		t.Errorf("ct-box type = %q, want container", types["ct-box"])
	}
}

func TestRun_Status_InstanceHeader(t *testing.T) {
	driver := fake.New()
	_ = driver.CreateInstance(t.Context(), provider.InstanceCreateRequest{
		Name: "vm-box", Type: provider.InstanceTypeVirtualMachine,
	})

	var stdout, stderr bytes.Buffer
	if code := run([]string{"status", "vm-box"}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("status returned %d: %s", code, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "Instance:") || !strings.Contains(out, "Type:") {
		t.Errorf("status header does not identify the instance type:\n%s", out)
	}
	if strings.Contains(out, "Container:") {
		t.Errorf("status still calls a virtual machine a container:\n%s", out)
	}
}
