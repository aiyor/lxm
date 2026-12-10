package config

import (
	"fmt"
	"net/netip"
	"regexp"
	"sort"
	"strings"
)

// ----------------------------------------------------------------------------
// Fleet-scoped host routes (`host_routes:`, ROUTES-SPEC §3, issue #46)
//
// lxm owns kernel FIB entries installed in the main table on declared cluster
// members. Ownership is expressed with a reserved kernel route protocol tag
// (`proto`, default 88) because kernel routes have no user.* metadata; the
// tag is what `ip route show proto <p>` enumerates.
//
// Identity is (member, destination). Destinations and gateways are
// canonicalised here so plan/apply compare stable forms.
// ----------------------------------------------------------------------------

// DefaultHostRouteProto is the kernel RTPROT tag reserved for lxm-installed
// host routes. 88 is unassigned in linux/rtnetlink.h and the iproute2
// rt_protos database; the tag is configurable per fleet (host_routes.proto)
// exactly like ovs.cookie_prefix so two lxm installations can be isolated.
const DefaultHostRouteProto = 88

var (
	hostRouteDeviceRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,14}$`)
)

// maxRouteMetric is the u32 range of the kernel RTA_PRIORITY attribute.
const maxRouteMetric = 4294967295

// HostRoutesConfig is the fleet-scoped kernel host-route declaration.
type HostRoutesConfig struct {
	Proto int `yaml:"proto,omitempty" json:"proto,omitempty"`
	// Members is the explicit route-plane ownership scope: "the members whose
	// FIB this fleet owns". It bounds observation and orphan cleanup to exactly
	// these members (both address families) so an unrelated hosts:/ovs.hosts:
	// key or cluster member is never contacted, cannot abort a plan/apply, and
	// can never have its routes deleted.
	//
	// A nil slice means "omitted": the scope is then the union of the members
	// named by explicit entries, the target members of derived routes and the
	// home member of every declared member-homed vswitch (never every cluster
	// member or every hosts: key). A non-nil (possibly empty) slice is an
	// explicit declaration, so unlike the omitted form it can express a
	// cleanup-only plane (members: [lab, node2] with no entries); it is
	// validated to contain every declared/derived route member, and the CLI
	// additionally requires it to contain every member-homed vswitch's home
	// member (lxm must observe the home member to detect a stale override route
	// left there by a previous home).
	Members []string    `yaml:"members,omitempty" json:"members,omitempty"`
	Entries []HostRoute `yaml:"entries,omitempty" json:"entries,omitempty"`
}

// HostRoute is one declared route on one member.
type HostRoute struct {
	Member      string `yaml:"member" json:"member"`
	Destination string `yaml:"destination" json:"destination"` // canonical masked CIDR
	Via         string `yaml:"via" json:"via"`                 // canonical IP
	Metric      *int   `yaml:"metric,omitempty" json:"metric,omitempty"`
	Device      string `yaml:"device,omitempty" json:"device,omitempty"`
	// Override grants explicit permission to replace a foreign (unmanaged or
	// connected) route on the destination. Without it a conflicting foreign
	// route is a hard CONFIG_ERROR: installing a competing route would either
	// fail or silently produce the "apply OK, traffic wrong" failure #46 is
	// about.
	Override bool `yaml:"override,omitempty" json:"override,omitempty"`
	// Derived marks a route generated from another declaration instead of an
	// explicit host_routes entry (issue #45: "vswitch:<name>"). It is not an
	// authoring key; an explicit entry always wins for the same
	// (member, destination).
	Derived string `yaml:"-" json:"-"`
}

// EffectiveProto returns the RTPROT tag used for ownership (default 88).
func (c *HostRoutesConfig) EffectiveProto() int {
	if c == nil || c.Proto == 0 {
		return DefaultHostRouteProto
	}
	return c.Proto
}

// reservedProto reports whether proto has a fixed kernel/iproute2 meaning and
// must never be claimed by lxm (union of linux/rtnetlink.h RTPROT_* and the
// /usr/share/iproute2/rt_protos database).
func reservedProto(proto int) bool {
	switch {
	case proto >= 0 && proto <= 4: // unspec, redirect, kernel, boot, static
		return true
	case proto >= 8 && proto <= 18: // gated, ra, mrt, zebra, bird, dnroute, xorp, ntk, dhcp, mrouted, keepalived
		return true
	case proto == 42, proto == 84, proto == 99, proto == 192:
		return true
	case proto >= 186 && proto <= 189: // bgp, isis, ospf, rip
		return true
	}
	return false
}

// ValidateHostRouteProto rejects protocol tags with a fixed meaning; a
// collision there would make lxm treat another daemon's routes as its own.
func ValidateHostRouteProto(proto int) error {
	if proto < 1 || proto > 255 {
		return fmt.Errorf("host_routes.proto: %d out of range 1-255", proto)
	}
	if reservedProto(proto) {
		return fmt.Errorf("host_routes.proto: %d is reserved for a known routing protocol; choose an unassigned value such as %d", proto, DefaultHostRouteProto)
	}
	return nil
}

// NormalizeHostRoutes validates and canonicalises the host_routes: block in
// place: default proto, canonical masked destinations, canonical gateways and
// per-entry grammar. It is safe on nil.
func NormalizeHostRoutes(routes *HostRoutesConfig) error {
	if routes == nil {
		return nil
	}
	if routes.Proto == 0 {
		routes.Proto = DefaultHostRouteProto
	}
	if err := ValidateHostRouteProto(routes.Proto); err != nil {
		return err
	}
	// members: explicit ownership scope. Dedupe and sort so the resolved form is
	// canonical; a nil slice stays nil (omitted = derive the scope from the
	// declarations), while an explicitly empty list stays non-nil so
	// `members: []` remains distinguishable from "no members: key".
	if routes.Members != nil {
		seen := make(map[string]bool, len(routes.Members))
		members := make([]string, 0, len(routes.Members))
		for i, member := range routes.Members {
			if err := ValidateHostKey(member); err != nil {
				return fmt.Errorf("host_routes.members[%d]: %w", i, err)
			}
			if seen[member] {
				continue
			}
			seen[member] = true
			members = append(members, member)
		}
		sort.Strings(members)
		routes.Members = members
	}
	// An empty (or absent) entries list is valid: the presence of the
	// host_routes: block declares that this fleet owns the lxm route plane on
	// the observed members, so removing the last declaration still plans the
	// deletion of orphaned managed routes (ROUTES-SPEC §4).
	seen := make(map[string]string, len(routes.Entries))
	for i := range routes.Entries {
		entry := &routes.Entries[i]
		if err := ValidateHostKey(entry.Member); err != nil {
			return fmt.Errorf("host_routes.entries[%d]: member: %w", i, err)
		}
		prefix, err := netip.ParsePrefix(strings.TrimSpace(entry.Destination))
		if err != nil {
			return fmt.Errorf("host_routes.entries[%d] (member %q): invalid destination %q: must be an IPv4 or IPv6 CIDR prefix", i, entry.Member, entry.Destination)
		}
		prefix = prefix.Masked()
		if prefix.Addr().Is4In6() {
			return fmt.Errorf("host_routes.entries[%d] (member %q): destination %q is an IPv4-mapped IPv6 prefix; use the plain IPv4 CIDR form", i, entry.Member, entry.Destination)
		}
		if prefix.Bits() == 0 {
			return fmt.Errorf("host_routes.entries[%d] (member %q): destination %q is a default route; lxm refuses to manage default routes", i, entry.Member, entry.Destination)
		}
		if prefix.Addr().IsMulticast() {
			return fmt.Errorf("host_routes.entries[%d] (member %q): destination %q is multicast; multicast routes are not supported", i, entry.Member, entry.Destination)
		}
		if prefix.Addr() == netip.MustParseAddr("255.255.255.255") {
			return fmt.Errorf("host_routes.entries[%d] (member %q): destination %q is the IPv4 broadcast address", i, entry.Member, entry.Destination)
		}
		entry.Destination = prefix.String()

		via, err := netip.ParseAddr(strings.TrimSpace(entry.Via))
		if err != nil {
			return fmt.Errorf("host_routes.entries[%d] (member %q): invalid via %q: must be an IP address (hostnames and interface names are not accepted)", i, entry.Member, entry.Via)
		}
		if via.Zone() != "" || strings.Contains(entry.Via, "%") {
			return fmt.Errorf("host_routes.entries[%d] (member %q): via %q must not carry an IPv6 zone", i, entry.Member, entry.Via)
		}
		if via.Is4In6() {
			return fmt.Errorf("host_routes.entries[%d] (member %q): via %q is an IPv4-mapped IPv6 address; use the plain IPv4 form", i, entry.Member, entry.Via)
		}
		if via = via.Unmap(); via.IsUnspecified() {
			return fmt.Errorf("host_routes.entries[%d] (member %q): via %q is the unspecified address", i, entry.Member, entry.Via)
		}
		if via.IsMulticast() {
			return fmt.Errorf("host_routes.entries[%d] (member %q): via %q is a multicast address", i, entry.Member, entry.Via)
		}
		if via.Is4() != prefix.Addr().Is4() {
			return fmt.Errorf("host_routes.entries[%d] (member %q): via %q and destination %q must be the same address family", i, entry.Member, entry.Via, entry.Destination)
		}
		entry.Via = via.String()

		if entry.Metric != nil {
			if *entry.Metric < 0 || *entry.Metric > maxRouteMetric {
				return fmt.Errorf("host_routes.entries[%d] (member %q): metric %d out of range 0-4294967295", i, entry.Member, *entry.Metric)
			}
			// The kernel coerces an IPv6 route metric of 0 to 1024 (static
			// default) or 256 (connected), so an explicit 0 can never be
			// observed again: it would make every plan report drift forever.
			// Reject it instead of silently treating it as unpinned.
			if *entry.Metric == 0 && prefix.Addr().Is6() {
				return fmt.Errorf("host_routes.entries[%d] (member %q): metric 0 on IPv6 destination %q is coerced by the kernel to 1024 and cannot be pinned; omit metric (IPv6 routes are compared without a metric pin) or use a metric > 0", i, entry.Member, entry.Destination)
			}
		}
		if entry.Device != "" && !hostRouteDeviceRe.MatchString(entry.Device) {
			return fmt.Errorf("host_routes.entries[%d] (member %q): invalid device %q (1-15 chars: letters, digits, '_', '.' or '-', starting alphanumerically)", i, entry.Member, entry.Device)
		}

		key := entry.Member + "\x00" + entry.Destination
		if prev, ok := seen[key]; ok {
			return fmt.Errorf("host_routes: duplicate route for member %q destination %q (entries %s and entry %d); (member, destination) is the route identity", entry.Member, entry.Destination, prev, i)
		}
		seen[key] = fmt.Sprintf("%d", i)
	}
	return ValidateHostRoutesMembers(routes)
}

// ValidateHostRoutesMembers rejects a route whose member is outside an
// explicitly declared `host_routes.members:` scope. It is the single check used
// by config validation, the fleet union and the post-derivation merge (issue
// #45 derived routes are entries too, so a derived route targeting a member
// that is not in the ownership scope is the same CONFIG_ERROR).
func ValidateHostRoutesMembers(routes *HostRoutesConfig) error {
	if routes == nil || routes.Members == nil {
		return nil
	}
	allowed := make(map[string]bool, len(routes.Members))
	for _, member := range routes.Members {
		allowed[member] = true
	}
	for i, entry := range routes.Entries {
		if allowed[entry.Member] {
			continue
		}
		if entry.Derived != "" {
			return fmt.Errorf(
				"host_routes.entries[%d]: the route derived from %s targets member %q, which is not listed in host_routes.members (%s); add the member to members: or remove the declaration that derives the route",
				i, entry.Derived, entry.Member, strings.Join(routes.Members, ", "))
		}
		return fmt.Errorf(
			"host_routes.entries[%d]: member %q is not listed in host_routes.members (%s); every declared route member must be in the explicit ownership scope",
			i, entry.Member, strings.Join(routes.Members, ", "))
	}
	return nil
}

// ScopeMembers returns the bounded route-plane member set expressed by the
// configuration alone: the explicit `members:` list when one is declared,
// otherwise the union of the members named by the configured entries (explicit
// entries plus issue #45 derived routes). The CLI unions the home members of
// declared member-homed vswitches into this set as well — they are topology
// members that must be observed for re-home/orphan detection — and only that
// union is the observation scope. It is deterministic (sorted) and never
// includes every cluster member or every hosts: key: an unrelated host is not
// route-plane state.
//
// The result is non-nil whenever the host_routes: block is enabled, so callers
// can distinguish "plane disabled" (nil config) from "plane enabled with an
// empty scope" (for example a proto-only block with no members:).
func (c *HostRoutesConfig) ScopeMembers() []string {
	if c == nil {
		return nil
	}
	if c.Members != nil {
		return append([]string{}, c.Members...)
	}
	seen := make(map[string]bool, len(c.Entries))
	members := make([]string, 0, len(c.Entries))
	for _, entry := range c.Entries {
		if entry.Member == "" || seen[entry.Member] {
			continue
		}
		seen[entry.Member] = true
		members = append(members, entry.Member)
	}
	sort.Strings(members)
	return members
}

// CopyHostRoutes deep-copies a HostRoutesConfig so merged/inherited configs
// never share mutable state.
func CopyHostRoutes(routes *HostRoutesConfig) *HostRoutesConfig {
	if routes == nil {
		return nil
	}
	cp := &HostRoutesConfig{
		Proto:   routes.Proto,
		Entries: make([]HostRoute, len(routes.Entries)),
	}
	if routes.Members != nil {
		cp.Members = make([]string, len(routes.Members))
		copy(cp.Members, routes.Members)
	}
	for i, entry := range routes.Entries {
		cp.Entries[i] = entry
		if entry.Metric != nil {
			metric := *entry.Metric
			cp.Entries[i].Metric = &metric
		}
	}
	return cp
}

// CollectHostRoutes unions the fleet-scoped host_routes: blocks across the
// loaded manifests. Identical declarations dedupe silently; a conflicting proto
// or a different attribute set for the same (member, destination) is a
// CONFIG_ERROR citing both files. A duplicate inside one manifest is an error.
func CollectHostRoutes(configs []*Config) (*HostRoutesConfig, error) {
	var out *HostRoutesConfig
	protoAttrib := map[string]string{}
	type entryAttrib struct {
		file  string
		entry HostRoute
	}
	seen := map[string]entryAttrib{}
	membersDeclared := false
	memberSet := map[string]bool{}
	for _, conf := range configs {
		if conf == nil || conf.HostRoutes == nil {
			continue
		}
		file := configAttribution(conf)
		routes := conf.HostRoutes
		if out == nil {
			out = &HostRoutesConfig{Proto: routes.EffectiveProto()}
		}
		if proto := routes.EffectiveProto(); proto != out.EffectiveProto() {
			return nil, fmt.Errorf("host_routes.proto %d declared in %s conflicts with %d in %s; one fleet must use one lxm route-protocol tag", proto, file, out.EffectiveProto(), protoAttrib["proto"])
		}
		if _, ok := protoAttrib["proto"]; !ok {
			protoAttrib["proto"] = file
		}
		if routes.Members != nil {
			membersDeclared = true
			for _, member := range routes.Members {
				memberSet[member] = true
			}
		}
		for _, entry := range routes.Entries {
			key := entry.Member + "\x00" + entry.Destination
			prev, ok := seen[key]
			if ok {
				if prev.file == file {
					return nil, fmt.Errorf("host_routes: route for member %q destination %q is declared twice in %s", entry.Member, entry.Destination, file)
				}
				if !hostRouteEqual(prev.entry, entry) {
					return nil, fmt.Errorf("host_routes: route for member %q destination %q declared with conflicting attributes in %s and %s", entry.Member, entry.Destination, prev.file, file)
				}
				continue
			}
			seen[key] = entryAttrib{file: file, entry: entry}
			out.Entries = append(out.Entries, entry)
		}
	}
	if out != nil && out.Proto == 0 {
		out.Proto = DefaultHostRouteProto
	}
	if out != nil && membersDeclared {
		out.Members = make([]string, 0, len(memberSet))
		for member := range memberSet {
			out.Members = append(out.Members, member)
		}
		sort.Strings(out.Members)
		if err := ValidateHostRoutesMembers(out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// hostRouteEqual compares the reconciliation-relevant attributes of two route
// declarations.
func hostRouteEqual(a, b HostRoute) bool {
	if a.Member != b.Member || a.Destination != b.Destination || a.Via != b.Via ||
		a.Device != b.Device || a.Override != b.Override {
		return false
	}
	if (a.Metric == nil) != (b.Metric == nil) {
		return false
	}
	return a.Metric == nil || *a.Metric == *b.Metric
}

// RoutesByMember groups declared routes by member in deterministic member
// order (sorted), preserving declaration order within a member.
func (c *HostRoutesConfig) RoutesByMember() ([]string, map[string][]HostRoute) {
	if c == nil {
		return nil, nil
	}
	grouped := map[string][]HostRoute{}
	for _, entry := range c.Entries {
		grouped[entry.Member] = append(grouped[entry.Member], entry)
	}
	members := make([]string, 0, len(grouped))
	for member := range grouped {
		members = append(members, member)
	}
	sort.Strings(members)
	return members, grouped
}
