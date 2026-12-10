package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/hostexec"
	"github.com/aiyor/lxm/internal/plan"
	"github.com/aiyor/lxm/internal/provider"
	"github.com/aiyor/lxm/internal/provider/fake"
	"github.com/aiyor/lxm/internal/routes"
)

// fakeHostRoutesManager records plan/apply calls and returns scripted data.
type fakeHostRoutesManager struct {
	cfg        *config.HostRoutesConfig
	transports map[string]string
	steps      []plan.RouteStep
	warnings   []string
	planErr    error
	results    []routes.Result
	applyErr   error
	planCalls  int
	applyCalls int
}

func (f *fakeHostRoutesManager) Plan(context.Context) ([]plan.RouteStep, []string, error) {
	f.planCalls++
	return f.steps, f.warnings, f.planErr
}

func (f *fakeHostRoutesManager) Apply(context.Context, []plan.RouteStep) ([]routes.Result, error) {
	f.applyCalls++
	return f.results, f.applyErr
}

// withFakeHostRoutesManager overrides the package factory for one test and
// restores it on cleanup.
func withFakeHostRoutesManager(t *testing.T, fakeMgr *fakeHostRoutesManager) {
	t.Helper()
	prev := newHostRoutesManager
	newHostRoutesManager = func(cfg *config.HostRoutesConfig, transports map[string]string) hostRoutesManager {
		fakeMgr.cfg = cfg
		fakeMgr.transports = transports
		return fakeMgr
	}
	t.Cleanup(func() { newHostRoutesManager = prev })
}

// hostRoutesFleet is a minimal fleet declaring fleet host transports and two
// host routes on two members.
func hostRoutesFleet(t *testing.T) string {
	t.Helper()
	return writeFleet(t, map[string]string{
		"_base.yaml": `schema: lxm/config/v2
base: true
hosts:
  lab: local
  node2: ssh://root@10.30.1.107
host_routes:
  entries:
    - member: lab
      destination: 10.99.13.0/24
      via: 10.30.1.107
    - member: node2
      destination: 10.99.11.0/24
      via: 10.30.1.149
`,
		"box.yaml": `schema: lxm/config/v2
name: routesbox
image: ubuntu:24.04
include:
  - _base.yaml
`,
	})
}

func routePlanSteps() []plan.RouteStep {
	metric := 100
	return []plan.RouteStep{
		{
			Kind:        "create_route",
			Member:      "lab",
			Destination: "10.99.13.0/24",
			Via:         "10.30.1.107",
			Changed:     true,
		},
		{
			Kind:        "update_route",
			Member:      "node2",
			Destination: "10.99.11.0/24",
			Via:         "10.30.1.149",
			Metric:      &metric,
			Changed:     true,
			Diff:        []plan.FieldDiff{{Field: "via", Old: "10.30.1.148", New: "10.30.1.149"}},
		},
		{
			Kind:        "check_route",
			Member:      "node2",
			Destination: "10.99.12.0/24",
			Via:         "10.30.1.148",
			Summary:     "already routed by an unmanaged route — left alone",
			Warnings:    []string{"route 10.99.12.0/24 on member \"node2\" is already satisfied by an unmanaged route (proto dhcp via 10.30.1.148); lxm does not adopt it and will report drift but never touch it"},
		},
	}
}

// TestRun_Plan_HostRoutesText proves the text plan section renders host routes
// with `*` for changes and `-` for observations, and renders step warnings
// inline exactly once.
func TestRun_Plan_HostRoutesText(t *testing.T) {
	dir := hostRoutesFleet(t)
	fakeMgr := &fakeHostRoutesManager{steps: routePlanSteps()}
	withFakeHostRoutesManager(t, fakeMgr)
	driver := fake.New()

	var stdout, stderr bytes.Buffer
	code := run([]string{"plan", dir}, &stdout, &stderr, driver)
	if code != 0 {
		t.Fatalf("plan returned %d, want 0. stderr: %s", code, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"Host routes: 3 step(s) on members lab, node2",
		"* create_route 10.99.13.0/24 on lab via 10.30.1.107",
		"* update_route 10.99.11.0/24 on node2 via 10.30.1.149 metric 100",
		"via: 10.30.1.148 -> 10.30.1.149",
		"- check_route 10.99.12.0/24 on node2 via 10.30.1.148 — already routed by an unmanaged route — left alone",
		"warning: route 10.99.12.0/24 on member \"node2\" is already satisfied by an unmanaged route",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("plan output missing %q:\n%s", want, out)
		}
	}
	if fakeMgr.planCalls != 1 {
		t.Errorf("expected one host-route plan call, got %d", fakeMgr.planCalls)
	}
	// The step warning is rendered inline exactly once, never repeated on
	// stderr in the aggregate Warning: block.
	if strings.Contains(stderr.String(), "already satisfied by an unmanaged route") {
		t.Errorf("step warning repeated on stderr: %s", stderr.String())
	}
	// Fleet transports reached the manager.
	if fakeMgr.transports["lab"] != "local" || fakeMgr.transports["node2"] != "ssh://root@10.30.1.107" {
		t.Errorf("transports = %v", fakeMgr.transports)
	}
}

// TestRun_Plan_HostRoutesJSON proves the additive JSON surface:
// plan.route_steps and plan.summary_details.routes.
func TestRun_Plan_HostRoutesJSON(t *testing.T) {
	dir := hostRoutesFleet(t)
	fakeMgr := &fakeHostRoutesManager{steps: routePlanSteps()}
	withFakeHostRoutesManager(t, fakeMgr)
	driver := fake.New()

	var stdout, stderr bytes.Buffer
	code := run([]string{"plan", dir, "--format", "json"}, &stdout, &stderr, driver)
	if code != 0 {
		t.Fatalf("plan --format json returned %d. stderr: %s", code, stderr.String())
	}
	var env struct {
		Plan struct {
			RouteSteps []struct {
				Kind        string `json:"kind"`
				Member      string `json:"member"`
				Destination string `json:"destination"`
				Via         string `json:"via"`
				Changed     bool   `json:"changed"`
			} `json:"route_steps"`
			Summary        map[string]int `json:"summary"`
			SummaryDetails *struct {
				Routes struct {
					Create int `json:"create"`
					Update int `json:"update"`
					Noop   int `json:"noop"`
				} `json:"routes"`
			} `json:"summary_details"`
		} `json:"plan"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("decoding envelope: %v\n%s", err, stdout.String())
	}
	if len(env.Plan.RouteSteps) != 3 {
		t.Fatalf("route_steps = %d, want 3: %s", len(env.Plan.RouteSteps), stdout.String())
	}
	if env.Plan.RouteSteps[0].Kind != "create_route" || env.Plan.RouteSteps[0].Member != "lab" {
		t.Errorf("first route step = %+v", env.Plan.RouteSteps[0])
	}
	if env.Plan.SummaryDetails == nil {
		t.Fatalf("summary_details missing: %s", stdout.String())
	}
	if got := env.Plan.SummaryDetails.Routes; got.Create != 1 || got.Update != 1 || got.Noop != 1 {
		t.Errorf("summary_details.routes = %+v", got)
	}
	// Route changes fold into the stable seven counters.
	// instance create (routesbox) + route create fold into the same counter.
	if env.Plan.Summary["create"] < 2 || env.Plan.Summary["update"] != 1 {
		t.Errorf("folded summary = %v", env.Plan.Summary)
	}
	if env.Plan.Summary["noop"] < 1 {
		t.Errorf("observation must fold into noop: %v", env.Plan.Summary)
	}
}

// TestRun_Apply_HostRoutes proves the executor route phase executes through the
// manager and the envelope/text surfaces report it.
func TestRun_Apply_HostRoutes(t *testing.T) {
	dir := hostRoutesFleet(t)
	fakeMgr := &fakeHostRoutesManager{
		steps: routePlanSteps(),
		results: []routes.Result{
			{Kind: "create_route", Member: "lab", Destination: "10.99.13.0/24", Changed: true},
			{Kind: "update_route", Member: "node2", Destination: "10.99.11.0/24", Changed: true},
			{Kind: "check_route", Member: "node2", Destination: "10.99.12.0/24", Skipped: true},
		},
	}
	withFakeHostRoutesManager(t, fakeMgr)
	driver := fake.New()

	var stdout, stderr bytes.Buffer
	code := run([]string{"apply", dir}, &stdout, &stderr, driver)
	if code != 0 {
		t.Fatalf("apply returned %d, want 0. stderr: %s", code, stderr.String())
	}
	if fakeMgr.applyCalls != 1 {
		t.Errorf("expected one host-route apply call, got %d", fakeMgr.applyCalls)
	}
	if !strings.Contains(stdout.String(), "; 3 host-route step(s)") {
		t.Errorf("apply summary missing host-route count:\n%s", stdout.String())
	}

	// JSON envelope: route_results and plan.route_steps.
	stdout.Reset()
	stderr.Reset()
	fakeMgr.applyCalls = 0
	code = run([]string{"apply", dir, "--format", "json"}, &stdout, &stderr, driver)
	if code != 0 {
		t.Fatalf("apply --format json returned %d. stderr: %s", code, stderr.String())
	}
	var env struct {
		RouteResults []struct {
			Kind        string `json:"kind"`
			Member      string `json:"member"`
			Destination string `json:"destination"`
			Changed     bool   `json:"changed"`
			OK          bool   `json:"ok"`
		} `json:"route_results"`
		Plan struct {
			RouteSteps []struct {
				Kind string `json:"kind"`
			} `json:"route_steps"`
		} `json:"plan"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("decoding envelope: %v\n%s", err, stdout.String())
	}
	if len(env.RouteResults) != 3 {
		t.Fatalf("route_results = %d, want 3: %s", len(env.RouteResults), stdout.String())
	}
	if env.RouteResults[0].Kind != "create_route" || !env.RouteResults[0].OK || !env.RouteResults[0].Changed {
		t.Errorf("first route result = %+v", env.RouteResults[0])
	}
	if len(env.Plan.RouteSteps) != 3 {
		t.Errorf("plan.route_steps = %d, want 3", len(env.Plan.RouteSteps))
	}
}

