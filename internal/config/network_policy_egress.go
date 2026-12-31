package config

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"
)

// normalizeEgressAllow canonicalizes and validates network_policy.egress_allow
// in place (issue #75).
func normalizeEgressAllow(p *NetworkPolicy) error {
	rules, err := NormalizeEgressAllow(p.EgressAllow)
	if err != nil {
		return err
	}
	p.EgressAllow = rules
	return nil
}

// NormalizeEgressAllow returns a canonical copy of the supplied egress rules.
// Mirrors NormalizeIngressAllow: canonical IPv4 masked CIDR, materialized
// protocol, sorted/deduplicated port tokens, duplicate rules rejected.
func NormalizeEgressAllow(rules []EgressAllowRule) ([]EgressAllowRule, error) {
	out := make([]EgressAllowRule, len(rules))
	seen := make(map[string]bool, len(rules))
	for i, rule := range rules {
		rule.From = strings.TrimSpace(rule.From)
		if rule.From == "" {
			return nil, fmt.Errorf("network_policy.egress_allow[%d]: from is required", i)
		}

		destination, err := normalizeEgressDestination(rule.Destination)
		if err != nil {
			return nil, fmt.Errorf("network_policy.egress_allow[%d]: %w", i, err)
		}
		rule.Destination = destination

		protocol := strings.ToLower(strings.TrimSpace(rule.Protocol))
		if protocol == "" {
			protocol = "tcp"
		}
		if protocol != "tcp" && protocol != "udp" {
			return nil, fmt.Errorf("network_policy.egress_allow[%d]: protocol must be tcp or udp, got %q", i, rule.Protocol)
		}
		rule.Protocol = protocol

		ports, err := normalizeACLPorts(rule.Ports)
		if err != nil {
			return nil, fmt.Errorf("network_policy.egress_allow[%d]: %w", i, err)
		}
		rule.Ports = ports

		key := rule.From + "\x00" + rule.Destination + "\x00" + rule.Protocol + "\x00" + strings.Join(rule.Ports, ",")
		if seen[key] {
			return nil, fmt.Errorf("network_policy.egress_allow[%d]: duplicate rule for group %q to %s (%s, ports %q)",
				i, rule.From, rule.Destination, rule.Protocol, strings.Join(rule.Ports, ","))
		}
		seen[key] = true
		out[i] = rule
	}
	// Deterministic order independent of declaration order across manifests.
	slices.SortFunc(out, func(a, b EgressAllowRule) int {
		if c := cmpString(a.From, b.From); c != 0 {
			return c
		}
		if c := cmpString(a.Destination, b.Destination); c != 0 {
			return c
		}
		if c := cmpString(a.Protocol, b.Protocol); c != 0 {
			return c
		}
		return cmpString(strings.Join(a.Ports, ","), strings.Join(b.Ports, ","))
	})
	return out, nil
}

// normalizeEgressDestination accepts only an explicit IPv4 CIDR and rejects
// wildcards. Scoped egress must name real destinations: 0.0.0.0/0 (and the
// equivalent /1 or /2 decomposition tricks) would silently re-open the whole
// internet, which is what internet: true already expresses.
func normalizeEgressDestination(raw string) (string, error) {
	destination := strings.TrimSpace(raw)
	if destination == "" {
		return "", fmt.Errorf("destination is required")
	}

	prefix, err := netip.ParsePrefix(destination)
	if err != nil {
		if addr, addrErr := netip.ParseAddr(destination); addrErr == nil {
			if addr.Is4() {
				return "", fmt.Errorf("destination %q must be a CIDR prefix, not a bare address (use %s/32)", raw, addr)
			}
			return "", fmt.Errorf("destination %q: only IPv4 destinations are supported in v1", raw)
		}
		return "", fmt.Errorf("destination %q is not a valid CIDR: %w", raw, err)
	}

	addr := prefix.Addr()
	if addr.Is4In6() {
		return "", fmt.Errorf("destination %q: 4-in-6 destination addresses are not supported", raw)
	}
	if !addr.Is4() {
		return "", fmt.Errorf("destination %q: only IPv4 destinations are supported in v1", raw)
	}
	ones := prefix.Bits()
	if ones == 0 {
		return "", fmt.Errorf("destination %q is a wildcard; use a specific external CIDR (or internet: true for unrestricted egress)", raw)
	}
	if ones < 8 {
		return "", fmt.Errorf("destination %q is too broad for scoped egress (prefix length %d < 8); declare specific external CIDRs (or internet: true for unrestricted egress)", raw, ones)
	}
	// The link-local range hosts cloud metadata endpoints (169.254.169.254)
	// and other host-local services. An isolation feature must not be able to
	// re-open it: reject any destination that overlaps it.
	linkLocal := netip.MustParsePrefix("169.254.0.0/16")
	if prefix.Masked().Overlaps(linkLocal) {
		return "", fmt.Errorf("destination %q overlaps the link-local/cloud-metadata range (169.254.0.0/16); egress_allow must not re-open metadata endpoints — declare a specific routable service CIDR instead", raw)
	}
	return prefix.Masked().String(), nil
}

// cmpString is a tiny string comparison helper kept local so this file's
// imports stay minimal.
func cmpString(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}
