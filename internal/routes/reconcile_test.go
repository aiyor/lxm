package routes

import (
	"errors"
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/hostexec"
	"github.com/aiyor/lxm/internal/plan"
)

// liveMember builds a LiveMember for reconcile tests.
func liveMember(member string, managed, foreign []LiveHostRoute) *LiveMember {
	for i := range managed {
		managed[i].Member = member
		managed[i].Managed = true
	}
	for i := range foreign {
		foreign[i].Member = member
	}
	return &LiveMember{Member: member, Managed: managed, Foreign: foreign}
}

// liveState builds a LiveState from members.
func liveState(members ...*LiveMember) *LiveState {
	state := NewLiveState()
	for _, member := range members {
		state.Members[member.Member] = member
	}
	return state
}

func TestReconciler_DriftTable(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		entries   []config.HostRoute
		live      *LiveState
		wantKind  string
		wantSteps int
		changed   int
		// wantCommand fragments the first executable command must contain.
		wantCommand []string
		wantWarn    []string
		wantErr     []string
		notKinds    []string
	}{
		{
			name:        "nothing live creates",
			entries:     []config.HostRoute{route("lab", "10.99.13.0/24", "10.30.1.107")},
			live:        liveState(liveMember("lab", nil, nil)),
			wantKind:    "create_route",
			wantSteps:   1,
			changed:     1,
			wantCommand: []string{"ip route add 10.99.13.0/24 via 10.30.1.107 proto 88"},
		},
		{
			name:    "converged managed route is a no-op",
			entries: []config.HostRoute{route("lab", "10.99.13.0/24", "10.30.1.107")},
			live: liveState(liveMember("lab", []LiveHostRoute{
				{Destination: "10.99.13.0/24", Via: "10.30.1.107"},
			}, nil)),
			wantSteps: 0,
			changed:   0,
		},
		{
			name:    "converged with declared metric and device",
			entries: []config.HostRoute{{Member: "lab", Destination: "10.99.13.0/24", Via: "10.30.1.107", Metric: intp(100), Device: "eno1"}},
			live: liveState(liveMember("lab", []LiveHostRoute{
				{Destination: "10.99.13.0/24", Via: "10.30.1.107", Device: "eno1", Metric: 100},
			}, nil)),
			wantSteps: 0,
			changed:   0,
		},
		{
			name:    "managed route with different via updates (del then add)",
			entries: []config.HostRoute{route("lab", "10.99.13.0/24", "10.30.1.107")},
			live: liveState(liveMember("lab", []LiveHostRoute{
				{Destination: "10.99.13.0/24", Via: "10.30.1.9", Device: "eno1"},
			}, nil)),
			wantKind:  "update_route",
			wantSteps: 1,
			changed:   1,
			wantCommand: []string{
				"ip route del 10.99.13.0/24 via 10.30.1.9 dev eno1 proto 88",
			},
			notKinds: []string{"delete_route"},
		},
		{
			name:    "duplicate managed routes keep the matching one and delete extras",
			entries: []config.HostRoute{route("lab", "10.99.13.0/24", "10.30.1.107")},
			live: liveState(liveMember("lab", []LiveHostRoute{
				{Destination: "10.99.13.0/24", Via: "10.30.1.108"},
				{Destination: "10.99.13.0/24", Via: "10.30.1.107"},
			}, nil)),
			wantKind:    "delete_route",
			wantSteps:   1,
			changed:     1,
			wantCommand: []string{"ip route del 10.99.13.0/24 via 10.30.1.108 proto 88"},
			notKinds:    []string{"update_route"},
		},
		{
			name:    "foreign route identical intent is an observation",
			entries: []config.HostRoute{route("lab", "10.99.13.0/24", "10.30.1.107")},
			live: liveState(liveMember("lab", nil, []LiveHostRoute{
				{Destination: "10.99.13.0/24", Via: "10.30.1.107", Protocol: "kernel"},
			})),
			wantKind:  "check_route",
			wantSteps: 1,
			changed:   0,
			wantWarn:  []string{"already satisfied by an unmanaged route", "never touch it"},
		},
		{
			name:    "foreign route different intent is a hard config error",
			entries: []config.HostRoute{route("lab", "10.99.13.0/24", "10.30.1.107")},
			live: liveState(liveMember("lab", nil, []LiveHostRoute{
				{Destination: "10.99.13.0/24", Via: "10.30.1.9", Protocol: "kernel"},
			})),
			wantErr: []string{"refusing to hijack a foreign route", "override: true", "10.30.1.9"},
		},
		{
			name:    "foreign route different intent with override adds a non-colliding route first then deletes the foreign route",
			entries: []config.HostRoute{{Member: "lab", Destination: "10.99.13.0/24", Via: "10.30.1.107", Override: true}},
			live: liveState(liveMember("lab", nil, []LiveHostRoute{
				{Destination: "10.99.13.0/24", Via: "10.30.1.9", Protocol: "kernel"},
			})),
			wantKind:  "update_route",
			wantSteps: 1,
			changed:   1,
			wantCommand: []string{
				"ip route add 10.99.13.0/24 via 10.30.1.107 metric 1 proto 88",
				"ip route del 10.99.13.0/24 via 10.30.1.9 proto kernel",
			},
			wantWarn: []string{"overrides an unmanaged route"},
		},
		{
			name:      "managed orphan is deleted with the exact live form",
			entries:   []config.HostRoute{route("lab", "10.99.13.0/24", "10.30.1.107")},
			live:      liveState(liveMember("lab", []LiveHostRoute{{Destination: "10.99.14.0/24", Via: "10.30.1.111", Device: "eno1", Metric: 100}}, nil)),
			wantSteps: 2,
			changed:   2,
			wantCommand: []string{
				"ip route del 10.99.14.0/24 via 10.30.1.111 dev eno1 metric 100 proto 88",
			},
		},
		{
			name:    "unmodelled managed route is never deleted",
			entries: []config.HostRoute{route("lab", "10.99.13.0/24", "10.30.1.107")},
			live: liveState(liveMember("lab", []LiveHostRoute{
				{Destination: "10.99.13.0/24", Unmodelled: true},
			}, nil)),
			wantKind:  "check_route",
			wantSteps: 1,
			changed:   0,
			wantWarn:  []string{"unexpected shape", "never deleted"},
		},
		{
			name:    "multipath foreign route is a conflict unless overridden",
			entries: []config.HostRoute{route("lab", "10.99.13.0/24", "10.30.1.107")},
			live: liveState(liveMember("lab", nil, []LiveHostRoute{
				{Destination: "10.99.13.0/24", Multipath: true, Protocol: "kernel"},
			})),
			wantErr: []string{"refusing to hijack a foreign route", "multipath"},
		},
		{
			name:    "device mismatch on managed route updates",
			entries: []config.HostRoute{{Member: "lab", Destination: "10.99.13.0/24", Via: "10.30.1.107", Device: "eno2"}},
			live: liveState(liveMember("lab", []LiveHostRoute{
				{Destination: "10.99.13.0/24", Via: "10.30.1.107", Device: "eno1"},
			}, nil)),
			wantKind:  "update_route",
			wantSteps: 1,
			changed:   1,
			wantWarn:  nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			steps, err := NewReconciler().Plan(testDesired(tc.entries...), tc.live)
			if len(tc.wantErr) > 0 {
				if err == nil {
					t.Fatalf("expected an error, got steps %+v", steps)
				}
				var cfgErr *ConfigError
				if !errors.As(err, &cfgErr) {
					t.Fatalf("error type = %T, want *ConfigError", err)
				}
				mustContain(t, err.Error(), tc.wantErr...)
				return
			}
			if err != nil {
				t.Fatalf("Plan: %v", err)
			}
			if tc.wantSteps >= 0 && len(steps) != tc.wantSteps {
				t.Fatalf("steps = %d (%+v), want %d", len(steps), steps, tc.wantSteps)
			}
			if got := changedSteps(steps); got != tc.changed {
				t.Errorf("changed steps = %d, want %d (%+v)", got, tc.changed, steps)
			}
			if tc.wantKind != "" {
				if findStep(steps, tc.wantKind, "lab", "10.99.13.0/24") == nil {
					t.Errorf("missing %s step in %+v", tc.wantKind, steps)
				}
			}
			for _, notKind := range tc.notKinds {
				if findStep(steps, notKind, "lab", "10.99.13.0/24") != nil {
					t.Errorf("unexpected %s step in %+v", notKind, steps)
				}
			}
			for _, want := range tc.wantWarn {
				found := false
				for _, warning := range CollectWarnings(steps) {
					if strings.Contains(warning, want) {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("warning %q missing from %v", want, CollectWarnings(steps))
				}
			}
			if len(tc.wantCommand) > 0 {
				actions, err := computeActions(testDesired(tc.entries...), tc.live)
				if err != nil {
					t.Fatalf("computeActions: %v", err)
				}
				var lines []string
				for _, act := range actions {
					for _, argv := range act.commands {
						lines = append(lines, hostexec.CommandLine(argv))
					}
				}
				got := strings.Join(lines, "\n")
				for _, want := range tc.wantCommand {
					if !strings.Contains(got, want) {
						t.Errorf("executed commands missing %q:\n%s", want, got)
					}
				}
			}
		})
	}
}