// TestRun_Apply_HostRoutesDryRun proves --dry-run executes nothing.
func TestRun_Apply_HostRoutesDryRun(t *testing.T) {
	dir := hostRoutesFleet(t)
	fakeMgr := &fakeHostRoutesManager{steps: routePlanSteps()}
	withFakeHostRoutesManager(t, fakeMgr)
	driver := fake.New()

	var stdout, stderr bytes.Buffer
	code := run([]string{"apply", dir, "--dry-run"}, &stdout, &stderr, driver)
	if code != 0 {
		t.Fatalf("apply --dry-run returned %d. stderr: %s", code, stderr.String())
	}
	if fakeMgr.applyCalls != 0 {
		t.Errorf("dry-run must not execute host routes, called %d time(s)", fakeMgr.applyCalls)
	}
	if !strings.Contains(stdout.String(), "Dry-run:") {
		t.Errorf("expected dry-run summary:\n%s", stdout.String())
	}
	// R2-P2-5: the dry-run headline must count the pending changed route steps
	// (2 of the 3 planned; check_route is an observation) in addition to the
	// pending instance create, while the step-count suffix stays.
	for _, want := range []string{"Dry-run: 3 change(s)", "; 3 host-route step(s)"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("dry-run summary missing %q:\n%s", want, stdout.String())
		}
	}
}

