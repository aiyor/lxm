package routes

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/hostexec"
)

// Client speaks to one or more fleet members through a hostexec.Runner. It is
// the only component that executes commands; the reconciler is pure
// (ROUTES-SPEC §4).
type Client struct {
	runner     hostexec.Runner
	transports map[string]string
}

// NewClient returns a Client that executes locally and over ssh according to
// the resolved transport map (member -> "local" | "ssh://[user@]host[:port]").
func NewClient(transports map[string]string) *Client {
	return NewClientWithRunner(hostexec.NewRunner(transports), transports)
}

// NewClientWithRunner returns a Client using the supplied Runner. It exists so
// tests can drive the provider through a scripted transport without a shell.
func NewClientWithRunner(runner hostexec.Runner, transports map[string]string) *Client {
	if runner == nil {
		runner = hostexec.NewRunner(nil)
	}
	copied := make(map[string]string, len(transports))
	for member, target := range transports {
		copied[member] = target
	}
	return &Client{runner: runner, transports: copied}
}

// Members returns the resolvable member names of the client in deterministic
// order. These are the hosts the fleet can execute host commands on; while the
// route plane is enabled it observes exactly this bounded set (never every
// cluster member or every hosts: key), so a member whose declarations were
// removed is still observed only when it is part of the declared ownership
// scope (host_routes.members:, ROUTES-SPEC §4).
func (c *Client) Members() []string {
	if c == nil {
		return nil
	}
	members := make([]string, 0, len(c.transports))
	for member := range c.transports {
		members = append(members, member)
	}
	slices.Sort(members)
	return members
}

// Target returns the declared transport for a member, for display and error
// output.
func (c *Client) Target(member string) string {
	if c != nil {
		if raw, ok := c.transports[member]; ok && raw != "" {
			return raw
		}
	}
	if member == "" || member == hostexec.LocalHost {
		return hostexec.LocalHost
	}
	return member
}

// run executes argv on member and wraps failures as RunnerError.
func (c *Client) run(ctx context.Context, member string, argv ...string) (string, error) {
	stdout, stderr, err := c.runner.Run(ctx, member, argv)
	if err != nil {
		return "", runnerErrorf(member, hostexec.CommandLine(argv), stderr, err)
	}
	return stdout, nil
}

// readSysctl reads a one-line /proc/sys value on member through runner. A
// failure is reported as ok=false and is never fatal: callers degrade to a
// warning (ROUTES-SPEC §6 forwarding precondition).
func readSysctl(ctx context.Context, runner hostexec.Runner, member, path string) (value string, ok bool) {
	if runner == nil {
		return "", false
	}
	stdout, _, err := runner.Run(ctx, member, []string{"cat", path})
	if err != nil {
		return "", false
	}
	fields := strings.Fields(stdout)
	if len(fields) == 0 {
		return "", false
	}
	return fields[0], true
}

// FetchState observes the live host-route state (ROUTES-SPEC §4) for the
// bounded route-plane scope. Observation is independent of the current
// declaration within that scope:
//
//   - every scope member is observed, not only the ones that still declare a
//     route (members is the caller's bounded scope; declared members are
//     unioned in so a test/client construction cannot silently drop one);
//   - both address families are always probed, so dropping the last IPv4 or
//     IPv6 entry for a member still surfaces the orphaned managed routes;
//   - every declared destination is probed with `ip route show exact <dst>`,
//     even when the proto selector already returned a managed route, so a
//     coexisting foreign route is observable (P2-2).
//
// Members outside the scope are never contacted: an unrelated hosts:/ovs.hosts:
// key is not route-plane state (R2-P1-1). Members inside the scope that declare
// no route are still contacted while the route plane is enabled: their orphaned
// managed routes must be deleted.
func (c *Client) FetchState(ctx context.Context, desired *config.HostRoutesConfig, members []string) (*LiveState, error) {
	return c.fetchState(ctx, desired, observationMembers(members, desired))
}

// FetchStateMembers observes exactly the supplied member set, without unioning
// in the declaration's members. It is used by post-apply verification, which
// only needs the members that executed a change: re-observing an unrelated
// scope member would let a transient outage of a member that was never touched
// fail an apply after routes were already changed (R2-P2-4).
func (c *Client) FetchStateMembers(ctx context.Context, desired *config.HostRoutesConfig, members []string) (*LiveState, error) {
	unique := make([]string, 0, len(members))
	seen := make(map[string]bool, len(members))
	for _, member := range members {
		if member == "" || seen[member] {
			continue
		}
		seen[member] = true
		unique = append(unique, member)
	}
	slices.Sort(unique)
	return c.fetchState(ctx, desired, unique)
}

