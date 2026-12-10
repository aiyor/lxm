package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/ovs"
	"github.com/aiyor/lxm/internal/plan"
	"github.com/aiyor/lxm/internal/provider"
	"github.com/aiyor/lxm/internal/provider/fake"
)

// fakeOvsManager records plan/apply calls for the command-layer integration
// tests. It implements ovsManager.
type fakeOvsManager struct {
	cfg       *config.OvsConfig
	steps     []plan.OVSStep
	results   []ovs.Result
	planErr   error
	applyErr  error
	planned   int
	appliedTo []plan.OVSStep
}

func (f *fakeOvsManager) Plan(ctx context.Context) ([]plan.OVSStep, error) {
	f.planned++
	return f.steps, f.planErr
}

func (f *fakeOvsManager) Apply(ctx context.Context, steps []plan.OVSStep) ([]ovs.Result, error) {
	f.appliedTo = steps
	return f.results, f.applyErr
}

// withFakeOvsManager overrides the package factory for one test and restores
// it on cleanup.
func withFakeOvsManager(t *testing.T, fakeMgr *fakeOvsManager) {
	t.Helper()
	prev := newOvsManager
	newOvsManager = func(cfg *config.OvsConfig) ovsManager {
		fakeMgr.cfg = cfg
		return fakeMgr
	}
	t.Cleanup(func() { newOvsManager = prev })
}

// ovsFleet is a minimal fleet whose base manifest declares raw-OVS state.
func ovsFleet(t *testing.T) string {
	t.Helper()
	return writeFleet(t, map[string]string{
		"_base.yaml": `schema: lxm/config/v2
base: true
ovs:
  hosts:
    lab: ssh://root@10.30.1.10
  bridges:
    - name: ovslab0
      member: lab
      fail_mode: secure
      flows:
        - id: deny-icmp
          priority: 100
          match: { icmp: true }
          actions: [ drop ]
`,
		"box.yaml": `schema: lxm/config/v2
name: ovsbox
image: ubuntu:24.04
include:
  - _base.yaml
networks:
  - {name: eth0, ipv4: 10.30.30.10, parent: ovslab0}
`,
	})
}

