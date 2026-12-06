package ovs

import (
	"errors"
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/plan"
)

// desiredTwoFlowBridge is the prototype's canonical two-flow declaration.
func desiredTwoFlowBridge(name string) config.OvsBridge {
	return config.OvsBridge{
		Name: name,
		Flows: []config.OvsFlow{
			testFlow("deny-ssh", 100, &config.OvsMatch{IPProto: "tcp", TCPDst: intPtr(22)}, symbol("drop")),
			testFlow("default-normal", 10, nil, symbol("normal")),
		},
	}
}

func installedTwoFlows(prefix uint16) []LiveFlow {
	return []LiveFlow{
		testInstalledFlow(prefix, "deny-ssh", 100, "tcp,tp_dst=22", "drop"),
		testInstalledFlow(prefix, "default-normal", 10, "", "NORMAL"),
	}
}

func TestPlanFreshBridgeCreatesBridgeAndFlows(t *testing.T) {
	t.Parallel()
	prefix := testPrefixValue(t)
	desired := testDesiredConfig(config.OvsBridge{
		Name:       "ovslab0",
		FailMode:   "secure",
		DatapathID: "0000000000000001",
		Flows:      desiredTwoFlowBridge("ovslab0").Flows,
	})
	steps, err := NewReconciler().Plan(desired, testLiveState())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if got := countChanged(steps); got != 2 {
		t.Fatalf("changed steps = %d, want 2 (create_bridge + reconcile_flows)", got)
	}
	create := findStep(steps, "create_bridge", "ovslab0")
	if create == nil || !create.Changed {
		t.Fatalf("missing changed create_bridge step: %+v", steps)
	}
	if !strings.Contains(create.Summary, "fail-mode=secure") || !strings.Contains(create.Summary, "datapath_id=0000000000000001") {
		t.Errorf("create_bridge summary = %q, want fail_mode and datapath_id", create.Summary)
	}
	flows := findStep(steps, "reconcile_flows", "ovslab0")
	if flows == nil || !flows.Changed {
		t.Fatalf("missing changed reconcile_flows step: %+v", steps)
	}
	if want := "add=2 update=0 orphaned=0 foreign=0"; flows.Summary != want {
		t.Errorf("flows summary = %q, want %q", flows.Summary, want)
	}
	// Bridge creation must precede flow reconciliation.
	if indexOfKind(steps, "create_bridge") >= indexOfKind(steps, "reconcile_flows") {
		t.Error("create_bridge must execute before reconcile_flows")
	}
	// Every added flow carries the prototype cookie.
	actions := computeActionMap(t, desired, testLiveState())
	commands := actions["reconcile_flows"].commands
	if line := commandContaining(commands, "add-flow", "ovslab0", "cookie="+FormatCookie(CookieFor(prefix, "deny-ssh"))); line == "" {
		t.Errorf("missing add-flow with deny-ssh cookie; commands=%v", commands)
	}
}

func indexOfKind(steps []plan.OVSStep, kind string) int {
	for i, step := range steps {
		if step.Kind == kind {
			return i
		}
	}
	return -1
}

func TestPlanIsIdempotentAgainstInstalledState(t *testing.T) {
	t.Parallel()
	prefix := testPrefixValue(t)
	live := testLiveBridge("", "ovslab0", true)
	live.Flows = installedTwoFlows(prefix)
	desired := testDesiredConfig(desiredTwoFlowBridge("ovslab0"))
	steps, err := NewReconciler().Plan(desired, testBridgeState(live))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(steps) != 0 || countChanged(steps) != 0 {
		t.Fatalf("re-plan against reconciled state produced %d step(s) (%d changed); want none: %+v",
			len(steps), countChanged(steps), steps)
	}
}

func TestPlanDetectsActionChangeAsUpdate(t *testing.T) {
	t.Parallel()
	prefix := testPrefixValue(t)
	live := testLiveBridge("", "ovslab0", true)
	live.Flows = []LiveFlow{
		testInstalledFlow(prefix, "deny-ssh", 100, "tcp,tp_dst=22", "NORMAL"), // drift: drop -> normal
		testInstalledFlow(prefix, "default-normal", 10, "", "NORMAL"),
	}
	desired := testDesiredConfig(desiredTwoFlowBridge("ovslab0"))
	steps, err := NewReconciler().Plan(desired, testBridgeState(live))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if countChanged(steps) != 1 {
		t.Fatalf("changed steps = %d, want 1: %+v", countChanged(steps), steps)
	}
	flows := findStep(steps, "reconcile_flows", "ovslab0")
	if want := "add=0 update=1 orphaned=0 foreign=0"; flows.Summary != want {
		t.Errorf("flows summary = %q, want %q", flows.Summary, want)
	}
	// An action change is delete-by-cookie then add, never add+delete.
	commands := computeActionMap(t, desired, testBridgeState(live))["reconcile_flows"].commands
	if len(commands) != 2 {
		t.Fatalf("commands = %v, want 2 (del + add)", commands)
	}
	if line := commandContaining(commands, "del-flows", "cookie="+FormatCookie(CookieFor(prefix, "deny-ssh"))+"/-1"); line == "" {
		t.Errorf("missing del-flows for drifted cookie: %v", commands)
	}
}

