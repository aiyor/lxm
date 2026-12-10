package routes

import (
	"errors"
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/config"
)

func TestManager_CreateThenConverge(t *testing.T) {
	t.Parallel()
	fib := newFibRunner()
	desired := testDesired(route("lab", "10.99.13.0/24", "10.30.1.107"))
	mgr := managerWithRunner(desired, fib)

	steps, warnings, err := mgr.Plan(t.Context())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(warnings) != 0 {
		t.Errorf("unexpected warnings: %v", warnings)
	}
	if len(steps) != 1 || steps[0].Kind != "create_route" || !steps[0].Changed {
		t.Fatalf("plan = %+v", steps)
	}

	before := fib.callCount()
	results, err := mgr.Apply(t.Context(), steps)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	executed := mutations(fib.recordedCommands()[before:])
	if len(results) != 1 || !results[0].Changed || results[0].Error != "" {
		t.Fatalf("results = %+v", results)
	}
	wantExecuted := []string{"ip route add 10.99.13.0/24 via 10.30.1.107 proto 88"}
	if strings.Join(executed, "\n") != strings.Join(wantExecuted, "\n") {
		t.Errorf("executed =\n%s\nwant\n%s", strings.Join(executed, "\n"), strings.Join(wantExecuted, "\n"))
	}
	if len(results[0].Commands) != 1 || results[0].Commands[0] != wantExecuted[0] {
		t.Errorf("recorded result commands = %v", results[0].Commands)
	}

	// Idempotent second plan: the route now exists with the lxm proto tag.
	steps, _, err = mgr.Plan(t.Context())
	if err != nil {
		t.Fatalf("second Plan: %v", err)
	}
	if len(steps) != 0 {
		t.Fatalf("second plan must be empty, got %+v", steps)
	}
}

func TestManager_UpdateConverges(t *testing.T) {
	t.Parallel()
	fib := newFibRunner()
	fib.seed("lab", &fibRoute{Dst: "10.99.13.0/24", Via: "10.30.1.9", Dev: "eno1", Proto: testProto})
	desired := testDesired(route("lab", "10.99.13.0/24", "10.30.1.107"))
	mgr := managerWithRunner(desired, fib)

	steps, _, err := mgr.Plan(t.Context())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(steps) != 1 || steps[0].Kind != "update_route" || len(steps[0].Diff) == 0 {
		t.Fatalf("plan = %+v", steps)
	}
	before := fib.callCount()
	results, err := mgr.Apply(t.Context(), steps)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	executed := mutations(fib.recordedCommands()[before:])
	want := []string{
		"ip route del 10.99.13.0/24 via 10.30.1.9 dev eno1 proto 88",
		"ip route add 10.99.13.0/24 via 10.30.1.107 proto 88",
	}
	if strings.Join(executed, "\n") != strings.Join(want, "\n") {
		t.Errorf("executed =\n%s\nwant\n%s", strings.Join(executed, "\n"), strings.Join(want, "\n"))
	}
	if len(results) != 1 || !results[0].Changed {
		t.Fatalf("results = %+v", results)
	}
	routes := fib.liveRoutes("lab")
	if len(routes) != 1 || routes[0].Via != "10.30.1.107" || routes[0].Proto != testProto {
		t.Fatalf("live routes after update = %+v", routes)
	}
}

func TestManager_DeleteOrphanKeepsUnrelatedRoutes(t *testing.T) {
	t.Parallel()
	fib := newFibRunner()
	fib.seed("lab",
		&fibRoute{Dst: "10.99.14.0/24", Via: "10.30.1.111", Dev: "eno1", Metric: 100, Proto: testProto},
		&fibRoute{Dst: "10.0.0.0/8", Via: "192.0.2.1", Proto: 2}, // unrelated kernel route
	)
	desired := testDesired(route("lab", "10.99.13.0/24", "10.30.1.107"))
	mgr := managerWithRunner(desired, fib)

	steps, _, err := mgr.Plan(t.Context())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	var deleteStep *int
	for i, step := range steps {
		if step.Kind == "delete_route" {
			deleteStep = &i
		}
	}
	if deleteStep == nil {
		t.Fatalf("plan has no delete_route: %+v", steps)
	}
	before := fib.callCount()
	if _, err := mgr.Apply(t.Context(), steps); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	executed := mutations(fib.recordedCommands()[before:])
	joined := strings.Join(executed, "\n")
	mustContain(t, joined, "ip route del 10.99.14.0/24 via 10.30.1.111 dev eno1 metric 100 proto 88")
	if strings.Contains(joined, "10.0.0.0/8") {
		t.Errorf("unrelated route must never be touched:\n%s", joined)
	}
	unrelatedAlive := false
	for _, route := range fib.liveRoutes("lab") {
		if route.Dst == "10.99.14.0/24" {
			t.Errorf("orphan route still present: %+v", route)
		}
		if route.Dst == "10.0.0.0/8" {
			unrelatedAlive = true
		}
	}
	if !unrelatedAlive {
		t.Error("unrelated route was deleted")
	}
}

func TestManager_OverrideReplacesForeignRoute(t *testing.T) {
	t.Parallel()
	fib := newFibRunner()
	fib.seed("lab", &fibRoute{Dst: "10.99.13.0/24", Via: "10.30.1.9", Proto: 2}) // connected route
	desired := testDesired(config.HostRoute{Member: "lab", Destination: "10.99.13.0/24", Via: "10.30.1.107", Override: true})
	mgr := managerWithRunner(desired, fib)

	steps, warnings, err := mgr.Plan(t.Context())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(warnings) == 0 || !strings.Contains(strings.Join(warnings, "\n"), "overrides an unmanaged route") {
		t.Errorf("expected an override warning, got %v", warnings)
	}
	if len(steps) != 1 || steps[0].Kind != "update_route" || !steps[0].Override {
		t.Fatalf("plan = %+v", steps)
	}
	before := fib.callCount()
	if _, err := mgr.Apply(t.Context(), steps); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	executed := mutations(fib.recordedCommands()[before:])
	// R2-P1-2: the managed route is added first at a non-colliding metric
	// (observed max 0 + 1), and the foreign route is only deleted afterwards.
	wantExecuted := []string{
		"ip route add 10.99.13.0/24 via 10.30.1.107 metric 1 proto 88",
		"ip route del 10.99.13.0/24 via 10.30.1.9 proto kernel",
	}
	if strings.Join(executed, "\n") != strings.Join(wantExecuted, "\n") {
		t.Fatalf("executed =\n%s\nwant\n%s", strings.Join(executed, "\n"), strings.Join(wantExecuted, "\n"))
	}
	routes := fib.liveRoutes("lab")
	if len(routes) != 1 || routes[0].Proto != testProto || routes[0].Via != "10.30.1.107" {
		t.Fatalf("live routes = %+v", routes)
	}
	steps, _, err = mgr.Plan(t.Context())
	if err != nil {
		t.Fatalf("second Plan: %v", err)
	}
	if len(steps) != 0 {
		t.Fatalf("second plan must be empty, got %+v", steps)
	}
}

