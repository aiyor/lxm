package ovs

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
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
	return statusFixtureResponderWithDatapathRows(t, datapathJSON)
}

// statusFixtureResponderWithDatapathRows serves the doctor command set with a
// verbatim Datapath table JSON, so row-union behaviour can be tested.
func statusFixtureResponderWithDatapathRows(t *testing.T, datapathJSON string) func(string, []string) (string, string, error) {
	t.Helper()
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
		case joined == "ovs-vsctl --timeout=5 --version":
			return "ovs-vsctl (Open vSwitch) 3.7.1\nDB Schema 8.3.0\n", "", nil
		case joined == "ovs-dpctl --timeout=5 show":
			return "system@ovs-system:\n\tlookups: hit:100 missed:0 lost:0\n\tflows: 4\n", "", nil
		case joined == "ovs-vsctl --timeout=5 get Open_vSwitch . datapath_types":
			return "[netdev, system]\n", "", nil
		case joined == "ovs-vsctl --timeout=5 --format=json --columns=capabilities list Datapath":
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

// conntrackProbeResponder serves a host with no configured Datapath capability
// rows, so the status probe must fall back to the functional conntrack check
// (issue #41: stock ovs-vswitchd never creates Datapath rows).
func conntrackProbeResponder(t *testing.T, datapaths string, ctStats bool) func(string, []string) (string, string, error) {
	t.Helper()
	return conntrackProbeResponderPerDatapath(t, datapaths, func(string) bool { return ctStats })
}

// conntrackProbeResponderPerDatapath answers the conntrack dump per datapath
// name, so a multi-datapath host can model a mixed capability set.
func conntrackProbeResponderPerDatapath(t *testing.T, datapaths string, ctStats func(datapath string) bool) func(string, []string) (string, string, error) {
	t.Helper()
	emptyDatapathRows := ovsdbTableJSON(t, []string{"capabilities"}, nil)
	bridgeRows := ovsdbTableJSON(t, []string{"name", "fail_mode", "datapath_id", "other_config"}, nil)
	ifaces := ovsdbTableJSON(t, []string{"name", "_uuid", "type", "ingress_policing_rate", "ingress_policing_burst", "ofport"}, nil)
	ports := ovsdbTableJSON(t, []string{"name", "_uuid"}, nil)
	emptyMirrors := ovsdbTableJSON(t, []string{"_uuid", "name", "select_all", "select_src_port", "select_dst_port", "output_port"}, nil)
	emptyNetFlow := ovsdbTableJSON(t, []string{"_uuid", "targets", "active_timeout"}, nil)
	emptySFlow := ovsdbTableJSON(t, []string{"_uuid", "agent", "targets", "sampling", "polling"}, nil)
	return func(_ string, argv []string) (string, string, error) {
		joined := joinArgv(argv)
		switch {
		case joined == "ovs-vsctl --timeout=5 --version":
			return "ovs-vsctl (Open vSwitch) 3.7.1\n", "", nil
		case joined == "ovs-dpctl --timeout=5 show":
			return "", "", nil
		case joined == "ovs-vsctl --timeout=5 get Open_vSwitch . datapath_types":
			return "[netdev, system]\n", "", nil
		case joined == "ovs-vsctl --timeout=5 --format=json --columns=capabilities list Datapath":
			return emptyDatapathRows, "", nil
		case containsArg(argv, "dpctl/ct-stats-show"):
			datapath := argv[len(argv)-1]
			if !ctStats(datapath) {
				return "", "ovs-appctl: ct_dump_start: Operation not supported", errTest
			}
			return "Connections Stats:\n    Total: 0\n", "", nil
		case strings.HasPrefix(joined, "ovs-appctl "):
			return datapaths, "", nil
		case hasArgvSuffix(joined, "list Bridge"):
			return bridgeRows, "", nil
		case hasArgvSuffix(joined, "list Port"):
			return ports, "", nil
		case hasArgvSuffix(joined, "list Interface"):
			return ifaces, "", nil
		case hasArgvSuffix(joined, "list Mirror"):
			return emptyMirrors, "", nil
		case hasArgvSuffix(joined, "list NetFlow"):
			return emptyNetFlow, "", nil
		case hasArgvSuffix(joined, "list sFlow"):
			return emptySFlow, "", nil
		}
		return "", "", nil
	}
}

// TestStatusConntrackFunctionalProbe covers the issue #41 acceptance criterion
// on a stock host where no Datapath capability rows exist: conntrack must be
// detected by probing the datapath, not silently reported false.
func TestStatusConntrackFunctionalProbe(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name               string
		datapaths          string
		ctStats            bool
		ctStatsPerDatapath func(string) bool
		want               bool
		wantWarn           string
	}{
		{
			name:      "one datapath supports conntrack",
			datapaths: "system@ovs-system:\n  lookups: hit:0 missed:0 lost:0\n",
			ctStats:   true,
			want:      true,
		},
		{
			name:      "one datapath without conntrack",
			datapaths: "system@ovs-system:\n  lookups: hit:0 missed:0 lost:0\n",
			ctStats:   false,
			want:      false,
		},
		{
			name:      "second of two datapaths supports conntrack",
			datapaths: "dummy@ovs-dummy:\nnetdev@ovs-netdev:\n  lookups: hit:0 missed:0 lost:0\n",
			ctStats:   false,
			// Only the second datapath answers the conntrack dump.
			ctStatsPerDatapath: func(datapath string) bool { return datapath == "netdev@ovs-netdev" },
			want:               true,
		},
		{
			name:      "no datapaths",
			datapaths: "",
			ctStats:   false,
			want:      false,
			wantWarn:  "no datapath present",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var appctlArgv [][]string
			ctStats := func(string) bool { return tc.ctStats }
			if tc.ctStatsPerDatapath != nil {
				ctStats = tc.ctStatsPerDatapath
			}
			responder := conntrackProbeResponderPerDatapath(t, tc.datapaths, ctStats)
			client := NewClientWithRunner(newTestRunner(func(host string, argv []string) (string, string, error) {
				if argv[0] == "ovs-appctl" {
					appctlArgv = append(appctlArgv, argv)
				}
				return responder(host, argv)
			}), nil)
			status, err := client.Status(context.Background(), nil)
			if err != nil {
				t.Fatalf("Status: %v", err)
			}
			host := status.Hosts[0]
			if !host.Available {
				t.Fatalf("host unavailable: %s", host.Error)
			}
			if host.Conntrack != tc.want {
				t.Errorf("conntrack = %v, want %v", host.Conntrack, tc.want)
			}
			if tc.wantWarn == "" {
				if len(host.Warnings) != 0 {
					t.Errorf("stock host produced warnings: %v", host.Warnings)
				}
			} else if len(host.Warnings) != 1 || !strings.Contains(host.Warnings[0], tc.wantWarn) {
				t.Errorf("warnings = %v, want one containing %q", host.Warnings, tc.wantWarn)
			}
			// Both control-socket queries must be bounded: ovs-appctl otherwise
			// waits indefinitely for a wedged daemon.
			if len(appctlArgv) == 0 {
				t.Fatal("no ovs-appctl query was issued")
			}
			for _, argv := range appctlArgv {
				if !containsArg(argv, "--timeout="+ovsCLITimeout) {
					t.Errorf("ovs-appctl query without the timeout bound: %v", argv)
				}
			}
		})
	}
}