func TestPlanRemovesOrphanedFlowByCookie(t *testing.T) {
	t.Parallel()
	prefix := testPrefixValue(t)
	live := testLiveBridge("", "ovslab0", true)
	live.Flows = installedTwoFlows(prefix)
	desired := testDesiredConfig(config.OvsBridge{
		Name:  "ovslab0",
		Flows: []config.OvsFlow{testFlow("default-normal", 10, nil, symbol("normal"))},
	})
	steps, err := NewReconciler().Plan(desired, testBridgeState(live))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	flows := findStep(steps, "reconcile_flows", "ovslab0")
	if want := "add=0 update=0 orphaned=1 foreign=0"; flows.Summary != want {
		t.Errorf("flows summary = %q, want %q", flows.Summary, want)
	}
	commands := computeActionMap(t, desired, testBridgeState(live))["reconcile_flows"].commands
	if line := commandContaining(commands, "del-flows", "cookie="+FormatCookie(CookieFor(prefix, "deny-ssh"))+"/-1"); line == "" {
		t.Errorf("missing orphan del-flows: %v", commands)
	}
}

func TestPlanForeignFlowAndCookieZeroAreUntouched(t *testing.T) {
	t.Parallel()
	prefix := testPrefixValue(t)
	live := testLiveBridge("", "ovslab0", true)
	live.Flows = append(installedTwoFlows(prefix),
		testForeignFlow(0xdeadbeef00000001, 500, "ip,nw_dst=10.0.0.1", "drop"),
		testTableMissFlow(),
	)
	desired := testDesiredConfig(desiredTwoFlowBridge("ovslab0"))
	steps, err := NewReconciler().Plan(desired, testBridgeState(live))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if countChanged(steps) != 0 {
		t.Fatalf("foreign/table-miss flows caused changes: %+v", steps)
	}
	flows := findStep(steps, "reconcile_flows", "ovslab0")
	if flows == nil {
		t.Fatalf("missing observational reconcile_flows step carrying foreign warning: %+v", steps)
	}
	if want := "add=0 update=0 orphaned=0 foreign=1"; flows.Summary != want {
		t.Errorf("flows summary = %q, want %q (cookie 0 must not count as foreign)", flows.Summary, want)
	}
	if !hasWarning(flows.Warnings, "1 foreign flow(s) on bridge ovslab0 are outside the lxm cookie range and were left untouched") {
		t.Errorf("warnings = %v, want foreign-flow warning", flows.Warnings)
	}
	// No command may mention the foreign cookie.
	for _, warning := range CollectWarnings(steps) {
		if strings.Contains(warning, "deadbeef") {
			t.Errorf("warning leaks foreign cookie: %q", warning)
		}
	}
}

func hasWarning(warnings []string, want string) bool {
	for _, warning := range warnings {
		if strings.Contains(warning, want) {
			return true
		}
	}
	return false
}

func TestPlanCookieCollisionIsConfigError(t *testing.T) {
	t.Parallel()
	// plumless and buckeroo have the same crc32 (0x4ddb0c25).
	desired := testDesiredConfig(config.OvsBridge{
		Name: "ovslab0",
		Flows: []config.OvsFlow{
			testFlow("plumless", 100, &config.OvsMatch{ICMP: true}, symbol("drop")),
			testFlow("buckeroo", 90, &config.OvsMatch{ICMP: true}, symbol("drop")),
		},
	})
	_, err := NewReconciler().Plan(desired, testLiveState())
	if err == nil {
		t.Fatal("Plan accepted two flow ids with the same cookie")
	}
	var configErr *ConfigError
	if !errors.As(err, &configErr) {
		t.Fatalf("error type = %T, want *ConfigError", err)
	}
	if !strings.Contains(err.Error(), "same cookie") {
		t.Errorf("error = %v, want cookie-collision explanation", err)
	}
}