func TestExecutor_VanishedDriftIsSkipped(t *testing.T) {
	t.Parallel()
	fib := newFibRunner()
	desired := testDesired(route("lab", "10.99.13.0/24", "10.30.1.107"))
	mgr := managerWithRunner(desired, fib)
	steps, _, err := mgr.Plan(t.Context())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	// Something else installed the route between plan and apply.
	fib.seed("lab", &fibRoute{Dst: "10.99.13.0/24", Via: "10.30.1.107", Proto: testProto})
	before := fib.callCount()
	results, err := mgr.Apply(t.Context(), steps)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(results) != 1 || results[0].Changed || !results[0].Skipped {
		t.Fatalf("results = %+v", results)
	}
	executed := mutations(fib.recordedCommands()[before:])
	for _, line := range executed {
		if strings.Contains(line, " route add ") || strings.Contains(line, " route del ") {
			t.Errorf("no mutation expected, executed %v", executed)
		}
	}
}

func TestExecutor_FirstFailureAborts(t *testing.T) {
	t.Parallel()
	fib := newFibRunner()
	desired := testDesired(
		route("lab", "10.99.13.0/24", "10.30.1.107"),
		route("lab", "10.99.14.0/24", "10.30.1.108"),
	)
	failures := 0
	fib.respond = func(_ string, argv []string) (string, string, error) {
		if strings.Contains(strings.Join(argv, " "), " route add ") {
			failures++
			return "", "RTNETLINK answers: Operation not permitted", errors.New("exit status 2")
		}
		return "", "", nil
	}
	mgr := managerWithRunner(desired, fib)
	steps, _, err := mgr.Plan(t.Context())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	results, err := mgr.Apply(t.Context(), steps)
	if err == nil {
		t.Fatal("expected apply to fail")
	}
	var runnerErr *RunnerError
	if !errors.As(err, &runnerErr) {
		t.Fatalf("error type = %T, want *RunnerError", err)
	}
	mustContain(t, err.Error(), "permission", "hint:")
	if failures != 1 {
		t.Errorf("expected the first mutation to fail and abort, failures=%d", failures)
	}
	if len(results) != 1 || results[0].Error == "" {
		t.Errorf("results must record the failed step: %+v", results)
	}
}

func TestExecutor_ConfigErrorWhenConflictAppearsAfterPlan(t *testing.T) {
	t.Parallel()
	fib := newFibRunner()
	desired := testDesired(route("lab", "10.99.13.0/24", "10.30.1.107"))
	mgr := managerWithRunner(desired, fib)
	steps, _, err := mgr.Plan(t.Context())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	// A foreign route for the destination shows up between plan and apply.
	fib.seed("lab", &fibRoute{Dst: "10.99.13.0/24", Via: "10.30.1.9", Proto: 2})
	before := fib.callCount()
	_, err = mgr.Apply(t.Context(), steps)
	if err == nil {
		t.Fatal("expected a config error")
	}
	var cfgErr *ConfigError
	if !errors.As(err, &cfgErr) {
		t.Fatalf("error type = %T, want *ConfigError: %v", err, err)
	}
	executed := mutations(fib.recordedCommands()[before:])
	for _, line := range executed {
		if strings.Contains(line, " add ") || strings.Contains(line, " del ") || strings.Contains(line, " replace ") {
			t.Errorf("a conflict must abort before mutating, executed %v", executed)
		}
	}
}

func TestExecutor_UnmodelledManagedRouteNeverDeleted(t *testing.T) {
	t.Parallel()
	fib := newFibRunner()
	fib.seed("lab", &fibRoute{Dst: "10.99.14.0/24", Via: "10.30.1.111", Proto: testProto, NoGateway: true})
	desired := testDesired(route("lab", "10.99.13.0/24", "10.30.1.107"))
	mgr := managerWithRunner(desired, fib)
	steps, warnings, err := mgr.Plan(t.Context())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(warnings) == 0 || !strings.Contains(strings.Join(warnings, "\n"), "unexpected shape") {
		t.Errorf("expected an unmodelled-shape warning, got %v", warnings)
	}
	var check *int
	for i, step := range steps {
		if step.Kind == "check_route" {
			check = &i
		}
	}
	if check == nil {
		t.Fatalf("expected a check_route observation, got %+v", steps)
	}
	before := fib.callCount()
	if _, err := mgr.Apply(t.Context(), steps); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	executed := mutations(fib.recordedCommands()[before:])
	for _, line := range executed {
		if strings.Contains(line, " route del ") {
			t.Errorf("unmodelled managed route must never be deleted, executed %v", executed)
		}
	}
}

func TestManager_DryObserveOnly(t *testing.T) {
	t.Parallel()
	runner := newTestRunner(func(string, []string) (string, string, error) { return "[]", "", nil })
	mgr := managerWithRunner(testDesired(route("lab", "10.99.13.0/24", "10.30.1.107")), runner)
	steps, _, err := mgr.Plan(t.Context())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(steps) != 1 {
		t.Fatalf("plan = %+v", steps)
	}
	// Executor.Apply with no steps is a no-op that contacts nothing.
	before := runner.callCount()
	results, err := mgr.Apply(t.Context(), nil)
	if err != nil || len(results) != 0 {
		t.Fatalf("no-step apply = %v, %v", results, err)
	}
	if runner.callCount() != before {
		t.Errorf("no-step apply must not contact any member")
	}
}

func TestManager_PlanSkipsUndeclaredConfiguration(t *testing.T) {
	t.Parallel()
	runner := newTestRunner(nil)
	mgr := managerWithRunner(nil, runner)
	steps, warnings, err := mgr.Plan(t.Context())
	if err != nil || steps != nil || warnings != nil {
		t.Errorf("nil config plan = %v %v %v", steps, warnings, err)
	}
	if runner.callCount() != 0 {
		t.Errorf("nil config must not contact any member")
	}
}

func TestManager_PlanReturnsObservationWarnings(t *testing.T) {
	t.Parallel()
	runner := newTestRunner(func(string, []string) (string, string, error) {
		return `[{"dst":"10.99.13.0/24","gateway":"10.30.1.107","table":"52"}]`, "", nil
	})
	mgr := managerWithRunner(testDesired(route("lab", "10.99.13.0/24", "10.30.1.107")), runner)
	_, warnings, err := mgr.Plan(t.Context())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	joined := strings.Join(warnings, "\n")
	mustContain(t, joined, "table 52", "main table")
}

