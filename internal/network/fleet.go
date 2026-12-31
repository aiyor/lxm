package network

import (
	"cmp"
	"fmt"
	"net"
	"slices"
	"strings"

	"github.com/aiyor/lxm/internal/config"
)

// VSwitch is a resolved, validated managed virtual switch.
type VSwitch struct {
	config.VSwitchConfig
	Subnet       *net.IPNet // canonical network CIDR (e.g. 10.50.0.0/24)
	File         string     // manifest file that declared it (conflict attribution)
	DNSResolvers []string   // optional DNS resolver CIDRs (e.g. 10.171.13.1/32) carved out on OVN
}

// EffectiveType returns the vswitch type (default "bridge").
func (v *VSwitch) EffectiveType() string {
	if v.Type == "" {
		return "bridge"
	}
	return v.Type
}

// EffectiveParent returns the uplink parent network for OVN (or empty for bridge).
func (v *VSwitch) EffectiveParent() string {
	return v.Parent
}

// EffectiveDriver returns the bridge.driver value (default "native").
func (v *VSwitch) EffectiveDriver() string {
	if v.Driver == "" {
		return "native"
	}
	return v.Driver
}

// EffectiveNAT returns the effective nat value (default true).
func (v *VSwitch) EffectiveNAT() bool {
	return boolVal(v.NAT)
}

// EffectiveInternet returns the effective internet value (default true).
func (v *VSwitch) EffectiveInternet() bool {
	return boolVal(v.Internet)
}

// gatewayIPv4CIDR returns the vswitch gateway address as a /32 CIDR (the
// first usable host of the subnet). Empty when the vswitch has no valid IPv4.
func (v *VSwitch) gatewayIPv4CIDR() string {
	if v.IPv4 == "" {
		return ""
	}
	ip, _, err := net.ParseCIDR(v.IPv4)
	if err != nil || ip.To4() == nil {
		return ""
	}
	return ip.String() + "/32"
}

// PolicyRule is a resolved inter-group allowance with attribution.
type PolicyRule struct {
	From      string
	To        string
	Direction string
	File      string
}

// IngressRule is a resolved external-source ingress grant with attribution.
type IngressRule struct {
	To       string
	Source   string
	Protocol string
	Ports    []string
	File     string
}

// EgressRule is a resolved scoped external-egress grant with attribution
// (issue #75).
type EgressRule struct {
	From        string
	Destination string
	Protocol    string
	Ports       []string
	File        string
}

// Fleet is the fleet-scoped union of vswitches and network_policy across all
// loaded manifests for an invocation (§7.2).
type Fleet struct {
	VSwitches     []*VSwitch
	ByName        map[string]*VSwitch
	ByGroup       map[string][]*VSwitch
	Allow         []PolicyRule
	IngressAllow  []IngressRule
	EgressAllow   []EgressRule
	InternalCIDRs []string // canonicalized internal set (defaults ∪ operator ∪ managed subnets)
	Warnings      []string
}

// defaultInternalCIDRs is the locked default internal set (§3.2). The IPv6
// entries are retained for the future IPv6 phase; the v1 IPv4-only compiler
// does not emit them as rules.
var defaultInternalCIDRs = []string{
	"10.0.0.0/8",
	"172.16.0.0/12",
	"192.168.0.0/16",
	"100.64.0.0/10",
	"127.0.0.0/8",
	"169.254.0.0/16",
	"::1/128",
	"fe80::/10",
	"fc00::/7",
}

func vswitchEqual(a, b config.VSwitchConfig) bool {
	if a.Status != b.Status {
		return false
	}
	if a.Status == "absent" {
		return a.Name == b.Name
	}
	return a.Name == b.Name &&
		a.Type == b.Type &&
		a.Parent == b.Parent &&
		a.Driver == b.Driver &&
		a.IPv4 == b.IPv4 &&
		a.IPv6 == b.IPv6 &&
		boolVal(a.NAT) == boolVal(b.NAT) &&
		a.Group == b.Group &&
		boolVal(a.Internet) == boolVal(b.Internet) &&
		a.HostAccess == b.HostAccess &&
		a.Member == b.Member &&
		a.Via == b.Via &&
		a.MTU == b.MTU &&
		configMapsEqual(a.Config, b.Config)
}

func configMapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// boolVal reports the effective value of an optional bool, treating a nil
// pointer as its documented default of true.
func boolVal(p *bool) bool {
	return p == nil || *p
}

