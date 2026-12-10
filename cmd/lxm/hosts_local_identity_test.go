package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/provider"
	"github.com/aiyor/lxm/internal/provider/fake"
)

// hostsLocalFleet declares `hosts: {lab: local}` plus an explicit route that
// forces member "lab" into the route-plane scope (issue #51).
func hostsLocalFleet(t *testing.T) string {
	t.Helper()
	return writeFleet(t, map[string]string{
		"_base.yaml": `schema: lxm/config/v2
base: true
hosts:
  lab: local
  node2: ssh://root@10.30.1.107
host_routes:
  members: [lab, node2]
  entries:
    - member: lab
      destination: 10.99.13.0/24
      via: 10.30.1.107
`,
		"box.yaml": `schema: lxm/config/v2
include:
  - _base.yaml
name: box
image: ubuntu:24.04
`,
	})
}

func boolPtr(b bool) *bool { return &b }

func clusteredFake(localMember string) *fake.FakeDriver {
	driver := fake.New()
	driver.Clustered = true
	driver.LocalMemberNameValue = localMember
	for _, name := range []string{"lab", "node2"} {
		driver.Members[name] = &provider.ClusterMember{
			ServerName: name,
			URL:        "https://10.30.1." + map[string]string{"lab": "149", "node2": "107"}[name] + ":8443",
			Status:     provider.ClusterMemberStatusOnline,
		}
	}
	return driver
}

// TestRun_Plan_HostsLocalRemoteEndpoint_Exit3 reproduces issue #51: lxm on a
// non-member host with a remote provider must not accept `lab: local`.
func TestRun_Plan_HostsLocalRemoteEndpoint_Exit3(t *testing.T) {
	dir := hostsLocalFleet(t)
	fakeMgr := &fakeHostRoutesManager{}
	withFakeHostRoutesManager(t, fakeMgr)

	driver := clusteredFake("lab")
	driver.LocalEndpointValue = boolPtr(false) // TLS/remote provider endpoint

	var stdout, stderr bytes.Buffer
	code := run([]string{"plan", dir}, &stdout, &stderr, driver)
	if code != 3 {
		t.Fatalf("plan returned %d, want 3 (CONFIG_ERROR). stderr: %s", code, stderr.String())
	}
	for _, want := range []string{
		`hosts: "lab" is declared local`,
		"remote provider endpoint",
		`declare lab: ssh://<address>`,
	} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("stderr missing %q:\n%s", want, stderr.String())
		}
	}
	if fakeMgr.planCalls != 0 {
		t.Errorf("no route observation may happen for an unverified local transport (plan calls %d)", fakeMgr.planCalls)
	}
}

// TestRun_Apply_HostsLocalWrongMachine_Exit3 proves apply refuses before any
// route mutation when the local machine is a different cluster member.
func TestRun_Apply_HostsLocalWrongMachine_Exit3(t *testing.T) {
	dir := hostsLocalFleet(t)
	fakeMgr := &fakeHostRoutesManager{}
	withFakeHostRoutesManager(t, fakeMgr)

	driver := clusteredFake("node2") // lxm runs on node2, not lab

	var stdout, stderr bytes.Buffer
	code := run([]string{"apply", dir}, &stdout, &stderr, driver)
	if code != 3 {
		t.Fatalf("apply returned %d, want 3 (CONFIG_ERROR). stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), `hosts: "lab" is declared local`) ||
		!strings.Contains(stderr.String(), `this machine is cluster member "node2"`) {
		t.Errorf("apply error lacks both identities:\n%s", stderr.String())
	}
	if fakeMgr.applyCalls != 0 {
		t.Errorf("apply must not execute route commands for an unverified local transport (apply calls %d)", fakeMgr.applyCalls)
	}
	if _, _, err := driver.GetInstance(t.Context(), "box"); err == nil {
		t.Errorf("apply must fail before creating the instance")
	}
}

// TestRun_Plan_HostsLocalMatchingMachine_Succeeds confirms the correct case
// still plans: lxm on member "lab" with `lab: local`.
func TestRun_Plan_HostsLocalMatchingMachine_Succeeds(t *testing.T) {
	dir := hostsLocalFleet(t)
	fakeMgr := &fakeHostRoutesManager{}
	withFakeHostRoutesManager(t, fakeMgr)

	driver := clusteredFake("lab")

	var stdout, stderr bytes.Buffer
	code := run([]string{"plan", dir}, &stdout, &stderr, driver)
	if code != 0 {
		t.Fatalf("plan returned %d, want 0. stderr: %s", code, stderr.String())
	}
	if fakeMgr.planCalls == 0 {
		t.Errorf("expected route observation for a verified local member")
	}
}

// TestPlanHostRoutes_OfflineLocalWarning keeps provider-less plans working but
// tells the operator the local identity could not be verified (#51). It calls
// the planner directly so the test is deterministic regardless of whether a
// local daemon happens to be reachable.
func TestPlanHostRoutes_OfflineLocalWarning(t *testing.T) {
	dir := hostsLocalFleet(t)
	loaded := loadFleetConfigs(t, dir)
	fakeMgr := &fakeHostRoutesManager{}
	withFakeHostRoutesManager(t, fakeMgr)

	_, _, warnings, _, _, err := planHostRoutes(context.Background(), nil, loaded)
	if err != nil {
		t.Fatalf("offline planHostRoutes: %v", err)
	}
	found := false
	for _, warning := range warnings {
		if strings.Contains(warning, "cannot be verified without a provider") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("offline plan must warn about the unverified local identity, got %v", warnings)
	}
}