func TestPlanImmutableDriftIsHardError(t *testing.T) {
	t.Parallel()
	live := testLiveBridge("", "ovslab0", true)
	live.FailMode = "standalone"
	desired := testDesiredConfig(config.OvsBridge{Name: "ovslab0", FailMode: "secure"})
	if _, err := NewReconciler().Plan(desired, testBridgeState(live)); err == nil {
		t.Fatal("Plan accepted fail_mode drift on an existing bridge")
	} else if !strings.Contains(err.Error(), "fail_mode is immutable") {
		t.Errorf("error = %v, want fail_mode immutability", err)
	}

	live.DatapathID = "00000000000000ff"
	desired = testDesiredConfig(config.OvsBridge{Name: "ovslab0", DatapathID: "0000000000000001"})
	if _, err := NewReconciler().Plan(desired, testBridgeState(live)); err == nil {
		t.Fatal("Plan accepted datapath_id drift on an existing bridge")
	} else if !strings.Contains(err.Error(), "datapath_id is immutable") {
		t.Errorf("error = %v, want datapath_id immutability", err)
	}
}

func TestPlanWarnsUnmarkedExistingBridge(t *testing.T) {
	t.Parallel()
	prefix := testPrefixValue(t)
	live := testLiveBridge("", "ovslab0", false) // exists, no lxm-managed marker
	live.Flows = installedTwoFlows(prefix)
	desired := testDesiredConfig(desiredTwoFlowBridge("ovslab0"))
	steps, err := NewReconciler().Plan(desired, testBridgeState(live))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if countChanged(steps) != 0 {
		t.Fatalf("unmarked bridge with matching flows caused changes: %+v", steps)
	}
	step := findStep(steps, "update_bridge", "ovslab0")
	if step == nil {
		t.Fatalf("missing ownership warning step: %+v", steps)
	}
	if !hasWarning(step.Warnings, "is not marked lxm-managed") || !hasWarning(step.Warnings, "Incus") {
		t.Errorf("warnings = %v, want ownership warning", step.Warnings)
	}
}

func TestPlanWarnsUndeclaredManagedBridge(t *testing.T) {
	t.Parallel()
	live := testLiveBridge("", "oldlab0", true)
	steps, err := NewReconciler().Plan(testDesiredConfig(), testBridgeState(live))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	step := findStep(steps, "delete_bridge", "oldlab0")
	if step == nil {
		t.Fatalf("missing unmanaged-by-omission warning step: %+v", steps)
	}
	if step.Changed {
		t.Error("delete_bridge observation must have Changed=false (lxm never deletes OVS bridges)")
	}
	if !hasWarning(step.Warnings, "no longer declared") || !hasWarning(step.Warnings, "left in place") {
		t.Errorf("warnings = %v, want left-in-place warning", step.Warnings)
	}
}

func TestPlanL3CreatesPortAddressAndRoutes(t *testing.T) {
	t.Parallel()
	live := testLiveBridge("", "ovslab0", true)
	desired := testDesiredConfig(config.OvsBridge{
		Name: "ovslab0",
		L3Ports: []config.OvsL3Port{{
			Name:   "r1",
			IPv4:   "10.90.1.1/24",
			Routes: []config.OvsL3Route{{To: "10.90.2.0/24", Via: "10.90.1.2"}},
		}},
	})
	act := computeActionMap(t, desired, testBridgeState(live))["reconcile_l3"]
	if act == nil || !act.changed {
		t.Fatalf("reconcile_l3 action = %+v, want changed", act)
	}
	if want := "ports=+1 ~0 addrs=1 routes=1"; act.summary != want {
		t.Errorf("summary = %q, want %q", act.summary, want)
	}
	for _, want := range [][]string{
		{"add-port", "ovslab0", "r1", "type=internal"},
		{"ip link set r1 up"},
		{"ip addr replace 10.90.1.1/24 dev r1"},
		{"ip route replace 10.90.2.0/24 via 10.90.1.2 dev r1"},
	} {
		if line := commandContaining(act.commands, want...); line == "" {
			t.Errorf("missing command containing %v; got %v", want, act.commands)
		}
	}
}

