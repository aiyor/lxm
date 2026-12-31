package network

import (
	"cmp"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"

	"github.com/aiyor/lxm/internal/provider"
)

// Rule is a single compiled ACL rule.
type Rule struct {
	Direction       string `json:"direction"`   // "egress" | "ingress"
	Action          string `json:"action"`      // "allow" | "reject"
	Source          string `json:"source"`      // CIDR
	Destination     string `json:"destination"` // CIDR
	Protocol        string `json:"protocol,omitempty"`
	DestinationPort string `json:"destination_port,omitempty"`
	ICMPType        string `json:"icmp_type,omitempty"`
}

// CompiledACL is the deterministic rule set for one grouped vswitch.
type CompiledACL struct {
	Name        string
	Description string
	Rules       []Rule
}

// APIRule is the network-ACL rule payload shape the reconciler submits.
type APIRule = provider.NetworkACLRule

// aclName returns the lxm-owned ACL name for a vswitch.
func aclName(vswitchName string) string {
	return "lxm-" + vswitchName
}

// ACLName returns the lxm-owned ACL name for a vswitch (exported for the
// reconciler's adoption/ownership checks).
func ACLName(vswitchName string) string {
	return aclName(vswitchName)
}

// Compile generates the ACL rule set for every grouped vswitch. It is a pure
// function of (vswitches, network_policy): identical input yields identical
// output, and rules within each ACL are deterministically ordered.
func Compile(f *Fleet) []*CompiledACL {
	aclIndex := make(map[string]*CompiledACL)
	for _, vs := range f.VSwitches {
		if vs.Status == "absent" || vs.Group == "" {
			continue
		}
		aclIndex[vs.Name] = &CompiledACL{
			Name:        aclName(vs.Name),
			Description: fmt.Sprintf("lxm managed policy for vswitch %s (group %s)", vs.Name, vs.Group),
			Rules:       []Rule{},
		}
	}

	for _, vs := range f.VSwitches {
		if vs.Status == "absent" || vs.Group == "" {
			continue
		}
		acl := aclIndex[vs.Name]
		src := vs.Subnet.String()

		// G0 — intra-vswitch (R1) for OVN: because OVN evaluates ACLs per port,
		// default reject would block intra-switch traffic unless explicitly allowed.
		if vs.EffectiveType() == "ovn" {
			acl.Rules = append(acl.Rules,
				Rule{Direction: "egress", Action: "allow", Source: src, Destination: src},
				Rule{Direction: "ingress", Action: "allow", Source: src, Destination: src},
			)
		}

		// G1/G2 — intra-group (R2): all peers share the group.
		for _, peer := range f.ByGroup[vs.Group] {
			if peer.Name == vs.Name || peer.Status == "absent" || peer.Subnet == nil {
				continue
			}
			peerNet := peer.Subnet.String()
			acl.Rules = append(acl.Rules,
				Rule{Direction: "egress", Action: "allow", Source: src, Destination: peerNet},
				Rule{Direction: "ingress", Action: "allow", Source: peerNet, Destination: src},
			)
		}

		// G3/G5 — policies from this group (R4/R5).
		for _, rule := range f.Allow {
			if rule.From != vs.Group {
				continue
			}
			for _, peer := range f.ByGroup[rule.To] {
				if peer.Name == vs.Name || peer.Status == "absent" || peer.Subnet == nil {
					continue
				}
				peerNet := peer.Subnet.String()
				if rule.Direction == "both" || rule.Direction == "egress" {
					acl.Rules = append(acl.Rules, Rule{Direction: "egress", Action: "allow", Source: src, Destination: peerNet})
				}
				if rule.Direction == "both" {
					acl.Rules = append(acl.Rules, Rule{Direction: "ingress", Action: "allow", Source: peerNet, Destination: src})
				}
			}
		}

		// G4/G6 — policies toward this group (R4/R5).
		for _, rule := range f.Allow {
			if rule.To != vs.Group {
				continue
			}
			for _, peer := range f.ByGroup[rule.From] {
				if peer.Name == vs.Name || peer.Status == "absent" || peer.Subnet == nil {
					continue
				}
				peerNet := peer.Subnet.String()
				if rule.Direction == "both" {
					acl.Rules = append(acl.Rules, Rule{Direction: "egress", Action: "allow", Source: src, Destination: peerNet})
				}
				if rule.Direction == "both" || rule.Direction == "egress" {
					acl.Rules = append(acl.Rules, Rule{Direction: "ingress", Action: "allow", Source: peerNet, Destination: src})
				}
			}
		}

		// G10 — host access (issue #14): the LXD host is also subject to the
		// ACL default ingress reject, so explicitly allow ingress from this
		// vswitch's gateway address (bridge only; OVN is rejected in config).
		if vs.HostAccess && vs.EffectiveType() == "bridge" {
			if gateway := vs.gatewayIPv4CIDR(); gateway != "" {
				acl.Rules = append(acl.Rules, Rule{Direction: "ingress", Action: "allow", Source: gateway, Destination: src})
			}
		}

		// G12 — scoped external egress grants (issue #75): permit this
		// vswitch's instances to reach specific external IPv4 CIDRs/ports even
		// though the ACL's default egress action is reject. LXD bridge ACLs are
		// stateful (the chain starts with `ct state established,related accept`)
		// and OVN maps allow to allow-related, so the return traffic needs no
		// separate ingress rule (live-verified on LXD 5.21.11). Rules aimed at
		// an internet: true vswitch are skipped: the wildcard allow plus the G8
		// internal rejects would outrank them, and Union already warns.
		for _, rule := range f.EgressAllow {
			if rule.From != vs.Group || vs.EffectiveInternet() {
				continue
			}
			acl.Rules = append(acl.Rules, Rule{
				Direction:       "egress",
				Action:          "allow",
				Source:          src,
				Destination:     rule.Destination,
				Protocol:        rule.Protocol,
				DestinationPort: strings.Join(rule.Ports, ","),
			})
		}

		// G11 — external-source ingress grants (issue #14): admit selected
		// source CIDRs (e.g. a tailnet client) to this group's instances.
		for _, rule := range f.IngressAllow {
			if rule.To != vs.Group {
				continue
			}
			acl.Rules = append(acl.Rules, Rule{
				Direction:       "ingress",
				Action:          "allow",
				Source:          rule.Source,
				Destination:     src,
				Protocol:        rule.Protocol,
				DestinationPort: strings.Join(rule.Ports, ","),
			})
		}

		// G7 — internet egress (R6). G8 reject rules are generated only when
		// G7 exists; otherwise the reject default action already covers (R6).
		if boolVal(vs.Internet) {
			acl.Rules = append(acl.Rules, Rule{Direction: "egress", Action: "allow", Source: src, Destination: "0.0.0.0/0"})
			acl.Rules = append(acl.Rules, compileRejectRules(f, vs)...)
		} else if vs.EffectiveType() == "ovn" {
			// On internet: false OVN networks, emit port 53 reject rules for derived upstream resolvers.
			// The provider maps reject->400, allow->300, baseline->200 on OVN (and orders reject before
			// allow on nftables bridges), ensuring explicit port 53 rejects override baseline DNS allows (EC-18/R8).
			// Skip in-network resolvers located inside vs.Subnet (R8), which are legitimately reachable
			// via G0 (allow S_V -> S_V) for intra-subnet DNS resolution.
			for _, res := range vs.DNSResolvers {
				if isIPv4CIDR(res) {
					ip, _, err := net.ParseCIDR(res)
					if err == nil && vs.Subnet != nil && vs.Subnet.Contains(ip) {
						continue
					}
					acl.Rules = append(acl.Rules,
						Rule{Direction: "egress", Action: "reject", Source: src, Destination: res, Protocol: "udp", DestinationPort: "53"},
						Rule{Direction: "egress", Action: "reject", Source: src, Destination: res, Protocol: "tcp", DestinationPort: "53"},
					)
				}
			}
		}

		acl.Rules = dedupRules(acl.Rules)
		slices.SortStableFunc(acl.Rules, ruleLessInt)
	}

	out := make([]*CompiledACL, 0, len(aclIndex))
	for _, acl := range aclIndex {
		out = append(out, acl)
	}
	slices.SortFunc(out, func(a, b *CompiledACL) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return out
}

// PermittedEgress returns the destination subnets this vswitch's own egress
// allows reach (G1/G3/G4 destinations), excluding its own subnet. Used as the
// carve-out set for G8 decomposition.
func PermittedEgress(f *Fleet, vs *VSwitch) []string {
	set := make(map[string]bool)
	for _, peer := range f.ByGroup[vs.Group] {
		if peer.Name != vs.Name && peer.Status != "absent" && peer.Subnet != nil {
			set[peer.Subnet.String()] = true
		}
	}
	for _, rule := range f.Allow {
		if rule.From == vs.Group {
			for _, peer := range f.ByGroup[rule.To] {
				if peer.Name != vs.Name && peer.Status != "absent" && peer.Subnet != nil {
					set[peer.Subnet.String()] = true
				}
			}
		}
		if rule.To == vs.Group && rule.Direction == "both" {
			for _, peer := range f.ByGroup[rule.From] {
				if peer.Name != vs.Name && peer.Status != "absent" && peer.Subnet != nil {
					set[peer.Subnet.String()] = true
				}
			}
		}
	}
	out := slices.Sorted(maps.Keys(set))
	return out
}

// compileRejectRules implements G8: egress rejects covering every internal
// CIDR not decomposed out by a permitted allowance, plus the vswitch's own
// subnet for bridges (host-gateway protection, NETWORK-SPEC §5.2). Only IPv4
// subjects are emitted in v1 (C2/C6).
func compileRejectRules(f *Fleet, vs *VSwitch) []Rule {
	src := vs.Subnet.String()
	carveNets := make([]*net.IPNet, 0)
	for _, c := range PermittedEgress(f, vs) {
		n, err := ParseCIDR(c)
		if err == nil {
			carveNets = append(carveNets, n)
		}
	}

	// For OVN vswitches, vs.Subnet and internal vs.DNSResolvers are carved out of the internal supernets
	// so that decomposed reject rules never shadow G0 (intra-switch allow) or uplink DNS queries.
	// For bridge vswitches, vs.Subnet is intentionally left in the reject set
	// to protect the host gateway IP alias (.1).
	if vs.EffectiveType() == "ovn" {
		carveNets = append(carveNets, vs.Subnet)
		for _, res := range vs.DNSResolvers {
			if rNet, err := ParseCIDR(res); err == nil && isIPv4CIDR(res) && cidrCoveredBySlice(f.InternalCIDRs, res) {
				carveNets = append(carveNets, rNet)
			}
		}
	}

	rejectSet := make(map[string]bool)
	for _, cidr := range f.InternalCIDRs {
		if !isIPv4CIDR(cidr) {
			continue // IPv6 defaults deferred to the future IPv6 phase
		}
		super, err := ParseCIDR(cidr)
		if err != nil {
			continue
		}
		for _, piece := range SubtractCIDRs(super, carveNets) {
			rejectSet[piece.String()] = true
		}
	}

	if vs.EffectiveType() == "bridge" {
		// The bridge vswitch's own subnet is always a reject subject (NETWORK-SPEC §5.2 host
		// protection) — added explicitly only when it is not already covered by a
		// decomposed internal supernet (e.g. an RFC1918 subnet under 10.0.0.0/8).
		if !cidrCoveredByAny(rejectSet, vs.Subnet.String()) {
			rejectSet[vs.Subnet.String()] = true
		}
	}

	rejects := slices.Sorted(maps.Keys(rejectSet))

	var rules []Rule
	// For OVN vswitches with carved DNS resolvers, emit port-guard reject rules
	// so that ONLY DNS (port 53 UDP/TCP) can reach the resolver IP, while all other
	// host gateway services (SSH, API, HTTP, ICMP) are strictly rejected.
	// We only emit port guards for internal / RFC1918 resolvers that fall within the internal set,
	// because public IPs (e.g. 1.1.1.1) are already permitted by G7 and never rejected by G8.
	if vs.EffectiveType() == "ovn" {
		for _, res := range vs.DNSResolvers {
			if isIPv4CIDR(res) && cidrCoveredBySlice(f.InternalCIDRs, res) {
				rules = append(rules,
					Rule{Direction: "egress", Action: "reject", Source: src, Destination: res, Protocol: "tcp", DestinationPort: "1-52,54-65535"},
					Rule{Direction: "egress", Action: "reject", Source: src, Destination: res, Protocol: "udp", DestinationPort: "1-52,54-65535"},
					Rule{Direction: "egress", Action: "reject", Source: src, Destination: res, Protocol: "icmp4"},
				)
			}
		}
	}

	for _, r := range rejects {
		rules = append(rules, Rule{Direction: "egress", Action: "reject", Source: src, Destination: r})
	}
	return rules
}

func dedupRules(rules []Rule) []Rule {
	seen := make(map[string]bool)
	var out []Rule
	for _, r := range rules {
		key := r.Direction + "\x00" + r.Action + "\x00" + r.Source + "\x00" + r.Destination + "\x00" + r.Protocol + "\x00" + r.DestinationPort + "\x00" + r.ICMPType
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, r)
	}
	return out
}

