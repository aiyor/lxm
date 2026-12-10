package routes

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/hostexec"
	"github.com/aiyor/lxm/internal/plan"
)

// ----------------------------------------------------------------------------
// Scripted transport
// ----------------------------------------------------------------------------

type recordedCall struct {
	member string
	argv   []string
}

// testRunner is a scripted hostexec.Runner: it records every argv and answers
// through a respond function, so no test needs root, a live FIB or ssh.
type testRunner struct {
	mu      sync.Mutex
	calls   []recordedCall
	respond func(member string, argv []string) (stdout string, stderr string, err error)
}

func newTestRunner(respond func(member string, argv []string) (string, string, error)) *testRunner {
	return &testRunner{respond: respond}
}

func (r *testRunner) Run(_ context.Context, member string, argv []string) (string, string, error) {
	r.mu.Lock()
	r.calls = append(r.calls, recordedCall{member: member, argv: append([]string(nil), argv...)})
	respond := r.respond
	r.mu.Unlock()
	if respond == nil {
		return "", "", nil
	}
	return respond(member, argv)
}

// recordedCommands renders the executed argv lines in order.
func (r *testRunner) recordedCommands() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	lines := make([]string, 0, len(r.calls))
	for _, call := range r.calls {
		lines = append(lines, hostexec.CommandLine(call.argv))
	}
	return lines
}

func (r *testRunner) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

// ----------------------------------------------------------------------------
// In-memory FIB transport
// ----------------------------------------------------------------------------

// fibRoute is one route in the simulated kernel FIB.
type fibRoute struct {
	Dst       string
	Via       string
	Dev       string
	Metric    int
	Proto     int  // 0 = boot (iproute2 omits the protocol field)
	Multipath bool // gateway is a nexthops array
	NoGateway bool // connected/direct route
	Scope     string
	Prefsrc   string
}

// fibRunner simulates the host FIB for `ip route …` so a full plan -> apply ->
// re-plan cycle can run without CAP_NET_ADMIN. It implements the exact command
// subset the provider emits and fails like the kernel on key collisions.
type fibRunner struct {
	mu      sync.Mutex
	routes  map[string][]*fibRoute // member -> routes
	calls   []recordedCall
	respond func(member string, argv []string) (string, string, error)
}

func newFibRunner() *fibRunner {
	return &fibRunner{routes: map[string][]*fibRoute{}}
}

// seed installs live routes without recording a call.
func (f *fibRunner) seed(member string, routes ...*fibRoute) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.routes[member] = append(f.routes[member], routes...)
}

// seedConnected installs a connected (proto kernel, no gateway) route with the
// kernel's per-family metric default: 0 on IPv4, 256 on IPv6.
func (f *fibRunner) seedConnected(member, dst, dev string) {
	metric := 0
	if routeIsFamily(dst, true) {
		metric = 256
	}
	f.seed(member, &fibRoute{Dst: dst, Dev: dev, Metric: metric, Proto: 2, NoGateway: true, Scope: "link"})
}

// liveRoutes returns a copy of one member's routes.
func (f *fibRunner) liveRoutes(member string) []fibRoute {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]fibRoute, 0, len(f.routes[member]))
	for _, route := range f.routes[member] {
		out = append(out, *route)
	}
	return out
}

func (f *fibRunner) Run(_ context.Context, member string, argv []string) (string, string, error) {
	f.mu.Lock()
	f.calls = append(f.calls, recordedCall{member: member, argv: append([]string(nil), argv...)})
	respond := f.respond
	f.mu.Unlock()
	if respond != nil {
		if out, errOut, err := respond(member, argv); out != "" || errOut != "" || err != nil {
			return out, errOut, err
		}
	}
	return f.run(member, argv)
}

func (f *fibRunner) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fibRunner) recordedCommands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	lines := make([]string, 0, len(f.calls))
	for _, call := range f.calls {
		lines = append(lines, hostexec.CommandLine(call.argv))
	}
	return lines
}