func TestManager_ApplyNoConfig(t *testing.T) {
	t.Parallel()
	mgr := managerWithRunner(nil, newTestRunner(nil))
	if _, err := mgr.Apply(t.Context(), nil); err != nil {
		t.Fatalf("empty-steps apply with no config: %v", err)
	}
}

func TestExecutor_ExecutesIPv6FamilyFlag(t *testing.T) {
	t.Parallel()
	fib := newFibRunner()
	desired := testDesired(route("lab", "2001:db8:99::/64", "2001:db8:30::1"))
	mgr := managerWithRunner(desired, fib)
	steps, _, err := mgr.Plan(t.Context())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	before := fib.callCount()
	if _, err := mgr.Apply(t.Context(), steps); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	executed := mutations(fib.recordedCommands()[before:])
	if len(executed) != 1 || !strings.HasPrefix(executed[0], "ip -6 route add ") {
		t.Errorf("v6 create executed %v", executed)
	}
}

// TestManager_IPv6CreateConvergeUpdateDelete is the P0-1 regression gate: an
// unpinned IPv6 route takes the kernel's 1024 default metric, must converge on
// the next plan, update with an exact delete that carries the observed metric,
// and be deleted as an orphan when the declaration is removed.
func TestManager_IPv6CreateConvergeUpdateDelete(t *testing.T) {
	t.Parallel()
	fib := newFibRunner()
	desired := testDesired(route("lab", "2001:db8:99::/64", "2001:db8:30::2"))
	mgr := managerWithRunner(desired, fib)

	steps, _, err := mgr.Plan(t.Context())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(steps) != 1 || steps[0].Kind != "create_route" {
		t.Fatalf("plan = %+v", steps)
	}
	before := fib.callCount()
	if _, err := mgr.Apply(t.Context(), steps); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	executed := mutations(fib.recordedCommands()[before:])
	wantCreate := []string{"ip -6 route add 2001:db8:99::/64 via 2001:db8:30::2 proto 88"}
	if strings.Join(executed, "\n") != strings.Join(wantCreate, "\n") {
		t.Fatalf("create executed =\n%s\nwant\n%s", strings.Join(executed, "\n"), strings.Join(wantCreate, "\n"))
	}
	if got := fib.liveRoutes("lab"); len(got) != 1 || got[0].Metric != 1024 {
		t.Fatalf("simulated kernel metric = %+v, want the IPv6 static default 1024", got)
	}

	// The kernel-assigned 1024 must not be compared against an undeclared
	// metric: the second plan converges.
	steps, _, err = mgr.Plan(t.Context())
	if err != nil {
		t.Fatalf("second Plan: %v", err)
	}
	if len(steps) != 0 {
		t.Fatalf("IPv6 plan must converge, got %+v", steps)
	}

	// Update the gateway: the delete must carry the observed metric.
	updated := managerWithRunner(testDesired(route("lab", "2001:db8:99::/64", "2001:db8:30::3")), fib)
	steps, _, err = updated.Plan(t.Context())
	if err != nil {
		t.Fatalf("update Plan: %v", err)
	}
	if len(steps) != 1 || steps[0].Kind != "update_route" {
		t.Fatalf("update plan = %+v", steps)
	}
	before = fib.callCount()
	if _, err := updated.Apply(t.Context(), steps); err != nil {
		t.Fatalf("update Apply: %v", err)
	}
	executed = mutations(fib.recordedCommands()[before:])
	wantUpdate := []string{
		"ip -6 route del 2001:db8:99::/64 via 2001:db8:30::2 metric 1024 proto 88",
		"ip -6 route add 2001:db8:99::/64 via 2001:db8:30::3 proto 88",
	}
	if strings.Join(executed, "\n") != strings.Join(wantUpdate, "\n") {
		t.Fatalf("update executed =\n%s\nwant\n%s", strings.Join(executed, "\n"), strings.Join(wantUpdate, "\n"))
	}
	steps, _, err = updated.Plan(t.Context())
	if err != nil {
		t.Fatalf("post-update Plan: %v", err)
	}
	if len(steps) != 0 {
		t.Fatalf("post-update plan must converge, got %+v", steps)
	}

	// Removing the last declaration deletes the orphan.
	empty := managerWithRunner(testDesired(), fib)
	steps, warnings, err := empty.Plan(t.Context())
	if err != nil {
		t.Fatalf("empty Plan: %v", err)
	}
	if len(steps) != 1 || steps[0].Kind != "delete_route" || steps[0].Destination != "2001:db8:99::/64" {
		t.Fatalf("orphan delete plan = %+v", steps)
	}
	if !strings.Contains(strings.Join(warnings, "\n"), "not declared in this fleet") {
		t.Errorf("orphan delete must warn about the shared proto/fleet scope, got %v", warnings)
	}
	before = fib.callCount()
	if _, err := empty.Apply(t.Context(), steps); err != nil {
		t.Fatalf("delete Apply: %v", err)
	}
	executed = mutations(fib.recordedCommands()[before:])
	wantDelete := []string{"ip -6 route del 2001:db8:99::/64 via 2001:db8:30::3 metric 1024 proto 88"}
	if strings.Join(executed, "\n") != strings.Join(wantDelete, "\n") {
		t.Fatalf("delete executed =\n%s\nwant\n%s", strings.Join(executed, "\n"), strings.Join(wantDelete, "\n"))
	}
	if got := fib.liveRoutes("lab"); len(got) != 0 {
		t.Fatalf("orphan route still present: %+v", got)
	}
}