func TestPlanL3AddressAndRouteDrift(t *testing.T) {
	t.Parallel()
	live := testLiveBridge("", "ovslab0", true)
	live.Ports = []string{"r1"}
	live.PortTypes["r1"] = "internal"
	live.PortNumbers["r1"] = 1
	live.Addresses["r1"] = []string{"10.90.9.1/24"}
	live.Routes["r1"] = nil
	desired := testDesiredConfig(config.OvsBridge{
		Name: "ovslab0",
		L3Ports: []config.OvsL3Port{{
			Name:   "r1",
			IPv4:   "10.90.1.1/24",
			Routes: []config.OvsL3Route{{To: "10.90.2.0/24", Via: "10.90.1.2"}},
		}},
	})
	act := computeActionMap(t, desired, testBridgeState(live))["reconcile_l3"]
	if act == nil || !act.changed {
		t.Fatalf("reconcile_l3 action = %+v, want changed", act)
	}
	for _, want := range [][]string{
		{"ip addr replace 10.90.1.1/24 dev r1"},
		{"ip addr del 10.90.9.1/24 dev r1"},
		{"ip route replace 10.90.2.0/24 via 10.90.1.2 dev r1"},
	} {
		if line := commandContaining(act.commands, want...); line == "" {
			t.Errorf("missing command containing %v; got %v", want, act.commands)
		}
	}
	if line := commandContaining(act.commands, "add-port"); line != "" {
		t.Errorf("existing port must not be re-added: %v", act.commands)
	}
}

func TestPlanL3UndeclaredInternalPortIsWarned(t *testing.T) {
	t.Parallel()
	live := testLiveBridge("", "ovslab0", true)
	live.Ports = []string{"oldp"}
	live.PortTypes["oldp"] = "internal"
	desired := testDesiredConfig(config.OvsBridge{Name: "ovslab0"})
	steps, err := NewReconciler().Plan(desired, testBridgeState(live))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if countChanged(steps) != 0 {
		t.Fatalf("undeclared internal port caused changes: %+v", steps)
	}
	step := findStep(steps, "reconcile_l3", "ovslab0")
	if step == nil || !hasWarning(step.Warnings, "not declared; left in place") {
		t.Fatalf("missing internal-port warning: %+v", steps)
	}
}

func TestPlanL3RefusesForeignPortCollision(t *testing.T) {
	t.Parallel()
	live := testLiveBridge("", "ovslab0", true)
	live.Ports = []string{"r1"}
	live.PortTypes["r1"] = "" // physical/foreign port
	desired := testDesiredConfig(config.OvsBridge{
		Name:    "ovslab0",
		L3Ports: []config.OvsL3Port{{Name: "r1", IPv4: "10.90.1.1/24"}},
	})
	_, err := NewReconciler().Plan(desired, testBridgeState(live))
	if err == nil || !strings.Contains(err.Error(), "refusing to hijack a foreign port") {
		t.Fatalf("Plan error = %v, want foreign-port refusal", err)
	}
}

func TestPlanMirrorCreate(t *testing.T) {
	t.Parallel()
	live := testLiveBridge("", "ovslab0", true)
	live.Ports = []string{"span1"}
	live.PortTypes["span1"] = ""
	desired := testDesiredConfig(config.OvsBridge{
		Name:    "ovslab0",
		Mirrors: []config.OvsMirror{{Name: "span0", SelectAll: true, OutputPort: "span1"}},
	})
	act := computeActionMap(t, desired, testBridgeState(live))["reconcile_mirrors"]
	if act == nil || !act.changed {
		t.Fatalf("reconcile_mirrors action = %+v, want changed", act)
	}
	if line := commandContaining(act.commands, "--id=@mirror", "create", "Mirror", "name=span0", "select_all=true", "output_port="+portUUIDPlaceholder("span1"), "add", "Bridge", "ovslab0", "mirrors", "@mirror"); line == "" {
		t.Errorf("missing Mirror create command: %v", act.commands)
	}
}

func TestPlanMirrorDriftRecreates(t *testing.T) {
	t.Parallel()
	live := testLiveBridge("", "ovslab0", true)
	live.Ports = []string{"span1", "span2"}
	live.PortTypes["span1"] = ""
	live.PortTypes["span2"] = ""
	live.Mirrors["span0"] = LiveMirror{UUID: "11111111-1111-1111-1111-111111111111", Name: "span0", SelectAll: true, OutputPort: "span1"}
	desired := testDesiredConfig(config.OvsBridge{
		Name:    "ovslab0",
		Mirrors: []config.OvsMirror{{Name: "span0", SelectAll: true, OutputPort: "span2"}},
	})
	act := computeActionMap(t, desired, testBridgeState(live))["reconcile_mirrors"]
	if act == nil || !act.changed {
		t.Fatalf("reconcile_mirrors action = %+v, want changed", act)
	}
	if line := commandContaining(act.commands, "remove", "Bridge", "ovslab0", "mirrors", "11111111-1111-1111-1111-111111111111"); line == "" {
		t.Errorf("missing mirror detach command: %v", act.commands)
	}
	if line := commandContaining(act.commands, "destroy", "Mirror", "11111111-1111-1111-1111-111111111111"); line == "" {
		t.Errorf("missing mirror destroy command: %v", act.commands)
	}
	if line := commandContaining(act.commands, "create", "Mirror", "output_port="+portUUIDPlaceholder("span2")); line == "" {
		t.Errorf("missing mirror recreate command: %v", act.commands)
	}
}