func TestReconciler_OverrideIdenticalForeignIsObservation(t *testing.T) {
	t.Parallel()
	desired := testDesired(config.HostRoute{Member: "lab", Destination: "10.99.13.0/24", Via: "10.30.1.107", Override: true})
	live := liveState(liveMember("lab", nil, []LiveHostRoute{
		{Destination: "10.99.13.0/24", Via: "10.30.1.107", Protocol: "dhcp"},
	}))
	steps, err := NewReconciler().Plan(desired, live)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(steps) != 1 || steps[0].Kind != "check_route" || steps[0].Changed {
		t.Fatalf("identical foreign intent must stay an observation, got %+v", steps)
	}
}

func TestReconciler_DeterministicOrdering(t *testing.T) {
	t.Parallel()
	desired := testDesired(
		route("node2", "10.99.11.0/24", "10.30.1.149"),
		route("lab", "10.99.13.0/24", "10.30.1.107"),
		route("lab", "10.99.12.0/24", "10.30.1.107"),
	)
	live := liveState(
		liveMember("lab", nil, nil),
		liveMember("node2", []LiveHostRoute{{Destination: "10.99.9.0/24", Via: "10.30.1.5"}}, nil),
	)
	steps, err := NewReconciler().Plan(desired, live)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	want := []string{
		"create_route lab 10.99.12.0/24",
		"create_route lab 10.99.13.0/24",
		"create_route node2 10.99.11.0/24",
		"delete_route node2 10.99.9.0/24",
	}
	var got []string
	for _, step := range steps {
		got = append(got, step.Kind+" "+step.Member+" "+step.Destination)
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("step order =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// Running the same plan twice must be deterministic.
	again, err := NewReconciler().Plan(desired, live)
	if err != nil {
		t.Fatalf("Plan again: %v", err)
	}
	if len(again) != len(steps) {
		t.Fatalf("second plan length %d != %d", len(again), len(steps))
	}
	for i := range steps {
		if again[i].Kind != steps[i].Kind || again[i].Destination != steps[i].Destination {
			t.Errorf("second plan differs at %d: %+v vs %+v", i, again[i], steps[i])
		}
	}
}

func TestReconciler_KindOrder(t *testing.T) {
	t.Parallel()
	for kind, want := range map[string]int{
		"create_route": 0,
		"update_route": 1,
		"delete_route": 2,
		"check_route":  3,
		"unknown":      10,
	} {
		if got := plan.RouteStepKindOrder(kind); got != want {
			t.Errorf("RouteStepKindOrder(%q) = %d, want %d", kind, got, want)
		}
	}
}

func TestReconciler_NoDuplicateIdentityAcrossMembers(t *testing.T) {
	t.Parallel()
	// The same destination may be routed differently on two members: identity
	// is (member, destination), so both must produce independent steps.
	desired := testDesired(
		route("lab", "10.99.13.0/24", "10.30.1.107"),
		route("node2", "10.99.13.0/24", "10.30.1.149"),
	)
	live := liveState(liveMember("lab", nil, nil), liveMember("node2", nil, nil))
	steps, err := NewReconciler().Plan(desired, live)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(steps) != 2 || steps[0].Member != "lab" || steps[1].Member != "node2" {
		t.Fatalf("per-member identity broken: %+v", steps)
	}
}

func TestReconciler_IPv6Commands(t *testing.T) {
	t.Parallel()
	desired := testDesired(route("lab", "2001:db8:99::/64", "2001:db8:30::1"))
	live := liveState(liveMember("lab", nil, nil))
	actions, err := computeActions(desired, live)
	if err != nil {
		t.Fatalf("computeActions: %v", err)
	}
	if len(actions) != 1 || len(actions[0].commands) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	want := "ip -6 route add 2001:db8:99::/64 via 2001:db8:30::1 proto 88"
	if got := hostexec.CommandLine(actions[0].commands[0]); got != want {
		t.Errorf("v6 create command = %q, want %q", got, want)
	}
}

func TestReconciler_UpdateCommandDropsOldMetric(t *testing.T) {
	t.Parallel()
	desired := testDesired(route("lab", "10.99.13.0/24", "10.30.1.107"))
	live := liveState(liveMember("lab", []LiveHostRoute{
		{Destination: "10.99.13.0/24", Via: "10.30.1.9", Metric: 100},
	}, nil))
	actions, err := computeActions(desired, live)
	if err != nil {
		t.Fatalf("computeActions: %v", err)
	}
	if len(actions) != 1 || len(actions[0].commands) != 2 {
		t.Fatalf("actions = %+v", actions)
	}
	// The new route's FIB key (metric 0) differs from the observed metric 100,
	// so the add runs first (a failed add must not destroy the working route)
	// and the old metric-100 route is deleted after it.
	add := hostexec.CommandLine(actions[0].commands[0])
	del := hostexec.CommandLine(actions[0].commands[1])
	if add != "ip route add 10.99.13.0/24 via 10.30.1.107 proto 88" {
		t.Errorf("add command = %q", add)
	}
	if del != "ip route del 10.99.13.0/24 via 10.30.1.9 metric 100 proto 88" {
		t.Errorf("delete command = %q", del)
	}
	// Rollback: delete the added route, re-add the previous exact route.
	if len(actions[0].rollback) != 2 {
		t.Fatalf("rollback = %+v", actions[0].rollback)
	}
	if got := hostexec.CommandLine(actions[0].rollback[0]); got != "ip route del 10.99.13.0/24 via 10.30.1.107 proto 88" {
		t.Errorf("rollback[0] = %q", got)
	}
	if got := hostexec.CommandLine(actions[0].rollback[1]); got != "ip route add 10.99.13.0/24 via 10.30.1.9 metric 100 proto 88" {
		t.Errorf("rollback[1] = %q", got)
	}
}

func TestReconciler_NilDesiredOrLive(t *testing.T) {
	t.Parallel()
	steps, err := NewReconciler().Plan(nil, nil)
	if err != nil || len(steps) != 0 {
		t.Errorf("nil desired: steps=%v err=%v", steps, err)
	}
	steps, err = NewReconciler().Plan(testDesired(route("lab", "10.99.13.0/24", "10.30.1.107")), nil)
	if err != nil || len(steps) != 1 || steps[0].Kind != "create_route" {
		t.Errorf("nil live: steps=%v err=%v", steps, err)
	}
}

// TestReconciler_UnpinnedMetricMatchesKernelDefault proves the optional-metric
// semantics: an undeclared metric is not compared against the observed (kernel
// assigned) metric, so an IPv6 route whose kernel default is 1024 is converged
// instead of drifting forever (P0-1).
func TestReconciler_UnpinnedMetricMatchesKernelDefault(t *testing.T) {
	t.Parallel()
	desired := testDesired(route("lab", "2001:db8:99::/64", "2001:db8:30::1"))
	live := liveState(liveMember("lab", []LiveHostRoute{
		{Destination: "2001:db8:99::/64", Via: "2001:db8:30::1", Metric: 1024},
	}, nil))
	steps, err := NewReconciler().Plan(desired, live)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(steps) != 0 {
		t.Fatalf("an unpinned metric must not plan metric drift, got %+v", steps)
	}
}

// TestReconciler_PinnedMetricComparesExactly proves an explicitly declared
// metric is compared exactly.
func TestReconciler_PinnedMetricComparesExactly(t *testing.T) {
	t.Parallel()
	desired := testDesired(config.HostRoute{Member: "lab", Destination: "2001:db8:99::/64", Via: "2001:db8:30::1", Metric: intp(100)})
	live := liveState(liveMember("lab", []LiveHostRoute{
		{Destination: "2001:db8:99::/64", Via: "2001:db8:30::1", Metric: 1024},
	}, nil))
	steps, err := NewReconciler().Plan(desired, live)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(steps) != 1 || steps[0].Kind != "update_route" {
		t.Fatalf("pinned metric mismatch must update, got %+v", steps)
	}
	diff := steps[0].Diff
	found := false
	for _, d := range diff {
		if d.Field == "metric" && d.Old == 1024 && d.New == 100 {
			found = true
		}
	}
	if !found {
		t.Errorf("metric diff missing: %+v", diff)
	}
}

// TestReconciler_OverrideConnectedRouteAddsBeforeDelete proves a foreign
// (connected) route override installs the managed route first at a non-colliding
// metric and only then deletes the connected route exactly: a failed add can no
// longer destroy the working connected route (R2-P1-2).
func TestReconciler_OverrideConnectedRouteAddsBeforeDelete(t *testing.T) {
	t.Parallel()
	desired := testDesired(config.HostRoute{Member: "lab", Destination: "10.99.11.0/24", Via: "10.30.1.12", Metric: intp(100), Override: true})
	live := liveState(liveMember("lab", nil, []LiveHostRoute{
		{Destination: "10.99.11.0/24", Device: "seg0", Protocol: "kernel", Unmodelled: true, Connected: true},
	}))
	actions, err := computeActions(desired, live)
	if err != nil {
		t.Fatalf("computeActions: %v", err)
	}
	if len(actions) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	var lines []string
	for _, argv := range actions[0].commands {
		lines = append(lines, hostexec.CommandLine(argv))
	}
	want := []string{
		"ip route add 10.99.11.0/24 via 10.30.1.12 metric 100 proto 88",
		"ip route del 10.99.11.0/24 dev seg0 proto kernel",
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Errorf("commands =\n%s\nwant\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
	if strings.Contains(lines[1], "via  ") || strings.Contains(lines[1], "via ;") || strings.Contains(lines[1], "via )") {
		t.Errorf("empty gateway must not be rendered in the delete: %v", lines)
	}
	// The rollback of the add-first override deletes the managed route and
	// re-adds the observed connected route (device + scope link, no gateway).
	if len(actions[0].rollback) != 2 {
		t.Fatalf("rollback = %+v", actions[0].rollback)
	}
	for _, wantRollback := range []string{
		"ip route del 10.99.11.0/24 via 10.30.1.12 metric 100 proto 88",
		"ip route add 10.99.11.0/24 dev seg0 proto kernel scope link",
	} {
		found := false
		for _, argv := range actions[0].rollback {
			if hostexec.CommandLine(argv) == wantRollback {
				found = true
			}
		}
		if !found {
			t.Errorf("rollback missing %q: %+v", wantRollback, actions[0].rollback)
		}
	}
}

// TestReconciler_ManagedMatchPlusForeign proves the managed+foreign drift row:
// without override the foreign coexistence is a warning observation; with
// override it plans the exact deletion of the foreign route.
func TestReconciler_ManagedMatchPlusForeign(t *testing.T) {
	t.Parallel()
	entry := config.HostRoute{Member: "lab", Destination: "10.99.13.0/24", Via: "10.30.1.107"}
	live := liveState(liveMember("lab",
		[]LiveHostRoute{{Destination: "10.99.13.0/24", Via: "10.30.1.107"}},
		[]LiveHostRoute{{Destination: "10.99.13.0/24", Device: "seg0", Protocol: "kernel", Unmodelled: true, Connected: true}}))

	steps, err := NewReconciler().Plan(testDesired(entry), live)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(steps) != 1 || steps[0].Kind != "check_route" || steps[0].Changed {
		t.Fatalf("without override the foreign route must be an observation, got %+v", steps)
	}
	mustContain(t, strings.Join(CollectWarnings(steps), "\n"), "may prefer the unmanaged route", "never touches it")

	entry.Override = true
	steps, err = NewReconciler().Plan(testDesired(entry), live)
	if err != nil {
		t.Fatalf("Plan override: %v", err)
	}
	if len(steps) != 1 || steps[0].Kind != "update_route" || !steps[0].Changed {
		t.Fatalf("with override the foreign route must be cleared, got %+v", steps)
	}
	actions, err := computeActions(testDesired(entry), live)
	if err != nil {
		t.Fatalf("computeActions: %v", err)
	}
	got := hostexec.CommandLine(actions[0].commands[0])
	if got != "ip route del 10.99.13.0/24 dev seg0 proto kernel" {
		t.Errorf("clear command = %q", got)
	}
}

// TestReconciler_IPv6ExplicitMetricOnCreate pins that a declared IPv6 metric is
// included in the add argv (the kernel would otherwise assign 1024).
func TestReconciler_IPv6ExplicitMetricOnCreate(t *testing.T) {
	t.Parallel()
	desired := testDesired(config.HostRoute{
		Member: "lab", Destination: "2001:db8:99::/64", Via: "2001:db8:30::1", Metric: intp(100),
	})
	actions, err := computeActions(desired, liveState(liveMember("lab", nil, nil)))
	if err != nil {
		t.Fatalf("computeActions: %v", err)
	}
	if len(actions) != 1 || len(actions[0].commands) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	want := "ip -6 route add 2001:db8:99::/64 via 2001:db8:30::1 metric 100 proto 88"
	if got := hostexec.CommandLine(actions[0].commands[0]); got != want {
		t.Errorf("create command = %q, want %q", got, want)
	}
}

// TestReconciler_DerivedMarkerPropagation proves create/update/delete steps keep
// the derived provenance marker of their declaration (issue #45, P2-12).
func TestReconciler_DerivedMarkerPropagation(t *testing.T) {
	t.Parallel()
	derivedEntry := func(via string) config.HostRoute {
		return config.HostRoute{Member: "lab", Destination: "10.99.11.0/24", Via: via, Override: true, Derived: "vswitch:l3-a"}
	}
	cases := []struct {
		name string
		live *LiveState
		kind string
	}{
		{name: "create", live: liveState(liveMember("lab", nil, nil)), kind: "create_route"},
		{
			name: "update",
			live: liveState(liveMember("lab", []LiveHostRoute{{Destination: "10.99.11.0/24", Via: "10.30.1.99", Metric: 0}}, nil)),
			kind: "update_route",
		},
		{
			name: "duplicate delete",
			live: liveState(liveMember("lab", []LiveHostRoute{
				{Destination: "10.99.11.0/24", Via: "10.30.1.107"},
				{Destination: "10.99.11.0/24", Via: "10.30.1.99"},
			}, nil)),
			kind: "delete_route",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			desired := testDesired(derivedEntry("10.30.1.107"))
			steps, err := NewReconciler().Plan(desired, tc.live)
			if err != nil {
				t.Fatalf("Plan: %v", err)
			}
			step := findStep(steps, tc.kind, "lab", "10.99.11.0/24")
			if step == nil {
				t.Fatalf("missing %s step: %+v", tc.kind, steps)
			}
			if step.Derived != "vswitch:l3-a" {
				t.Errorf("derived marker = %q, want vswitch:l3-a", step.Derived)
			}
		})
	}
}

// TestReconciler_OverrideMetricCollisionFallsBackToDeleteThenAdd proves the
// R2-P1-2 fallback: when the declared metric shares its FIB key with an observed
// foreign route an add-first cannot succeed (EEXIST), so the foreign routes are
// deleted exactly first and the add follows, with rollback commands that
// reconstruct the observed connected route.
func TestReconciler_OverrideMetricCollisionFallsBackToDeleteThenAdd(t *testing.T) {
	t.Parallel()
	desired := testDesired(config.HostRoute{
		Member: "lab", Destination: "10.99.11.0/24", Via: "10.30.1.12", Metric: intp(0), Override: true,
	})
	live := liveState(liveMember("lab", nil, []LiveHostRoute{{
		Destination: "10.99.11.0/24", Device: "seg0", Metric: 0, Protocol: "kernel",
		Unmodelled: true, Connected: true, Prefsrc: "10.99.11.1", Scope: "link",
	}}))
	actions, err := computeActions(desired, live)
	if err != nil {
		t.Fatalf("computeActions: %v", err)
	}
	if len(actions) != 1 {
		t.Fatalf("actions = %+v", actions)
	}
	var lines []string
	for _, argv := range actions[0].commands {
		lines = append(lines, hostexec.CommandLine(argv))
	}
	want := []string{
		"ip route del 10.99.11.0/24 dev seg0 proto kernel",
		"ip route add 10.99.11.0/24 via 10.30.1.12 proto 88",
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Errorf("commands =\n%s\nwant\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
	// The add's rollback has nothing to undo; the delete's rollback re-adds the
	// connected route with its observed device, scope link and preferred source.
	if len(actions[0].rollback) != 2 {
		t.Fatalf("rollback = %+v", actions[0].rollback)
	}
	if got := hostexec.CommandLine(actions[0].rollback[0]); got != "ip route add 10.99.11.0/24 dev seg0 proto kernel scope link src 10.99.11.1" {
		t.Errorf("rollback[0] = %q", got)
	}
	if len(actions[0].rollback[1]) != 0 {
		t.Errorf("rollback[1] = %v, want none for the add", actions[0].rollback[1])
	}
}
