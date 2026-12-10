package apply_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/apply"
	"github.com/aiyor/lxm/internal/plan"
	"github.com/aiyor/lxm/internal/provider"
	"github.com/aiyor/lxm/internal/provider/fake"
)

// fakeRouteApplier records the apply phase calls and returns scripted results.
type fakeRouteApplier struct {
	calls   []string
	steps   []plan.RouteStep
	results []apply.RouteResult
	err     error
	record  func(string)
}

func (f *fakeRouteApplier) Apply(_ context.Context, steps []plan.RouteStep) ([]apply.RouteResult, error) {
	f.calls = append(f.calls, "routes")
	f.steps = append([]plan.RouteStep(nil), steps...)
	if f.record != nil {
		f.record("routes")
	}
	return f.results, f.err
}

// exitCodeError is a route error that declares its exit code, mirroring
// routes.ConfigError (3) / routes.RunnerError (4).
type exitCodeError struct {
	code int
	msg  string
}

func (e *exitCodeError) Error() string { return e.msg }
func (e *exitCodeError) ExitCode() int { return e.code }

// phasePlan is a plan touching all three phases, with an operation recorder so
// the phase order can be asserted.
func phasePlan(record func(string)) *plan.Plan {
	return &plan.Plan{
		Schema: "lxm/plan/v1",
		NetworkSteps: []plan.NetworkStep{{
			Kind:    "update_vswitch",
			Name:    "lxdbr0",
			Changed: true,
			NetPut:  &provider.NetworkUpdateRequest{},
		}},
		RouteSteps: []plan.RouteStep{{
			Kind:        "create_route",
			Member:      "lab",
			Destination: "10.99.13.0/24",
			Via:         "10.30.1.107",
			Changed:     true,
		}},
		Steps: []plan.Step{{
			Container:     "box1",
			Action:        "create",
			Changed:       true,
			InstancesPost: &provider.InstanceCreateRequest{Name: "box1", Type: provider.InstanceTypeContainer},
		}},
	}
}

func newRecordingDriver(record func(string)) *fake.FakeDriver {
	driver := fake.New()
	driver.UpdateNetworkFunc = func(name string, req provider.NetworkUpdateRequest, etag string) error {
		record("network")
		return nil
	}
	driver.CreateInstanceFunc = func(req provider.InstanceCreateRequest) error {
		record("instance")
		return nil
	}
	return driver
}

// TestExecutor_PhaseOrder_RoutesAfterNetworkBeforeInstances proves the route
// phase sits between the pre-instance network phase and instance steps.
func TestExecutor_PhaseOrder_RoutesAfterNetworkBeforeInstances(t *testing.T) {
	t.Parallel()
	var order []string
	driver := newRecordingDriver(func(phase string) { order = append(order, phase) })
	applier := &fakeRouteApplier{
		results: []apply.RouteResult{{Kind: "create_route", Member: "lab", Destination: "10.99.13.0/24", Changed: true, OK: true}},
	}
	applier.record = func(phase string) { order = append(order, phase) }
	exec := apply.NewExecutor(driver, apply.WithRouteApplier(applier))

	report, err := exec.Apply(t.Context(), phasePlan(func(phase string) { order = append(order, phase) }), apply.ApplyOpts{Jobs: 1, NoStart: true})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if report.ExitCode != 0 {
		t.Fatalf("report exit code = %d (%+v)", report.ExitCode, report.Errors)
	}
	want := []string{"network", "routes", "instance"}
	if strings.Join(order, ",") != strings.Join(want, ",") {
		t.Fatalf("phase order = %v, want %v", order, want)
	}
	if len(applier.steps) != 1 || applier.steps[0].Kind != "create_route" {
		t.Errorf("applier received %+v", applier.steps)
	}
	if len(report.RouteResults) != 1 || !report.RouteResults[0].OK || !report.RouteResults[0].Changed {
		t.Errorf("report route results = %+v", report.RouteResults)
	}
}

// TestExecutor_RouteFailureAbortsBeforeInstances proves exit 4 (transport) and
// that no instance mutation happens after a route failure.
func TestExecutor_RouteFailureAbortsBeforeInstances(t *testing.T) {
	t.Parallel()
	var order []string
	driver := newRecordingDriver(func(phase string) { order = append(order, phase) })
	applier := &fakeRouteApplier{
		results: []apply.RouteResult{{Kind: "create_route", Member: "lab", Destination: "10.99.13.0/24", Changed: true, Error: "boom"}},
		err:     &exitCodeError{code: 4, msg: "host-route command failed"},
	}
	exec := apply.NewExecutor(driver, apply.WithRouteApplier(applier))
	report, err := exec.Apply(t.Context(), phasePlan(nil), apply.ApplyOpts{Jobs: 1})
	if err != nil {
		t.Fatalf("Apply returned an error instead of an exit code: %v", err)
	}
	if report.ExitCode != 4 {
		t.Fatalf("exit code = %d, want 4 (%+v)", report.ExitCode, report.Errors)
	}
	if len(report.Errors) == 0 || report.Errors[0].Code != "PROVIDER_ERROR" {
		t.Errorf("errors = %+v", report.Errors)
	}
	if len(order) != 1 || order[0] != "network" {
		t.Errorf("instance phase must not run after a route failure: order=%v", order)
	}
	if len(report.RouteResults) != 1 || report.RouteResults[0].Error != "boom" {
		t.Errorf("route results = %+v", report.RouteResults)
	}
}