// cidrCoveredByAny reports whether any CIDR string in set covers (contains)
// the given network.
func cidrCoveredByAny(set map[string]bool, cidr string) bool {
	inner, err := ParseCIDR(cidr)
	if err != nil {
		return false
	}
	for s := range set {
		outer, err := ParseCIDR(s)
		if err != nil {
			continue
		}
		if covers(outer, inner) {
			return true
		}
	}
	return false
}

// cidrCoveredBySlice reports whether any CIDR string in list covers (contains)
// the given network.
func cidrCoveredBySlice(list []string, cidr string) bool {
	inner, err := ParseCIDR(cidr)
	if err != nil {
		return false
	}
	for _, s := range list {
		outer, err := ParseCIDR(s)
		if err != nil {
			continue
		}
		if covers(outer, inner) {
			return true
		}
	}
	return false
}

// ruleLessInt orders rules by (direction, action, source, destination, protocol, destination_port, icmp_type).
func ruleLessInt(a, b Rule) int {
	if c := cmp.Compare(a.Direction, b.Direction); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Action, b.Action); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Source, b.Source); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Destination, b.Destination); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Protocol, b.Protocol); c != 0 {
		return c
	}
	if c := cmp.Compare(a.DestinationPort, b.DestinationPort); c != 0 {
		return c
	}
	return cmp.Compare(a.ICMPType, b.ICMPType)
}