// Union deduplicates vswitches and network_policy across all loaded manifests,
// resolves group references, and canonicalizes the internal CIDR set.
func Union(configs []*config.Config) (*Fleet, error) {
	f := &Fleet{
		ByName:   make(map[string]*VSwitch),
		ByGroup:  make(map[string][]*VSwitch),
		Warnings: []string{},
	}

	// 1. Vswitch union (identical dedup; conflicting spec -> exit 3).
	for _, conf := range configs {
		file := conf.ConfigFile
		if file == "" {
			file = conf.ConfigBaseDir
		}
		for _, raw := range conf.VSwitches {
			var ipnet *net.IPNet
			if raw.Status != "absent" {
				var err error
				_, ipnet, err = ParseSubnet(raw.IPv4)
				if err != nil {
					return nil, fmt.Errorf("vswitch %q: invalid ipv4 %q: %w", raw.Name, raw.IPv4, err)
				}
			}
			vs := &VSwitch{
				VSwitchConfig: raw,
				Subnet:        ipnet,
				File:          file,
			}

			if existing, ok := f.ByName[raw.Name]; ok {
				if !vswitchEqual(existing.VSwitchConfig, raw) {
					return nil, fmt.Errorf("vswitch %q declared with conflicting specs in %q and %q", raw.Name, existing.File, file)
				}
				continue
			}
			// Cross-vswitch subnet overlap check (fleet level, present vswitches only).
			if raw.Status != "absent" && ipnet != nil {
				for _, other := range f.VSwitches {
					if other.Status != "absent" && other.Subnet != nil && overlaps(other.Subnet, ipnet) {
						return nil, fmt.Errorf("vswitch %q: subnet %s overlaps vswitch %q subnet %s", raw.Name, ipnet.String(), other.Name, other.Subnet.String())
					}
				}
			}
			f.ByName[raw.Name] = vs
			f.VSwitches = append(f.VSwitches, vs)
			if raw.Status != "absent" && raw.Group != "" {
				f.ByGroup[raw.Group] = append(f.ByGroup[raw.Group], vs)
			}
		}
	}

	// 2. network_policy union (identical dedup; conflicting direction -> exit 3).
	policyIndex := make(map[string]PolicyRule) // from\x00to -> rule
	for _, conf := range configs {
		if conf.NetworkPolicy == nil {
			continue
		}
		file := conf.ConfigFile
		if file == "" {
			file = conf.ConfigBaseDir
		}
		for _, a := range conf.NetworkPolicy.Allow {
			dir := a.Direction
			if dir == "" {
				dir = "both"
			}
			key := a.From + "\x00" + a.To
			if prev, ok := policyIndex[key]; ok {
				if prev.Direction != dir {
					return nil, fmt.Errorf("network_policy: conflicting declarations for %q -> %q (%s vs %s) in %q and %q",
						a.From, a.To, prev.Direction, dir, prev.File, file)
				}
				continue
			}
			policyIndex[key] = PolicyRule{From: a.From, To: a.To, Direction: dir, File: file}
		}
	}
	for _, r := range policyIndex {
		f.Allow = append(f.Allow, r)
	}
	slices.SortFunc(f.Allow, func(a, b PolicyRule) int {
		if c := cmp.Compare(a.From, b.From); c != 0 {
			return c
		}
		if c := cmp.Compare(a.To, b.To); c != 0 {
			return c
		}
		return cmp.Compare(a.Direction, b.Direction)
	})

	// 2b. Fleet-scoped ingress grants (external source -> group). Identical
	// declarations across manifests dedupe; conflicting/semantically distinct
	// rules are all retained.
	ingressIndex := make(map[string]IngressRule)
	for _, conf := range configs {
		if conf.NetworkPolicy == nil {
			continue
		}
		file := conf.ConfigFile
		if file == "" {
			file = conf.ConfigBaseDir
		}
		rules, err := config.NormalizeIngressAllow(conf.NetworkPolicy.IngressAllow)
		if err != nil {
			if file != "" {
				return nil, fmt.Errorf("manifest %q: %w", file, err)
			}
			return nil, err
		}
		for _, a := range rules {
			key := a.To + "\x00" + a.Source + "\x00" + a.Protocol + "\x00" + strings.Join(a.Ports, ",")
			if _, ok := ingressIndex[key]; ok {
				continue
			}
			ingressIndex[key] = IngressRule{To: a.To, Source: a.Source, Protocol: a.Protocol, Ports: a.Ports, File: file}
		}
	}
	f.IngressAllow = make([]IngressRule, 0, len(ingressIndex))
	for _, r := range ingressIndex {
		f.IngressAllow = append(f.IngressAllow, r)
	}
	slices.SortFunc(f.IngressAllow, func(a, b IngressRule) int {
		if c := cmp.Compare(a.To, b.To); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Source, b.Source); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Protocol, b.Protocol); c != 0 {
			return c
		}
		return cmp.Compare(strings.Join(a.Ports, ","), strings.Join(b.Ports, ","))
	})

	// 2c. Fleet-scoped egress grants (group -> external destination, issue #75).
	egressIndex := make(map[string]EgressRule)
	for _, conf := range configs {
		if conf.NetworkPolicy == nil {
			continue
		}
		file := conf.ConfigFile
		if file == "" {
			file = conf.ConfigBaseDir
		}
		rules, err := config.NormalizeEgressAllow(conf.NetworkPolicy.EgressAllow)
		if err != nil {
			if file != "" {
				return nil, fmt.Errorf("manifest %q: %w", file, err)
			}
			return nil, err
		}
		for _, a := range rules {
			key := a.From + "\x00" + a.Destination + "\x00" + a.Protocol + "\x00" + strings.Join(a.Ports, ",")
			if _, ok := egressIndex[key]; ok {
				continue
			}
			egressIndex[key] = EgressRule{From: a.From, Destination: a.Destination, Protocol: a.Protocol, Ports: a.Ports, File: file}
		}
	}
	f.EgressAllow = make([]EgressRule, 0, len(egressIndex))
	for _, r := range egressIndex {
		f.EgressAllow = append(f.EgressAllow, r)
	}
	slices.SortFunc(f.EgressAllow, func(a, b EgressRule) int {
		if c := cmp.Compare(a.From, b.From); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Destination, b.Destination); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Protocol, b.Protocol); c != 0 {
			return c
		}
		return cmp.Compare(strings.Join(a.Ports, ","), strings.Join(b.Ports, ","))
	})

	// 3. Policy group resolution (exit 3 on unknown group).
	for _, r := range f.Allow {
		if len(f.ByGroup[r.From]) == 0 {
			return nil, fmt.Errorf("network_policy: group %q has no vswitches assigned", r.From)
		}
		if len(f.ByGroup[r.To]) == 0 {
			return nil, fmt.Errorf("network_policy: group %q has no vswitches assigned", r.To)
		}
		if r.From == r.To {
			f.Warnings = append(f.Warnings, fmt.Sprintf("network_policy: rule %q -> %q is a no-op (intra-group is already allowed)", r.From, r.To))
		}
	}
	for _, r := range f.IngressAllow {
		targets := f.ByGroup[r.To]
		if len(targets) == 0 {
			return nil, fmt.Errorf("network_policy.ingress_allow: group %q has no vswitches assigned%s", r.To, ingressRuleOrigin(r))
		}
		sourceNet, err := ParseCIDR(r.Source)
		if err != nil {
			return nil, fmt.Errorf("network_policy.ingress_allow: invalid source %q%s: %w", r.Source, ingressRuleOrigin(r), err)
		}
		ones, _ := sourceNet.Mask.Size()
		if ones == 0 {
			f.Warnings = append(f.Warnings, fmt.Sprintf(
				"network_policy.ingress_allow: wildcard source %s admits every IPv4 client to group %q; "+
					"scope it to specific client CIDRs%s",
				r.Source,
				r.To,
				ingressRuleOrigin(r),
			))
			continue
		}
		for _, vs := range targets {
			if vs.Subnet == nil {
				continue
			}
			if overlaps(sourceNet, vs.Subnet) {
				return nil, fmt.Errorf(
					"network_policy.ingress_allow: source %s overlaps vswitch %q subnet %s of target group %q "+
						"(intra-switch traffic is unfiltered on bridges; use a group-to-group allow)%s",
					r.Source,
					vs.Name,
					vs.Subnet.String(),
					r.To,
					ingressRuleOrigin(r),
				)
			}
		}
		// A source that overlaps another managed vswitch subnet is not an
		// external client; group-to-group policy should model it. Warn rather
		// than reject so broad pairs (e.g. /8 vswitch subnets) stay usable.
		for _, other := range f.VSwitches {
			if other.Status == "absent" || other.Subnet == nil || !overlaps(sourceNet, other.Subnet) {
				continue
			}
			isTarget := false
			for _, target := range targets {
				if target.Name == other.Name {
					isTarget = true
					break
				}
			}
			if isTarget {
				continue // already rejected above
			}
			peerHint := "use a group-to-group allow for managed peers"
			if other.Group == "" {
				peerHint = "the vswitch is ungrouped; group it and use a group-to-group allow"
			}
			f.Warnings = append(f.Warnings, fmt.Sprintf(
				"network_policy.ingress_allow: source %s overlaps managed vswitch %q subnet %s; "+
					"%s (ingress_allow is intended for external clients)%s",
				r.Source,
				other.Name,
				other.Subnet.String(),
				peerHint,
				ingressRuleOrigin(r),
			))
			break
		}
	}

	// 3c. Egress-grant validation (issue #75): group must exist, destination
	// must be a real external network (never a managed vswitch subnet), and a
	// rule aimed at an internet: true group is reported as ineffective.
	for _, r := range f.EgressAllow {
		targets := f.ByGroup[r.From]
		if len(targets) == 0 {
			return nil, fmt.Errorf("network_policy.egress_allow: group %q has no vswitches assigned%s", r.From, egressRuleOrigin(r))
		}
		destNet, err := ParseCIDR(r.Destination)
		if err != nil {
			return nil, fmt.Errorf("network_policy.egress_allow: invalid destination %q%s: %w", r.Destination, egressRuleOrigin(r), err)
		}
		for _, vs := range f.VSwitches {
			if vs.Status == "absent" || vs.Subnet == nil {
				continue
			}
			if overlaps(destNet, vs.Subnet) {
				return nil, fmt.Errorf(
					"network_policy.egress_allow: destination %s overlaps managed vswitch %q subnet %s; "+
						"use a group-to-group allow for managed peers%s",
					r.Destination, vs.Name, vs.Subnet.String(), egressRuleOrigin(r))
			}
		}
		if cidrExistsWithin("169.254.0.0/16", r.Destination) {
			f.Warnings = append(f.Warnings, fmt.Sprintf(
				"network_policy.egress_allow: destination %s admits the link-local/cloud-metadata range "+
					"(e.g. 169.254.169.254); confirm this is intentional%s",
				r.Destination, egressRuleOrigin(r)))
		}
		allInternet := true
		for _, vs := range targets {
			if !vs.EffectiveInternet() {
				allInternet = false
				break
			}
		}
		if allInternet {
			f.Warnings = append(f.Warnings, fmt.Sprintf(
				"network_policy.egress_allow: group %q has internet: true, so unrestricted egress is already allowed; "+
					"the rule for %s is redundant for external destinations and cannot override the internal-set "+
					"reject rules for internal destinations (use egress_allow on internet: false groups, and a "+
					"group-to-group allow for managed peers)%s",
				r.From, r.Destination, egressRuleOrigin(r)))
		}
	}

	// 4. Operator internal_cidrs + managed subnets + defaults -> canonical set.
	internalSet := slices.Clone(defaultInternalCIDRs)
	internalSet = append(internalSet, f.managedSubnets()...)
	for _, conf := range configs {
		if conf.NetworkPolicy != nil {
			internalSet = append(internalSet, conf.NetworkPolicy.InternalCIDRs...)
		}
	}
	canonical, err := CanonicalizeCIDRs(internalSet)
	if err != nil {
		return nil, err
	}
	f.InternalCIDRs = canonical

	// 5. Cross-field validation/warnings.
	for _, vs := range f.VSwitches {
		if err := vs.ValidateHostAccess(); err != nil {
			return nil, err
		}
		if vs.Group != "" && !boolVal(vs.NAT) && boolVal(vs.Internet) {
			f.Warnings = append(f.Warnings, fmt.Sprintf("vswitch %q: nat: false with internet: true emits a wildcard egress with no source NAT (RFC1918 sources dropped upstream)", vs.Name))
		}
	}

	// 5b. Egress grants aimed inside the internal set are usually a modelling
	// mistake: prefer a group-to-group allow (warn; internet: false permits the
	// destination explicitly, internet: true would be outranked by the internal
	// reject rules).
	for _, r := range f.EgressAllow {
		if cidrCoveredBySlice(f.InternalCIDRs, r.Destination) {
			f.Warnings = append(f.Warnings, fmt.Sprintf(
				"network_policy.egress_allow: destination %s is inside the internal CIDR set; "+
					"prefer a group-to-group allow when the destination is a managed network%s",
				r.Destination, egressRuleOrigin(r)))
		}
	}

	return f, nil
}

