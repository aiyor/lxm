package ovs

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/config"
)

// TestParseOvsdbTableCanonicalColumnNames guards the row-key invariant behind
// issue #38: every row is keyed by the OVSDB schema column name, and lookups
// must use that name. Real ovs-vsctl output already emits schema headings
// (verified against OVS sources and the issue's live capture); the
// hyphen-spelled heading is a deliberately fabricated defensive case proving
// the parser cannot make a schema-name lookup miss because of an alias
// spelling.
func TestParseOvsdbTableCanonicalColumnNames(t *testing.T) {
	t.Parallel()

	table := func(heading string) string {
		return mustJSON(t, map[string]any{
			"headings": []string{"name", heading},
			"data":     []any{[]any{"ovslab0", ovsdbMapValue(t, map[string]string{"lxm-managed": "true"})}},
		})
	}

	for _, heading := range []string{"other_config", "other-config"} {
		rows, err := parseOvsdbTable(table(heading))
		if err != nil {
			t.Fatalf("heading %q: parseOvsdbTable: %v", heading, err)
		}
		if len(rows) != 1 {
			t.Fatalf("heading %q: rows = %d, want 1", heading, len(rows))
		}
		// Lookup must use the schema name regardless of the emitted spelling.
		if got := ovsdbMap(rows[0]["other_config"])["lxm-managed"]; got != "true" {
			t.Errorf("heading %q: row[other_config] marker = %q, want true (row keys: %v)", heading, got, rows[0])
		}
	}
}

// fakeBridge describes one Bridge row (and its ports) for the scripted
// responder. Real OVS bridges always carry their own local port, so the
// responder models that faithfully instead of the impossible "bridge without
// ports" shape that hid the local-port false positive.
type fakeBridge struct {
	name     string
	other    map[string]string
	extra    []string // additional internal ports beyond the automatic local port
	failMode string
	datapath string
}

// portUUID returns the deterministic OVSDB uuid reference name for a port.
func portUUID(bridge, port string) string { return "u-" + bridge + "-" + port }

// ownershipResponder answers the read commands FetchState/Status issue for a
// fleet of fake bridges with a realistic table shape: the Bridge row references
// a Port + Interface row for the bridge's own local port and for each extra
// internal port, and empty optional scalars are encoded as ["set",[]].
func ownershipResponder(t *testing.T, bridges []fakeBridge) func(string, []string) (string, string, error) {
	t.Helper()

	bridgeRows := make([][]any, 0, len(bridges))
	portRows := make([][]any, 0, len(bridges))
	ifaceRows := make([][]any, 0, len(bridges))
	ofport := 1
	for _, bridge := range bridges {
		ports := append([]string{bridge.name}, bridge.extra...)
		portRefs := make([]string, 0, len(ports))
		for _, port := range ports {
			portRefs = append(portRefs, portUUID(bridge.name, port))
			portRows = append(portRows, []any{port, ovsdbUUIDRef(portUUID(bridge.name, port))})
			ifaceRows = append(ifaceRows, []any{port, ovsdbUUIDRef(portUUID(bridge.name, port)), "internal", float64(0), float64(0), float64(ofport)})
			ofport++
		}
		failMode := any(bridge.failMode)
		if bridge.failMode == "" {
			failMode = ovsdbStringSet()
		}
		datapath := any(bridge.datapath)
		if bridge.datapath == "" {
			datapath = ovsdbStringSet()
		}
		bridgeRows = append(bridgeRows, []any{
			bridge.name, failMode, datapath, ovsdbMapValue(t, bridge.other),
			ovsdbUUIDSet(portRefs...), ovsdbUUIDSet(), ovsdbUUIDSet(), ovsdbUUIDSet(),
		})
	}

	bridgeJSON := ovsdbTableJSON(t, []string{"name", "fail_mode", "datapath_id", "other_config", "ports", "mirrors", "netflow", "sflow"}, bridgeRows)
	ports := ovsdbTableJSON(t, []string{"name", "_uuid"}, portRows)
	interfaces := ovsdbTableJSON(t, []string{"name", "_uuid", "type", "ingress_policing_rate", "ingress_policing_burst", "ofport"}, ifaceRows)
	emptyMirrors := ovsdbTableJSON(t, []string{"_uuid", "name", "select_all", "select_src_port", "select_dst_port", "output_port"}, nil)
	emptyNetFlow := ovsdbTableJSON(t, []string{"_uuid", "targets", "active_timeout"}, nil)
	emptySFlow := ovsdbTableJSON(t, []string{"_uuid", "agent", "targets", "sampling", "polling"}, nil)

	return func(_ string, argv []string) (string, string, error) {
		joined := joinArgv(argv)
		switch {
		case hasArgvSuffix(joined, "list Bridge"):
			return bridgeJSON, "", nil
		case hasArgvSuffix(joined, "list Port"):
			return ports, "", nil
		case hasArgvSuffix(joined, "list Interface"):
			return interfaces, "", nil
		case hasArgvSuffix(joined, "list Mirror"):
			return emptyMirrors, "", nil
		case hasArgvSuffix(joined, "list NetFlow"):
			return emptyNetFlow, "", nil
		case hasArgvSuffix(joined, "list sFlow"):
			return emptySFlow, "", nil
		case containsArg(argv, "dump-flows"):
			return "NXST_FLOW reply (xid=0x4):\n", "", nil
		}
		return "", "", nil
	}
}

