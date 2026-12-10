package routes

import (
	"net/netip"
	"slices"
	"sort"
)

// LiveHostRoute is one observed kernel route on one fleet member
// (ROUTES-SPEC §4). It is deliberately separate from ovs.LiveRoute: the host
// provider compares protocol/metric/device as well, and OVS keeps its own
// narrower route type with `==` map semantics.
type LiveHostRoute struct {
	Member      string `json:"member"`
	Destination string `json:"destination"`   // canonical masked CIDR ("default" normalised)
	Via         string `json:"via,omitempty"` // scalar gateway; empty for gateway-less routes
	Device      string `json:"device,omitempty"`
	Metric      int    `json:"metric,omitempty"`
	// Prefsrc is the observed preferred source address (`ip route show` field
	// "prefsrc"). It is not part of the route identity, but a connected route
	// reconstructed in a rollback (a failed override removed it) must carry the
	// same src to keep the segment's local address selection working.
	Prefsrc string `json:"prefsrc,omitempty"`
	// Scope is the observed kernel route scope ("link" for connected routes).
	Scope string `json:"scope,omitempty"`
	// Protocol is the display form of the kernel RTPROT tag: the name
	// iproute2 printed ("kernel", "dhcp", ...), the decimal value for custom
	// tags, or "boot" when the field was omitted (the kernel default).
	Protocol string `json:"protocol,omitempty"`
	// Managed is true when the route was returned by the configured
	// `ip route show proto <p>` selector (or carried the configured tag).
	Managed bool `json:"managed"`
	// Multipath marks an entry whose gateway is a nexthops array; such shapes
	// are not modelled and are never deleted.
	Multipath bool `json:"multipath,omitempty"`
	// Unmodelled marks a route lxm cannot reason about (no scalar gateway or
	// multipath). Unmodelled managed routes are warned about and left in place.
	Unmodelled bool `json:"unmodelled,omitempty"`
	// Connected marks a gateway-less direct/connected route (a kernel `proto
	// kernel` route with no next hop). A managed route never has this shape,
	// but a *foreign* connected route is exactly deletable by destination,
	// device, metric and protocol — which is what `override: true` needs to
	// replace a segment's connected route (issue #45).
	Connected bool `json:"connected,omitempty"`
}

// LiveMember is the observed host-route state of one fleet member.
type LiveMember struct {
	Member string `json:"member"`
	// Managed routes are those the configured protocol tag attributes to lxm
	// (observed through the proto selector). Sorted deterministically.
	Managed []LiveHostRoute `json:"managed,omitempty"`
	// Foreign routes are routes on a declared destination that lxm does not own
	// (observed via `ip route show exact <dst>`). Sorted deterministically.
	Foreign []LiveHostRoute `json:"foreign,omitempty"`
	// Warnings records observation findings that are not tied to one declared
	// entry (e.g. a managed route in a non-main table that was skipped).
	Warnings []string `json:"warnings,omitempty"`
}

// LiveState is the observed host-route state, per member (ROUTES-SPEC §4).
type LiveState struct {
	Members map[string]*LiveMember `json:"members"`
}

// NewLiveState returns an empty LiveState.
func NewLiveState() *LiveState { return &LiveState{Members: map[string]*LiveMember{}} }

// ManagedFor returns the managed routes for destination, in deterministic
// order.
func (m *LiveMember) ManagedFor(destination string) []LiveHostRoute {
	if m == nil {
		return nil
	}
	var out []LiveHostRoute
	for _, route := range m.Managed {
		if route.Destination == destination {
			out = append(out, route)
		}
	}
	return out
}

// ForeignFor returns the foreign routes for destination, in deterministic
// order.
func (m *LiveMember) ForeignFor(destination string) []LiveHostRoute {
	if m == nil {
		return nil
	}
	var out []LiveHostRoute
	for _, route := range m.Foreign {
		if route.Destination == destination {
			out = append(out, route)
		}
	}
	return out
}

// SortLiveRoutes orders routes deterministically: destination, metric, gateway,
// device.
func SortLiveRoutes(routes []LiveHostRoute) {
	sort.SliceStable(routes, func(i, j int) bool {
		if routes[i].Destination != routes[j].Destination {
			return routes[i].Destination < routes[j].Destination
		}
		if routes[i].Metric != routes[j].Metric {
			return routes[i].Metric < routes[j].Metric
		}
		if routes[i].Via != routes[j].Via {
			return routes[i].Via < routes[j].Via
		}
		if routes[i].Device != routes[j].Device {
			return routes[i].Device < routes[j].Device
		}
		return routes[i].Protocol < routes[j].Protocol
	})
}

// SortedMembers returns the member names of the state in deterministic order.
func (s *LiveState) SortedMembers() []string {
	if s == nil {
		return nil
	}
	members := make([]string, 0, len(s.Members))
	for member := range s.Members {
		members = append(members, member)
	}
	slices.Sort(members)
	return members
}

// RouteDestinationIsIPv6 reports whether a canonical destination prefix belongs
// to the IPv6 address family. It is the single family classifier shared by the
// reconciler, the observer and the forwarding precondition probe.
func RouteDestinationIsIPv6(destination string) bool {
	prefix, err := netip.ParsePrefix(destination)
	if err != nil {
		return false
	}
	return prefix.Addr().Is6()
}

// FamilyLabel renders the address family of a destination for diagnostics.
func FamilyLabel(destination string) string {
	if RouteDestinationIsIPv6(destination) {
		return "IPv6"
	}
	return "IPv4"
}
