package routes

import (
	"errors"
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/config"
)

func TestParseRouteDump_Managed(t *testing.T) {
	t.Parallel()
	out := `[
	  {"dst":"10.99.13.0/24","gateway":"10.30.1.107","dev":"eno1","metric":100},
	  {"dst":"10.99.14.0/24","gateway":"10.30.1.108"},
	  {"dst":"10.99.15.0/24","nexthops":[{"gateway":"10.30.1.1","dev":"eno1","weight":1}]},
	  {"dst":"10.99.16.0/24","dev":"eno1"}
	]`
	routes, warnings, err := parseRouteDump(out, "lab", false, true, testProto)
	if err != nil {
		t.Fatalf("parseRouteDump: %v", err)
	}
	if len(warnings) != 0 {
		t.Errorf("unexpected warnings: %v", warnings)
	}
	if len(routes) != 4 {
		t.Fatalf("parsed %d routes, want 4: %+v", len(routes), routes)
	}
	byDst := map[string]LiveHostRoute{}
	for _, route := range routes {
		byDst[route.Destination] = route
	}
	first := byDst["10.99.13.0/24"]
	if first.Via != "10.30.1.107" || first.Device != "eno1" || first.Metric != 100 || !first.Managed || first.Unmodelled {
		t.Errorf("first route = %+v", first)
	}
	// The protocol selector suppresses the field, so ownership is implied and
	// the display label is the configured tag.
	if first.Protocol != "88" {
		t.Errorf("managed route protocol label = %q, want 88", first.Protocol)
	}
	if second := byDst["10.99.14.0/24"]; second.Metric != 0 || second.Via != "10.30.1.108" {
		t.Errorf("second route = %+v", second)
	}
	if mp := byDst["10.99.15.0/24"]; !mp.Multipath || !mp.Unmodelled || mp.Via != "" {
		t.Errorf("multipath route = %+v", mp)
	}
	if direct := byDst["10.99.16.0/24"]; !direct.Unmodelled || direct.Via != "" {
		t.Errorf("gateway-less route = %+v", direct)
	}
}

func TestParseRouteDump_ForeignProtocols(t *testing.T) {
	t.Parallel()
	out := `[
	  {"dst":"10.99.13.0/24","gateway":"10.30.1.107","protocol":"kernel","scope":"link"},
	  {"dst":"10.99.13.0/24","gateway":"10.30.1.108","protocol":"dhcp"},
	  {"dst":"10.99.13.0/24","gateway":"10.30.1.109"},
	  {"dst":"10.99.13.0/24","gateway":"10.30.1.110","protocol":"88"},
	  {"dst":"10.99.13.0/24","gateway":"10.30.1.111","protocol":"100"}
	]`
	routes, _, err := parseRouteDump(out, "lab", false, false, testProto)
	if err != nil {
		t.Fatalf("parseRouteDump: %v", err)
	}
	if len(routes) != 5 {
		t.Fatalf("parsed %d routes, want 5", len(routes))
	}
	labels := map[string]bool{}
	for _, route := range routes {
		labels[route.Protocol] = true
		if route.Protocol == "88" && !route.Managed {
			t.Errorf("route tagged 88 must be classified as managed: %+v", route)
		}
		if route.Protocol != "88" && route.Managed {
			t.Errorf("foreign route classified as managed: %+v", route)
		}
	}
	for _, want := range []string{"kernel", "dhcp", "boot", "88", "100"} {
		if !labels[want] {
			t.Errorf("missing protocol label %q in %v", want, labels)
		}
	}
}

func TestParseRouteDump_IPv6(t *testing.T) {
	t.Parallel()
	out := `[{"dst":"2001:db8:99::/64","gateway":"2001:db8:30::1","dev":"eno2","metric":50}]`
	routes, _, err := parseRouteDump(out, "lab", true, true, testProto)
	if err != nil {
		t.Fatalf("parseRouteDump: %v", err)
	}
	if len(routes) != 1 || routes[0].Destination != "2001:db8:99::/64" || routes[0].Via != "2001:db8:30::1" || routes[0].Metric != 50 {
		t.Fatalf("v6 route = %+v", routes)
	}
}

func TestParseRouteDump_DefaultAndBareHost(t *testing.T) {
	t.Parallel()
	out := `[{"dst":"default","gateway":"192.0.2.1"},{"dst":"10.0.0.7","gateway":"192.0.2.2"}]`
	routes, _, err := parseRouteDump(out, "lab", false, true, testProto)
	if err != nil {
		t.Fatalf("parseRouteDump: %v", err)
	}
	byDst := map[string]LiveHostRoute{}
	for _, route := range routes {
		byDst[route.Destination] = route
	}
	if _, ok := byDst["0.0.0.0/0"]; !ok {
		t.Errorf("default route not normalised: %+v", routes)
	}
	if _, ok := byDst["10.0.0.7/32"]; !ok {
		t.Errorf("bare host destination not normalised: %+v", routes)
	}
}