// fetchState observes one LiveMember per given member.
func (c *Client) fetchState(ctx context.Context, desired *config.HostRoutesConfig, members []string) (*LiveState, error) {
	state := NewLiveState()
	if desired == nil {
		return state, nil
	}
	proto := desired.EffectiveProto()
	_, grouped := desired.RoutesByMember()
	for _, member := range members {
		live, err := c.fetchMemberState(ctx, member, grouped[member], proto)
		if err != nil {
			return nil, err
		}
		state.Members[member] = live
	}
	return state, nil
}

// observationMembers returns the union of the caller-provided members and the
// configuration's declared members, sorted and de-duplicated.
func observationMembers(members []string, desired *config.HostRoutesConfig) []string {
	seen := make(map[string]bool, len(members))
	out := make([]string, 0, len(members))
	for _, member := range members {
		if member == "" || seen[member] {
			continue
		}
		seen[member] = true
		out = append(out, member)
	}
	if desired != nil {
		declared, _ := desired.RoutesByMember()
		for _, member := range declared {
			if seen[member] {
				continue
			}
			seen[member] = true
			out = append(out, member)
		}
	}
	slices.Sort(out)
	return out
}

// fetchMemberState observes one member: both managed-route selectors and the
// exact-destination probes for the member's declared destinations.
func (c *Client) fetchMemberState(ctx context.Context, member string, entries []config.HostRoute, proto int) (*LiveMember, error) {
	live := &LiveMember{Member: member}
	managedSeen := make(map[string]bool)

	for _, ipv6 := range []bool{false, true} {
		argv := routeShowProtoArgv(proto, ipv6)
		out, err := c.run(ctx, member, argv...)
		if err != nil {
			return nil, err
		}
		observed, warnings, err := parseRouteDump(out, member, ipv6, true, proto)
		if err != nil {
			return nil, &RunnerError{Member: member, Command: hostexec.CommandLine(argv), Err: err}
		}
		live.Warnings = append(live.Warnings, warnings...)
		for _, route := range observed {
			key := liveRouteKey(route)
			if managedSeen[key] {
				continue
			}
			managedSeen[key] = true
			live.Managed = append(live.Managed, route)
		}
	}

	seenDeclared := make(map[string]bool)
	for _, entry := range entries {
		prefix, err := netip.ParsePrefix(entry.Destination)
		if err != nil {
			return nil, &ConfigError{Err: fmt.Errorf("member %q: invalid destination %q: %w", member, entry.Destination, err)}
		}
		if seenDeclared[entry.Destination] {
			continue
		}
		seenDeclared[entry.Destination] = true
		ipv6 := prefix.Addr().Is6()
		detailArgv := routeShowExactArgv(entry.Destination, ipv6)
		detailOut, err := c.run(ctx, member, detailArgv...)
		if err != nil {
			return nil, err
		}
		observed, warnings, err := parseRouteDump(detailOut, member, ipv6, false, proto)
		if err != nil {
			return nil, &RunnerError{Member: member, Command: hostexec.CommandLine(detailArgv), Err: err}
		}
		live.Warnings = append(live.Warnings, warnings...)
		for _, route := range observed {
			if route.Managed {
				key := liveRouteKey(route)
				if managedSeen[key] {
					continue
				}
				managedSeen[key] = true
				live.Managed = append(live.Managed, route)
				continue
			}
			live.Foreign = append(live.Foreign, route)
		}
	}

	SortLiveRoutes(live.Managed)
	SortLiveRoutes(live.Foreign)
	live.Warnings = dedupeStrings(live.Warnings)
	return live, nil
}

// liveRouteKey identifies one observed route so the proto selector and the exact
// probe cannot double-count the same route.
func liveRouteKey(route LiveHostRoute) string {
	return route.Destination + "\x00" + route.Via + "\x00" + route.Device + "\x00" + strconv.Itoa(route.Metric)
}

// routeShowProtoArgv builds `ip [-6] -j route show proto <p>`.
func routeShowProtoArgv(proto int, ipv6 bool) []string {
	argv := []string{"ip"}
	if ipv6 {
		argv = append(argv, "-6")
	}
	argv = append(argv, "-j", "route", "show", "proto", strconv.Itoa(proto))
	return argv
}

// routeShowExactArgv builds `ip [-6] -j route show exact <dst>`.
func routeShowExactArgv(destination string, ipv6 bool) []string {
	argv := []string{"ip"}
	if ipv6 {
		argv = append(argv, "-6")
	}
	argv = append(argv, "-j", "route", "show", "exact", destination)
	return argv
}