// TestExecutor_RouteConfigFailureIsExit3 proves a route config error maps to
// CONFIG_ERROR rather than PROVIDER_ERROR.
func TestExecutor_RouteConfigFailureIsExit3(t *testing.T) {
	t.Parallel()
	driver := newRecordingDriver(func(string) {})
	applier := &fakeRouteApplier{err: &exitCodeError{code: 3, msg: "refusing to hijack a foreign route"}}
	exec := apply.NewExecutor(driver, apply.WithRouteApplier(applier))
	report, err := exec.Apply(t.Context(), phasePlan(nil), apply.ApplyOpts{Jobs: 1})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if report.ExitCode != 3 {
		t.Fatalf("exit code = %d, want 3 (%+v)", report.ExitCode, report.Errors)
	}
	if len(report.Errors) == 0 || report.Errors[0].Code != "CONFIG_ERROR" {
		t.Errorf("errors = %+v", report.Errors)
	}
}

// TestExecutor_DryRunNeverCallsRouteApplier proves --dry-run executes nothing.
func TestExecutor_DryRunNeverCallsRouteApplier(t *testing.T) {
	t.Parallel()
	var order []string
	driver := newRecordingDriver(func(phase string) { order = append(order, phase) })
	applier := &fakeRouteApplier{results: []apply.RouteResult{{Kind: "create_route", Member: "lab", Destination: "10.99.13.0/24", Changed: true, OK: true}}}
	exec := apply.NewExecutor(driver, apply.WithRouteApplier(applier))
	report, err := exec.Apply(t.Context(), phasePlan(nil), apply.ApplyOpts{Jobs: 1, DryRun: true})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(applier.calls) != 0 {
		t.Errorf("dry-run must not call the route applier, got %v", applier.calls)
	}
	if len(report.RouteResults) != 0 {
		t.Errorf("dry-run must not report route results: %+v", report.RouteResults)
	}
	if report.ExitCode != 0 {
		t.Errorf("dry-run exit code = %d", report.ExitCode)
	}
}

// TestExecutor_RouteStepsWithoutApplierIsInternalError proves routes are never
// silently skipped.
func TestExecutor_RouteStepsWithoutApplierIsInternalError(t *testing.T) {
	t.Parallel()
	driver := fake.New()
	exec := apply.NewExecutor(driver)
	report, err := exec.Apply(t.Context(), phasePlan(nil), apply.ApplyOpts{Jobs: 1})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if report.ExitCode != 1 {
		t.Fatalf("exit code = %d, want 1 (%+v)", report.ExitCode, report.Errors)
	}
	joined := ""
	for _, e := range report.Errors {
		joined += e.Message + "\n"
	}
	if !strings.Contains(joined, "no host-route applier") {
		t.Errorf("missing applier error not reported: %s", joined)
	}
	if len(report.Results) != 0 {
		t.Errorf("instance steps must not run: %+v", report.Results)
	}
}

// TestExecutor_NoRouteStepsKeepsApplierIdle proves the route phase is inert
// when the plan has no route steps.
func TestExecutor_NoRouteStepsKeepsApplierIdle(t *testing.T) {
	t.Parallel()
	driver := fake.New()
	applier := &fakeRouteApplier{}
	exec := apply.NewExecutor(driver, apply.WithRouteApplier(applier))
	p := &plan.Plan{Schema: "lxm/plan/v1", Steps: []plan.Step{}}
	report, err := exec.Apply(t.Context(), p, apply.ApplyOpts{})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if report.ExitCode != 0 || len(applier.calls) != 0 {
		t.Errorf("report=%+v calls=%v", report, applier.calls)
	}
}

func TestExecutor_RouteApplierErrorWithoutExitCodeDefaultsToProviderError(t *testing.T) {
	t.Parallel()
	driver := fake.New()
	applier := &fakeRouteApplier{err: errors.New("unclassified failure")}
	exec := apply.NewExecutor(driver, apply.WithRouteApplier(applier))
	report, err := exec.Apply(t.Context(), phasePlan(nil), apply.ApplyOpts{Jobs: 1})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if report.ExitCode != 4 {
		t.Errorf("exit code = %d, want 4", report.ExitCode)
	}
}