func TestPlanMirrorMissingPortIsConfigError(t *testing.T) {
	t.Parallel()
	live := testLiveBridge("", "ovslab0", true)
	desired := testDesiredConfig(config.OvsBridge{
		Name:    "ovslab0",
		Mirrors: []config.OvsMirror{{Name: "span0", SelectAll: true, OutputPort: "ghost"}},
	})
	_, err := NewReconciler().Plan(desired, testBridgeState(live))
	if err == nil || !strings.Contains(err.Error(), "is not attached to the bridge") {
		t.Fatalf("Plan error = %v, want missing mirror port error", err)
	}
}

func TestPlanMirrorUndeclaredIsWarned(t *testing.T) {
	t.Parallel()
	live := testLiveBridge("", "ovslab0", true)
	live.Mirrors["oldspan"] = LiveMirror{UUID: "22222222-2222-2222-2222-222222222222", Name: "oldspan", SelectAll: true, OutputPort: "p1"}
	desired := testDesiredConfig(config.OvsBridge{Name: "ovslab0"})
	steps, err := NewReconciler().Plan(desired, testBridgeState(live))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if countChanged(steps) != 0 {
		t.Fatalf("undeclared mirror caused changes: %+v", steps)
	}
	step := findStep(steps, "reconcile_mirrors", "ovslab0")
	if step == nil || !hasWarning(step.Warnings, "left in place") {
		t.Fatalf("missing undeclared-mirror warning: %+v", steps)
	}
}

func TestPlanQoSDriftAndClearBurst(t *testing.T) {
	t.Parallel()
	live := testLiveBridge("", "ovslab0", true)
	live.Ports = []string{"p1"}
	live.PortTypes["p1"] = ""
	desired := testDesiredConfig(config.OvsBridge{
		Name: "ovslab0",
		QoS:  []config.OvsQoS{{Port: "p1", IngressPolicingRate: 1000, IngressPolicingBurst: intPtr(100)}},
	})
	act := computeActionMap(t, desired, testBridgeState(live))["reconcile_qos"]
	if act == nil || !act.changed {
		t.Fatalf("reconcile_qos action = %+v, want changed", act)
	}
	if line := commandContaining(act.commands, "set", "Interface", "p1", "ingress_policing_rate=1000", "ingress_policing_burst=100"); line == "" {
		t.Errorf("missing policing set command: %v", act.commands)
	}

	live.QoS["p1"] = QoSState{Rate: 1000, Burst: 100}
	desired.Bridges[0].QoS[0].IngressPolicingBurst = nil
	act = computeActionMap(t, desired, testBridgeState(live))["reconcile_qos"]
	if act == nil || !act.changed {
		t.Fatalf("reconcile_qos action = %+v, want changed on cleared burst", act)
	}
	if line := commandContaining(act.commands, "set", "Interface", "p1", "ingress_policing_rate=1000", "ingress_policing_burst=0"); line == "" {
		t.Errorf("missing burst clear command: %v", act.commands)
	}
}

func TestPlanQoSUndeclaredIsWarned(t *testing.T) {
	t.Parallel()
	live := testLiveBridge("", "ovslab0", true)
	live.Ports = []string{"p1"}
	live.PortTypes["p1"] = ""
	live.QoS["p1"] = QoSState{Rate: 500, Burst: 10}
	desired := testDesiredConfig(config.OvsBridge{Name: "ovslab0"})
	steps, err := NewReconciler().Plan(desired, testBridgeState(live))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	step := findStep(steps, "reconcile_qos", "ovslab0")
	if step == nil || !hasWarning(step.Warnings, "left in place") {
		t.Fatalf("missing undeclared-QoS warning: %+v", steps)
	}
}