// fetchOwnershipState builds a FetchState from the scripted realistic fixture,
// pinning the Bridge read command so the canonical column convention cannot
// silently regress.
func fetchOwnershipState(t *testing.T, desired *config.OvsConfig, bridges []fakeBridge) (*LiveState, string) {
	t.Helper()
	responder := ownershipResponder(t, bridges)
	var bridgeArgv string
	runner := newTestRunner(func(host string, argv []string) (string, string, error) {
		if hasArgvSuffix(joinArgv(argv), "list Bridge") {
			bridgeArgv = joinArgv(argv)
		}
		return responder(host, argv)
	})
	client := NewClientWithRunner(runner, nil)
	state, err := client.FetchState(context.Background(), desired)
	if err != nil {
		t.Fatalf("FetchState: %v", err)
	}
	return state, bridgeArgv
}

// TestFetchStateReadsOwnershipMarker is the regression test for issue #38: an
// lxm-created bridge (other_config:lxm-managed=true) must be observed as
// managed from real OVSDB output, while a foreign bridge — or a bridge whose
// marker is anything ambiguous ("false", "yes") — must stay unmanaged.
func TestFetchStateReadsOwnershipMarker(t *testing.T) {
	t.Parallel()
	desired := &config.OvsConfig{
		CookiePrefix: testPrefix,
		Bridges: []config.OvsBridge{
			{Name: "lxmbr0"}, {Name: "handbr0"}, {Name: "offbr0"}, {Name: "yesbr0"},
			{Name: "upperbr0"}, {Name: "titlebr0"}, {Name: "onebr0"}, {Name: "emptybr0"},
		},
	}
	state, bridgeArgv := fetchOwnershipState(t, desired, []fakeBridge{
		{name: "lxmbr0", other: map[string]string{"lxm-managed": "true"}},
		{name: "handbr0", other: map[string]string{}},
		{name: "offbr0", other: map[string]string{"lxm-managed": "false"}},
		{name: "yesbr0", other: map[string]string{"lxm-managed": "yes"}},
		{name: "upperbr0", other: map[string]string{"lxm-managed": "TRUE"}},
		{name: "titlebr0", other: map[string]string{"lxm-managed": "True"}},
		{name: "onebr0", other: map[string]string{"lxm-managed": "1"}},
		{name: "emptybr0", other: map[string]string{"lxm-managed": ""}},
	})

	owned := state.Bridges[LiveKey("", "lxmbr0")]
	if owned == nil || !owned.Managed {
		t.Fatalf("lxmbr0 managed = %v, want true from other_config:lxm-managed", owned)
	}
	// Realism: an OVS bridge always has its own local port, typed internal.
	if !owned.hasPort("lxmbr0") || !owned.isInternal("lxmbr0") {
		t.Errorf("lxmbr0 ports = %v types = %v, want the bridge's internal local port", owned.Ports, owned.PortTypes)
	}
	// Only the exact marker value "true" means lxm-owned; absence, "false",
	// "yes", case variants, "1" and "" are all unowned (a loose predicate would
	// silently adopt a bridge the operator explicitly un-marked).
	for _, name := range []string{"handbr0", "offbr0", "yesbr0", "upperbr0", "titlebr0", "onebr0", "emptybr0"} {
		bridge := state.Bridges[LiveKey("", name)]
		if bridge == nil || bridge.Managed {
			t.Errorf("%s managed = %v, want false (marker absent or not exactly true)", name, bridge)
		}
	}
	// Read requests use the schema spelling too, matching the row-key
	// convention (OVS accepts either; this pins the project convention).
	if !strings.Contains(bridgeArgv, "other_config") || strings.Contains(bridgeArgv, "other-config") {
		t.Errorf("Bridge read command = %q, want columns requested with the schema spelling other_config", bridgeArgv)
	}
}