// TestStatusEmptyDatapathRowFallsBackToProbe proves a configured-but-empty
// Datapath row (created by a monitoring app for a datapath this host is not
// running) is not evidence of anything: the functional probe must still run.
func TestStatusEmptyDatapathRowFallsBackToProbe(t *testing.T) {
	t.Parallel()
	base := conntrackProbeResponder(t, "dummy@ovs-dummy:\n  lookups: hit:0 missed:0 lost:0\n", true)
	emptyRow := ovsdbTableJSON(t, []string{"capabilities"}, [][]any{{ovsdbMapValue(t, map[string]string{})}})
	client := NewClientWithRunner(newTestRunner(func(host string, argv []string) (string, string, error) {
		if hasArgvSuffix(joinArgv(argv), "list Datapath") {
			return emptyRow, "", nil
		}
		return base(host, argv)
	}), nil)
	status, err := client.Status(context.Background(), nil)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	host := status.Hosts[0]
	if !host.Conntrack {
		t.Error("conntrack = false, want true: an empty Datapath row must not mask a ct-capable datapath")
	}
	if len(host.DatapathCapabilities) != 0 {
		t.Errorf("datapath capabilities = %v, want none advertised", host.DatapathCapabilities)
	}
}

// TestStatusPartialDatapathRowFallsBackToProbe covers the narrower variant of
// the masking defect: a configured row that carries capabilities but not
// ct_state says nothing about conntrack, so it must not suppress the probe.
func TestStatusPartialDatapathRowFallsBackToProbe(t *testing.T) {
	t.Parallel()
	base := conntrackProbeResponder(t, "dummy@ovs-dummy:\n  lookups: hit:0 missed:0 lost:0\n", true)
	partialRow := ovsdbTableJSON(t, []string{"capabilities"}, [][]any{{ovsdbMapValue(t, map[string]string{"recirc": "true"})}})
	client := NewClientWithRunner(newTestRunner(func(host string, argv []string) (string, string, error) {
		if hasArgvSuffix(joinArgv(argv), "list Datapath") {
			return partialRow, "", nil
		}
		return base(host, argv)
	}), nil)
	status, err := client.Status(context.Background(), nil)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	host := status.Hosts[0]
	if !host.Conntrack {
		t.Error("conntrack = false, want true: a row without ct_state must not mask a ct-capable datapath")
	}
}