// TestPlanLocalPortDeclarationOnNewBridge is the regression test for issue
// #41: declaring the bridge's own local port as an l3_port must reconcile
// addresses/routes only. OVS creates that port with the bridge, so emitting
// `ovs-vsctl add-port <br> <br>` makes apply fail with
// "cannot create a port named <br> because a bridge named <br> already exists".
func TestPlanLocalPortDeclarationOnNewBridge(t *testing.T) {
	t.Parallel()
	desired := testDesiredConfig(config.OvsBridge{
		Name:    "ovslab0",
		L3Ports: []config.OvsL3Port{{Name: "ovslab0", IPv4: "10.90.1.1/24", Routes: []config.OvsL3Route{{To: "0.0.0.0/0", Via: "10.90.1.254"}}}},
	})
	steps, err := NewReconciler().Plan(desired, testLiveState())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	l3 := findStep(steps, "reconcile_l3", "ovslab0")
	if l3 == nil || !l3.Changed {
		t.Fatalf("missing changed reconcile_l3 step: %+v", steps)
	}
	actions := computeActionMap(t, desired, testLiveState())
	commands := actions["reconcile_l3"].commands
	if line := commandContaining(commands, "add-port", "ovslab0", "ovslab0"); line != "" {
		t.Errorf("local-port declaration must not emit add-port: %q", line)
	}
	if line := commandContaining(commands, "ip", "link", "set", "ovslab0", "up"); line == "" {
		t.Errorf("missing local-port link-up command: %v", commands)
	}
	if line := commandContaining(commands, "ip", "addr", "replace", "10.90.1.1/24", "dev", "ovslab0"); line == "" {
		t.Errorf("missing local-port address command: %v", commands)
	}
	if line := commandContaining(commands, "ip", "route", "replace", "0.0.0.0/0", "via", "10.90.1.254", "dev", "ovslab0"); line == "" {
		t.Errorf("missing local-port route command: %v", commands)
	}
	// The local port exists with the bridge, so the summary must report an
	// update, not a port addition (it would read ports=+1 otherwise).
	if summary := actions["reconcile_l3"].summary; !strings.Contains(summary, "ports=+0 ~1") {
		t.Errorf("local-port summary = %q, want ports=+0 ~1", summary)
	}
	// The bridge must be created before the local port is brought up/configured.
	if indexOfKind(steps, "create_bridge") >= indexOfKind(steps, "reconcile_l3") {
		t.Error("create_bridge must execute before reconcile_l3")
	}
}

// TestPlanLocalPortLookAlikeStillAddsPort proves the local-port special case is
// exact-name equality, not a prefix match: a genuine port whose name merely
// starts with the bridge name must still get its add-port command.
func TestPlanLocalPortLookAlikeStillAddsPort(t *testing.T) {
	t.Parallel()
	desired := testDesiredConfig(config.OvsBridge{
		Name:    "ovslab0",
		L3Ports: []config.OvsL3Port{{Name: "ovslab0-p1", IPv4: "10.90.1.1/24"}},
	})
	actions := computeActionMap(t, desired, testLiveState())
	if line := commandContaining(actions["reconcile_l3"].commands, "add-port", "ovslab0", "ovslab0-p1"); line == "" {
		t.Errorf("look-alike port must still be added: %v", actions["reconcile_l3"].commands)
	}
}

// TestPlanLocalPortDeclarationOnExistingBridge proves the declaration is a
// no-op when the local port already carries the declared address, and that no
// add-port is planned on the update path either.
func TestPlanLocalPortDeclarationOnExistingBridge(t *testing.T) {
	t.Parallel()
	live := testLiveBridge("", "ovslab0", true)
	live.Ports = []string{"ovslab0"}
	live.PortTypes["ovslab0"] = "internal"
	live.Addresses["ovslab0"] = []string{"10.90.1.1/24"}
	live.Routes["ovslab0"] = []LiveRoute{{To: "0.0.0.0/0", Via: "10.90.1.254"}}
	desired := testDesiredConfig(config.OvsBridge{
		Name:    "ovslab0",
		L3Ports: []config.OvsL3Port{{Name: "ovslab0", IPv4: "10.90.1.1/24", Routes: []config.OvsL3Route{{To: "0.0.0.0/0", Via: "10.90.1.254"}}}},
	})
	steps, err := NewReconciler().Plan(desired, testBridgeState(live))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if got := countChanged(steps); got != 0 {
		t.Fatalf("changed steps = %d, want 0 for an already-reconciled local port: %+v", got, steps)
	}
}