// TestManager_OverrideWithMetricClearsConnectedRoute is the P0-2 regression
// gate: `override: true` plus an explicit metric must delete the connected route
// and install the managed one with that metric — `replace` alone would leave the
// connected route winning.
func TestManager_OverrideWithMetricClearsConnectedRoute(t *testing.T) {
	t.Parallel()
	fib := newFibRunner()
	fib.seedConnected("lab", "10.99.11.0/24", "seg0")
	desired := testDesired(config.HostRoute{
		Member: "lab", Destination: "10.99.11.0/24", Via: "10.30.1.12", Metric: intp(100), Override: true,
	})
	mgr := managerWithRunner(desired, fib)

	steps, warnings, err := mgr.Plan(t.Context())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(steps) != 1 || steps[0].Kind != "update_route" || !steps[0].Override {
		t.Fatalf("plan = %+v", steps)
	}
	if !strings.Contains(strings.Join(warnings, "\n"), "overrides an unmanaged route") {
		t.Errorf("override warning missing: %v", warnings)
	}
	before := fib.callCount()
	if _, err := mgr.Apply(t.Context(), steps); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	executed := mutations(fib.recordedCommands()[before:])
	// R2-P1-2: add-first at the declared metric (it does not collide with the
	// connected route's FIB key), then delete the connected route exactly.
	want := []string{
		"ip route add 10.99.11.0/24 via 10.30.1.12 metric 100 proto 88",
		"ip route del 10.99.11.0/24 dev seg0 proto kernel",
	}
	if strings.Join(executed, "\n") != strings.Join(want, "\n") {
		t.Fatalf("executed =\n%s\nwant\n%s", strings.Join(executed, "\n"), strings.Join(want, "\n"))
	}
	routes := fib.liveRoutes("lab")
	if len(routes) != 1 || routes[0].Proto != testProto || routes[0].Metric != 100 {
		t.Fatalf("live routes after override = %+v (the connected route must be gone)", routes)
	}
	steps, _, err = mgr.Plan(t.Context())
	if err != nil {
		t.Fatalf("second Plan: %v", err)
	}
	if len(steps) != 0 {
		t.Fatalf("override+metric plan must converge, got %+v", steps)
	}
}

// TestExecutor_VerificationFailureIsRunnerError proves apply does not report
// success when the post-apply observation shows the declared route is not there.
func TestExecutor_VerificationFailureIsRunnerError(t *testing.T) {
	t.Parallel()
	// A transport whose mutations silently do nothing: only the observation can
	// reveal that the route was not installed.
	runner := newTestRunner(func(_ string, argv []string) (string, string, error) {
		line := strings.Join(argv, " ")
		if strings.HasPrefix(line, "cat ") {
			return "1\n", "", nil
		}
		if strings.Contains(line, " show ") {
			return "[]", "", nil
		}
		return "", "", nil
	})
	mgr := managerWithRunner(testDesired(route("lab", "10.99.13.0/24", "10.30.1.107")), runner)
	steps, _, err := mgr.Plan(t.Context())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	results, err := mgr.Apply(t.Context(), steps)
	if err == nil {
		t.Fatalf("expected the verification to fail, results = %+v", results)
	}
	var runnerErr *RunnerError
	if !errors.As(err, &runnerErr) {
		t.Fatalf("error type = %T, want *RunnerError: %v", err, err)
	}
	mustContain(t, err.Error(), "verify", "10.99.13.0/24", "want exactly 1")
}

// TestExecutor_VerificationFailsWhenForeignRouteSurvives proves an override
// whose foreign route survives is an exit-4 error, not a success.
func TestExecutor_VerificationFailsWhenForeignRouteSurvives(t *testing.T) {
	t.Parallel()
	foreign := `[{"dst":"10.99.11.0/24","dev":"seg0","protocol":"kernel"}]`
	runner := newTestRunner(func(_ string, argv []string) (string, string, error) {
		line := strings.Join(argv, " ")
		switch {
		case strings.HasPrefix(line, "cat "):
			return "1\n", "", nil
		case strings.Contains(line, "exact 10.99.11.0/24"):
			return foreign, "", nil
		}
		return "[]", "", nil
	})
	desired := testDesired(config.HostRoute{
		Member: "lab", Destination: "10.99.11.0/24", Via: "10.30.1.12", Override: true,
	})
	mgr := managerWithRunner(desired, runner)
	steps, _, err := mgr.Plan(t.Context())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if _, err := mgr.Apply(t.Context(), steps); err == nil {
		t.Fatal("expected verification failure for a surviving foreign route")
	} else {
		var runnerErr *RunnerError
		if !errors.As(err, &runnerErr) {
			t.Fatalf("error type = %T, want *RunnerError: %v", err, err)
		}
		mustContain(t, err.Error(), "unmanaged route", "still exists")
	}
}

// TestExecutor_DriftClassChangeExecutesFreshAction covers P2-3: when a foreign
// route appears between plan (create_route) and apply, the freshly recomputed
// update_route action for the same (member, destination) is executed instead of
// reporting a vanished drift.
func TestExecutor_DriftClassChangeExecutesFreshAction(t *testing.T) {
	t.Parallel()
	fib := newFibRunner()
	desired := testDesired(config.HostRoute{
		Member: "lab", Destination: "10.99.13.0/24", Via: "10.30.1.107", Override: true,
	})
	mgr := managerWithRunner(desired, fib)
	steps, _, err := mgr.Plan(t.Context())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(steps) != 1 || steps[0].Kind != "create_route" {
		t.Fatalf("plan = %+v", steps)
	}
	// A connected route shows up between plan and apply: the fresh action class
	// is update_route, not create_route.
	fib.seedConnected("lab", "10.99.13.0/24", "seg0")
	before := fib.callCount()
	results, err := mgr.Apply(t.Context(), steps)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(results) != 1 || !results[0].Changed || results[0].Skipped {
		t.Fatalf("results = %+v", results)
	}
	if results[0].Kind != "update_route" {
		t.Errorf("executed kind = %q, want the fresh update_route", results[0].Kind)
	}
	executed := mutations(fib.recordedCommands()[before:])
	mustContain(t, strings.Join(executed, "\n"),
		"ip route add 10.99.13.0/24 via 10.30.1.107 metric 1 proto 88",
		"ip route del 10.99.13.0/24 dev seg0 proto kernel")
	routes := fib.liveRoutes("lab")
	if len(routes) != 1 || routes[0].Proto != testProto {
		t.Fatalf("live routes = %+v", routes)
	}
}

// TestManager_OrphanCleanupForMemberWithNoDeclaration proves a member whose
// whole declaration was removed still gets its managed routes deleted (P0-3).
func TestManager_OrphanCleanupForMemberWithNoDeclaration(t *testing.T) {
	t.Parallel()
	fib := newFibRunner()
	fib.seed("lab", &fibRoute{Dst: "10.99.14.0/24", Via: "10.30.1.111", Proto: testProto})
	client := clientWithRunner(fib) // member "lab" is resolvable/observable
	mgr := NewManagerWithClient(testDesired(), client)
	steps, warnings, err := mgr.Plan(t.Context())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(steps) != 1 || steps[0].Kind != "delete_route" || steps[0].Destination != "10.99.14.0/24" {
		t.Fatalf("plan = %+v", steps)
	}
	if !strings.Contains(strings.Join(warnings, "\n"), "not restored automatically") {
		t.Errorf("orphan warning missing: %v", warnings)
	}
	before := fib.callCount()
	if _, err := mgr.Apply(t.Context(), steps); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	executed := mutations(fib.recordedCommands()[before:])
	want := []string{"ip route del 10.99.14.0/24 via 10.30.1.111 proto 88"}
	if strings.Join(executed, "\n") != strings.Join(want, "\n") {
		t.Fatalf("executed =\n%s\nwant\n%s", strings.Join(executed, "\n"), strings.Join(want, "\n"))
	}
	if got := fib.liveRoutes("lab"); len(got) != 0 {
		t.Fatalf("orphan route still present: %+v", got)
	}
}