// TestStatusConntrackProbeTimeoutWarns proves a timed-out conntrack dump is
// reported as unknown instead of silently claiming the datapath lacks
// conntrack (the probe is bounded by ovs-appctl --timeout).
func TestStatusConntrackProbeTimeoutWarns(t *testing.T) {
	t.Parallel()
	base := conntrackProbeResponder(t, "system@ovs-system:\n  lookups: hit:0 missed:0 lost:0\n", true)
	client := NewClientWithRunner(newTestRunner(func(host string, argv []string) (string, string, error) {
		if containsArg(argv, "dpctl/ct-stats-show") {
			return "", "ovs-appctl: timeout waiting for response", &RunnerError{
				Command: joinArgv(argv),
				Err:     errors.New("signal: alarm clock"),
			}
		}
		return base(host, argv)
	}), nil)
	status, err := client.Status(context.Background(), nil)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	host := status.Hosts[0]
	if host.Conntrack {
		t.Error("conntrack = true after a timed-out probe")
	}
	if len(host.Warnings) != 1 || !strings.Contains(host.Warnings[0], "timed out") {
		t.Errorf("warnings = %v, want a probe-timeout warning", host.Warnings)
	}
}

// TestStatusConntrackProbeUnavailableWarns proves an unusable ovs-appctl channel
// (vswitchd down/missing binary/permission) is reported instead of silently
// claiming the datapath has no conntrack support.
func TestStatusConntrackProbeUnavailableWarns(t *testing.T) {
	t.Parallel()
	base := statusFixtureResponderWithDatapathRows(t, ovsdbTableJSON(t, []string{"capabilities"}, nil))
	client := NewClientWithRunner(newTestRunner(func(host string, argv []string) (string, string, error) {
		if strings.HasPrefix(joinArgv(argv), "ovs-appctl") {
			return "", "ovs-appctl: cannot read pidfile", errTest
		}
		return base(host, argv)
	}), nil)
	status, err := client.Status(context.Background(), nil)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	hostStatus := status.Hosts[0]
	if hostStatus.Conntrack {
		t.Error("conntrack = true without a working probe")
	}
	if len(hostStatus.Warnings) != 1 || !strings.Contains(hostStatus.Warnings[0], "conntrack probe unavailable") {
		t.Errorf("warnings = %v, want the unavailable-probe warning", hostStatus.Warnings)
	}
}

// TestStatusConfiguredDatapathRowsTakePrecedence proves a monitoring-provided
// Datapath capability row is authoritative and avoids the functional probe.
func TestStatusConfiguredDatapathRowsTakePrecedence(t *testing.T) {
	t.Parallel()
	capabilities := ovsdbTableJSON(t, []string{"capabilities"}, [][]any{
		{ovsdbMapValue(t, map[string]string{"ct_state": "false", "max_vlan_headers": "2"})},
	})
	base := statusFixtureResponder(t)
	probed := false
	client := NewClientWithRunner(newTestRunner(func(host string, argv []string) (string, string, error) {
		joined := joinArgv(argv)
		switch {
		case joined == "ovs-vsctl --timeout=5 --format=json --columns=capabilities list Datapath":
			return capabilities, "", nil
		case containsArg(argv, "ovs-appctl"):
			probed = true
		}
		return base(host, argv)
	}), nil)
	status, err := client.Status(context.Background(), nil)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.Hosts[0].Conntrack {
		t.Error("conntrack = true, want the configured Datapath row's ct_state=false to be authoritative")
	}
	if probed {
		t.Error("functional conntrack probe ran despite a configured Datapath capability row")
	}
}