// TestRun_Plan_HostRoutesConfigErrorIsExit3 proves a foreign-route conflict maps
// to CONFIG_ERROR.
func TestRun_Plan_HostRoutesConfigErrorIsExit3(t *testing.T) {
	dir := hostRoutesFleet(t)
	fakeMgr := &fakeHostRoutesManager{planErr: &routes.ConfigError{Err: errStr("route 10.99.13.0/24 on member \"lab\" is already routed by an unmanaged route; refusing to hijack a foreign route")}}
	withFakeHostRoutesManager(t, fakeMgr)
	driver := fake.New()

	var stdout, stderr bytes.Buffer
	code := run([]string{"plan", dir}, &stdout, &stderr, driver)
	if code != 3 {
		t.Fatalf("plan returned %d, want 3. stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "refusing to hijack a foreign route") {
		t.Errorf("stderr = %s", stderr.String())
	}
}

// TestRun_Plan_HostRoutesTransportErrorIsExit4 proves a transport failure maps
// to PROVIDER_ERROR.
func TestRun_Plan_HostRoutesTransportErrorIsExit4(t *testing.T) {
	dir := hostRoutesFleet(t)
	fakeMgr := &fakeHostRoutesManager{planErr: &routes.RunnerError{Member: "lab", Command: "ip -j route show proto 88", Err: errStr("exit status 2")}}
	withFakeHostRoutesManager(t, fakeMgr)
	driver := fake.New()

	var stdout, stderr bytes.Buffer
	code := run([]string{"plan", dir}, &stdout, &stderr, driver)
	if code != 4 {
		t.Fatalf("plan returned %d, want 4. stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "host-route command failed") {
		t.Errorf("stderr = %s", stderr.String())
	}
}

// TestPlanHostRoutes_DoesNotFilterMembersByTarget proves route planning works
// on the full loaded fleet, never on the instance-selection subset that a
// --target/--group filter produces.
func TestPlanHostRoutes_DoesNotFilterMembersByTarget(t *testing.T) {
	dir := hostRoutesFleet(t)
	fakeMgr := &fakeHostRoutesManager{}
	withFakeHostRoutesManager(t, fakeMgr)
	driver := fake.New()
	driver.SetClustered(true)
	driver.SetClusterMembers(nil)
	driver.LocalMemberNameValue = "lab"

	loaded := loadFleetForTest(t, dir)
	cfg, steps, warnings, mgr, scope, err := planHostRoutes(t.Context(), driver, loaded)
	if err != nil {
		t.Fatalf("planHostRoutes: %v", err)
	}
	if cfg == nil || len(cfg.Entries) != 2 {
		t.Fatalf("config = %+v", cfg)
	}
	if len(steps) != 0 || len(warnings) != 0 || mgr == nil {
		t.Errorf("manager plan not called as expected: steps=%v warnings=%v mgr=%v", steps, warnings, mgr)
	}
	if fakeMgr.planCalls != 1 {
		t.Errorf("plan calls = %d", fakeMgr.planCalls)
	}
	if fakeMgr.transports["lab"] != "local" || fakeMgr.transports["node2"] != "ssh://root@10.30.1.107" {
		t.Errorf("transports = %v", fakeMgr.transports)
	}
	if strings.Join(scope, ",") != "lab,node2" {
		t.Errorf("observation scope = %v, want the two declared members", scope)
	}
}

// errStr is a tiny error helper for scripted failures.
type errStr string

func (e errStr) Error() string { return string(e) }

// loadFleetForTest loads every manifest under dir the way plan/apply do.
func loadFleetForTest(t *testing.T, dir string) []*config.Config {
	t.Helper()
	files, err := discoverYAMLFiles(dir, false, nil)
	if err != nil {
		t.Fatalf("discoverYAMLFiles: %v", err)
	}
	loaded := make([]*config.Config, 0, len(files))
	for _, file := range files {
		conf, err := config.LoadConfig(file)
		if err != nil {
			t.Fatalf("LoadConfig(%s): %v", file, err)
		}
		if err := conf.Validate(dir); err != nil {
			t.Fatalf("Validate(%s): %v", file, err)
		}
		loaded = append(loaded, conf)
	}
	return loaded
}

// TestRun_Plan_OvsBridgeMemberFromFleetHosts proves the raw-OVS provider accepts
// a bridge member declared in the fleet-wide hosts: registry, not only under
// ovs.hosts, and that the merged transport view reaches the OVS manager.
func TestRun_Plan_OvsBridgeMemberFromFleetHosts(t *testing.T) {
	dir := writeFleet(t, map[string]string{
		"_base.yaml": `schema: lxm/config/v2
base: true
hosts:
  lab: local
ovs:
  bridges:
    - name: ovslab0
      member: lab
      flows:
        - id: allow-all
          priority: 1
          actions: [ normal ]
`,
		"box.yaml": `schema: lxm/config/v2
name: ovsbox
image: ubuntu:24.04
include:
  - _base.yaml
`,
	})
	fakeMgr := &fakeOvsManager{}
	withFakeOvsManager(t, fakeMgr)
	driver := fake.New()

	var stdout, stderr bytes.Buffer
	code := run([]string{"plan", dir}, &stdout, &stderr, driver)
	if code != 0 {
		t.Fatalf("plan returned %d, want 0. stderr: %s", code, stderr.String())
	}
	if fakeMgr.cfg == nil || fakeMgr.cfg.Hosts["lab"] != "local" {
		t.Errorf("OVS manager did not receive the merged transport view: %+v", fakeMgr.cfg)
	}
}

// planeOnlyFleet declares a cleanup-only host-route plane: an explicit members:
// scope with no entries. It is how orphaned managed routes are deleted after the
// last declaration for those members was removed (R2-P1-1).
func planeOnlyFleet(t *testing.T) string {
	t.Helper()
	return writeFleet(t, map[string]string{
		"_base.yaml": `schema: lxm/config/v2
base: true
hosts:
  lab: local
  node2: ssh://root@10.30.1.107
host_routes:
  proto: 100
  members:
    - lab
    - node2
`,
		"box.yaml": `schema: lxm/config/v2
name: routesbox
image: ubuntu:24.04
include:
  - _base.yaml
`,
	})
}

// TestPlanHostRoutes_PlaneEnabledWithoutEntries proves a cleanup-only
// declaration (host_routes.members: with no entries) enables the route plane:
// the manager is created, exactly the listed members are passed as observation
// transports, and a planned orphan delete survives (P0-3/P2-1/R2-P1-1).
func TestPlanHostRoutes_PlaneEnabledWithoutEntries(t *testing.T) {
	dir := planeOnlyFleet(t)
	fakeMgr := &fakeHostRoutesManager{steps: []plan.RouteStep{
		{Kind: "delete_route", Member: "node2", Destination: "10.99.11.0/24", Via: "10.30.1.107", Changed: true},
	}}
	withFakeHostRoutesManager(t, fakeMgr)
	driver := fake.New()

	loaded := loadFleetForTest(t, dir)
	cfg, steps, _, mgr, scope, err := planHostRoutes(t.Context(), driver, loaded)
	if err != nil {
		t.Fatalf("planHostRoutes: %v", err)
	}
	if cfg == nil || len(cfg.Entries) != 0 || cfg.EffectiveProto() != 100 || len(cfg.Members) != 2 {
		t.Fatalf("plane config = %+v", cfg)
	}
	if mgr == nil || fakeMgr.planCalls != 1 {
		t.Fatalf("the route plane must be planned even without entries: mgr=%v calls=%d", mgr, fakeMgr.planCalls)
	}
	if len(steps) != 1 || steps[0].Kind != "delete_route" {
		t.Fatalf("steps = %+v", steps)
	}
	// Observation covers exactly the explicit members scope, so node2's orphan
	// is visible without touching any other host.
	if fakeMgr.transports["lab"] != "local" || fakeMgr.transports["node2"] != "ssh://root@10.30.1.107" {
		t.Errorf("transports = %v", fakeMgr.transports)
	}
	if strings.Join(scope, ",") != "lab,node2" {
		t.Errorf("scope = %v", scope)
	}
}

// TestPlanHostRoutes_BoundedScopeIgnoresUndeclaredHosts proves R2-P1-1: with no
// members: list the observation scope is the union of the declared route
// members only. Unrelated hosts: and ovs.hosts: keys (even reachable ones) are
// neither resolved nor observed, so they cannot abort the plan and can never
// lose routes.
func TestPlanHostRoutes_BoundedScopeIgnoresUndeclaredHosts(t *testing.T) {
	dir := writeFleet(t, map[string]string{
		"_base.yaml": `schema: lxm/config/v2
base: true
hosts:
  lab: local
  node2: ssh://root@10.30.1.107
  ovsbox: ssh://root@127.0.0.1:1
ovs:
  hosts:
    ovsbox: ssh://root@127.0.0.1:1
host_routes:
  entries:
    - member: lab
      destination: 10.99.13.0/24
      via: 10.30.1.107
`,
		"box.yaml": `schema: lxm/config/v2
name: routesbox
image: ubuntu:24.04
include:
  - _base.yaml
`,
	})
	fakeMgr := &fakeHostRoutesManager{}
	withFakeHostRoutesManager(t, fakeMgr)
	loaded := loadFleetForTest(t, dir)
	_, _, _, _, scope, err := planHostRoutes(t.Context(), fake.New(), loaded)
	if err != nil {
		t.Fatalf("planHostRoutes: %v", err)
	}
	if strings.Join(scope, ",") != "lab" {
		t.Fatalf("scope = %v, want only the declared route member", scope)
	}
	if _, ok := fakeMgr.transports["node2"]; ok {
		t.Errorf("unrelated hosts: key node2 must not be observed: %v", fakeMgr.transports)
	}
	if _, ok := fakeMgr.transports["ovsbox"]; ok {
		t.Errorf("unrelated ovs.hosts key must not be observed: %v", fakeMgr.transports)
	}
}

// TestPlanHostRoutes_IPv4AndIPv6Orphans proves both families of orphan are
// planned when the declarations are removed (the plan-level companion of the
// routes package family test).
func TestPlanHostRoutes_IPv4AndIPv6Orphans(t *testing.T) {
	dir := planeOnlyFleet(t)
	fakeMgr := &fakeHostRoutesManager{steps: []plan.RouteStep{
		{Kind: "delete_route", Member: "lab", Destination: "10.99.14.0/24", Changed: true},
		{Kind: "delete_route", Member: "lab", Destination: "2001:db8:99::/64", Changed: true},
	}}
	withFakeHostRoutesManager(t, fakeMgr)
	loaded := loadFleetForTest(t, dir)
	_, steps, _, _, scope, err := planHostRoutes(t.Context(), fake.New(), loaded)
	if err != nil {
		t.Fatalf("planHostRoutes: %v", err)
	}
	if strings.Join(scope, ",") != "lab,node2" {
		t.Errorf("scope = %v", scope)
	}
	kinds := 0
	for _, step := range steps {
		if step.Kind == "delete_route" {
			kinds++
		}
	}
	if kinds != 2 {
		t.Fatalf("expected both orphan families, got %+v", steps)
	}
}

// TestPlanHostRoutes_UnresolvableMemberStillErrors proves resolution never
// skips a member: a declared member with no transport and no provider is a
// CONFIG_ERROR.
func TestPlanHostRoutes_UnresolvableMemberStillErrors(t *testing.T) {
	dir := writeFleet(t, map[string]string{
		"_base.yaml": `schema: lxm/config/v2
base: true
host_routes:
  entries:
    - member: ghost
      destination: 10.99.13.0/24
      via: 10.30.1.107
`,
		"box.yaml": `schema: lxm/config/v2
name: routesbox
image: ubuntu:24.04
include:
  - _base.yaml
`,
	})
	fakeMgr := &fakeHostRoutesManager{}
	withFakeHostRoutesManager(t, fakeMgr)
	loaded := loadFleetForTest(t, dir)
	_, _, _, _, _, err := planHostRoutes(t.Context(), nil, loaded)
	if err == nil {
		t.Fatal("expected an unresolvable-member error")
	}
	var exitErr *exitError
	if !errors.As(err, &exitErr) || exitErr.code != 3 {
		t.Fatalf("error = %v, want exit 3", err)
	}
	if !strings.Contains(err.Error(), "cannot decide whether host-route member") {
		t.Errorf("error message = %v", err)
	}
	if fakeMgr.planCalls != 0 {
		t.Errorf("no manager must be planned when a member is unresolvable")
	}
}

// TestPlanHostRoutes_ReHomeStaleOverrideIsConfigError covers P1-4: a
// member-homed vswitch whose new home member still has a delete_route step for
// the segment subnet (a stale override from the previous home) cannot be
// applied safely and must fail with remediation.
func TestPlanHostRoutes_ReHomeStaleOverrideIsConfigError(t *testing.T) {
	dir := memberSegmentFleet(t)
	fakeMgr := &fakeHostRoutesManager{steps: []plan.RouteStep{
		{Kind: "delete_route", Member: "node2", Destination: "10.99.13.0/24", Changed: true},
	}}
	withFakeHostRoutesManager(t, fakeMgr)
	loaded := loadFleetForTest(t, dir)
	_, _, _, _, _, err := planHostRoutes(t.Context(), clusteredDriver(), loaded)
	if err == nil {
		t.Fatal("expected the re-home transition to be rejected")
	}
	var exitErr *exitError
	if !errors.As(err, &exitErr) || exitErr.code != 3 {
		t.Fatalf("error = %v, want exit 3", err)
	}
	for _, want := range []string{"cannot be applied safely", "Re-create the Incus network", "stale override"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err.Error(), want)
		}
	}
}