// TestRun_Plan_OvsSteps proves lxm plan surfaces raw-OVS reconciliation steps
// (issue #26, OVS-SPEC §5) and serialises them in the JSON envelope.
func TestRun_Plan_OvsSteps(t *testing.T) {
	dir := ovsFleet(t)
	fakeMgr := &fakeOvsManager{
		steps: []plan.OVSStep{
			{Kind: "create_bridge", Bridge: "ovslab0", Host: "lab", Changed: true, Summary: "fail_mode=secure",
				Warnings: []string{"bridge ovslab0 exists and is not marked lxm-managed; it may be owned by Incus"}},
			{Kind: "reconcile_flows", Bridge: "ovslab0", Host: "lab", Changed: true, Summary: "add=1 orphaned=0 foreign=0"},
		},
	}
	withFakeOvsManager(t, fakeMgr)
	driver := fake.New()

	var stdout, stderr bytes.Buffer
	code := run([]string{"plan", dir}, &stdout, &stderr, driver)
	if code != 0 {
		t.Fatalf("plan returned %d, want 0. Stderr: %s", code, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{"OVS: 2 change(s), 2 step(s)", "create_bridge ovslab0", "reconcile_flows ovslab0", "not marked lxm-managed"} {
		if !strings.Contains(out, want) {
			t.Errorf("plan output missing %q:\n%s", want, out)
		}
	}
	if fakeMgr.planned != 1 {
		t.Errorf("expected one OVS plan call, got %d", fakeMgr.planned)
	}
	// Raw-OVS step warnings are rendered inline under their step (once), not
	// repeated in the aggregate Warning: block (issue #47 nearby defect N8).
	if strings.Contains(stderr.String(), "not marked lxm-managed") {
		t.Errorf("raw-OVS step warning should not be repeated on stderr, got: %s", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = run([]string{"plan", dir, "--format", "json"}, &stdout, &stderr, driver)
	if code != 0 {
		t.Fatalf("plan --format json returned %d, want 0. Stderr: %s", code, stderr.String())
	}
	var env struct {
		Plan struct {
			OVSSteps []struct {
				Kind   string `json:"kind"`
				Bridge string `json:"bridge"`
			} `json:"ovs_steps"`
		} `json:"plan"`
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("decoding envelope: %v\n%s", err, stdout.String())
	}
	if len(env.Plan.OVSSteps) != 2 || env.Plan.OVSSteps[0].Bridge != "ovslab0" {
		t.Errorf("unexpected ovs_steps in envelope: %+v", env.Plan.OVSSteps)
	}
	if len(env.Warnings) == 0 {
		t.Errorf("expected raw-OVS warnings in the envelope, got none")
	}
}

// TestRun_Apply_OvsSteps proves lxm apply executes raw-OVS steps through the
// manager and reports them in text and JSON.
func TestRun_Apply_OvsSteps(t *testing.T) {
	dir := ovsFleet(t)
	fakeMgr := &fakeOvsManager{
		steps: []plan.OVSStep{{Kind: "create_bridge", Bridge: "ovslab0", Host: "lab", Changed: true}},
		results: []ovs.Result{
			{Kind: "create_bridge", Bridge: "ovslab0", Host: "lab", Changed: true},
			{Kind: "reconcile_flows", Bridge: "ovslab0", Host: "lab", Changed: true},
		},
	}
	withFakeOvsManager(t, fakeMgr)
	driver := fake.New()
	driver.ExecInstanceFunc = func(name string, cmd []string, uid uint32, env map[string]string) (provider.ExecResult, error) {
		// Keep the readiness gates happy (network wait polls hostname -I).
		return provider.ExecResult{ExitCode: 0, Stdout: "10.30.30.10"}, nil
	}

	var stdout, stderr bytes.Buffer
	code := run([]string{"apply", dir}, &stdout, &stderr, driver)
	if code != 0 {
		t.Fatalf("apply returned %d, want 0. Stderr: %s", code, stderr.String())
	}
	if len(fakeMgr.appliedTo) != 1 {
		t.Fatalf("expected the OVS steps to be applied, got %+v", fakeMgr.appliedTo)
	}
	if !strings.Contains(stdout.String(), "raw-OVS step(s)") {
		t.Errorf("expected the raw-OVS apply summary:\n%s", stdout.String())
	}
	if _, _, err := driver.GetInstance(t.Context(), "ovsbox"); err != nil {
		t.Errorf("instance should still have been created: %v", err)
	}
}

// TestRun_OvsPlan_HostOverrides covers PR-review finding F2: `lxm ovs plan`
// accepts --hosts NAME=TARGET as an override of the manifest's ovs.hosts,
// matching `lxm ovs status` semantics.
func TestRun_OvsPlan_HostOverrides(t *testing.T) {
	dir := ovsFleet(t)
	fakeMgr := &fakeOvsManager{steps: []plan.OVSStep{{Kind: "create_bridge", Bridge: "ovslab0", Host: "lab", Changed: true}}}
	withFakeOvsManager(t, fakeMgr)

	var stdout, stderr bytes.Buffer
	code := run([]string{"ovs", "plan", dir, "--hosts", "lab=ssh://root@10.9.9.9"}, &stdout, &stderr, nil)
	if code != 0 {
		t.Fatalf("ovs plan returned %d, want 0. Stderr: %s", code, stderr.String())
	}
	if fakeMgr.cfg == nil {
		t.Fatal("manager did not receive the OVS config")
	}
	if got := fakeMgr.cfg.Hosts["lab"]; got != "ssh://root@10.9.9.9" {
		t.Errorf("host override not applied: lab=%q", got)
	}

	// Malformed --hosts is a usage error (exit 2) and must not reach the manager.
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"ovs", "plan", dir, "--hosts", "lab"}, &stdout, &stderr, nil)
	if code != 2 {
		t.Fatalf("malformed --hosts returned %d, want 2. Stderr: %s", code, stderr.String())
	}
}

// TestRun_Plan_OvsOwnershipConflict proves the plan refuses the dual-owner
// state: the same bridge declared by ovs.bridges[] and an Incus vswitch with
// driver: openvswitch (issue #26, exit 3).
func TestRun_Plan_OvsOwnershipConflict(t *testing.T) {
	dir := writeFleet(t, map[string]string{
		"_base.yaml": `schema: lxm/config/v2
base: true
vswitches:
  - name: ovslab0
    type: bridge
    driver: openvswitch
    ipv4: 10.30.30.1/24
ovs:
  bridges:
    - name: ovslab0
`,
		"box.yaml": `schema: lxm/config/v2
name: conflictbox
image: ubuntu:24.04
include:
  - _base.yaml
`,
	})
	driver := fake.New()
	var stdout, stderr bytes.Buffer
	code := run([]string{"plan", dir}, &stdout, &stderr, driver)
	if code != 3 {
		t.Fatalf("expected exit 3 for the ownership conflict, got %d. Stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "exactly one owner") {
		t.Errorf("expected the ownership-invariant message, got: %s", stderr.String())
	}
}

// fakeOvsStatus implements ovsStatusProbe for the doctor test.
type fakeOvsStatus struct {
	status *ovs.Status
	err    error
}

func (f *fakeOvsStatus) Status(ctx context.Context) (*ovs.Status, error) { return f.status, f.err }

// TestRun_Doctor_OvsStatus proves lxm doctor reports raw-OVS host capability
// and ownership when the manifest directory declares ovs: state.
func TestRun_Doctor_OvsStatus(t *testing.T) {
	dir := ovsFleet(t)
	prev := newOvsStatusProbe
	newOvsStatusProbe = func(cfg *config.OvsConfig) ovsStatusProbe {
		return &fakeOvsStatus{status: &ovs.Status{Hosts: []ovs.HostStatus{{
			Host:      "lab",
			Available: true,
			Version:   "ovs-vsctl (Open vSwitch) 3.7.1",
			Conntrack: true,
			Bridges: []ovs.BridgeStatus{
				{Name: "ovslab0", Ownership: ovs.OwnershipLxm},
			},
		}}}}
	}
	t.Cleanup(func() { newOvsStatusProbe = prev })

	driver := fake.New()
	var stdout, stderr bytes.Buffer
	code := run([]string{"doctor", dir}, &stdout, &stderr, driver)
	if code != 0 {
		t.Fatalf("doctor returned %d, want 0. Stderr: %s", code, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{"raw OVS host lab", "lxm-managed bridge(s)"} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor output missing %q:\n%s", want, out)
		}
	}
}

// TestRun_Doctor_OvsConntrackUnknown proves an undecidable conntrack capability
// is reported as unknown (with the probe's reason) instead of asserting that
// ct_state flows will not enforce (issue #41 review).
func TestRun_Doctor_OvsConntrackUnknown(t *testing.T) {
	dir := ovsFleet(t)
	prev := newOvsStatusProbe
	newOvsStatusProbe = func(cfg *config.OvsConfig) ovsStatusProbe {
		return &fakeOvsStatus{status: &ovs.Status{Hosts: []ovs.HostStatus{
			{
				Host:      "lab",
				Available: true,
				Version:   "ovs-vsctl (Open vSwitch) 3.7.1",
				Conntrack: false,
				Warnings:  []string{"no datapath present; conntrack support is unknown"},
			},
			{Host: "node2", Available: true, Version: "ovs-vsctl (Open vSwitch) 2.13.0", Conntrack: true},
		}}}
	}
	t.Cleanup(func() { newOvsStatusProbe = prev })

	driver := fake.New()
	var stdout, stderr bytes.Buffer
	code := run([]string{"doctor", dir}, &stdout, &stderr, driver)
	if code != 0 {
		t.Fatalf("doctor returned %d, want 0. Stderr: %s", code, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "datapath conntrack unknown") {
		t.Errorf("doctor output must report the capability as unknown:\n%s", out)
	}
	if strings.Contains(out, "ct_state flows will not enforce") {
		t.Errorf("doctor must not claim enforcement is impossible when the probe is undecided:\n%s", out)
	}
	if !strings.Contains(out, "no datapath present") {
		t.Errorf("doctor output must carry the probe reason:\n%s", out)
	}
	if !strings.Contains(out, "datapath conntrack available") {
		t.Errorf("a host with a decided capability must still be reported:\n%s", out)
	}
}