// TestManager_ForwardingWarnings covers the P1-3 plan warnings: a changed route
// step probes ip_forward (and ipv6 forwarding for an IPv6 destination), a "0"
// value is a warning, and a probe failure is not an error.
func TestManager_ForwardingWarnings(t *testing.T) {
	t.Parallel()
	t.Run("ipv4 forwarding disabled", func(t *testing.T) {
		t.Parallel()
		fib := newFibRunner()
		fib.respond = func(_ string, argv []string) (string, string, error) {
			if argv[0] == "cat" {
				return "0\n", "", nil
			}
			return "", "", nil
		}
		mgr := managerWithRunner(testDesired(route("lab", "10.99.13.0/24", "10.30.1.107")), fib)
		_, warnings, err := mgr.Plan(t.Context())
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		joined := strings.Join(warnings, "\n")
		mustContain(t, joined, "does not forward IPv4", "net.ipv4.ip_forward=0", "black-holed")
	})
	t.Run("ipv6 forwarding disabled", func(t *testing.T) {
		t.Parallel()
		fib := newFibRunner()
		fib.respond = func(_ string, argv []string) (string, string, error) {
			if argv[0] == "cat" {
				if strings.Contains(argv[1], "ipv6") {
					return "0\n", "", nil
				}
				return "1\n", "", nil
			}
			return "", "", nil
		}
		mgr := managerWithRunner(testDesired(route("lab", "2001:db8:99::/64", "2001:db8:30::1")), fib)
		_, warnings, err := mgr.Plan(t.Context())
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		joined := strings.Join(warnings, "\n")
		mustContain(t, joined, "does not forward IPv6", "net.ipv6.conf.all.forwarding=0")
	})
	t.Run("probe failure is a warning not an error", func(t *testing.T) {
		t.Parallel()
		runner := newTestRunner(func(_ string, argv []string) (string, string, error) {
			if argv[0] == "cat" {
				return "", "cat: /proc/sys/net/ipv4/ip_forward: Permission denied", errors.New("exit status 1")
			}
			return "[]", "", nil
		})
		mgr := managerWithRunner(testDesired(route("lab", "10.99.13.0/24", "10.30.1.107")), runner)
		_, warnings, err := mgr.Plan(t.Context())
		if err != nil {
			t.Fatalf("a forwarding probe failure must not fail the plan: %v", err)
		}
		joined := strings.Join(warnings, "\n")
		if !strings.Contains(joined, `could not read member "lab"`) || !strings.Contains(joined, "verify forwarding") {
			t.Errorf("an unreadable probe must warn about the unverified precondition: %v", warnings)
		}
		if strings.Contains(joined, "does not forward") {
			t.Errorf("an unreadable probe must not claim forwarding is disabled: %v", warnings)
		}
	})
}

// TestManager_OverrideDeleteFailureIsRunnerError proves the P0-2 safety rule: if
// the exact foreign-route delete fails (concurrent change / wrong shape), the
// step fails with a RunnerError (exit 4) instead of reporting success.
func TestManager_OverrideDeleteFailureIsRunnerError(t *testing.T) {
	t.Parallel()
	fib := newFibRunner()
	fib.seedConnected("lab", "10.99.11.0/24", "seg0")
	fib.respond = func(_ string, argv []string) (string, string, error) {
		if strings.Contains(strings.Join(argv, " "), " route del ") {
			return "", "RTNETLINK answers: No such process", errors.New("exit status 2")
		}
		return "", "", nil
	}
	desired := testDesired(config.HostRoute{
		Member: "lab", Destination: "10.99.11.0/24", Via: "10.30.1.12", Metric: intp(100), Override: true,
	})
	mgr := managerWithRunner(desired, fib)
	steps, _, err := mgr.Plan(t.Context())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	results, err := mgr.Apply(t.Context(), steps)
	if err == nil {
		t.Fatalf("expected the failed foreign delete to abort, results = %+v", results)
	}
	var runnerErr *RunnerError
	if !errors.As(err, &runnerErr) {
		t.Fatalf("error type = %T, want *RunnerError: %v", err, err)
	}
	if len(results) != 1 || results[0].Error == "" {
		t.Errorf("results must record the failed step: %+v", results)
	}
}

// TestManager_OverrideConnectedWarningHasNoEmptyGateway proves P2-4: the plan
// warning for a gateway-less (connected) foreign route renders "no gateway"
// instead of an empty "via".
func TestManager_OverrideConnectedWarningHasNoEmptyGateway(t *testing.T) {
	t.Parallel()
	fib := newFibRunner()
	fib.seedConnected("lab", "10.99.11.0/24", "seg0")
	desired := testDesired(config.HostRoute{
		Member: "lab", Destination: "10.99.11.0/24", Via: "10.30.1.12", Override: true,
	})
	mgr := managerWithRunner(desired, fib)
	_, warnings, err := mgr.Plan(t.Context())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	joined := strings.Join(warnings, "\n")
	for _, want := range []string{"overrides an unmanaged route", "no gateway", "dev seg0"} {
		if !strings.Contains(joined, want) {
			t.Errorf("warning %q missing %q", joined, want)
		}
	}
	if strings.Contains(joined, "via ;") || strings.Contains(joined, "via ,") || strings.Contains(joined, "via )") {
		t.Errorf("warning renders an empty gateway: %q", joined)
	}
}

