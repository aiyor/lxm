package ovs

import (
	"context"
	"strings"
	"testing"
)

// statusFixtureResponder answers the doctor command set for the local host and
// fails the ssh host, proving partial-fleet status handling.
func statusFixtureResponder(t *testing.T) func(string, []string) (string, string, error) {
	t.Helper()
	return statusFixtureResponderWithCaps(t, map[string]string{
		"ct_mark": "true", "ct_state": "true", "ct_zone": "true", "max_meter": "true",
	})
}

// statusFixtureResponderWithCaps serves the doctor command set with the given
// Datapath.capabilities map, so the conntrack verdict can be exercised against
// capability sets real datapaths report.
func statusFixtureResponderWithCaps(t *testing.T, capabilities map[string]string) func(string, []string) (string, string, error) {
	t.Helper()
	datapathJSON := ovsdbTableJSON(t, []string{"capabilities"}, [][]any{{ovsdbMapValue(t, capabilities)}})
	bridgeJSON := ovsdbTableJSON(t, []string{"name", "fail_mode", "datapath_id", "other_config"}, [][]any{
		{"ovslab0", "secure", "0000000000000001", ovsdbMapValue(t, map[string]string{"lxm-managed": "true"})},
		{"incusbr0", ovsdbStringSet(), ovsdbStringSet(), ovsdbMapValue(t, map[string]string{})},
		{"offbr0", ovsdbStringSet(), ovsdbStringSet(), ovsdbMapValue(t, map[string]string{"lxm-managed": "false"})},
		{"yesbr0", ovsdbStringSet(), ovsdbStringSet(), ovsdbMapValue(t, map[string]string{"lxm-managed": "yes"})},
		{"upperbr0", ovsdbStringSet(), ovsdbStringSet(), ovsdbMapValue(t, map[string]string{"lxm-managed": "TRUE"})},
		{"onebr0", ovsdbStringSet(), ovsdbStringSet(), ovsdbMapValue(t, map[string]string{"lxm-managed": "1"})},
	})
	return func(host string, argv []string) (string, string, error) {
		if host == "lab" {
			return "", "ssh: connect to host lab.example port 22: Connection refused", errTest
		}
		joined := joinArgv(argv)
		switch {
		case joined == "ovs-vsctl --version":
			return "ovs-vsctl (Open vSwitch) 3.7.1\nDB Schema 8.3.0\n", "", nil
		case joined == "ovs-dpctl show":
			return "system@ovs-system:\n\tlookups: hit:100 missed:0 lost:0\n\tflows: 4\n", "", nil
		case joined == "ovs-vsctl get Open_vSwitch . datapath_types":
			return "[netdev, system]\n", "", nil
		case joined == "ovs-vsctl --format=json --columns=capabilities list Datapath":
			return datapathJSON, "", nil
		case hasArgvSuffix(joined, "list Bridge"):
			return bridgeJSON, "", nil
		}
		return "", "", nil
	}
}

