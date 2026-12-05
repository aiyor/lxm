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
	bridgeJSON := ovsdbTableJSON(t, []string{"name", "fail_mode", "datapath_id", "other_config"}, [][]any{
		{"ovslab0", "secure", "0000000000000001", ovsdbMapValue(t, map[string]string{"lxm-managed": "true"})},
		{"incusbr0", ovsdbStringSet(), ovsdbStringSet(), ovsdbMapValue(t, map[string]string{})},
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
		case joined == "ovs-vsctl get Open_vSwitch . datapath_capabilities":
			return "[max_meter, ct_state, ct_zone, ct_mark]\n", "", nil
		case hasArgvSuffix(joined, "list Bridge"):
			return bridgeJSON, "", nil
		}
		return "", "", nil
	}
}

func TestStatusClassifiesBridgesAndCapabilities(t *testing.T) {
	t.Parallel()
	client := NewClientWithRunner(newTestRunner(statusFixtureResponder(t)), map[string]string{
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
		t.Errorf("conntrack = false, want true with ct_state/ct_zone capabilities: %v", local.DatapathCapabilities)
	}
	if len(local.Bridges) != 2 {
		t.Fatalf("bridges = %+v, want 2", local.Bridges)
	}
	if local.Bridges[0].Name != "incusbr0" || local.Bridges[0].Ownership != OwnershipUnmanaged {
		t.Errorf("bridge[0] = %+v, want unmanaged incusbr0", local.Bridges[0])
	}
	if local.Bridges[0].Note == "" {
		t.Error("unmanaged bridge must carry the ownership-unknown note")
	}
	if local.Bridges[1].Name != "ovslab0" || local.Bridges[1].Ownership != OwnershipLxm || local.Bridges[1].FailMode != "secure" {
		t.Errorf("bridge[1] = %+v, want lxm-managed ovslab0 fail-mode secure", local.Bridges[1])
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