// TestPlanHostRoutes_DeleteOfStillDeclaredSegmentKeepsProvenance covers P2-12:
// an orphan delete for a destination belonging to a still-declared member-homed
// vswitch keeps/gets the derived marker when it is not on the home member.
func TestPlanHostRoutes_DeleteOfStillDeclaredSegmentKeepsProvenance(t *testing.T) {
	dir := memberSegmentFleet(t)
	fakeMgr := &fakeHostRoutesManager{steps: []plan.RouteStep{
		{Kind: "delete_route", Member: "lab", Destination: "10.99.13.0/24", Changed: true},
	}}
	withFakeHostRoutesManager(t, fakeMgr)
	loaded := loadFleetForTest(t, dir)
	_, steps, _, _, _, err := planHostRoutes(t.Context(), clusteredDriver(), loaded)
	if err != nil {
		t.Fatalf("planHostRoutes: %v", err)
	}
	if len(steps) != 1 || steps[0].Derived != "vswitch:l3-c" {
		t.Fatalf("orphan delete must keep the derived provenance: %+v", steps)
	}
}

// TestPlanHostRoutes_RemoteProviderRequiresExplicitHosts covers P1-1 at the CLI
// wiring level: a remote provider endpoint's local member name is not "this
// machine", so the member must be declared under hosts: instead of silently
// running its routes locally.
func TestPlanHostRoutes_RemoteProviderRequiresExplicitHosts(t *testing.T) {
	dir := writeFleet(t, map[string]string{
		"_base.yaml": `schema: lxm/config/v2
base: true
host_routes:
  entries:
    - member: lab
      destination: 10.99.13.0/24
      via: 10.30.1.107
`,
		"box.yaml": `schema: lxm/config/v2
name: routesbox
image: ubuntu:24.04
include:
  - _base.yaml
`,
	})
	driver := fake.New()
	driver.Clustered = true
	driver.LocalMemberNameValue = "lab"
	driver.Members["lab"] = &provider.ClusterMember{ServerName: "lab", URL: "https://10.30.1.149:8443"}
	remote := false
	driver.LocalEndpointValue = &remote

	loaded := loadFleetForTest(t, dir)
	_, _, _, _, _, err := planHostRoutes(t.Context(), driver, loaded)
	if err == nil {
		t.Fatal("a remote provider endpoint must not resolve its local member name to this machine")
	}
	var exitErr *exitError
	if !errors.As(err, &exitErr) || exitErr.code != 3 {
		t.Fatalf("error = %v, want exit 3", err)
	}
	for _, want := range []string{"provider endpoint is remote", "declare the transport under hosts:"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err.Error(), want)
		}
	}
}

// TestPlanHostRoutes_TargetedProviderRequiresExplicitHosts covers the --target
// half of P1-1.
func TestPlanHostRoutes_TargetedProviderRequiresExplicitHosts(t *testing.T) {
	dir := writeFleet(t, map[string]string{
		"_base.yaml": `schema: lxm/config/v2
base: true
host_routes:
  entries:
    - member: node2
      destination: 10.99.11.0/24
      via: 10.30.1.149
`,
		"box.yaml": `schema: lxm/config/v2
name: routesbox
image: ubuntu:24.04
include:
  - _base.yaml
`,
	})
	driver := fake.New()
	driver.Clustered = true
	driver.LocalMemberNameValue = "node2"
	driver.Members["node2"] = &provider.ClusterMember{ServerName: "node2", URL: "https://10.30.1.107:8443"}
	targeted, ok := driver.UseTarget("node2").(*fake.FakeDriver)
	if !ok {
		t.Fatal("UseTarget did not return a FakeDriver")
	}

	loaded := loadFleetForTest(t, dir)
	_, _, _, _, _, err := planHostRoutes(t.Context(), targeted, loaded)
	if err == nil {
		t.Fatal("a targeted provider's local member name must not resolve to this machine")
	}
	var exitErr *exitError
	if !errors.As(err, &exitErr) || exitErr.code != 3 {
		t.Fatalf("error = %v, want exit 3", err)
	}
	for _, want := range []string{"targeted at", "declare the transport under hosts:"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err.Error(), want)
		}
	}
}

// TestPlanHostRoutes_RemovedMemberDeclarationPlansDelete proves the last-entry
// removal case at the CLI layer: the member whose declaration disappeared is
// still observed, so the manager can plan its delete_route (P0-3).
func TestPlanHostRoutes_RemovedMemberDeclarationPlansDelete(t *testing.T) {
	dir := writeFleet(t, map[string]string{
		"_base.yaml": `schema: lxm/config/v2
base: true
hosts:
  lab: local
  node2: ssh://root@10.30.1.107
host_routes:
  members:
    - lab
    - node2
  entries:
    - member: lab
      destination: 10.99.13.0/24
      via: 10.30.1.107
`,
		"box.yaml": `schema: lxm/config/v2
name: routesbox
image: ubuntu:24.04
include:
  - _base.yaml
`,
	})
	fakeMgr := &fakeHostRoutesManager{steps: []plan.RouteStep{
		{Kind: "delete_route", Member: "node2", Destination: "10.99.11.0/24", Changed: true},
	}}
	withFakeHostRoutesManager(t, fakeMgr)
	loaded := loadFleetForTest(t, dir)
	_, steps, _, _, _, err := planHostRoutes(t.Context(), fake.New(), loaded)
	if err != nil {
		t.Fatalf("planHostRoutes: %v", err)
	}
	var found bool
	for _, step := range steps {
		if step.Kind == "delete_route" && step.Member == "node2" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the removed member's orphan delete was not planned: %+v", steps)
	}
}

// ----------------------------------------------------------------------------
// Bounded observation scope (R2-P1-1): scripted real-manager tests
// ----------------------------------------------------------------------------

// scriptedHostRunner is a hostexec.Runner for cmd-level tests: it records every
// (member, argv) and answers through a scripted response function, so tests can
// prove exactly which members the route plane contacts.
type scriptedHostRunner struct {
	mu      sync.Mutex
	calls   []string
	members []string
	respond func(member string, argv []string) (stdout string, stderr string, err error)
}

func (r *scriptedHostRunner) Run(_ context.Context, member string, argv []string) (string, string, error) {
	r.mu.Lock()
	r.calls = append(r.calls, member+" "+strings.Join(argv, " "))
	r.members = append(r.members, member)
	respond := r.respond
	r.mu.Unlock()
	if respond == nil {
		return "", "", nil
	}
	return respond(member, argv)
}

func (r *scriptedHostRunner) calledMembers() map[string]bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	seen := make(map[string]bool, len(r.members))
	for _, member := range r.members {
		seen[member] = true
	}
	return seen
}

// withScriptedHostRoutesManager replaces the host-route manager factory with a
// real Manager over a scripted Runner, so the full observation path (transport
// resolution included) runs without root or a remote host.
func withScriptedHostRoutesManager(t *testing.T, runner *scriptedHostRunner) {
	t.Helper()
	prev := newHostRoutesManager
	newHostRoutesManager = func(cfg *config.HostRoutesConfig, transports map[string]string) hostRoutesManager {
		client := routes.NewClientWithRunner(runner, transports)
		return routes.NewManagerWithClient(cfg, client)
	}
	t.Cleanup(func() { newHostRoutesManager = prev })
}

// emptyRouteResponder answers every command with no routes and forwarding
// enabled.
func emptyRouteResponder(_ string, argv []string) (string, string, error) {
	if len(argv) > 0 && argv[0] == "cat" {
		return "1\n", "", nil
	}
	return "[]", "", nil
}

