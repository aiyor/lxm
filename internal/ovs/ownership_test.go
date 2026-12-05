package ovs

import (
	"context"
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/config"
)

// TestParseOvsdbTableCanonicalColumnNames guards the bug in issue #38: OVSDB
// JSON headings are schema column names (underscores), even when --columns was
// spelled with a hyphen (ovs-vsctl's db-ctl-base normalises '-' to '_' when
// matching, but list output always emits column->name). Rows must therefore be
// keyed by the schema spelling at every lookup.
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

// ownershipResponder serves a Bridge table with the given rows and empty
// auxiliary tables, so FetchState can be exercised without a live OVS daemon.
func ownershipResponder(t *testing.T, bridgeJSON string) func(string, []string) (string, string, error) {
	t.Helper()
	empty := func(headings ...string) string { return ovsdbTableJSON(t, headings, nil) }
	ports := empty("name", "_uuid")
	ifaces := empty("name", "_uuid", "type", "ingress_policing_rate", "ingress_policing_burst", "ofport")
	mirrors := empty("_uuid", "name", "select_all", "select_src_port", "select_dst_port", "output_port")
	netflows := empty("_uuid", "targets", "active_timeout")
	sflows := empty("_uuid", "agent", "targets", "sampling", "polling")
	return func(_ string, argv []string) (string, string, error) {
		joined := joinArgv(argv)
		switch {
		case hasArgvSuffix(joined, "list Bridge"):
			return bridgeJSON, "", nil
		case hasArgvSuffix(joined, "list Port"):
			return ports, "", nil
		case hasArgvSuffix(joined, "list Interface"):
			return ifaces, "", nil
		case hasArgvSuffix(joined, "list Mirror"):
			return mirrors, "", nil
		case hasArgvSuffix(joined, "list NetFlow"):
			return netflows, "", nil
		case hasArgvSuffix(joined, "list sFlow"):
			return sflows, "", nil
		case containsArg(argv, "dump-flows"):
			return "NXST_FLOW reply (xid=0x4):\n", "", nil
		}
		return "", "", nil
	}
}

// bridgeTableFixture builds a Bridge table with the real OVSDB headings. The
// ownership marker lives in the other_config map.
func bridgeTableFixture(t *testing.T, bridges map[string]map[string]string) string {
	t.Helper()
	headings := []string{"name", "fail_mode", "datapath_id", "other_config", "ports", "mirrors", "netflow", "sflow"}
	rows := make([][]any, 0, len(bridges))
	for name, cfg := range bridges {
		rows = append(rows, []any{
			name, "", "", ovsdbMapValue(t, cfg),
			ovsdbUUIDSet(), ovsdbUUIDSet(), ovsdbUUIDSet(), ovsdbUUIDSet(),
		})
	}
	return ovsdbTableJSON(t, headings, rows)
}

// TestFetchStateReadsOwnershipMarker is the regression test for issue #38: an
// lxm-created bridge (other_config:lxm-managed=true) must be observed as
// managed from real OVSDB output, and a foreign bridge as unmanaged.
func TestFetchStateReadsOwnershipMarker(t *testing.T) {
	t.Parallel()
	bridgeJSON := bridgeTableFixture(t, map[string]map[string]string{
		"lxmbr0":  {"lxm-managed": "true"},
		"handbr0": {},
	})
	client := NewClientWithRunner(newTestRunner(ownershipResponder(t, bridgeJSON)), nil)
	desired := &config.OvsConfig{
		CookiePrefix: testPrefix,
		Bridges: []config.OvsBridge{
			{Name: "lxmbr0"},
			{Name: "handbr0"},
		},
	}
	state, err := client.FetchState(context.Background(), desired)
	if err != nil {
		t.Fatalf("FetchState: %v", err)
	}
	owned := state.Bridges[LiveKey("", "lxmbr0")]
	if owned == nil || !owned.Managed {
		t.Fatalf("lxmbr0 managed = %v, want true from other_config:lxm-managed (state: %+v)", owned, owned)
	}
	foreign := state.Bridges[LiveKey("", "handbr0")]
	if foreign == nil || foreign.Managed {
		t.Fatalf("handbr0 managed = %v, want false without the marker (state: %+v)", foreign, foreign)
	}
}

// TestPlanManagedBridgeIsNoiseFree covers the user-visible symptom from issue
// #38: once the marker is read, planning an already-reconciled lxm bridge is a
// clean no-op; a bridge without the marker still produces the single
// observational ownership warning that tells the operator to check.
func TestPlanManagedBridgeIsNoiseFree(t *testing.T) {
	t.Parallel()
	desired := &config.OvsConfig{
		CookiePrefix: testPrefix,
		Bridges: []config.OvsBridge{{
			Name:   "lxmbr0",
			Member: "",
		}},
	}

	t.Run("lxm-managed bridge plans clean", func(t *testing.T) {
		bridgeJSON := bridgeTableFixture(t, map[string]map[string]string{"lxmbr0": {"lxm-managed": "true"}})
		client := NewClientWithRunner(newTestRunner(ownershipResponder(t, bridgeJSON)), nil)
		state, err := client.FetchState(context.Background(), desired)
		if err != nil {
			t.Fatalf("FetchState: %v", err)
		}
		steps, err := NewReconciler().Plan(desired, state)
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		if len(steps) != 0 {
			t.Fatalf("expected a clean plan for an already-reconciled lxm bridge, got %+v", steps)
		}
	})

	t.Run("unmarked bridge still warns once", func(t *testing.T) {
		bridgeJSON := bridgeTableFixture(t, map[string]map[string]string{"lxmbr0": {}})
		client := NewClientWithRunner(newTestRunner(ownershipResponder(t, bridgeJSON)), nil)
		state, err := client.FetchState(context.Background(), desired)
		if err != nil {
			t.Fatalf("FetchState: %v", err)
		}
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
