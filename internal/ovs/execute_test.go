package ovs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/plan"
)

func testExecutor(t *testing.T, runner *testRunner) *Executor {
	t.Helper()
	return NewExecutor(NewClientWithRunner(runner, nil))
}

// TestExecutorEmitsExactCommandsForCreateAndFlows proves the apply surface
// emits exactly the OVS commands the reconciler planned (OVS-SPEC §7.3).
func TestExecutorEmitsExactCommandsForCreateAndFlows(t *testing.T) {
	t.Parallel()
	prefix := testPrefixValue(t)
	desired := testDesiredConfig(desiredTwoFlowBridge("ovslab0"))
	live := testLiveState()
	steps, err := NewReconciler().Plan(desired, live)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	runner := newTestRunner(nil)
	results, err := testExecutor(t, runner).apply(context.Background(), steps, desired, live)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("results = %d, want 2: %+v", len(results), results)
	}

	got := runner.recordedCommands()
	want := []string{
		"ovs-vsctl add-br ovslab0 -- set Bridge ovslab0 other-config:lxm-managed=true",
		"ovs-ofctl add-flow ovslab0 cookie=" + FormatCookie(CookieFor(prefix, "deny-ssh")) + ",priority=100,tcp,tp_dst=22,actions=drop",
		"ovs-ofctl add-flow ovslab0 cookie=" + FormatCookie(CookieFor(prefix, "default-normal")) + ",priority=10,actions=normal",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("executed commands:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if results[0].Kind != "create_bridge" || results[1].Kind != "reconcile_flows" {
		t.Errorf("results order = %s, %s; want create_bridge then reconcile_flows", results[0].Kind, results[1].Kind)
	}
	if len(results[1].Commands) != 2 {
		t.Errorf("flow result commands = %v, want 2", results[1].Commands)
	}
}

// TestExecutorIdempotentReapply proves a second apply against reconciled state
// emits no mutating command at all.
func TestExecutorIdempotentReapply(t *testing.T) {
	t.Parallel()
	prefix := testPrefixValue(t)
	desired := testDesiredConfig(desiredTwoFlowBridge("ovslab0"))

	// Plan against an empty datapath...
	steps, err := NewReconciler().Plan(desired, testLiveState())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	// ...then apply when the datapath already matches (fresh observation).
	reconciled := testLiveBridge("", "ovslab0", true)
	reconciled.Flows = installedTwoFlows(prefix)

	runner := newTestRunner(nil)
	results, err := testExecutor(t, runner).apply(context.Background(), steps, desired, testBridgeState(reconciled))
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if calls := runner.recordedCommands(); len(calls) != 0 {
		t.Fatalf("idempotent re-apply executed commands: %v", calls)
	}
	for _, result := range results {
		if !result.Skipped || result.Changed {
			t.Errorf("result = %+v, want skipped/unchanged", result)
		}
	}
}

// TestExecutorSkipsObservationalSteps proves Changed=false steps (which carry
// warnings only) are never executed.
func TestExecutorSkipsObservationalSteps(t *testing.T) {
	t.Parallel()
	prefix := testPrefixValue(t)
	live := testLiveBridge("", "ovslab0", true)
	live.Flows = append(installedTwoFlows(prefix),
		testForeignFlow(0xdeadbeef00000001, 500, "ip,nw_dst=10.0.0.1", "drop"))
	desired := testDesiredConfig(desiredTwoFlowBridge("ovslab0"))
	steps, err := NewReconciler().Plan(desired, testBridgeState(live))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(steps) == 0 {
		t.Fatal("expected an observational step carrying the foreign-flow warning")
	}
	runner := newTestRunner(nil)
	results, err := testExecutor(t, runner).apply(context.Background(), steps, desired, testBridgeState(live))
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if calls := runner.recordedCommands(); len(calls) != 0 {
		t.Fatalf("observational step executed commands: %v", calls)
	}
	for _, result := range results {
		if !result.Skipped {
			t.Errorf("result = %+v, want skipped", result)
		}
	}
}