func (f *fibRunner) run(member string, argv []string) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	// Forwarding-precondition probes read /proc/sys; the simulated kernel has
	// forwarding enabled.
	if len(argv) == 2 && argv[0] == "cat" && strings.HasPrefix(argv[1], "/proc/sys/net/") {
		return "1\n", "", nil
	}
	if len(argv) < 2 || argv[0] != "ip" {
		return "", "", fmt.Errorf("unexpected command %q", hostexec.CommandLine(argv))
	}
	args := argv[1:]
	ipv6 := false
	if len(args) > 0 && args[0] == "-6" {
		ipv6 = true
		args = args[1:]
	}
	if len(args) > 0 && args[0] == "-j" {
		args = args[1:]
	}
	if len(args) < 2 || args[0] != "route" {
		return "", "", fmt.Errorf("unsupported command %q", hostexec.CommandLine(argv))
	}
	verb := args[1]
	rest := args[2:]

	switch verb {
	case "show":
		return f.show(member, rest, ipv6)
	case "add", "replace":
		return f.addOrReplace(member, verb, rest)
	case "del":
		return f.delete(member, rest)
	}
	return "", "", fmt.Errorf("unsupported route verb %q", verb)
}

func (f *fibRunner) show(member string, args []string, ipv6 bool) (string, string, error) {
	if len(args) < 1 {
		return "", "", fmt.Errorf("unsupported show form")
	}
	var selected []*fibRoute
	switch args[0] {
	case "proto":
		if len(args) < 2 {
			return "", "", fmt.Errorf("show proto: missing protocol")
		}
		proto, err := strconv.Atoi(args[1])
		if err != nil {
			return "", "", fmt.Errorf("show proto: bad protocol %q", args[1])
		}
		for _, route := range f.routes[member] {
			if route.Proto == proto && routeIsFamily(route.Dst, ipv6) {
				selected = append(selected, route)
			}
		}
	case "exact":
		if len(args) < 2 {
			return "", "", fmt.Errorf("show exact: missing destination")
		}
		for _, route := range f.routes[member] {
			if route.Dst == args[1] && routeIsFamily(route.Dst, ipv6) {
				selected = append(selected, route)
			}
		}
	default:
		return "", "", fmt.Errorf("unsupported show selector %q", args[0])
	}
	return encodeRoutes(selected), "", nil
}

func routeIsFamily(dst string, ipv6 bool) bool {
	p, err := netip.ParsePrefix(dst)
	if err != nil {
		return false
	}
	return p.Addr().Is6() == ipv6
}

func (f *fibRunner) addOrReplace(member, verb string, args []string) (string, string, error) {
	route := &fibRoute{}
	route.Dst = args[0]
	args = args[1:]
	metricSet := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "via":
			i++
			route.Via = args[i]
		case "dev":
			i++
			route.Dev = args[i]
		case "metric":
			i++
			metric, err := strconv.Atoi(args[i])
			if err != nil {
				return "", "", fmt.Errorf("bad metric %q", args[i])
			}
			route.Metric = metric
			metricSet = true
		case "proto":
			i++
			proto, ok := protoNumber(args[i])
			if !ok {
				return "", "", fmt.Errorf("bad proto %q", args[i])
			}
			route.Proto = proto
		case "scope":
			i++
			route.Scope = args[i]
		case "src":
			i++
			route.Prefsrc = args[i]
		default:
			return "", "", fmt.Errorf("unsupported route attribute %q", args[i])
		}
	}
	// Model the kernel's per-family metric defaults: IPv4 static routes default
	// to 0, IPv6 static routes to 1024. An explicit IPv6 metric 0 is coerced to
	// 1024 by the kernel (that is why config normalization rejects it).
	ipv6 := routeIsFamily(route.Dst, true)
	if !metricSet {
		if ipv6 {
			route.Metric = 1024
		}
	} else if ipv6 && route.Metric == 0 {
		route.Metric = 1024
	}
	for _, existing := range f.routes[member] {
		if existing.Dst == route.Dst && existing.Metric == route.Metric {
			if verb == "add" {
				return "", "RTNETLINK answers: File exists", fmt.Errorf("exit status 2")
			}
			*existing = *route
			return "", "", nil
		}
	}
	f.routes[member] = append(f.routes[member], route)
	return "", "", nil
}

func (f *fibRunner) delete(member string, args []string) (string, string, error) {
	route := &fibRoute{}
	route.Dst = args[0]
	args = args[1:]
	metricSet := false
	protoSet := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "via":
			i++
			route.Via = args[i]
		case "dev":
			i++
			route.Dev = args[i]
		case "metric":
			i++
			metric, err := strconv.Atoi(args[i])
			if err != nil {
				return "", "", fmt.Errorf("bad metric %q", args[i])
			}
			route.Metric = metric
			metricSet = true
		case "proto":
			i++
			proto, ok := protoNumber(args[i])
			if !ok {
				return "", "", fmt.Errorf("bad proto %q", args[i])
			}
			route.Proto = proto
			protoSet = true
		default:
			return "", "", fmt.Errorf("unsupported route attribute %q", args[i])
		}
	}
	routes := f.routes[member]
	for i, existing := range routes {
		if existing.Dst != route.Dst {
			continue
		}
		if route.Via != "" && existing.Via != route.Via {
			continue
		}
		if route.Dev != "" && existing.Dev != route.Dev {
			continue
		}
		if metricSet && existing.Metric != route.Metric {
			continue
		}
		if protoSet && existing.Proto != route.Proto {
			continue
		}
		f.routes[member] = append(routes[:i], routes[i+1:]...)
		return "", "", nil
	}
	return "", "RTNETLINK answers: No such process", fmt.Errorf("exit status 2")
}