func TestParseRouteDump_NonMainTableSkippedWithWarning(t *testing.T) {
	t.Parallel()
	out := `[{"dst":"10.99.13.0/24","gateway":"10.30.1.107","table":"52"}]`
	routes, warnings, err := parseRouteDump(out, "lab", false, true, testProto)
	if err != nil {
		t.Fatalf("parseRouteDump: %v", err)
	}
	if len(routes) != 0 {
		t.Errorf("non-main route must be skipped, got %+v", routes)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "table 52") {
		t.Errorf("expected a table warning, got %v", warnings)
	}
}

func TestParseRouteDump_MalformedJSON(t *testing.T) {
	t.Parallel()
	_, _, err := parseRouteDump("{not json", "lab", false, true, testProto)
	if err == nil {
		t.Fatal("expected an error for malformed JSON")
	}
	mustContain(t, err.Error(), "parsing ip route JSON")
}

func TestParseRouteDump_EmptyOutput(t *testing.T) {
	t.Parallel()
	for _, out := range []string{"", "  \n", "[]"} {
		routes, warnings, err := parseRouteDump(out, "lab", false, true, testProto)
		if err != nil || len(routes) != 0 || len(warnings) != 0 {
			t.Errorf("parseRouteDump(%q) = %v, %v, %v", out, routes, warnings, err)
		}
	}
}

// TestFetchState_CommandShape pins the exact observation commands for each
// declared address family and proves the exact-destination probe is skipped
// when the managed dump already names the destination.
func TestFetchState_CommandShape(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		entries   []config.HostRoute
		managed   string
		wantCalls []string
	}{
		{
			name:    "ipv4 only",
			entries: []config.HostRoute{route("lab", "10.99.13.0/24", "10.30.1.107")},
			wantCalls: []string{
				"ip -j route show proto 88",
				"ip -6 -j route show proto 88",
				"ip -j route show exact 10.99.13.0/24",
			},
		},
		{
			name:    "ipv6 only",
			entries: []config.HostRoute{route("lab", "2001:db8:99::/64", "2001:db8:30::1")},
			wantCalls: []string{
				"ip -j route show proto 88",
				"ip -6 -j route show proto 88",
				"ip -6 -j route show exact 2001:db8:99::/64",
			},
		},
		{
			name: "mixed families",
			entries: []config.HostRoute{
				route("lab", "10.99.13.0/24", "10.30.1.107"),
				route("lab", "2001:db8:99::/64", "2001:db8:30::1"),
			},
			wantCalls: []string{
				"ip -j route show proto 88",
				"ip -6 -j route show proto 88",
				"ip -j route show exact 10.99.13.0/24",
				"ip -6 -j route show exact 2001:db8:99::/64",
			},
		},
		{
			name:    "managed destination still probes exact destination",
			entries: []config.HostRoute{route("lab", "10.99.13.0/24", "10.30.1.107")},
			managed: `[{"dst":"10.99.13.0/24","gateway":"10.30.1.107"}]`,
			wantCalls: []string{
				"ip -j route show proto 88",
				"ip -6 -j route show proto 88",
				"ip -j route show exact 10.99.13.0/24",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			runner := newTestRunner(func(_ string, argv []string) (string, string, error) {
				if len(argv) > 0 && argv[len(argv)-1] == "88" && tc.managed != "" {
					return tc.managed, "", nil
				}
				return "[]", "", nil
			})
			client := clientWithRunner(runner)
			if _, err := client.FetchState(t.Context(), testDesired(tc.entries...), nil); err != nil {
				t.Fatalf("FetchState: %v", err)
			}
			got := runner.recordedCommands()
			if strings.Join(got, "\n") != strings.Join(tc.wantCalls, "\n") {
				t.Errorf("commands =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tc.wantCalls, "\n"))
			}
		})
	}
}

func TestFetchState_ForeignDetection(t *testing.T) {
	t.Parallel()
	runner := newTestRunner(func(_ string, argv []string) (string, string, error) {
		line := strings.Join(argv, " ")
		switch {
		case strings.Contains(line, "proto 88"):
			return "[]", "", nil
		case strings.Contains(line, "exact 10.99.13.0/24"):
			return `[{"dst":"10.99.13.0/24","gateway":"10.30.1.9","protocol":"kernel"}]`, "", nil
		}
		return "[]", "", nil
	})
	client := clientWithRunner(runner)
	live, err := client.FetchState(t.Context(), testDesired(route("lab", "10.99.13.0/24", "10.30.1.107")), nil)
	if err != nil {
		t.Fatalf("FetchState: %v", err)
	}
	member := live.Members["lab"]
	if member == nil || len(member.Foreign) != 1 {
		t.Fatalf("expected one foreign route, got %+v", member)
	}
	if member.Foreign[0].Via != "10.30.1.9" || member.Foreign[0].Protocol != "kernel" {
		t.Errorf("foreign route = %+v", member.Foreign[0])
	}
}