// TestManager_IPv6OverrideConnectedRoute proves the #45-derived-route shape on
// IPv6: a connected route (kernel metric 256) is deleted exactly by its observed
// metric/proto and replaced by the managed route, and the plan converges despite
// the new route's kernel metric 1024.
func TestManager_IPv6OverrideConnectedRoute(t *testing.T) {
	t.Parallel()
	fib := newFibRunner()
	fib.seedConnected("lab", "2001:db8:11::/64", "seg6")
	desired := testDesired(config.HostRoute{
		Member: "lab", Destination: "2001:db8:11::/64", Via: "2001:db8:30::2", Override: true,
	})
	mgr := managerWithRunner(desired, fib)

	steps, warnings, err := mgr.Plan(t.Context())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(steps) != 1 || steps[0].Kind != "update_route" || !steps[0].Override {
		t.Fatalf("plan = %+v", steps)
	}
	if !strings.Contains(strings.Join(warnings, "\n"), "no gateway") {
		t.Errorf("connected-route override warning must not render an empty via: %v", warnings)
	}
	before := fib.callCount()
	if _, err := mgr.Apply(t.Context(), steps); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	executed := mutations(fib.recordedCommands()[before:])
	// R2-P1-2: add-first at a non-colliding IPv6 metric (the family default
	// 1024; the connected route holds 256), then delete the connected route.
	want := []string{
		"ip -6 route add 2001:db8:11::/64 via 2001:db8:30::2 metric 1024 proto 88",
		"ip -6 route del 2001:db8:11::/64 dev seg6 metric 256 proto kernel",
	}
	if strings.Join(executed, "\n") != strings.Join(want, "\n") {
		t.Fatalf("executed =\n%s\nwant\n%s", strings.Join(executed, "\n"), strings.Join(want, "\n"))
	}
	steps, _, err = mgr.Plan(t.Context())
	if err != nil {
		t.Fatalf("second Plan: %v", err)
	}
	if len(steps) != 0 {
		t.Fatalf("IPv6 override plan must converge, got %+v", steps)
	}
}

// TestManager_ForwardingWarningForDerivedRoute proves a converged derived route
// still probes forwarding (the route exists even though the plan has no changed
// step), so a misconfigured member is reported before traffic is black-holed.
func TestManager_ForwardingWarningForDerivedRoute(t *testing.T) {
	t.Parallel()
	fib := newFibRunner()
	fib.seed("lab", &fibRoute{Dst: "10.99.11.0/24", Via: "10.30.1.107", Proto: testProto})
	fib.respond = func(_ string, argv []string) (string, string, error) {
		if argv[0] == "cat" {
			return "0\n", "", nil
		}
		return "", "", nil
	}
	derived := config.HostRoute{Member: "lab", Destination: "10.99.11.0/24", Via: "10.30.1.107", Override: true, Derived: "vswitch:l3-a"}
	mgr := managerWithRunner(testDesired(derived), fib)
	steps, warnings, err := mgr.Plan(t.Context())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(steps) != 0 {
		t.Fatalf("the derived route should be converged, got %+v", steps)
	}
	mustContain(t, strings.Join(warnings, "\n"), "does not forward IPv4", "black-holed")
}

// ----------------------------------------------------------------------------
// Two-phase / rollback semantics (R2-P1-2)
// ----------------------------------------------------------------------------

// TestManager_OverrideUnreachableGatewayLeavesConnectedRouteIntact is the
// real-kernel failure shape from R2-P1-B: an override whose gateway is
// unreachable must fail (exit 4) without removing the working connected route.
func TestManager_OverrideUnreachableGatewayLeavesConnectedRouteIntact(t *testing.T) {
	t.Parallel()
	fib := newFibRunner()
	fib.seedConnected("lab", "10.99.11.0/24", "seg0")
	fib.respond = func(_ string, argv []string) (string, string, error) {
		if strings.Contains(strings.Join(argv, " "), " route add ") {
			return "", "RTNETLINK answers: Nexthop has invalid gateway", errors.New("exit status 2")
		}
		return "", "", nil
	}
	desired := testDesired(config.HostRoute{
		Member: "lab", Destination: "10.99.11.0/24", Via: "10.30.9.9", Override: true,
	})
	mgr := managerWithRunner(desired, fib)
	steps, _, err := mgr.Plan(t.Context())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	before := fib.callCount()
	results, err := mgr.Apply(t.Context(), steps)
	if err == nil {
		t.Fatalf("expected the unreachable-gateway add to fail, results = %+v", results)
	}
	var runnerErr *RunnerError
	if !errors.As(err, &runnerErr) {
		t.Fatalf("error type = %T, want *RunnerError: %v", err, err)
	}
	if len(results) != 1 || results[0].Error == "" {
		t.Errorf("results must record the failed step: %+v", results)
	}
	executed := mutations(fib.recordedCommands()[before:])
	// Add-first: only the add ran (and failed); no delete was attempted, so the
	// connected route is still there.
	want := []string{"ip route add 10.99.11.0/24 via 10.30.9.9 metric 1 proto 88"}
	if strings.Join(executed, "\n") != strings.Join(want, "\n") {
		t.Fatalf("executed =\n%s\nwant\n%s", strings.Join(executed, "\n"), strings.Join(want, "\n"))
	}
	routes := fib.liveRoutes("lab")
	if len(routes) != 1 || !routes[0].NoGateway || routes[0].Dev != "seg0" || routes[0].Proto != 2 {
		t.Fatalf("the connected route must survive a failed override add: %+v", routes)
	}
}

// TestExecutor_UpdateAddFailureRestoresPreviousManagedRoute proves a same-FIB-key
// managed update (delete-then-add is unavoidable there) re-adds the previous
// exact managed route when the new add fails.
func TestExecutor_UpdateAddFailureRestoresPreviousManagedRoute(t *testing.T) {
	t.Parallel()
	fib := newFibRunner()
	// Old route shares the new route's FIB key (destination + metric 0), so the
	// reconciler must delete before adding; the rollback re-adds it.
	fib.seed("lab", &fibRoute{Dst: "10.99.13.0/24", Via: "10.30.1.9", Dev: "eno1", Proto: testProto})
	fib.respond = func(_ string, argv []string) (string, string, error) {
		line := strings.Join(argv, " ")
		// Only the new gateway is unreachable; the rollback re-add of the old
		// route succeeds.
		if strings.Contains(line, " route add ") && strings.Contains(line, "via 10.30.1.107") {
			return "", "RTNETLINK answers: Nexthop has invalid gateway", errors.New("exit status 2")
		}
		return "", "", nil
	}
	desired := testDesired(route("lab", "10.99.13.0/24", "10.30.1.107"))
	mgr := managerWithRunner(desired, fib)
	steps, _, err := mgr.Plan(t.Context())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	before := fib.callCount()
	results, err := mgr.Apply(t.Context(), steps)
	if err == nil {
		t.Fatalf("expected the update add to fail, results = %+v", results)
	}
	var runnerErr *RunnerError
	if !errors.As(err, &runnerErr) {
		t.Fatalf("error type = %T, want *RunnerError: %v", err, err)
	}
	if len(results) != 1 || !results[0].RolledBack || results[0].RollbackError != "" {
		t.Fatalf("results must report a successful rollback: %+v", results)
	}
	executed := mutations(fib.recordedCommands()[before:])
	want := []string{
		"ip route del 10.99.13.0/24 via 10.30.1.9 dev eno1 proto 88",
		"ip route add 10.99.13.0/24 via 10.30.1.107 proto 88",
		"ip route add 10.99.13.0/24 via 10.30.1.9 dev eno1 proto 88",
	}
	if strings.Join(executed, "\n") != strings.Join(want, "\n") {
		t.Fatalf("executed =\n%s\nwant\n%s", strings.Join(executed, "\n"), strings.Join(want, "\n"))
	}
	routes := fib.liveRoutes("lab")
	if len(routes) != 1 || routes[0].Via != "10.30.1.9" {
		t.Fatalf("the previous managed route must be restored: %+v", routes)
	}
}