// protoNumber maps an iproute2 protocol name (or a decimal tag) to the kernel
// RTPROT value the simulator stores.
func protoNumber(label string) (int, bool) {
	switch label {
	case "kernel":
		return 2, true
	case "boot":
		return 0, true
	case "dhcp":
		return 16, true
	case "static":
		return 4, true
	}
	value, err := strconv.Atoi(label)
	if err != nil {
		return 0, false
	}
	return value, true
}

// encodeRoutes renders routes as iproute2 JSON.
func encodeRoutes(routes []*fibRoute) string {
	type jsonRoute struct {
		Dst      string           `json:"dst"`
		Gateway  string           `json:"gateway,omitempty"`
		Dev      string           `json:"dev,omitempty"`
		Metric   int              `json:"metric,omitempty"`
		Protocol string           `json:"protocol,omitempty"`
		Scope    string           `json:"scope,omitempty"`
		Prefsrc  string           `json:"prefsrc,omitempty"`
		Nexthops []map[string]any `json:"nexthops,omitempty"`
	}
	out := make([]jsonRoute, 0, len(routes))
	for _, route := range routes {
		entry := jsonRoute{Dst: route.Dst, Dev: route.Dev, Metric: route.Metric, Scope: route.Scope, Prefsrc: route.Prefsrc}
		switch {
		case route.Multipath:
			entry.Nexthops = []map[string]any{{"gateway": "10.0.0.1", "dev": route.Dev, "weight": 1}}
		case !route.NoGateway:
			entry.Gateway = route.Via
		}
		switch route.Proto {
		case 0:
			// boot: iproute2 omits the protocol field
		case 2:
			entry.Protocol = "kernel"
		case 16:
			entry.Protocol = "dhcp"
		default:
			entry.Protocol = strconv.Itoa(route.Proto)
		}
		out = append(out, entry)
	}
	data, err := json.Marshal(out)
	if err != nil {
		return "[]"
	}
	return string(data)
}

// ----------------------------------------------------------------------------
// Config construction helpers
// ----------------------------------------------------------------------------

const testProto = 88

func intp(value int) *int { return &value }

// testDesired builds a normalized host_routes config.
func testDesired(entries ...config.HostRoute) *config.HostRoutesConfig {
	return &config.HostRoutesConfig{Proto: testProto, Entries: entries}
}

func route(member, destination, via string) config.HostRoute {
	return config.HostRoute{Member: member, Destination: destination, Via: via}
}

// clientWithRunner builds a Client over a scripted runner.
func clientWithRunner(runner hostexec.Runner) *Client {
	return NewClientWithRunner(runner, map[string]string{"lab": "local"})
}

// managerWithRunner builds a Manager over a scripted runner.
func managerWithRunner(cfg *config.HostRoutesConfig, runner hostexec.Runner) *Manager {
	return NewManagerWithClient(cfg, clientWithRunner(runner))
}

// findStep returns the first step matching kind/member/destination.
func findStep(steps []plan.RouteStep, kind, member, destination string) *plan.RouteStep {
	for i := range steps {
		if steps[i].Kind == kind && steps[i].Member == member && steps[i].Destination == destination {
			return &steps[i]
		}
	}
	return nil
}

// changedSteps counts executable (Changed) steps.
func changedSteps(steps []plan.RouteStep) int {
	count := 0
	for _, step := range steps {
		if step.Changed {
			count++
		}
	}
	return count
}

// mustContain fails unless s contains all wants.
func mustContain(t *testing.T, s string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(s, want) {
			t.Errorf("%q missing %q", s, want)
		}
	}
}

// mutations filters recorded command lines down to route mutations, excluding
// the read-only observation commands a plan or an executor re-observation runs.
func mutations(lines []string) []string {
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		if strings.Contains(line, " route add ") || strings.Contains(line, " route del ") ||
			strings.Contains(line, " route replace ") {
			out = append(out, line)
		}
	}
	return out
}