func TestPlanNetFlowAndSFlow(t *testing.T) {
	t.Parallel()
	live := testLiveBridge("", "ovslab0", true)
	desired := testDesiredConfig(config.OvsBridge{
		Name:    "ovslab0",
		NetFlow: &config.OvsNetFlow{Targets: []string{"10.0.0.5:2055"}, ActiveTimeout: intPtr(60)},
		SFlow:   &config.OvsSFlow{Targets: []string{"10.0.0.5:6343"}, Sampling: intPtr(400), Polling: intPtr(60)},
	})
	actions := computeActionMap(t, desired, testBridgeState(live))
	netflow := actions["reconcile_netflow"]
	if netflow == nil || !netflow.changed {
		t.Fatalf("reconcile_netflow action = %+v, want changed", netflow)
	}
	if line := commandContaining(netflow.commands, "--id=@netflow", "create", "NetFlow", `targets=["10.0.0.5:2055"]`, "active_timeout=60", "set", "Bridge", "ovslab0", "netflow=@netflow"); line == "" {
		t.Errorf("missing NetFlow create command: %v", netflow.commands)
	}
	sflow := actions["reconcile_sflow"]
	if sflow == nil || !sflow.changed {
		t.Fatalf("reconcile_sflow action = %+v, want changed", sflow)
	}
	if line := commandContaining(sflow.commands, "--id=@sflow", "create", "sFlow", "agent=ovslab0", `targets=["10.0.0.5:6343"]`, "sampling=400", "polling=60", "set", "Bridge", "ovslab0", "sflow=@sflow"); line == "" {
		t.Errorf("missing sFlow create command: %v", sflow.commands)
	}

	// Drift: different collector means recreate (non-root table GCs the old row).
	live.NetFlow = &NetFlowState{Targets: []string{"10.0.0.6:2055"}, ActiveTimeout: 60}
	live.SFlow = &SFlowState{Targets: []string{"10.0.0.6:6343"}, Sampling: 400, Polling: 60}
	actions = computeActionMap(t, desired, testBridgeState(live))
	if actions["reconcile_netflow"].summary == "" || !strings.Contains(actions["reconcile_netflow"].summary, "update targets=10.0.0.5:2055") {
		t.Errorf("netflow summary = %q, want update", actions["reconcile_netflow"].summary)
	}
	if !strings.Contains(actions["reconcile_sflow"].summary, "update targets=10.0.0.5:6343") {
		t.Errorf("sflow summary = %q, want update", actions["reconcile_sflow"].summary)
	}

	// Multiple collectors must be rendered as a bracketed, quoted set; a bare
	// comma-joined value is parsed by ovs-vsctl as a broken map key (issue #41).
	multi := testDesiredConfig(config.OvsBridge{
		Name:    "ovslab0",
		NetFlow: &config.OvsNetFlow{Targets: []string{"10.0.0.5:2055", "10.0.0.6:2055"}},
		SFlow:   &config.OvsSFlow{Targets: []string{"10.0.0.5:6343", "10.0.0.6:6343"}},
	})
	live.NetFlow = nil
	live.SFlow = nil
	actions = computeActionMap(t, multi, testBridgeState(live))
	if line := commandContaining(actions["reconcile_netflow"].commands, "--id=@netflow", "create", "NetFlow", `targets=["10.0.0.5:2055","10.0.0.6:2055"]`); line == "" {
		t.Errorf("multi-target NetFlow command missing the quoted set: %v", actions["reconcile_netflow"].commands)
	}
	if line := commandContaining(actions["reconcile_sflow"].commands, "--id=@sflow", "create", "sFlow", "agent=ovslab0", `targets=["10.0.0.5:6343","10.0.0.6:6343"]`); line == "" {
		t.Errorf("multi-target sFlow command missing the quoted set: %v", actions["reconcile_sflow"].commands)
	}
}