// TestExecutor_VerificationFailureRollsBackExecutedActions proves a failed
// post-apply verification rolls the executed actions back (reverse order) and
// marks the changed results failed instead of ok=true.
func TestExecutor_VerificationFailureRollsBackExecutedActions(t *testing.T) {
	t.Parallel()
	// Mutations are accepted but have no effect; only observation can reveal
	// that the route was not installed.
	runner := newTestRunner(func(_ string, argv []string) (string, string, error) {
		line := strings.Join(argv, " ")
		if strings.HasPrefix(line, "cat ") {
			return "1\n", "", nil
		}
		if strings.Contains(line, " show ") {
			return "[]", "", nil
		}
		return "", "", nil
	})
	desired := testDesired(route("lab", "10.99.13.0/24", "10.30.1.107"))
	mgr := managerWithRunner(desired, runner)
	steps, _, err := mgr.Plan(t.Context())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	results, err := mgr.Apply(t.Context(), steps)
	if err == nil {
		t.Fatalf("expected verification to fail, results = %+v", results)
	}
	var runnerErr *RunnerError
	if !errors.As(err, &runnerErr) {
		t.Fatalf("error type = %T, want *RunnerError: %v", err, err)
	}
	mustContain(t, err.Error(), "verify", "want exactly 1")
	if len(results) != 1 {
		t.Fatalf("results = %+v", results)
	}
	if results[0].Error == "" {
		t.Errorf("a verification failure must mark the executed change failed: %+v", results[0])
	}
	if !results[0].RolledBack {
		t.Errorf("verification failure must roll the executed action back: %+v", results[0])
	}
	// The create's rollback deletes the route it added.
	joined := strings.Join(results[0].Commands, "\n")
	mustContain(t, joined,
		"ip route add 10.99.13.0/24 via 10.30.1.107 proto 88",
		"ip route del 10.99.13.0/24 via 10.30.1.107 proto 88")
}

// TestManager_OverrideSuccessRemovesForeignRoute pins the success path of the
// add-first override: the managed route is installed and every foreign route is
// gone afterwards (no plan drift).
func TestManager_OverrideSuccessRemovesForeignRoute(t *testing.T) {
	t.Parallel()
	fib := newFibRunner()
	fib.seedConnected("lab", "10.99.11.0/24", "seg0")
	desired := testDesired(config.HostRoute{
		Member: "lab", Destination: "10.99.11.0/24", Via: "10.30.1.12", Override: true,
	})
	mgr := managerWithRunner(desired, fib)
	steps, _, err := mgr.Plan(t.Context())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if _, err := mgr.Apply(t.Context(), steps); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	routes := fib.liveRoutes("lab")
	if len(routes) != 1 || routes[0].Proto != testProto || routes[0].Via != "10.30.1.12" {
		t.Fatalf("override must leave exactly the managed route: %+v", routes)
	}
	steps, _, err = mgr.Plan(t.Context())
	if err != nil {
		t.Fatalf("second Plan: %v", err)
	}
	if len(steps) != 0 {
		t.Fatalf("override must converge, got %+v", steps)
	}
}

// TestExecutor_VerificationObservesOnlyExecutedMembers proves R2-P2-4: post-apply
// verification re-observes only the members with executed actions, so an
// unrelated scope member becoming unreachable after mutation cannot fail an
// apply whose changes never targeted it.
func TestExecutor_VerificationObservesOnlyExecutedMembers(t *testing.T) {
	t.Parallel()
	failNode2 := false
	node2Calls := 0
	node2CallsAtMutation := -1
	var managedLab []string
	runner := newTestRunner(func(member string, argv []string) (string, string, error) {
		line := strings.Join(argv, " ")
		if member == "node2" {
			node2Calls++
			if failNode2 {
				return "", "ssh: connect to host 10.30.1.107 port 22: No route to host", errors.New("exit status 255")
			}
			return "[]", "", nil
		}
		switch {
		case strings.HasPrefix(line, "cat "):
			return "1\n", "", nil
		case strings.Contains(line, " route add "):
			// Model the installed managed route so verification observes it.
			managedLab = append(managedLab, `{"dst":"10.99.13.0/24","gateway":"10.30.1.107"}`)
			// The unrelated member goes offline right after the mutation lands.
			node2CallsAtMutation = node2Calls
			failNode2 = true
			return "", "", nil
		case strings.Contains(line, " show exact "):
			return "[]", "", nil
		case strings.Contains(line, " show proto ") && !strings.Contains(line, " -6 "):
			return "[" + strings.Join(managedLab, ",") + "]", "", nil
		}
		return "[]", "", nil
	})
	client := NewClientWithRunner(runner, map[string]string{
		"lab":   "local",
		"node2": "ssh://root@10.30.1.107",
	})
	// The manager scope is bounded to the transports map, so node2 is observed
	// during planning but is never an execution target.
	mgr := NewManagerWithClient(testDesired(route("lab", "10.99.13.0/24", "10.30.1.107")), client)
	steps, _, err := mgr.Plan(t.Context())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(steps) != 1 || steps[0].Kind != "create_route" {
		t.Fatalf("plan = %+v", steps)
	}
	results, err := mgr.Apply(t.Context(), steps)
	if err != nil {
		t.Fatalf("an unreachable unrelated member must not fail verification: %v", err)
	}
	if len(results) != 1 || !results[0].Changed || results[0].Error != "" {
		t.Fatalf("results = %+v", results)
	}
	if node2CallsAtMutation < 0 {
		t.Fatal("the mutation never ran")
	}
	if node2Calls != node2CallsAtMutation {
		t.Errorf("verification re-observed the unrelated member (%d -> %d calls)", node2CallsAtMutation, node2Calls)
	}
}