// TestExecutorResolvesInPortPlaceholder proves named in_port matches are
// resolved to the live OpenFlow port number at execution time (port numbers are
// assigned when the port is attached, so they cannot be baked into the plan).
func TestExecutorResolvesInPortPlaceholder(t *testing.T) {
	t.Parallel()
	live := testLiveBridge("", "ovslab0", true)
	live.Ports = []string{"p1"}
	live.PortTypes["p1"] = "internal"
	live.PortNumbers["p1"] = 1
	desired := testDesiredConfig(config.OvsBridge{
		Name: "ovslab0",
		Flows: []config.OvsFlow{
			testFlow("deny-ssh", 100, &config.OvsMatch{InPort: "p1", IPProto: "tcp", TCPDst: intPtr(22)}, symbol("drop")),
		},
	})
	steps, err := NewReconciler().Plan(desired, testBridgeState(live))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	runner := newTestRunner(func(_ string, argv []string) (string, string, error) {
		if strings.Join(argv, " ") == "ovs-vsctl get Interface p1 ofport" {
			return "1\n", "", nil
		}
		return "", "", nil
	})
	results, err := testExecutor(t, runner).apply(context.Background(), steps, desired, testBridgeState(live))
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	calls := runner.recordedCommands()
	if len(calls) != 2 {
		t.Fatalf("recorded calls = %v, want lookup + add-flow", calls)
	}
	if calls[0] != "ovs-vsctl get Interface p1 ofport" {
		t.Errorf("first call = %q, want ofport lookup", calls[0])
	}
	if want := "in_port=1,tcp,tp_dst=22"; !strings.Contains(calls[1], want) {
		t.Errorf("add-flow = %q, want %q", calls[1], want)
	}
	var flowResult *Result
	for i := range results {
		if results[i].Kind == "reconcile_flows" {
			flowResult = &results[i]
		}
	}
	if flowResult == nil || len(flowResult.Commands) != 2 {
		t.Fatalf("flow result = %+v, want lookup + mutation", flowResult)
	}
	if flowResult.Commands[0] != calls[0] {
		t.Errorf("result.Commands[0] = %q, want lookup command %q", flowResult.Commands[0], calls[0])
	}
}

// TestExecutorResolvesMirrorPortUUID proves mirror port references are resolved
// to OVSDB UUIDs immediately before the create command runs.
func TestExecutorResolvesMirrorPortUUID(t *testing.T) {
	t.Parallel()
	live := testLiveBridge("", "ovslab0", true)
	live.Ports = []string{"span1"}
	live.PortTypes["span1"] = ""
	desired := testDesiredConfig(config.OvsBridge{
		Name:    "ovslab0",
		Mirrors: []config.OvsMirror{{Name: "span0", SelectAll: true, OutputPort: "span1"}},
	})
	steps, err := NewReconciler().Plan(desired, testBridgeState(live))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	runner := newTestRunner(func(_ string, argv []string) (string, string, error) {
		if strings.Join(argv, " ") == "ovs-vsctl get Port span1 _uuid" {
			return "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee\n", "", nil
		}
		return "", "", nil
	})
	if _, err := testExecutor(t, runner).apply(context.Background(), steps, desired, testBridgeState(live)); err != nil {
		t.Fatalf("apply: %v", err)
	}
	calls := runner.recordedCommands()
	if len(calls) != 2 {
		t.Fatalf("recorded calls = %v, want lookup + create Mirror", calls)
	}
	if calls[0] != "ovs-vsctl get Port span1 _uuid" {
		t.Errorf("first call = %q, want port UUID lookup", calls[0])
	}
	if !strings.Contains(calls[1], "output_port=aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee") {
		t.Errorf("create Mirror = %q, want resolved output_port UUID", calls[1])
	}
	if !strings.Contains(calls[1], "add Bridge ovslab0 mirrors @mirror") {
		t.Errorf("create Mirror = %q, want add-to-bridge command", calls[1])
	}
}

// TestExecutorFailureIsRunnerError proves command failures are reported with
// the host, command and stderr, classified for exit code 4.
func TestExecutorFailureIsRunnerError(t *testing.T) {
	t.Parallel()
	desired := testDesiredConfig(config.OvsBridge{Name: "ovslab0"})
	steps, err := NewReconciler().Plan(desired, testLiveState())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	runner := newTestRunner(func(_ string, argv []string) (string, string, error) {
		return "", "ovs-vsctl: database connection failed", fmt.Errorf("exit status 1")
	})
	results, err := testExecutor(t, runner).apply(context.Background(), steps, desired, testLiveState())
	if err == nil {
		t.Fatal("apply succeeded despite a failing command")
	}
	var runnerErr *RunnerError
	if !errors.As(err, &runnerErr) {
		t.Fatalf("error type = %T, want *RunnerError", err)
	}
	if runnerErr.Command == "" || !strings.Contains(runnerErr.Error(), "database connection failed") {
		t.Errorf("RunnerError = %+v, want command and stderr", runnerErr)
	}
	if len(results) != 1 || results[0].Error == "" {
		t.Errorf("results = %+v, want failing result with error text", results)
	}
}

func TestExecutorRequiresDesiredConfig(t *testing.T) {
	t.Parallel()
	executor := NewExecutor(NewClientWithRunner(newTestRunner(nil), nil))
	if results, err := executor.Apply(context.Background(), nil, nil); err != nil || len(results) != 0 {
		t.Fatalf("Apply with no steps = (%v, %v), want empty result and nil", results, err)
	}
	steps := []plan.OVSStep{{Kind: "create_bridge", Bridge: "ovslab0", Changed: true}}
	_, err := executor.Apply(context.Background(), steps, nil)
	if err == nil {
		t.Fatal("Apply without desired configuration succeeded")
	}
	var configErr *ConfigError
	if !errors.As(err, &configErr) {
		t.Fatalf("error type = %T, want *ConfigError", err)
	}
}