// TestOvsSetOfStrings pins the OVS CLI value encoding for set-of-strings
// columns: collector targets are host:port and ':' must not be parsed as the
// map key/value separator (issue #41).
func TestOvsSetOfStrings(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   []string
		want string
	}{
		{in: []string{"10.0.0.5:2055"}, want: `["10.0.0.5:2055"]`},
		{in: []string{"10.0.0.5:2055", "10.0.0.6:2055"}, want: `["10.0.0.5:2055","10.0.0.6:2055"]`},
		{in: []string{"[2001:db8::1]:2055"}, want: `["[2001:db8::1]:2055"]`},
	}
	for _, tc := range cases {
		if got := ovsSetOfStrings(tc.in); got != tc.want {
			t.Errorf("ovsSetOfStrings(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestPlanUndeclaredTelemetryIsWarned(t *testing.T) {
	t.Parallel()
	live := testLiveBridge("", "ovslab0", true)
	live.NetFlow = &NetFlowState{Targets: []string{"10.0.0.5:2055"}}
	live.SFlow = &SFlowState{Targets: []string{"10.0.0.5:6343"}}
	desired := testDesiredConfig(config.OvsBridge{Name: "ovslab0"})
	steps, err := NewReconciler().Plan(desired, testBridgeState(live))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if countChanged(steps) != 0 {
		t.Fatalf("undeclared telemetry caused changes: %+v", steps)
	}
	if step := findStep(steps, "reconcile_netflow", "ovslab0"); step == nil || !hasWarning(step.Warnings, "no longer declared") {
		t.Fatalf("missing undeclared NetFlow warning: %+v", steps)
	}
	if step := findStep(steps, "reconcile_sflow", "ovslab0"); step == nil || !hasWarning(step.Warnings, "no longer declared") {
		t.Fatalf("missing undeclared sFlow warning: %+v", steps)
	}
}

func TestPlanInvalidMatchIsConfigError(t *testing.T) {
	t.Parallel()
	desired := testDesiredConfig(config.OvsBridge{
		Name: "ovslab0",
		Flows: []config.OvsFlow{
			testFlow("bad-flow", 100, &config.OvsMatch{TCPDst: intPtr(22), UDPDst: intPtr(53)}, symbol("drop")),
		},
	})
	_, err := NewReconciler().Plan(desired, testLiveState())
	if err == nil {
		t.Fatal("Plan accepted a contradictory match")
	}
	var configErr *ConfigError
	if !errors.As(err, &configErr) {
		t.Fatalf("error type = %T, want *ConfigError", err)
	}
}

func TestPlanRawActionWarning(t *testing.T) {
	t.Parallel()
	desired := testDesiredConfig(config.OvsBridge{
		Name: "ovslab0",
		Flows: []config.OvsFlow{
			{
				ID:       "raw-ct",
				Priority: 100,
				Match:    &config.OvsMatch{CTState: "-trk", IP: true},
				Actions:  []config.OvsAction{{RawText: "ct(table=0)"}},
			},
		},
	})
	steps, err := NewReconciler().Plan(desired, testLiveState())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	flows := findStep(steps, "reconcile_flows", "ovslab0")
	if !hasWarning(flows.Warnings, "flow raw-ct uses raw actions; modelled actions are preferred") {
		t.Errorf("warnings = %v, want raw-action warning", flows.Warnings)
	}
}

func TestPlanStepsAreSortedByKindOrder(t *testing.T) {
	t.Parallel()
	live := testLiveState(testLiveBridge("", "brb", true), testLiveBridge("", "bra", true))
	desired := testDesiredConfig(
		config.OvsBridge{Name: "brb", Flows: []config.OvsFlow{testFlow("deny-ssh", 100, &config.OvsMatch{ICMP: true}, symbol("drop"))}},
		config.OvsBridge{Name: "bra", L3Ports: []config.OvsL3Port{{Name: "r1", IPv4: "10.90.1.1/24"}}},
	)
	steps, err := NewReconciler().Plan(desired, live)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	last := -1
	for _, step := range steps {
		order := plan.OVSStepKindOrder(step.Kind)
		if order < last {
			t.Fatalf("steps not sorted by OVSStepKindOrder: %+v", steps)
		}
		last = order
	}
}

func TestCollectWarningsDeduplicates(t *testing.T) {
	t.Parallel()
	steps := []plan.OVSStep{
		{Kind: "reconcile_flows", Warnings: []string{"same", "first"}},
		{Kind: "reconcile_l3", Warnings: []string{"same"}},
	}
	warnings := CollectWarnings(steps)
	if len(warnings) != 2 || warnings[0] != "same" || warnings[1] != "first" {
		t.Errorf("CollectWarnings = %v, want [same first]", warnings)
	}
}

// TestPlanWarnsForeignPortsOnUnmarkedBridge covers the second ownership risk:
// an existing bridge that lxm did not mark and whose ports lxm did not declare
// must be reported, and must generate no mutation.
func TestPlanWarnsForeignPortsOnUnmarkedBridge(t *testing.T) {
	t.Parallel()
	live := testLiveBridge("", "incusbr0", false)
	live.Ports = []string{"veth123", "veth456"}
	live.PortTypes["veth123"] = ""
	live.PortTypes["veth456"] = ""
	desired := testDesiredConfig(config.OvsBridge{Name: "incusbr0"})
	steps, err := NewReconciler().Plan(desired, testBridgeState(live))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if countChanged(steps) != 0 {
		t.Fatalf("foreign ports on an unmarked bridge caused changes: %+v", steps)
	}
	step := findStep(steps, "update_bridge", "incusbr0")
	if step == nil || !hasWarning(step.Warnings, "may be owned by Incus") {
		t.Fatalf("missing ownership warning: %+v", steps)
	}
}