// TestInternalPortsExcludesLocalPort pins the local-port rule directly: OVS
// creates a port named after the bridge with type=internal, and it must never
// be treated as an undeclared user port (issue #38 follow-up).
func TestInternalPortsExcludesLocalPort(t *testing.T) {
	t.Parallel()
	live := &LiveBridge{
		Name: "lxmbr0",
		// Only the exact local-port name is excluded: case variants and prefixes
		// are genuine user ports and must stay visible.
		Ports:     []string{"eth9", "lxmbr0", "LXMBR0", "lxmbr0-p1", "p1"},
		PortTypes: map[string]string{"lxmbr0": "internal", "LXMBR0": "internal", "lxmbr0-p1": "internal", "eth9": "internal", "p1": "internal"},
	}
	got := live.internalPorts()
	want := []string{"LXMBR0", "eth9", "lxmbr0-p1", "p1"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("internalPorts() = %v, want %v (local port must be excluded)", got, want)
	}
}

// TestPlanManagedBridgeIsNoiseFree covers the user-visible symptom of issue
// #38 with a realistic bridge shape (local port included): a reconciled
// lxm-managed bridge plans zero steps; an unmarked bridge still produces the
// single observational ownership warning.
func TestPlanManagedBridgeIsNoiseFree(t *testing.T) {
	t.Parallel()
	desired := &config.OvsConfig{
		CookiePrefix: testPrefix,
		Bridges:      []config.OvsBridge{{Name: "lxmbr0"}},
	}

	t.Run("lxm-managed bridge plans clean", func(t *testing.T) {
		state, _ := fetchOwnershipState(t, desired, []fakeBridge{{name: "lxmbr0", other: map[string]string{"lxm-managed": "true"}}})
		steps, err := NewReconciler().Plan(desired, state)
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		if len(steps) != 0 {
			t.Fatalf("expected a clean plan for an already-reconciled lxm bridge, got %+v", steps)
		}
	})

	t.Run("unmarked bridge still warns once", func(t *testing.T) {
		state, _ := fetchOwnershipState(t, desired, []fakeBridge{{name: "lxmbr0", other: map[string]string{}}})
		steps, err := NewReconciler().Plan(desired, state)
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		if len(steps) != 1 || steps[0].Kind != "update_bridge" || steps[0].Changed {
			t.Fatalf("expected one observational update_bridge step, got %+v", steps)
		}
		if !strings.Contains(strings.Join(steps[0].Warnings, " "), "not marked lxm-managed") {
			t.Errorf("warnings = %v, want the ownership warning", steps[0].Warnings)
		}
	})
}

// TestPlanUndeclaredInternalPortWarns proves a genuine undeclared internal port
// is still reported exactly once, and that the bridge's own local port is not.
func TestPlanUndeclaredInternalPortWarns(t *testing.T) {
	t.Parallel()
	desired := &config.OvsConfig{
		CookiePrefix: testPrefix,
		Bridges:      []config.OvsBridge{{Name: "lxmbr0"}},
	}
	state, _ := fetchOwnershipState(t, desired, []fakeBridge{{
		name:  "lxmbr0",
		other: map[string]string{"lxm-managed": "true"},
		extra: []string{"extra0"},
	}})
	steps, err := NewReconciler().Plan(desired, state)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(steps) != 1 || steps[0].Kind != "reconcile_l3" || steps[0].Changed {
		t.Fatalf("expected one observational reconcile_l3 step, got %+v", steps)
	}
	warnings := strings.Join(steps[0].Warnings, " ")
	if !strings.Contains(warnings, `internal port "extra0"`) {
		t.Errorf("warnings = %v, want the undeclared extra0 port", steps[0].Warnings)
	}
	if strings.Contains(warnings, `internal port "lxmbr0"`) {
		t.Errorf("bridges local port must not be reported as undeclared: %v", steps[0].Warnings)
	}
	// The observational diff count is the undeclared user-port surface only:
	// the bridge's own local port must not inflate it.
	if len(steps[0].Diff) != 1 || steps[0].Diff[0].Old != "1 live internal port(s)" || steps[0].Diff[0].New != "0 declared port(s)" {
		t.Errorf("diff = %+v, want only the undeclared extra0 port counted", steps[0].Diff)
	}
}