func TestStatusClassifiesBridgesAndCapabilities(t *testing.T) {
	t.Parallel()
	responder := statusFixtureResponder(t)
	var bridgeArgv string
	client := NewClientWithRunner(newTestRunner(func(host string, argv []string) (string, string, error) {
		if hasArgvSuffix(joinArgv(argv), "list Bridge") {
			bridgeArgv = joinArgv(argv)
		}
		return responder(host, argv)
	}), map[string]string{
		"lab": "ssh://lab.example",
	})
	status, err := client.Status(context.Background(), []string{"lab", ""})
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if len(status.Hosts) != 2 {
		t.Fatalf("hosts = %d, want 2", len(status.Hosts))
	}
	local := status.Hosts[0]
	if local.Host != "" || local.Target != LocalHost {
		t.Errorf("first host = %+v, want local host first (deterministic order)", local)
	}
	if !local.Available {
		t.Fatalf("local host unavailable: %s", local.Error)
	}
	if !strings.Contains(local.Version, "3.7.1") {
		t.Errorf("version = %q, want ovs-vsctl version line", local.Version)
	}
	if len(local.Datapaths) != 1 || local.Datapaths[0] != "system@ovs-system" {
		t.Errorf("datapaths = %v, want [system@ovs-system]", local.Datapaths)
	}
	if len(local.DatapathTypes) != 2 || local.DatapathTypes[0] != "netdev" {
		t.Errorf("datapath types = %v", local.DatapathTypes)
	}
	if !local.Conntrack {
		t.Errorf("conntrack = false, want true with ct_state capability: %v", local.DatapathCapabilities)
	}
	wantCaps := []string{"ct_mark", "ct_state", "ct_zone", "max_meter"}
	if strings.Join(local.DatapathCapabilities, ",") != strings.Join(wantCaps, ",") {
		t.Errorf("datapath capabilities = %v, want sorted %v", local.DatapathCapabilities, wantCaps)
	}
	for _, warning := range local.Warnings {
		if strings.Contains(warning, "Datapath") || strings.Contains(warning, "capabilities") {
			t.Errorf("stock host produced a capability warning: %v", local.Warnings)
		}
	}
	if len(local.Bridges) != 6 {
		t.Fatalf("bridges = %+v, want 6", local.Bridges)
	}
	byName := make(map[string]BridgeStatus, len(local.Bridges))
	for _, bridge := range local.Bridges {
		byName[bridge.Name] = bridge
	}
	if incus, ok := byName["incusbr0"]; !ok || incus.Ownership != OwnershipUnmanaged || incus.Note == "" {
		t.Errorf("incusbr0 = %+v, want unmanaged with the ownership-unknown note", byName["incusbr0"])
	}
	if owned, ok := byName["ovslab0"]; !ok || owned.Ownership != OwnershipLxm || owned.FailMode != "secure" {
		t.Errorf("ovslab0 = %+v, want lxm-managed fail-mode secure", byName["ovslab0"])
	}
	// Only the exact marker value true means lxm-owned; ambiguous values must
	// not be treated as ownership (the predicate is consciously strict).
	for _, name := range []string{"offbr0", "yesbr0", "upperbr0", "onebr0"} {
		if bridge, ok := byName[name]; !ok || bridge.Ownership != OwnershipUnmanaged {
			t.Errorf("%s = %+v, want unmanaged (marker is not exactly \"true\")", name, byName[name])
		}
	}
	// The status read requests the schema column spelling, matching the row-key
	// convention (OVS accepts either; this pins the project convention).
	if !strings.Contains(bridgeArgv, "other_config") || strings.Contains(bridgeArgv, "other-config") {
		t.Errorf("status Bridge read command = %q, want the schema spelling other_config", bridgeArgv)
	}

	remote := status.Hosts[1]
	if remote.Host != "lab" || remote.Available {
		t.Errorf("remote host = %+v, want unavailable lab", remote)
	}
	if remote.Error == "" || !strings.Contains(remote.Error, "Connection refused") {
		t.Errorf("remote error = %q, want runner error", remote.Error)
	}
}

func TestStatusWithoutManifestUsesLocalHost(t *testing.T) {
	t.Parallel()
	runner := newTestRunner(func(_ string, _ []string) (string, string, error) {
		return "", "exec: \"ovs-vsctl\": executable file not found in $PATH", errTest
	})
	client := NewClientWithRunner(runner, nil)
	status, err := client.Status(context.Background(), nil)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if len(status.Hosts) != 1 || status.Hosts[0].Host != "" {
		t.Fatalf("hosts = %+v, want one local host", status.Hosts)
	}
	if status.Hosts[0].Available {
		t.Fatal("host reported available without ovs-vsctl")
	}
	if status.Hosts[0].Error == "" {
		t.Error("unavailable host has no error text")
	}
	if !strings.Contains(status.Hosts[0].Error, "ovs-vsctl") {
		t.Errorf("error = %q, want the failing command named", status.Hosts[0].Error)
	}
}

// TestStatusConntrackFromDatapathCapabilities is the regression test for issue
// #41: the conntrack verdict must come from Datapath.capabilities (ct_state),
// not from the non-existent Open_vSwitch.datapath_capabilities column.
func TestStatusConntrackFromDatapathCapabilities(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		capabilities map[string]string
		want         bool
	}{
		{name: "ct_state true", capabilities: map[string]string{"ct_state": "true", "max_meter": "true"}, want: true},
		{name: "ct_state with extra keys", capabilities: map[string]string{"ct_state": "true", "ct_zone": "true", "recirc": "true"}, want: true},
		{name: "ct_state false", capabilities: map[string]string{"ct_state": "false", "max_meter": "true"}, want: false},
		{name: "no ct_state", capabilities: map[string]string{"max_meter": "true", "recirc": "true"}, want: false},
		{name: "no capabilities", capabilities: map[string]string{}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := NewClientWithRunner(newTestRunner(statusFixtureResponderWithCaps(t, tc.capabilities)), nil)
			status, err := client.Status(context.Background(), nil)
			if err != nil {
				t.Fatalf("Status: %v", err)
			}
			if len(status.Hosts) != 1 {
				t.Fatalf("hosts = %d, want 1", len(status.Hosts))
			}
			host := status.Hosts[0]
			if !host.Available {
				t.Fatalf("host unavailable: %s", host.Error)
			}
			if host.Conntrack != tc.want {
				t.Errorf("conntrack = %v, want %v (capabilities %v)", host.Conntrack, tc.want, tc.capabilities)
			}
		})
	}
}