// TestPlanHostRoutes_UnrelatedOvsHostUnreachableDoesNotAbort proves R2-P1-1
// repro 1: an OVS-only host (unreachable transport) that no route targets must
// not be contacted, so it cannot fail the plan.
func TestPlanHostRoutes_UnrelatedOvsHostUnreachableDoesNotAbort(t *testing.T) {
	dir := writeFleet(t, map[string]string{
		"_base.yaml": `schema: lxm/config/v2
base: true
hosts:
  lab: local
ovs:
  hosts:
    ovsbox: ssh://root@127.0.0.1:1
host_routes:
  entries:
    - member: lab
      destination: 10.99.13.0/24
      via: 10.30.1.107
`,
		"box.yaml": `schema: lxm/config/v2
name: routesbox
image: ubuntu:24.04
include:
  - _base.yaml
`,
	})
	runner := &scriptedHostRunner{respond: func(member string, argv []string) (string, string, error) {
		if member != "lab" {
			return "", "ssh: connect to host 127.0.0.1 port 1: Connection refused", errStr("exit status 255")
		}
		return emptyRouteResponder(member, argv)
	}}
	withScriptedHostRoutesManager(t, runner)
	loaded := loadFleetForTest(t, dir)
	_, steps, _, _, scope, err := planHostRoutes(t.Context(), fake.New(), loaded)
	if err != nil {
		t.Fatalf("an unrelated unreachable OVS host must not abort the plan: %v", err)
	}
	if strings.Join(scope, ",") != "lab" {
		t.Errorf("scope = %v", scope)
	}
	if len(steps) != 1 || steps[0].Kind != "create_route" || steps[0].Member != "lab" {
		t.Errorf("steps = %+v", steps)
	}
	if runner.calledMembers()["ovsbox"] {
		t.Errorf("the OVS-only host must never be contacted: %v", runner.calls)
	}
}

// TestPlanHostRoutes_UnrelatedReachableHostNeverDeleted proves R2-P1-1 repro 2:
// even a reachable unrelated host that carries an lxm-tagged route is not route
// scope, so the plan never deletes its route.
func TestPlanHostRoutes_UnrelatedReachableHostNeverDeleted(t *testing.T) {
	dir := writeFleet(t, map[string]string{
		"_base.yaml": `schema: lxm/config/v2
base: true
hosts:
  lab: local
  shared: local
host_routes:
  entries:
    - member: lab
      destination: 10.99.13.0/24
      via: 10.30.1.107
`,
		"box.yaml": `schema: lxm/config/v2
name: routesbox
image: ubuntu:24.04
include:
  - _base.yaml
`,
	})
	runner := &scriptedHostRunner{respond: func(member string, argv []string) (string, string, error) {
		if member == "shared" && len(argv) > 2 && argv[1] == "route" {
			// A route another lxm fleet owns on a host this manifest never
			// declares as a route member.
			return `[{"dst":"10.9.9.0/24","gateway":"10.30.9.9","metric":100}]`, "", nil
		}
		return emptyRouteResponder(member, argv)
	}}
	withScriptedHostRoutesManager(t, runner)
	loaded := loadFleetForTest(t, dir)
	_, steps, _, _, _, err := planHostRoutes(t.Context(), fake.New(), loaded)
	if err != nil {
		t.Fatalf("planHostRoutes: %v", err)
	}
	for _, step := range steps {
		if step.Kind == "delete_route" {
			t.Errorf("unrelated host route must never be planned for deletion: %+v", step)
		}
	}
	if runner.calledMembers()["shared"] {
		t.Errorf("an unrelated hosts: key must not be observed: %v", runner.calls)
	}
}

// TestPlanHostRoutes_ExplicitMembersEnablesCleanupOnlyPlane proves the
// cleanup-only declaration: members: with no entries observes exactly those
// members and plans the deletion of their orphaned managed routes.
func TestPlanHostRoutes_ExplicitMembersEnablesCleanupOnlyPlane(t *testing.T) {
	dir := writeFleet(t, map[string]string{
		"_base.yaml": `schema: lxm/config/v2
base: true
hosts:
  lab: local
  node2: ssh://root@10.30.1.107
host_routes:
  proto: 88
  members:
    - node2
    - lab
`,
		"box.yaml": `schema: lxm/config/v2
name: routesbox
image: ubuntu:24.04
include:
  - _base.yaml
`,
	})
	runner := &scriptedHostRunner{respond: func(member string, argv []string) (string, string, error) {
		if member == "node2" && len(argv) > 5 && argv[len(argv)-1] == "88" {
			return `[{"dst":"10.99.11.0/24","gateway":"10.30.1.107","metric":100}]`, "", nil
		}
		return emptyRouteResponder(member, argv)
	}}
	withScriptedHostRoutesManager(t, runner)
	loaded := loadFleetForTest(t, dir)
	cfg, steps, _, _, scope, err := planHostRoutes(t.Context(), fake.New(), loaded)
	if err != nil {
		t.Fatalf("planHostRoutes: %v", err)
	}
	if cfg == nil || len(cfg.Entries) != 0 {
		t.Fatalf("config = %+v", cfg)
	}
	// The scope is canonicalised (sorted) by config normalization.
	if strings.Join(scope, ",") != "lab,node2" {
		t.Errorf("scope = %v", scope)
	}
	if len(steps) != 1 || steps[0].Kind != "delete_route" || steps[0].Member != "node2" || steps[0].Destination != "10.99.11.0/24" {
		t.Fatalf("steps = %+v", steps)
	}
	if !runner.calledMembers()["node2"] || !runner.calledMembers()["lab"] {
		t.Errorf("both declared members must be observed: %v", runner.calledMembers())
	}
}

// TestPlanHostRoutes_EntriesMemberOutsideMembersIsConfigError proves a route
// member outside an explicit members: scope is CONFIG_ERROR (exit 3), including
// when the conflict only appears at the fleet union.
func TestPlanHostRoutes_EntriesMemberOutsideMembersIsConfigError(t *testing.T) {
	dir := writeFleet(t, map[string]string{
		"_base.yaml": `schema: lxm/config/v2
base: true
hosts:
  lab: local
  node2: ssh://root@10.30.1.107
host_routes:
  members:
    - lab
`,
		"other.yaml": `schema: lxm/config/v2
name: otherbox
image: ubuntu:24.04
host_routes:
  entries:
    - member: node2
      destination: 10.99.11.0/24
      via: 10.30.1.149
`,
		"box.yaml": `schema: lxm/config/v2
name: routesbox
image: ubuntu:24.04
include:
  - _base.yaml
`,
	})
	withFakeHostRoutesManager(t, &fakeHostRoutesManager{})
	loaded := loadFleetForTest(t, dir)
	_, _, _, _, _, err := planHostRoutes(t.Context(), fake.New(), loaded)
	if err == nil {
		t.Fatal("expected an entries-member-outside-members error")
	}
	var exitErr *exitError
	if !errors.As(err, &exitErr) || exitErr.code != 3 {
		t.Fatalf("error = %v, want exit 3", err)
	}
	for _, want := range []string{"not listed in host_routes.members", "node2"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err.Error(), want)
		}
	}
}

// TestPlanHostRoutes_DerivedMemberOutsideMembersIsConfigError proves a derived
// route (issue #45) targeting a member outside an explicit members: scope is the
// same CONFIG_ERROR.
func TestPlanHostRoutes_DerivedMemberOutsideMembersIsConfigError(t *testing.T) {
	dir := writeFleet(t, map[string]string{
		"_base.yaml": `schema: lxm/config/v2
base: true
hosts:
  lab: local
vswitches:
  - name: l3-a
    ipv4: 10.99.11.1/24
    member: lab
host_routes:
  members:
    - lab
`,
		"box.yaml": `schema: lxm/config/v2
name: l3box
image: ubuntu:24.04
include:
  - _base.yaml
`,
	})
	withFakeHostRoutesManager(t, &fakeHostRoutesManager{})
	loaded := loadFleetForTest(t, dir)
	_, _, _, _, _, err := planHostRoutes(t.Context(), clusteredDriver(), loaded)
	if err == nil {
		t.Fatal("expected a derived-member-outside-members error")
	}
	var exitErr *exitError
	if !errors.As(err, &exitErr) || exitErr.code != 3 {
		t.Fatalf("error = %v, want exit 3", err)
	}
	for _, want := range []string{"not listed in host_routes.members", "node2", "derived"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err.Error(), want)
		}
	}
}