// rawRoute is one entry of `ip -j route show` output. Unknown fields are
// ignored; the fields below are the modelled subset.
type rawRoute struct {
	Dst      string `json:"dst"`
	Gateway  any    `json:"gateway"`
	Dev      string `json:"dev"`
	Metric   *int   `json:"metric"`
	Prefsrc  string `json:"prefsrc"`
	Scope    string `json:"scope"`
	Protocol any    `json:"protocol"`
	Table    string `json:"table"`
	Type     string `json:"type"`
	Nexthops []any  `json:"nexthops"`
}

// parseRouteDump parses one `ip -j [-6] route show` dump. managed selects
// whether the entries were obtained through the protocol selector (ownership is
// then implied by the query, because iproute2 suppresses the protocol field
// under a proto filter). Unparsable JSON is an error; routes in a non-main
// table or with an unmodelled shape produce warnings and are marked so the
// reconciler never deletes them.
func parseRouteDump(out, member string, ipv6 bool, managed bool, proto int) ([]LiveHostRoute, []string, error) {
	if strings.TrimSpace(out) == "" {
		return nil, nil, nil
	}
	var raw []rawRoute
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		return nil, nil, fmt.Errorf("parsing ip route JSON: %w", err)
	}
	routes := make([]LiveHostRoute, 0, len(raw))
	var warnings []string
	for _, entry := range raw {
		table := entry.Table
		if table != "" && table != "main" {
			warnings = append(warnings, fmt.Sprintf("route %q on member %q is in table %s; lxm only manages the main table — left alone", entry.Dst, member, table))
			continue
		}
		dst, ok := canonicalDestination(entry.Dst, ipv6)
		if !ok {
			warnings = append(warnings, fmt.Sprintf("route with unparsable destination %q on member %q; left alone", entry.Dst, member))
			continue
		}
		route := LiveHostRoute{
			Member:      member,
			Destination: dst,
			Device:      entry.Dev,
			Prefsrc:     entry.Prefsrc,
			Scope:       entry.Scope,
		}
		if entry.Metric != nil {
			route.Metric = *entry.Metric
		}
		via := scalarString(entry.Gateway)
		route.Multipath = len(entry.Nexthops) > 0
		if via != "" {
			if addr, err := netip.ParseAddr(via); err == nil {
				route.Via = addr.Unmap().String()
			} else {
				route.Unmodelled = true
			}
		} else {
			// Gateway-less (connected/direct) routes have no next hop lxm could
			// reproduce as a managed route: mark them unmodelled so a managed
			// one is never deleted. A *foreign* one is still exactly deletable
			// and is what override: true replaces.
			route.Unmodelled = true
			route.Connected = true
		}
		if entry.Type != "" && entry.Type != "unicast" {
			route.Unmodelled = true
			route.Connected = false
		}
		if managed {
			route.Managed = true
			route.Protocol = strconv.Itoa(proto)
		} else {
			route.Protocol = protocolLabel(entry.Protocol)
			route.Managed = protocolIsOurs(entry.Protocol, proto)
		}
		routes = append(routes, route)
	}
	SortLiveRoutes(routes)
	return routes, warnings, nil
}

// canonicalDestination normalises an ip-route dst value to a canonical masked
// prefix. "default" and an empty value map to the family's default route (which
// this provider refuses to manage, but the parser must still represent it).
func canonicalDestination(raw string, ipv6 bool) (string, bool) {
	if raw == "" || raw == "default" {
		if ipv6 {
			return "::/0", true
		}
		return "0.0.0.0/0", true
	}
	if prefix, err := netip.ParsePrefix(raw); err == nil {
		return prefix.Masked().String(), true
	}
	if addr, err := netip.ParseAddr(raw); err == nil {
		bits := 32
		if addr.Is6() {
			bits = 128
		}
		return netip.PrefixFrom(addr, bits).String(), true
	}
	return "", false
}

// scalarString renders a scalar JSON value as a string; composite values (such
// as the multipath gateway array) return "".
func scalarString(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64)
	case json.Number:
		return typed.String()
	}
	return ""
}

// protocolLabel renders the kernel RTPROT field for diagnostics: the printed
// name, the decimal value for a custom tag, or "boot" when iproute2 omitted the
// field (the kernel default for routes installed without proto).
func protocolLabel(value any) string {
	label := scalarString(value)
	if label == "" {
		return "boot"
	}
	return label
}

// protocolIsOurs reports whether a raw protocol field names the configured
// protocol tag. An omitted field is the kernel boot protocol and never ours.
func protocolIsOurs(value any, proto int) bool {
	label := scalarString(value)
	if label == "" {
		return false
	}
	n, err := strconv.Atoi(label)
	return err == nil && n == proto
}

// dedupeStrings removes duplicates while preserving order.
func dedupeStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, value := range in {
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	return out
}
