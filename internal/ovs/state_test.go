package ovs

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/aiyor/lxm/internal/config"
)

// OVSDB JSON helpers -------------------------------------------------------

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}
	return string(data)
}

func ovsdbTableJSON(t *testing.T, headings []string, rows [][]any) string {
	t.Helper()
	return mustJSON(t, map[string]any{"headings": headings, "data": rows})
}

func ovsdbUUIDRef(uuid string) []any { return []any{"uuid", uuid} }
func ovsdbUUIDSet(uuids ...string) []any {
	values := make([]any, 0, len(uuids))
	for _, uuid := range uuids {
		values = append(values, ovsdbUUIDRef(uuid))
	}
	return []any{"set", values}
}

func ovsdbStringSet(values ...string) []any {
	items := make([]any, 0, len(values))
	for _, value := range values {
		items = append(items, value)
	}
	return []any{"set", items}
}

func ovsdbMapValue(t *testing.T, pairs map[string]string) []any {
	t.Helper()
	entries := make([]any, 0, len(pairs))
	for key, value := range pairs {
		entries = append(entries, []any{key, value})
	}
	return []any{"map", entries}
}

// stateFixture builds a host snapshot with one managed bridge "ovslab0"
// carrying two internal L3 ports (p1/r1), a mirror, QoS, NetFlow, sFlow, and a
// flow table containing lxm, foreign and cookie-0 flows.
func stateFixture(t *testing.T, prefix uint16) map[string]string {
	t.Helper()
	bridges := ovsdbTableJSON(t, []string{"name", "fail_mode", "datapath_id", "other_config", "ports", "mirrors", "netflow", "sflow"}, [][]any{
		// A real OVS bridge always carries its own local port (name == bridge,
		// type=internal); the fixture models it so the internal port surface is
		// faithful (issue #38 follow-up).
		{"ovslab0", "secure", "0000000000000001", ovsdbMapValue(t, map[string]string{"lxm-managed": "true"}),
			ovsdbUUIDSet("u-local", "u-p1", "u-r1"), ovsdbUUIDSet("u-mirror"), ovsdbUUIDRef("u-netflow"), ovsdbUUIDRef("u-sflow")},
		{"oldlab0", ovsdbStringSet(), "00000000000000ff", ovsdbMapValue(t, map[string]string{"lxm-managed": "true"}),
			ovsdbUUIDSet(), ovsdbUUIDSet(), ovsdbUUIDSet(), ovsdbUUIDSet()},
	})
	ports := ovsdbTableJSON(t, []string{"name", "_uuid"}, [][]any{
		{"ovslab0", ovsdbUUIDRef("u-local")},
		{"p1", ovsdbUUIDRef("u-p1")},
		{"r1", ovsdbUUIDRef("u-r1")},
		{"span1", ovsdbUUIDRef("u-span1")},
	})
	interfaces := ovsdbTableJSON(t, []string{"name", "_uuid", "type", "ingress_policing_rate", "ingress_policing_burst", "ofport"}, [][]any{
		{"ovslab0", ovsdbUUIDRef("u-local"), "internal", float64(0), float64(0), float64(1)},
		{"p1", ovsdbUUIDRef("u-p1"), "internal", float64(1000), float64(100), float64(2)},
		{"r1", ovsdbUUIDRef("u-r1"), "internal", float64(0), float64(0), float64(3)},
		{"span1", ovsdbUUIDRef("u-span1"), "", float64(0), float64(0), float64(4)},
	})
	mirrors := ovsdbTableJSON(t, []string{"_uuid", "name", "select_all", "select_src_port", "select_dst_port", "output_port"}, [][]any{
		{ovsdbUUIDRef("u-mirror"), "span0", true, ovsdbUUIDSet(), ovsdbUUIDSet(), ovsdbUUIDRef("u-span1")},
	})
	netflows := ovsdbTableJSON(t, []string{"_uuid", "targets", "active_timeout"}, [][]any{
		{ovsdbUUIDRef("u-netflow"), ovsdbStringSet("10.0.0.5:2055"), float64(60)},
	})
	sflows := ovsdbTableJSON(t, []string{"_uuid", "agent", "targets", "sampling", "polling"}, [][]any{
		{ovsdbUUIDRef("u-sflow"), "ovslab0", ovsdbStringSet("10.0.0.5:6343"), float64(400), float64(60)},
	})
	flows := "NXST_FLOW reply (xid=0x4):\n" +
		" " + testInstalledLine(prefix, "deny-ssh", 100, "tcp,tp_dst=22", "drop") + "\n" +
		" " + testInstalledLine(prefix, "default-normal", 10, "", "NORMAL") + "\n" +
		" " + testForeignFlow(0xdeadbeef00000001, 500, "ip,nw_dst=10.0.0.1", "drop").Line + "\n" +
		" " + testTableMissFlow().Line + "\n"
	addr := mustJSON(t, []any{map[string]any{
		"ifname": "r1",
		"addr_info": []any{
			map[string]any{"family": "inet", "local": "10.90.1.1", "prefixlen": 24, "scope": "global"},
			map[string]any{"family": "inet6", "local": "fe80::1", "prefixlen": 64, "scope": "link"},
		},
	}})
	routes := mustJSON(t, []any{
		map[string]any{"dst": "10.90.2.0/24", "gateway": "10.90.1.2", "dev": "r1", "protocol": "static"},
		map[string]any{"dst": "10.90.1.0/24", "dev": "r1", "protocol": "kernel", "scope": "link"},
	})
	return map[string]string{
		"list Bridge":    bridges,
		"list Port":      ports,
		"list Interface": interfaces,
		"list Mirror":    mirrors,
		"list NetFlow":   netflows,
		"list sFlow":     sflows,
		"dump-flows":     flows,
		"ip addr":        addr,
		"ip route":       routes,
	}
}