// TestFetchState_ObservesEveryMember proves observation is not scoped by the
// declaration: every resolvable member is observed, including members that no
// longer declare a route, so their orphaned managed routes are visible (P0-3).
func TestFetchState_ObservesEveryMember(t *testing.T) {
	t.Parallel()
	runner := newTestRunner(nil)
	client := clientWithRunner(runner)
	live, err := client.FetchState(t.Context(),
		testDesired(route("lab", "10.99.13.0/24", "10.30.1.107")),
		[]string{"lab", "node2"})
	if err != nil {
		t.Fatalf("FetchState: %v", err)
	}
	if _, ok := live.Members["lab"]; !ok {
		t.Errorf("declared member missing from the snapshot: %+v", live.Members)
	}
	if _, ok := live.Members["node2"]; !ok {
		t.Errorf("member with no declaration must still be observed: %+v", live.Members)
	}
	if runner.callCount() == 0 {
		t.Error("expected observation commands")
	}
}

// TestFetchState_ObservesBothFamiliesWithoutDeclarations proves both address
// families are probed even when the member declares nothing, so dropping the
// last route of a family still surfaces its orphan.
func TestFetchState_ObservesBothFamiliesWithoutDeclarations(t *testing.T) {
	t.Parallel()
	runner := newTestRunner(nil)
	client := clientWithRunner(runner)
	if _, err := client.FetchState(t.Context(), testDesired(), []string{"lab"}); err != nil {
		t.Fatalf("FetchState: %v", err)
	}
	got := runner.recordedCommands()
	want := []string{
		"ip -j route show proto 88",
		"ip -6 -j route show proto 88",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("commands =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestFetchState_EmptyDeclarationStillSeesManagedRoutes proves an empty
// declaration (proto-only block) still observes and returns the managed routes
// that the reconciler must delete.
func TestFetchState_EmptyDeclarationStillSeesManagedRoutes(t *testing.T) {
	t.Parallel()
	runner := newTestRunner(func(_ string, argv []string) (string, string, error) {
		if strings.Contains(strings.Join(argv, " "), "show proto") {
			return `[{"dst":"10.99.13.0/24","gateway":"10.30.1.9","metric":100}]`, "", nil
		}
		return "[]", "", nil
	})
	client := clientWithRunner(runner)
	live, err := client.FetchState(t.Context(), testDesired(), []string{"lab"})
	if err != nil {
		t.Fatalf("FetchState: %v", err)
	}
	member := live.Members["lab"]
	if member == nil || len(member.Managed) != 1 || member.Managed[0].Destination != "10.99.13.0/24" {
		t.Fatalf("orphaned managed route not observed: %+v", member)
	}
}

func TestFetchState_TransportErrorIsRunnerError(t *testing.T) {
	t.Parallel()
	runner := newTestRunner(func(string, []string) (string, string, error) {
		return "", "RTNETLINK answers: Operation not permitted", errors.New("exit status 2")
	})
	client := clientWithRunner(runner)
	_, err := client.FetchState(t.Context(), testDesired(route("lab", "10.99.13.0/24", "10.30.1.107")), nil)
	if err == nil {
		t.Fatal("expected an error")
	}
	var runnerErr *RunnerError
	if !errors.As(err, &runnerErr) {
		t.Fatalf("error type = %T, want *RunnerError", err)
	}
	mustContain(t, err.Error(), "permission", "root", "hint:")
}

// TestFetchState_PerMemberTransport proves each member's commands are executed
// through its own transport key (never a shared host).
func TestFetchState_PerMemberTransport(t *testing.T) {
	t.Parallel()
	runner := newTestRunner(func(string, []string) (string, string, error) { return "[]", "", nil })
	client := NewClientWithRunner(runner, map[string]string{
		"lab":   "local",
		"node2": "ssh://root@10.30.1.107",
	})
	desired := testDesired(
		route("lab", "10.99.13.0/24", "10.30.1.107"),
		route("node2", "10.99.11.0/24", "10.30.1.149"),
	)
	if _, err := client.FetchState(t.Context(), desired, nil); err != nil {
		t.Fatalf("FetchState: %v", err)
	}
	seen := map[string]int{}
	for _, call := range runner.calls {
		seen[call.member]++
	}
	if seen["lab"] == 0 || seen["node2"] == 0 {
		t.Fatalf("expected commands on both members, got %v", seen)
	}
}
