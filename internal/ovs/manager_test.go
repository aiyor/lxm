package ovs

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/config"
)

// emptyHostResponder answers every OVSDB table read with an empty table, so
// plan/apply can be exercised end to end without a datapath.
func emptyHostResponder(_ string, argv []string) (string, string, error) {
	if containsArg(argv, "list") || strings.HasSuffix(joinArgv(argv), "list Bridge") {
		return `{"data":[],"headings":[]}`, "", nil
	}
	return "", "", nil
}

func TestManagerPlanAndApplyAgainstEmptyHost(t *testing.T) {
	t.Parallel()
	cfg := &config.OvsConfig{
		CookiePrefix: testPrefix,
		Bridges:      []config.OvsBridge{{Name: "ovslab0"}},
	}
	runner := newTestRunner(emptyHostResponder)
	manager := NewManagerWithClient(cfg, NewClientWithRunner(runner, nil))

	steps, err := manager.Plan(context.Background())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(steps) != 1 || steps[0].Kind != "create_bridge" || !steps[0].Changed {
		t.Fatalf("steps = %+v, want one changed create_bridge", steps)
	}

	results, err := manager.Apply(context.Background(), steps)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(results) != 1 || !results[0].Changed {
		t.Fatalf("results = %+v, want one changed result", results)
	}
	if want := "ovs-vsctl add-br ovslab0 -- set Bridge ovslab0 other-config:lxm-managed=true"; len(results[0].Commands) != 1 || results[0].Commands[0] != want {
		t.Errorf("commands = %v, want [%s]", results[0].Commands, want)
	}
}

func TestManagerPlanWithoutConfig(t *testing.T) {
	t.Parallel()
	manager := NewManager(nil)
	steps, err := manager.Plan(context.Background())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(steps) != 0 {
		t.Errorf("steps = %+v, want none", steps)
	}
	results, err := manager.Apply(context.Background(), nil)
	if err != nil || len(results) != 0 {
		t.Errorf("Apply(nil) = (%v, %v), want empty and nil", results, err)
	}
}

func TestManagerStatusWithoutManifestProbesLocalHost(t *testing.T) {
	t.Parallel()
	runner := newTestRunner(func(_ string, _ []string) (string, string, error) {
		return "", "ovs-vsctl not installed", errTest
	})
	manager := NewManager(&config.OvsConfig{})
	status, err := manager.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if len(status.Hosts) != 1 {
		t.Fatalf("hosts = %d, want 1", len(status.Hosts))
	}
	if status.Hosts[0].Available {
		t.Error("local host reported available without OVS")
	}
	_ = runner
}

// TestManagerStatusUsesDeclaredHosts proves status probes ovs.hosts keys even
// when no bridge references them.
func TestManagerStatusUsesDeclaredHosts(t *testing.T) {
	t.Parallel()
	cfg := &config.OvsConfig{Hosts: map[string]string{"lab": "ssh://lab.example", "node2": "local"}}
	runner := newTestRunner(func(_ string, _ []string) (string, string, error) {
		return "", "unavailable", errTest
	})
	manager := NewManagerWithClient(cfg, NewClientWithRunner(runner, cfg.Hosts))
	status, err := manager.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if len(status.Hosts) != 2 || status.Hosts[0].Host != "lab" || status.Hosts[1].Host != "node2" {
		t.Fatalf("hosts = %+v, want [lab, node2]", status.Hosts)
	}
}

// TestManagerPlanSurfacesImmutableDrift proves the manager surfaces declaration
// errors as *ConfigError (exit 3) from a real live-state fetch.
func TestManagerPlanSurfacesImmutableDrift(t *testing.T) {
	t.Parallel()
	prefix := testPrefixValue(t)
	fixture := stateFixture(t, prefix)
	runner := newTestRunner(stateFixtureResponder(t, fixture))
	cfg := &config.OvsConfig{
		CookiePrefix: testPrefix,
		Hosts:        map[string]string{"lab": "local"},
		Bridges:      []config.OvsBridge{{Name: "ovslab0", Member: "lab", FailMode: "standalone"}},
	}
	manager := NewManagerWithClient(cfg, NewClientWithRunner(runner, cfg.Hosts))
	if _, err := manager.Plan(context.Background()); err == nil {
		t.Fatal("Plan succeeded despite fail_mode drift")
	} else {
		var configErr *ConfigError
		if !errors.As(err, &configErr) {
			t.Fatalf("error type = %T, want *ConfigError: %v", err, err)
		}
		if !strings.Contains(err.Error(), "fail_mode is immutable") {
			t.Errorf("error = %v, want fail_mode immutability", err)
		}
	}
}

// TestOwnershipInvariantRejectsDualOwnedBridge proves the Incus-managed XOR
// lxm-managed invariant is enforced by config.CollectOvs (OVS-SPEC §2): the
// manager is only ever handed a union that has passed this check.
func TestOwnershipInvariantRejectsDualOwnedBridge(t *testing.T) {
	t.Parallel()
	incusManaged := &config.Config{
		ConfigFile: "incus.yaml",
		VSwitches:  []config.VSwitchConfig{{Name: "ovslab0", Type: "bridge", Driver: "openvswitch"}},
	}
	lxmManaged := &config.Config{
		ConfigFile: "lxm.yaml",
		Ovs:        &config.OvsConfig{Bridges: []config.OvsBridge{{Name: "ovslab0"}}},
	}
	_, err := config.CollectOvs([]*config.Config{incusManaged, lxmManaged})
	if err == nil {
		t.Fatal("CollectOvs accepted a bridge declared by both providers")
	}
	if !strings.Contains(err.Error(), "exactly one owner") {
		t.Errorf("error = %v, want ownership-invariant message", err)
	}

	// A pure lxm-owned fleet unions cleanly and feeds the manager.
	unioned, err := config.CollectOvs([]*config.Config{lxmManaged})
	if err != nil {
		t.Fatalf("CollectOvs: %v", err)
	}
	if unioned == nil || len(unioned.Bridges) != 1 {
		t.Fatalf("unioned = %+v, want one bridge", unioned)
	}
	runner := newTestRunner(emptyHostResponder)
	manager := NewManagerWithClient(unioned, NewClientWithRunner(runner, unioned.Hosts))
	steps, err := manager.Plan(context.Background())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(steps) == 0 || steps[0].Kind != "create_bridge" {
		t.Errorf("steps = %+v, want create_bridge", steps)
	}
}