func stateFixtureResponder(t *testing.T, fixture map[string]string) func(string, []string) (string, string, error) {
	t.Helper()
	return func(_ string, argv []string) (string, string, error) {
		joined := joinArgv(argv)
		switch {
		case hasArgvSuffix(joined, "list Bridge"):
			return fixture["list Bridge"], "", nil
		case hasArgvSuffix(joined, "list Port"):
			return fixture["list Port"], "", nil
		case hasArgvSuffix(joined, "list Interface"):
			return fixture["list Interface"], "", nil
		case hasArgvSuffix(joined, "list Mirror"):
			return fixture["list Mirror"], "", nil
		case hasArgvSuffix(joined, "list NetFlow"):
			return fixture["list NetFlow"], "", nil
		case hasArgvSuffix(joined, "list sFlow"):
			return fixture["list sFlow"], "", nil
		case containsArg(argv, "dump-flows"):
			return fixture["dump-flows"], "", nil
		case containsArg(argv, "addr") && containsArg(argv, "-j"):
			return fixture["ip addr"], "", nil
		case containsArg(argv, "route") && containsArg(argv, "-j"):
			return fixture["ip route"], "", nil
		}
		return "", "", nil
	}
}

func joinArgv(argv []string) string {
	joined := ""
	for i, arg := range argv {
		if i > 0 {
			joined += " "
		}
		joined += arg
	}
	return joined
}

func hasArgvSuffix(joined, suffix string) bool {
	return len(joined) >= len(suffix) && joined[len(joined)-len(suffix):] == suffix
}

func containsArg(argv []string, want string) bool {
	for _, arg := range argv {
		if arg == want {
			return true
		}
	}
	return false
}