// TestManager_OverrideDeleteFailureRollsBackAddedRoute proves the add-first
// override rollback: if the foreign delete fails after the managed route was
// added, the added route is removed again and the pre-existing route (which the
// failed delete never removed) is all that remains.
func TestManager_OverrideDeleteFailureRollsBackAddedRoute(t *testing.T) {
	t.Parallel()
	fib := newFibRunner()
	fib.seedConnected("lab", "10.99.11.0/24", "seg0")
	fib.respond = func(_ string, argv []string) (string, string, error) {
		line := strings.Join(argv, " ")
		// Only the connected-route delete fails; the rollback delete of the
		// managed route succeeds through the simulated kernel.
		if strings.Contains(line, " route del ") && strings.Contains(line, "dev seg0") {
			return "", "RTNETLINK answers: No such process", errors.New("exit status 2")
		}
		return "", "", nil
	}
	desired := testDesired(config.HostRoute{
		Member: "lab", Destination: "10.99.11.0/24", Via: "10.30.1.12", Override: true,
	})
	mgr := managerWithRunner(desired, fib)
	steps, _, err := mgr.Plan(t.Context())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	results, err := mgr.Apply(t.Context(), steps)
	if err == nil {
		t.Fatalf("expected the foreign delete failure to abort, results = %+v", results)
	}
	if len(results) != 1 || !results[0].RolledBack || results[0].RollbackError != "" {
		t.Fatalf("the added route must be rolled back cleanly: %+v", results)
	}
	// Only the connected route is left: the delete failed so it was never
	// removed, and the managed route added first was rolled back.
	routes := fib.liveRoutes("lab")
	if len(routes) != 1 || !routes[0].NoGateway || routes[0].Dev != "seg0" || routes[0].Proto != 2 {
		t.Fatalf("rollback must restore the pre-apply FIB: %+v", routes)
	}
}

// TestManager_OverrideCollisionRollbackRestoresConnectedRoute proves the
// delete-then-add fallback (declared metric collides with the connected route's
// FIB key): when the add fails, the observed connected route is reconstructed
// from its captured attributes, including scope link and preferred source.
func TestManager_OverrideCollisionRollbackRestoresConnectedRoute(t *testing.T) {
	t.Parallel()
	fib := newFibRunner()
	fib.seed("lab", &fibRoute{
		Dst: "10.99.11.0/24", Dev: "seg0", Metric: 0, Proto: 2, NoGateway: true,
		Scope: "link", Prefsrc: "10.99.11.1",
	})
	fib.respond = func(_ string, argv []string) (string, string, error) {
		line := strings.Join(argv, " ")
		// The declared gateway is unreachable; the rollback connected-route
		// re-add (no gateway) succeeds through the simulated kernel.
		if strings.Contains(line, " route add ") && strings.Contains(line, "via 10.30.9.9") {
			return "", "RTNETLINK answers: Nexthop has invalid gateway", errors.New("exit status 2")
		}
		return "", "", nil
	}
	desired := testDesired(config.HostRoute{
		Member: "lab", Destination: "10.99.11.0/24", Via: "10.30.9.9", Metric: intp(0), Override: true,
	})
	mgr := managerWithRunner(desired, fib)
	steps, _, err := mgr.Plan(t.Context())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	before := fib.callCount()
	results, err := mgr.Apply(t.Context(), steps)
	if err == nil {
		t.Fatalf("expected the fallback add to fail, results = %+v", results)
	}
	if len(results) != 1 || !results[0].RolledBack {
		t.Fatalf("results = %+v", results)
	}
	executed := mutations(fib.recordedCommands()[before:])
	want := []string{
		"ip route del 10.99.11.0/24 dev seg0 proto kernel",
		"ip route add 10.99.11.0/24 via 10.30.9.9 proto 88",
		"ip route add 10.99.11.0/24 dev seg0 proto kernel scope link src 10.99.11.1",
	}
	if strings.Join(executed, "\n") != strings.Join(want, "\n") {
		t.Fatalf("executed =\n%s\nwant\n%s", strings.Join(executed, "\n"), strings.Join(want, "\n"))
	}
	routes := fib.liveRoutes("lab")
	if len(routes) != 1 || routes[0].Via != "" || routes[0].Dev != "seg0" || routes[0].Prefsrc != "10.99.11.1" || routes[0].Scope != "link" {
		t.Fatalf("the connected route must be reconstructed from its observed attributes: %+v", routes)
	}
}

// TestExecutor_PrimaryAndRollbackFailureBothReported proves R3-P2-1: when the
// primary command fails and the rollback of the already-executed commands also
// fails, both failures appear in the returned error and in the result, so an
// operator is told the FIB may be degraded (never only half the story).
func TestExecutor_PrimaryAndRollbackFailureBothReported(t *testing.T) {
	t.Parallel()
	runner := newTestRunner(func(_ string, argv []string) (string, string, error) {
		line := strings.Join(argv, " ")
		switch {
		case strings.HasPrefix(line, "cat "):
			return "1\n", "", nil
		case strings.Contains(line, " show exact 10.99.11.0/24"):
			return `[{"dst":"10.99.11.0/24","dev":"seg0","protocol":"kernel","scope":"link","prefsrc":"10.99.11.1"}]`, "", nil
		case strings.Contains(line, " show proto "):
			return "[]", "", nil
		case strings.Contains(line, " route add ") && strings.Contains(line, "via 10.30.9.9"):
			return "", "RTNETLINK answers: Nexthop has invalid gateway", errors.New("exit status 2")
		case strings.Contains(line, " route add "):
			// The rollback re-add of the connected route also fails.
			return "", "RTNETLINK answers: Operation not permitted", errors.New("exit status 2")
		}
		return "", "", nil
	})
	desired := testDesired(config.HostRoute{
		Member: "lab", Destination: "10.99.11.0/24", Via: "10.30.9.9", Metric: intp(0), Override: true,
	})
	mgr := managerWithRunner(desired, runner)
	steps, _, err := mgr.Plan(t.Context())
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	results, err := mgr.Apply(t.Context(), steps)
	if err == nil {
		t.Fatalf("expected both the add and its rollback to fail, results = %+v", results)
	}
	var runnerErr *RunnerError
	if !errors.As(err, &runnerErr) {
		t.Fatalf("error type = %T, want *RunnerError: %v", err, err)
	}
	mustContain(t, err.Error(), "Nexthop has invalid gateway", "rollback failed", "Operation not permitted")
	if len(results) != 1 {
		t.Fatalf("results = %+v", results)
	}
	if !results[0].RolledBack || results[0].RollbackError == "" {
		t.Fatalf("the result must record the rollback attempt/failure: %+v", results[0])
	}
	mustContain(t, results[0].Error,
		"Nexthop has invalid gateway", "rollback failed", "Operation not permitted")
}