// TestApplyHostRoutes_VerificationFailureMarksResultsNotOK proves the apply
// report never claims ok=true for a step whose post-apply verification failed
// (R2-P2-4): applyHostRoutes derives OK from the routes result error.
func TestApplyHostRoutes_VerificationFailureMarksResultsNotOK(t *testing.T) {
	verifyErr := &routes.RunnerError{Member: "lab", Command: "ip route verify 10.99.13.0/24", Err: errStr("observed 0 managed route(s) matching the declared route")}
	mgr := &fakeHostRoutesManager{
		results: []routes.Result{{
			Kind: "create_route", Member: "lab", Destination: "10.99.13.0/24",
			Changed: true, Error: verifyErr.Error(), RolledBack: true,
		}},
		applyErr: verifyErr,
	}
	results, err := applyHostRoutes(t.Context(), mgr, []plan.RouteStep{{Kind: "create_route", Member: "lab", Destination: "10.99.13.0/24", Changed: true}})
	if err == nil {
		t.Fatal("expected the verification failure to be returned")
	}
	if len(results) != 1 || results[0].OK {
		t.Fatalf("a verification failure must report ok=false: %+v", results)
	}
	if results[0].Error == "" {
		t.Errorf("the changed result must carry the verification error: %+v", results[0])
	}
}

// TestRun_Plan_PlaneWithoutMembersWarns proves a plane-enabled block with no
// members:/entries is visibly a no-op: the plan renders the empty observation
// scope and warns that no orphan cleanup can happen (R2-P2-6).
func TestRun_Plan_PlaneWithoutMembersWarns(t *testing.T) {
	dir := writeFleet(t, map[string]string{
		"_base.yaml": `schema: lxm/config/v2
base: true
hosts:
  lab: local
host_routes:
  proto: 100
`,
		"box.yaml": `schema: lxm/config/v2
name: routesbox
image: ubuntu:24.04
include:
  - _base.yaml
`,
	})
	fakeMgr := &fakeHostRoutesManager{}
	withFakeHostRoutesManager(t, fakeMgr)
	var stdout, stderr bytes.Buffer
	if code := run([]string{"plan", dir}, &stdout, &stderr, fake.New()); code != 0 {
		t.Fatalf("plan returned %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Host routes: 0 step(s) on members (none)") {
		t.Errorf("plan must render the empty observation scope:\n%s", stdout.String())
	}
	if !strings.Contains(stderr.String(), "observation scope is empty") {
		t.Errorf("plan must warn about the empty scope:\n%s", stderr.String())
	}
	if len(fakeMgr.transports) != 0 {
		t.Errorf("no member may be observed: %v", fakeMgr.transports)
	}
}

// forwardingProbeStub answers the advisory forwarding probes in-process.
type forwardingProbeStub struct {
	value  string
	mu     sync.Mutex
	member []string
}

func (p *forwardingProbeStub) Run(_ context.Context, member string, argv []string) (string, string, error) {
	p.mu.Lock()
	p.member = append(p.member, member)
	value := p.value
	p.mu.Unlock()
	if len(argv) > 0 && argv[0] == "cat" {
		if value == "" {
			value = "1"
		}
		return value + "\n", "", nil
	}
	return "[]", "", nil
}

func (p *forwardingProbeStub) members() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.member...)
}

// stubForwardingProbes installs a forwarding probe stub for the package tests.
func stubForwardingProbes() {
	newForwardingProbeRunner = func(map[string]string) hostexec.Runner {
		return &forwardingProbeStub{}
	}
}

// withForwardingProbe replaces the forwarding probe runner for one test.
func withForwardingProbe(t *testing.T, probe *forwardingProbeStub) {
	t.Helper()
	prev := newForwardingProbeRunner
	newForwardingProbeRunner = func(map[string]string) hostexec.Runner { return probe }
	t.Cleanup(func() { newForwardingProbeRunner = prev })
}

// TestPlanHostRoutes_HomeMemberForwardingProbed proves R2-P2-3/R3-P1: the home
// member of a member-homed vswitch carries no derived override route but is
// route-plane topology — it is always included in the observation scope and its
// forwarding precondition is probed even when no planned step names it.
func TestPlanHostRoutes_HomeMemberForwardingProbed(t *testing.T) {
	dir := writeFleet(t, map[string]string{
		"_base.yaml": `schema: lxm/config/v2
base: true
hosts:
  lab: local
vswitches:
  - name: l3-a
    ipv4: 10.99.11.1/24
    member: lab
host_routes:
  entries:
    - member: node2
      destination: 10.99.20.0/24
      via: 10.30.1.149
`,
		"box.yaml": `schema: lxm/config/v2
name: l3box
image: ubuntu:24.04
include:
  - _base.yaml
`,
	})
	probe := &forwardingProbeStub{value: "0"}
	withForwardingProbe(t, probe)
	fakeMgr := &fakeHostRoutesManager{}
	withFakeHostRoutesManager(t, fakeMgr)
	loaded := loadFleetForTest(t, dir)
	_, _, warnings, _, scope, err := planHostRoutes(t.Context(), clusteredDriver(), loaded)
	if err != nil {
		t.Fatalf("planHostRoutes: %v", err)
	}
	if strings.Join(scope, ",") != "lab,node2" {
		t.Errorf("scope = %v, want the route-target member and the home member", scope)
	}
	joined := strings.Join(warnings, "\n")
	for _, want := range []string{`member "lab" does not forward IPv4`, "black-holed"} {
		if !strings.Contains(joined, want) {
			t.Errorf("warnings %q missing %q", joined, want)
		}
	}
	found := false
	for _, member := range probe.members() {
		if member == "lab" {
			found = true
		}
	}
	if !found {
		t.Errorf("the home member lab was not probed: %v", probe.members())
	}
}