// cidrExistsWithin reports whether cidr overlaps the given containing CIDR.
func cidrExistsWithin(super, cidr string) bool {
	outer, err := ParseCIDR(super)
	if err != nil {
		return false
	}
	inner, err := ParseCIDR(cidr)
	if err != nil {
		return false
	}
	return overlaps(outer, inner)
}

// egressRuleOrigin renders manifest attribution for egress diagnostics.
func egressRuleOrigin(r EgressRule) string {
	if r.File == "" {
		return ""
	}
	return fmt.Sprintf(" (declared in %q)", r.File)
}

// ingressRuleOrigin renders manifest attribution for ingress diagnostics.
func ingressRuleOrigin(r IngressRule) string {
	if r.File == "" {
		return ""
	}
	return fmt.Sprintf(" (declared in %q)", r.File)
}

func (f *Fleet) managedSubnets() []string {
	out := make([]string, 0, len(f.VSwitches))
	for _, vs := range f.VSwitches {
		if vs.Status != "absent" && vs.Subnet != nil {
			out = append(out, vs.Subnet.String())
		}
	}
	return out
}

// Groups returns the sorted set of group names with at least one vswitch.
func (f *Fleet) Groups() []string {
	out := make([]string, 0, len(f.ByGroup))
	for g := range f.ByGroup {
		out = append(out, g)
	}
	slices.Sort(out)
	return out
}