func TestParseDatapathNames(t *testing.T) {
	t.Parallel()
	// Indented lines (caches, ports, statistics) must not be mistaken for
	// datapath names even though they end in ':' — e.g. a port line
	// "  port 0: ovs-system (internal)".
	out := "system@ovs-system:\n  lookups: hit:0 missed:0 lost:0\n  flows: 0\n  port 0: ovs-system (internal)\n  caches:\nnetdev@ovs-netdev:\n  lookups: hit:1 missed:2 lost:0\n"
	if got, want := strings.Join(parseDatapathNames(out), ","), "system@ovs-system,netdev@ovs-netdev"; got != want {
		t.Errorf("parseDatapathNames = %q, want %q", got, want)
	}
}

// TestStatusConfiguredDatapathRowsUnionAcrossRows pins that every configured
// Datapath row contributes: a later row advertising ct_state must be honoured,
// and the capability keys are the sorted union (issue #41 review).
func TestStatusConfiguredDatapathRowsUnionAcrossRows(t *testing.T) {
	t.Parallel()
	datapathJSON := ovsdbTableJSON(t, []string{"capabilities"}, [][]any{
		{ovsdbMapValue(t, map[string]string{"ct_state": "false", "max_vlan_headers": "2"})},
		{ovsdbMapValue(t, map[string]string{"ct_state": "true", "recirc": "true"})},
	})
	client := NewClientWithRunner(newTestRunner(statusFixtureResponderWithDatapathRows(t, datapathJSON)), nil)
	status, err := client.Status(context.Background(), nil)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	host := status.Hosts[0]
	if !host.Conntrack {
		t.Error("conntrack = false, want true when any Datapath row advertises ct_state")
	}
	if got, want := strings.Join(host.DatapathCapabilities, ","), "ct_state,max_vlan_headers,recirc"; got != want {
		t.Errorf("datapath capabilities = %q, want sorted union %q", got, want)
	}
}

// TestIsProbeTimeoutSSHShape pins the ssh shape of an ovs-appctl timeout: the
// remote command is killed by SIGALRM, which ssh relays as "exit status 142"
// with "Alarm clock" on stderr inside the RunnerError — not as a local
// WaitStatus (issue #41 final review).
func TestIsProbeTimeoutSSHShape(t *testing.T) {
	t.Parallel()
	sshTimeout := &RunnerError{
		Host:    "lab",
		Command: "ovs-appctl --timeout=5 dpctl/ct-stats-show system@ovs-system",
		Stderr:  "Alarm clock",
		Err:     errors.New("exit status 142"),
	}
	if !isProbeTimeout(sshTimeout) {
		t.Error("ssh SIGALRM timeout (exit status 142) not recognised")
	}
	if !isProbeTimeout(fmt.Errorf("wrap: %w", sshTimeout)) {
		t.Error("wrapped ssh SIGALRM timeout not recognised")
	}
	// The remote command itself exits 128+SIGALRM over ssh, which reaches us as
	// an *exec.ExitError with code 142 (no local signal status). Reproduce it
	// with a real child process.
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available on this host")
	}
	exit142 := exec.CommandContext(t.Context(), sh, "-c", "exit 142")
	runErr := exit142.Run()
	if !isProbeTimeout(&RunnerError{Command: "ovs-appctl --timeout=5 dpctl/ct-stats-show dp", Err: runErr}) {
		t.Errorf("exit status 142 (%v) not recognised as a timeout", runErr)
	}
	// A genuine "not supported" failure must not be mistaken for a timeout.
	unsupported := &RunnerError{Command: "ovs-appctl dpctl/ct-stats-show dp", Stderr: "ovs-appctl: ct_dump_start: Operation not supported", Err: errors.New("exit status 1")}
	if isProbeTimeout(unsupported) {
		t.Error("unsupported-datapath failure misclassified as a timeout")
	}
}