// TestRun_Apply_FailedOverrideAddExits4AndPreservesRoute proves the CLI contract
// for R2-P1-2: a failed override add (unreachable gateway) exits 4 and the
// connected route was not deleted first.
func TestRun_Apply_FailedOverrideAddExits4AndPreservesRoute(t *testing.T) {
	dir := writeFleet(t, map[string]string{
		"_base.yaml": `schema: lxm/config/v2
base: true
hosts:
  lab: local
host_routes:
  entries:
    - member: lab
      destination: 10.99.41.0/24
      via: 10.30.9.9
      override: true
`,
		"box.yaml": `schema: lxm/config/v2
name: routesbox
image: ubuntu:24.04
include:
  - _base.yaml
`,
	})
	runner := &scriptedHostRunner{respond: func(_ string, argv []string) (string, string, error) {
		line := strings.Join(argv, " ")
		switch {
		case strings.HasPrefix(line, "cat "):
			return "1\n", "", nil
		case strings.Contains(line, "exact 10.99.41.0/24"):
			return `[{"dst":"10.99.41.0/24","dev":"seg0","protocol":"kernel"}]`, "", nil
		case strings.Contains(line, " route add "):
			return "", "RTNETLINK answers: Nexthop has invalid gateway", errStr("exit status 2")
		}
		return "[]", "", nil
	}}
	withScriptedHostRoutesManager(t, runner)
	var stdout, stderr bytes.Buffer
	code := run([]string{"apply", dir}, &stdout, &stderr, fake.New())
	if code != 4 {
		t.Fatalf("apply returned %d, want 4 (PROVIDER_ERROR). stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "Nexthop has invalid gateway") {
		t.Errorf("stderr must carry the route failure: %s", stderr.String())
	}
	var deleted bool
	for _, call := range runner.calls {
		if strings.Contains(call, " route del ") {
			deleted = true
			t.Errorf("the connected route must not be deleted before the add succeeds: %q", call)
		}
	}
	if deleted {
		t.FailNow()
	}
}

// TestPlanHostRoutes_StandaloneLocalProviderResolvesHostnameMember proves the
// R2-P2 standalone-provider regression is fixed: a non-clustered local
// Unix-socket daemon (empty ServerName) can resolve `member: <os.Hostname>`
// without a hosts: entry, because the local endpoint identity is unambiguous.
func TestPlanHostRoutes_StandaloneLocalProviderResolvesHostnameMember(t *testing.T) {
	hostname, err := os.Hostname()
	if err != nil || hostname == "" {
		t.Skip("no hostname available")
	}
	if err := config.ValidateHostKey(hostname); err != nil {
		t.Skipf("hostname %q is not a valid member name: %v", hostname, err)
	}
	dir := writeFleet(t, map[string]string{
		"_base.yaml": `schema: lxm/config/v2
base: true
host_routes:
  entries:
    - member: ` + hostname + `
      destination: 10.99.13.0/24
      via: 10.30.1.107
`,
		"box.yaml": `schema: lxm/config/v2
name: routesbox
image: ubuntu:24.04
include:
  - _base.yaml
`,
	})
	fakeMgr := &fakeHostRoutesManager{}
	withFakeHostRoutesManager(t, fakeMgr)
	// A standalone local daemon: not clustered, Unix-socket endpoint, untargeted.
	driver := fake.New()
	loaded := loadFleetForTest(t, dir)
	_, _, _, _, scope, err := planHostRoutes(t.Context(), driver, loaded)
	if err != nil {
		t.Fatalf("a standalone local provider must resolve the hostname member: %v", err)
	}
	if strings.Join(scope, ",") != hostname {
		t.Errorf("scope = %v, want [%s]", scope, hostname)
	}
	if got := fakeMgr.transports[hostname]; got != "local" {
		t.Errorf("transport[%s] = %q, want local", hostname, got)
	}
}

// TestRun_Apply_HostRoutesVerificationFailureJSON proves the JSON surface never
// reports ok=true for a changed route step whose post-apply verification failed
// (R2-P2-4): route_results carries ok=false and the verification error.
func TestRun_Apply_HostRoutesVerificationFailureJSON(t *testing.T) {
	dir := hostRoutesFleet(t)
	verifyErr := "host-route command failed on member \"lab\": ip route verify 10.99.13.0/24: observed 0 managed route(s) matching the declared route (want exactly 1)"
	fakeMgr := &fakeHostRoutesManager{
		steps: routePlanSteps(),
		results: []routes.Result{{
			Kind: "create_route", Member: "lab", Destination: "10.99.13.0/24",
			Changed: true, Error: verifyErr, RolledBack: true,
		}},
		applyErr: &routes.RunnerError{Member: "lab", Command: "ip route verify 10.99.13.0/24", Err: errStr("observed 0 managed route(s)")},
	}
	withFakeHostRoutesManager(t, fakeMgr)
	driver := fake.New()
	var stdout, stderr bytes.Buffer
	code := run([]string{"apply", dir, "--format", "json"}, &stdout, &stderr, driver)
	if code != 4 {
		t.Fatalf("apply --format json returned %d, want 4. stderr: %s", code, stderr.String())
	}
	var env struct {
		RouteResults []struct {
			Kind    string `json:"kind"`
			Changed bool   `json:"changed"`
			OK      bool   `json:"ok"`
			Error   string `json:"error"`
		} `json:"route_results"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("decoding envelope: %v\n%s", err, stdout.String())
	}
	if len(env.RouteResults) != 1 {
		t.Fatalf("route_results = %d, want 1: %s", len(env.RouteResults), stdout.String())
	}
	if env.RouteResults[0].OK {
		t.Errorf("a verification failure must report ok=false: %+v", env.RouteResults[0])
	}
	if env.RouteResults[0].Error == "" {
		t.Errorf("the changed result must carry the verification error: %+v", env.RouteResults[0])
	}
}

// TestPlanHostRoutes_UnreachableClusterMemberOutsideScopeDoesNotAbort proves
// R2-P1-1 repro 3: a fleet that declares a route on one member of a larger
// cluster does not contact (or require) the other cluster members.
func TestPlanHostRoutes_UnreachableClusterMemberOutsideScopeDoesNotAbort(t *testing.T) {
	dir := writeFleet(t, map[string]string{
		"_base.yaml": `schema: lxm/config/v2
base: true
hosts:
  lab: local
host_routes:
  members:
    - lab
  entries:
    - member: lab
      destination: 10.99.13.0/24
      via: 10.30.1.107
`,
		"box.yaml": `schema: lxm/config/v2
name: routesbox
image: ubuntu:24.04
include:
  - _base.yaml
`,
	})
	runner := &scriptedHostRunner{respond: func(member string, argv []string) (string, string, error) {
		if member != "lab" {
			return "", "ssh: connect to host node2: No route to host", errStr("exit status 255")
		}
		return emptyRouteResponder(member, argv)
	}}
	withScriptedHostRoutesManager(t, runner)
	driver := clusteredDriver()
	driver.Members["node3"] = &provider.ClusterMember{ServerName: "node3"}
	loaded := loadFleetForTest(t, dir)
	_, steps, _, _, scope, err := planHostRoutes(t.Context(), driver, loaded)
	if err != nil {
		t.Fatalf("an unreachable cluster member outside the scope must not abort the plan: %v", err)
	}
	if strings.Join(scope, ",") != "lab" {
		t.Errorf("scope = %v", scope)
	}
	if len(steps) != 1 || steps[0].Kind != "create_route" {
		t.Errorf("steps = %+v", steps)
	}
	for member := range runner.calledMembers() {
		if member != "lab" {
			t.Errorf("member %q outside the scope must not be contacted", member)
		}
	}
}

// ----------------------------------------------------------------------------
// Round-3 P1: member-homed vswitch home members are route-plane topology
// ----------------------------------------------------------------------------

// TestPlanHostRoutes_ReHomeDetectedWithoutMembersList proves R3-P1: with no
// explicit members: list the auto-scope includes the home member of a declared
// member-homed vswitch, so a stale managed override route left on the new home
// (a re-home) is observed and the safety check fires instead of being bypassed.
func TestPlanHostRoutes_ReHomeDetectedWithoutMembersList(t *testing.T) {
	dir := writeFleet(t, map[string]string{
		"_base.yaml": `schema: lxm/config/v2
base: true
hosts:
  lab: local
vswitches:
  - name: l3-c
    ipv4: 10.99.13.1/24
    member: node2
`,
		"box.yaml": `schema: lxm/config/v2
name: l3box
image: ubuntu:24.04
include:
  - _base.yaml
`,
	})
	runner := &scriptedHostRunner{respond: func(member string, argv []string) (string, string, error) {
		line := strings.Join(argv, " ")
		if strings.HasPrefix(line, "cat ") {
			return "1\n", "", nil
		}
		if member == "node2" && strings.Contains(line, " show proto ") && !strings.Contains(line, " -6 ") {
			// The stale override left by the previous home (lab) still points
			// this member's segment at lab.
			return `[{"dst":"10.99.13.0/24","gateway":"10.30.1.149","metric":100}]`, "", nil
		}
		return "[]", "", nil
	}}
	withScriptedHostRoutesManager(t, runner)
	loaded := loadFleetForTest(t, dir)
	_, _, _, _, _, err := planHostRoutes(t.Context(), clusteredDriver(), loaded)
	if err == nil {
		t.Fatal("a re-home with a stale override on the new home must not plan silently")
	}
	var exitErr *exitError
	if !errors.As(err, &exitErr) || exitErr.code != 3 {
		t.Fatalf("error = %v, want exit 3", err)
	}
	for _, want := range []string{"cannot be applied safely", "stale override", "Re-create the Incus network"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err.Error(), want)
		}
	}
	// The error is only reachable if home member node2 was observed: its scope
	// is discarded on the failure path, and the runner proves the contact.
	if !runner.calledMembers()["node2"] {
		t.Errorf("the home member must be observed for re-home detection: %v", runner.calledMembers())
	}
}

// TestPlanHostRoutes_RemovedSegmentOrphanOnOtherSegmentHomeIsCleaned proves
// R3-P1 repro B: cluster lab/node2/node3, vswitch A (home lab) removed while
// vswitch B (home node2) remains. The auto-scope from B is only B's derived
// targets (lab, node3); node2 — B's home, carrying A's stale override — is
// observed because home members are topology, so A's orphan is planned and does
// not leak silently. The connected-route warning stays (the kernel does not
// restore the destroyed connected route).
func TestPlanHostRoutes_RemovedSegmentOrphanOnOtherSegmentHomeIsCleaned(t *testing.T) {
	dir := writeFleet(t, map[string]string{
		"_base.yaml": `schema: lxm/config/v2
base: true
hosts:
  lab: local
vswitches:
  - name: l3-b
    ipv4: 10.99.12.1/24
    member: node2
`,
		"box.yaml": `schema: lxm/config/v2
name: l3box
image: ubuntu:24.04
include:
  - _base.yaml
`,
	})
	runner := &scriptedHostRunner{respond: func(member string, argv []string) (string, string, error) {
		line := strings.Join(argv, " ")
		if strings.HasPrefix(line, "cat ") {
			return "1\n", "", nil
		}
		if member == "node2" && strings.Contains(line, " show proto ") && !strings.Contains(line, " -6 ") {
			// The removed vswitch (home lab) had installed this on node2, which
			// is also l3-b's home and therefore part of the bounded scope.
			return `[{"dst":"10.99.11.0/24","gateway":"10.30.1.149","metric":100}]`, "", nil
		}
		return "[]", "", nil
	}}
	withScriptedHostRoutesManager(t, runner)
	driver := clusteredDriver()
	driver.Members["node3"] = &provider.ClusterMember{ServerName: "node3", URL: "https://10.30.1.150:8443"}
	loaded := loadFleetForTest(t, dir)
	_, steps, warnings, _, scope, err := planHostRoutes(t.Context(), driver, loaded)
	if err != nil {
		t.Fatalf("planHostRoutes: %v", err)
	}
	if strings.Join(scope, ",") != "lab,node2,node3" {
		t.Errorf("scope = %v, want B's derived targets plus its home member", scope)
	}
	var deleteStep *plan.RouteStep
	for i := range steps {
		if steps[i].Kind == "delete_route" && steps[i].Member == "node2" && steps[i].Destination == "10.99.11.0/24" {
			deleteStep = &steps[i]
		}
	}
	if deleteStep == nil {
		t.Fatalf("the removed segment's orphan on the other segment's home was not planned: %+v", steps)
	}
	joined := strings.Join(warnings, "\n")
	for _, want := range []string{"not declared in this fleet", "not restored automatically"} {
		if !strings.Contains(joined, want) {
			t.Errorf("warnings %q missing %q", joined, want)
		}
	}
}

// TestPlanHostRoutes_ExplicitMembersMustIncludeHomeMember proves R3-P1: an
// explicit host_routes.members: scope that omits a declared member-homed
// vswitch's home member is CONFIG_ERROR with an explanation (the home member
// must be observed to detect re-homing).
func TestPlanHostRoutes_ExplicitMembersMustIncludeHomeMember(t *testing.T) {
	dir := writeFleet(t, map[string]string{
		"_base.yaml": `schema: lxm/config/v2
base: true
hosts:
  lab: local
vswitches:
  - name: l3-a
    ipv4: 10.99.11.1/24
    member: lab
host_routes:
  members:
    - node2
`,
		"box.yaml": `schema: lxm/config/v2
name: l3box
image: ubuntu:24.04
include:
  - _base.yaml
`,
	})
	withFakeHostRoutesManager(t, &fakeHostRoutesManager{})
	loaded := loadFleetForTest(t, dir)
	_, _, _, _, _, err := planHostRoutes(t.Context(), clusteredDriver(), loaded)
	if err == nil {
		t.Fatal("expected the missing home member to be rejected")
	}
	var exitErr *exitError
	if !errors.As(err, &exitErr) || exitErr.code != 3 {
		t.Fatalf("error = %v, want exit 3", err)
	}
	for _, want := range []string{`host_routes.members`, `"lab"`, "home of a declared member-homed vswitch", "re-home"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err.Error(), want)
		}
	}
}

// TestPlanHostRoutes_HomeMembersAreTopologyNotArbitraryHosts proves the two
// rules together: member-homed vswitch home members join the observation scope,
// while unrelated hosts:/ovs.hosts: keys (and unrelated cluster members) are
// still never contacted and cannot abort the plan (R3-P1 + R2-P1-1).
func TestPlanHostRoutes_HomeMembersAreTopologyNotArbitraryHosts(t *testing.T) {
	dir := writeFleet(t, map[string]string{
		"_base.yaml": `schema: lxm/config/v2
base: true
hosts:
  lab: local
  node2: ssh://root@10.30.1.107
  ghost: ssh://root@127.0.0.1:1
ovs:
  hosts:
    ghost: ssh://root@127.0.0.1:1
vswitches:
  - name: l3-a
    ipv4: 10.99.11.1/24
    member: lab
host_routes:
  entries:
    - member: node2
      destination: 10.99.20.0/24
      via: 10.30.1.149
`,
		"box.yaml": `schema: lxm/config/v2
name: l3box
image: ubuntu:24.04
include:
  - _base.yaml
`,
	})
	runner := &scriptedHostRunner{respond: func(member string, argv []string) (string, string, error) {
		if member == "ghost" {
			return "", "ssh: connect to host 127.0.0.1 port 1: Connection refused", errStr("exit status 255")
		}
		return emptyRouteResponder(member, argv)
	}}
	withScriptedHostRoutesManager(t, runner)
	loaded := loadFleetForTest(t, dir)
	_, _, _, _, scope, err := planHostRoutes(t.Context(), clusteredDriver(), loaded)
	if err != nil {
		t.Fatalf("unrelated hosts must not abort the plan: %v", err)
	}
	if strings.Join(scope, ",") != "lab,node2" {
		t.Errorf("scope = %v, want the home member lab and the route member node2 only", scope)
	}
	if runner.calledMembers()["ghost"] {
		t.Errorf("unrelated hosts:/ovs.hosts: keys must not be contacted: %v", runner.calledMembers())
	}
}

// TestRun_Apply_PrimaryAndRollbackFailureBothReported proves R3-P2-1 end to end:
// when the route change fails and its rollback also fails, the CLI error, the
// text output and the JSON route_results[].error all name both failures (with
// ok=false), so the operator knows the FIB was left degraded.
func TestRun_Apply_PrimaryAndRollbackFailureBothReported(t *testing.T) {
	dir := writeFleet(t, map[string]string{
		"_base.yaml": `schema: lxm/config/v2
base: true
hosts:
  lab: local
host_routes:
  entries:
    - member: lab
      destination: 10.99.11.0/24
      via: 10.30.9.9
      metric: 0
      override: true
`,
		"box.yaml": `schema: lxm/config/v2
name: routesbox
image: ubuntu:24.04
include:
  - _base.yaml
`,
	})
	runner := &scriptedHostRunner{respond: func(_ string, argv []string) (string, string, error) {
		line := strings.Join(argv, " ")
		switch {
		case strings.HasPrefix(line, "cat "):
			return "1\n", "", nil
		case strings.Contains(line, " show exact 10.99.11.0/24"):
			return `[{"dst":"10.99.11.0/24","dev":"seg0","protocol":"kernel","scope":"link","prefsrc":"10.99.11.1"}]`, "", nil
		case strings.Contains(line, " show proto "):
			return "[]", "", nil
		case strings.Contains(line, " route add ") && strings.Contains(line, "via 10.30.9.9"):
			return "", "RTNETLINK answers: Nexthop has invalid gateway", errStr("exit status 2")
		case strings.Contains(line, " route add "):
			return "", "RTNETLINK answers: Operation not permitted", errStr("exit status 2")
		}
		return "", "", nil
	}}
	withScriptedHostRoutesManager(t, runner)

	var stdout, stderr bytes.Buffer
	if code := run([]string{"apply", dir}, &stdout, &stderr, fake.New()); code != 4 {
		t.Fatalf("apply returned %d, want 4. stderr: %s", code, stderr.String())
	}
	for _, want := range []string{"Nexthop has invalid gateway", "rollback failed", "Operation not permitted"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("apply stderr missing %q:\n%s", want, stderr.String())
		}
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"apply", dir, "--format", "json"}, &stdout, &stderr, fake.New()); code != 4 {
		t.Fatalf("apply --format json returned %d, want 4. stderr: %s", code, stderr.String())
	}
	var env struct {
		RouteResults []struct {
			Kind    string `json:"kind"`
			Changed bool   `json:"changed"`
			OK      bool   `json:"ok"`
			Error   string `json:"error"`
		} `json:"route_results"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("decoding envelope: %v\n%s", err, stdout.String())
	}
	if len(env.RouteResults) != 1 {
		t.Fatalf("route_results = %d, want 1: %s", len(env.RouteResults), stdout.String())
	}
	result := env.RouteResults[0]
	if result.OK {
		t.Errorf("a primary+rollback failure must report ok=false: %+v", result)
	}
	for _, want := range []string{"Nexthop has invalid gateway", "rollback failed", "Operation not permitted"} {
		if !strings.Contains(result.Error, want) {
			t.Errorf("route_results[0].error missing %q: %q", want, result.Error)
		}
	}
}