// TestFetchStateParsesHostSnapshot verifies ovs-vsctl JSON / ovs-ofctl /
// ip -j output is turned into the LiveState the reconciler plans against.
func TestFetchStateParsesHostSnapshot(t *testing.T) {
	t.Parallel()
	prefix := testPrefixValue(t)
	fixture := stateFixture(t, prefix)
	runner := newTestRunner(stateFixtureResponder(t, fixture))
	client := NewClientWithRunner(runner, map[string]string{"lab": "local"})
	desired := &config.OvsConfig{
		CookiePrefix: testPrefix,
		Hosts:        map[string]string{"lab": "local"},
		Bridges: []config.OvsBridge{{
			Name:    "ovslab0",
			Member:  "lab",
			L3Ports: []config.OvsL3Port{{Name: "r1", IPv4: "10.90.1.1/24"}},
		}},
	}
	state, err := client.FetchState(context.Background(), desired)
	if err != nil {
		t.Fatalf("FetchState: %v", err)
	}
	bridge := state.Bridges[LiveKey("lab", "ovslab0")]
	if bridge == nil || !bridge.Exists {
		t.Fatalf("bridge not observed: %+v", state.Bridges)
	}
	if !bridge.Managed {
		t.Error("managed = false, want true from other_config:lxm-managed")
	}
	if bridge.FailMode != "secure" || bridge.DatapathID != "0000000000000001" {
		t.Errorf("fail_mode/datapath_id = %q/%q", bridge.FailMode, bridge.DatapathID)
	}
	wantPorts := []string{"ovslab0", "p1", "r1"}
	if len(bridge.Ports) != len(wantPorts) || bridge.Ports[0] != wantPorts[0] || bridge.Ports[1] != wantPorts[1] || bridge.Ports[2] != wantPorts[2] {
		t.Errorf("ports = %v, want %v", bridge.Ports, wantPorts)
	}
	if bridge.PortTypes["p1"] != "internal" || !bridge.isInternal("r1") || !bridge.isInternal("ovslab0") {
		t.Errorf("port types = %v, want internal ovslab0/p1/r1", bridge.PortTypes)
	}
	if bridge.PortNumbers["ovslab0"] != 1 || bridge.PortNumbers["p1"] != 2 || bridge.PortNumbers["r1"] != 3 {
		t.Errorf("port numbers = %v, want ovslab0=1 p1=2 r1=3", bridge.PortNumbers)
	}
	if len(bridge.Flows) != 4 {
		t.Fatalf("flows = %d, want 4 (2 lxm + foreign + cookie0)", len(bridge.Flows))
	}
	if !bridge.hasFlow(0xdeadbeef00000001) || !bridge.hasFlow(0) {
		t.Errorf("flow cookies = %+v, want foreign + cookie 0 preserved", bridge.Flows)
	}
	if bridge.QoS["p1"].Rate != 1000 || bridge.QoS["p1"].Burst != 100 {
		t.Errorf("qos = %+v, want p1 rate=1000 burst=100", bridge.QoS)
	}
	mirror, ok := bridge.Mirrors["span0"]
	if !ok || !mirror.SelectAll || mirror.OutputPort != "span1" || mirror.UUID != "u-mirror" {
		t.Errorf("mirror = %+v, want span0 select_all output span1", mirror)
	}
	if bridge.NetFlow == nil || len(bridge.NetFlow.Targets) != 1 || bridge.NetFlow.Targets[0] != "10.0.0.5:2055" || bridge.NetFlow.ActiveTimeout != 60 {
		t.Errorf("netflow = %+v", bridge.NetFlow)
	}
	if bridge.SFlow == nil || bridge.SFlow.Sampling != 400 || bridge.SFlow.Polling != 60 || bridge.SFlow.Agent != "ovslab0" {
		t.Errorf("sflow = %+v", bridge.SFlow)
	}
	if got := bridge.Addresses["r1"]; len(got) != 1 || got[0] != "10.90.1.1/24" {
		t.Errorf("addresses = %v, want [10.90.1.1/24] (link-local filtered)", got)
	}
	if got := bridge.Routes["r1"]; len(got) != 1 || got[0].To != "10.90.2.0/24" || got[0].Via != "10.90.1.2" {
		t.Errorf("routes = %+v, want 10.90.2.0/24 via 10.90.1.2", got)
	}

	// Undeclared managed bridges are observed for the unmanaged-by-omission
	// warning, without flow/L3 detail.
	orphan := state.Bridges[LiveKey("lab", "oldlab0")]
	if orphan == nil || !orphan.Managed || len(orphan.Flows) != 0 {
		t.Errorf("orphan bridge = %+v, want managed with no flow dump", orphan)
	}
}

func TestFetchStatePropagatesRunnerError(t *testing.T) {
	t.Parallel()
	runner := newTestRunner(func(_ string, _ []string) (string, string, error) {
		return "", "connection refused", errTest
	})
	client := NewClientWithRunner(runner, nil)
	desired := &config.OvsConfig{Bridges: []config.OvsBridge{{Name: "ovslab0"}}}
	if _, err := client.FetchState(context.Background(), desired); err == nil {
		t.Fatal("FetchState succeeded despite a failing runner")
	}
}

var errTest = &testError{"boom"}

type testError struct{ message string }

func (e *testError) Error() string { return e.message }