// ACLToAPIRules converts compiled rules into network ACL rule payloads,
// partitioned into ingress and egress lists.
func ACLToAPIRules(acl *CompiledACL) (ingress, egress []provider.NetworkACLRule) {
	for _, r := range acl.Rules {
		rule := provider.NetworkACLRule{
			Action:          r.Action,
			Source:          r.Source,
			Destination:     r.Destination,
			Protocol:        r.Protocol,
			DestinationPort: r.DestinationPort,
			ICMPType:        r.ICMPType,
			State:           "enabled",
		}
		if r.Direction == "ingress" {
			ingress = append(ingress, rule)
		} else {
			egress = append(egress, rule)
		}
	}
	return ingress, egress
}

// RulesEqual reports whether two ACL rule lists are semantically identical
// (order-independent).
func RulesEqual(a, b []provider.NetworkACLRule) bool {
	if len(a) != len(b) {
		return false
	}
	key := func(r provider.NetworkACLRule) string {
		return r.Action + "\x00" + r.Source + "\x00" + r.Destination + "\x00" + r.Protocol + "\x00" + r.DestinationPort + "\x00" + r.ICMPType + "\x00" + r.State
	}
	sa := make([]string, len(a))
	sb := make([]string, len(b))
	for i := range a {
		sa[i] = key(a[i])
		sb[i] = key(b[i])
	}
	slices.Sort(sa)
	slices.Sort(sb)
	for i := range sa {
		if sa[i] != sb[i] {
			return false
		}
	}
	return true
}

func isIPv4CIDR(cidr string) bool {
	return strings.Count(cidr, ":") == 0
}

// RuleCount returns the number of rules in a compiled ACL (for the >256 guard).
func RuleCount(acl *CompiledACL) int {
	return len(acl.Rules)
}

// RejectRuleCount returns the number of reject rules in a compiled ACL (the
// §3.2 guard is defined over the compiled reject set).
func RejectRuleCount(acl *CompiledACL) int {
	n := 0
	for _, r := range acl.Rules {
		if r.Action == "reject" {
			n++
		}
	}
	return n
}
