package config

import (
	"fmt"
	"net"
	"slices"
	"strings"
)

// ----------------------------------------------------------------------------
// Routing intent model (ROUTING-SPEC, issues #27–#32).
//
// `routing:` is a per-instance declaration of how that instance participates
// in a routing fabric. It is an *observation model*: lxm asserts invariants and
// reports drift, but never generates FRR configuration and never manages the
// routing daemon (see ISSUES-ASSESSMENT §E).
// ----------------------------------------------------------------------------

// RoutingConfig declares one instance's routing participation.
type RoutingConfig struct {
	Daemon   string `yaml:"daemon,omitempty" json:"daemon,omitempty"`
	Role     string `yaml:"role,omitempty" json:"role,omitempty"`
	LocalAS  int64  `yaml:"local_as,omitempty" json:"local_as,omitempty"`
	RouterID string `yaml:"router_id,omitempty" json:"router_id,omitempty"`
	// Address is this instance's own address as seen by its routing peers. It
	// is an assertion-model input only: lxm never configures it. Static
	// topology checks resolve a peer address against every instance's
	// Address, networks[].ipv4 and RouterID (in that order); declaring the
	// peer-visible address here lets a fabric whose BGP sessions use interface
	// addresses distinct from the declared RouterID be analysed.
	Address   string        `yaml:"address,omitempty" json:"address,omitempty"`
	Peers     []RoutingPeer `yaml:"peers,omitempty" json:"peers,omitempty"`
	Originate []string      `yaml:"originate,omitempty" json:"originate,omitempty"`
}

// RoutingPeer is one declared BGP session.
type RoutingPeer struct {
	Address     string `yaml:"address" json:"address"`
	RemoteAS    int64  `yaml:"remote_as" json:"remote_as"`
	Role        string `yaml:"role,omitempty" json:"role,omitempty"` // reflector | client | peer
	NextHopSelf bool   `yaml:"next_hop_self,omitempty" json:"next_hop_self,omitempty"`
}

// EffectiveDaemon returns the routing daemon (default "frr").
func (r *RoutingConfig) EffectiveDaemon() string {
	if r == nil || r.Daemon == "" {
		return "frr"
	}
	return r.Daemon
}

// EffectiveRole returns the routing role (default "speaker").
func (r *RoutingConfig) EffectiveRole() string {
	if r == nil || r.Role == "" {
		return "speaker"
	}
	return r.Role
}

// IsReflector reports whether the instance is declared as a route reflector.
func (r *RoutingConfig) IsReflector() bool {
	return r != nil && r.EffectiveRole() == "reflector"
}

// ValidateRouting validates and normalises one instance's routing: declaration
// in place. Defaults are materialised so downstream checks do not repeat them.
func ValidateRouting(instance string, r *RoutingConfig) error {
	if r == nil {
		return nil
	}
	where := fmt.Sprintf("instance %q routing", instance)
	if r.Daemon == "" {
		r.Daemon = "frr"
	}
	if r.Daemon != "frr" {
		return fmt.Errorf("%s: unsupported daemon %q (only \"frr\" is modelled)", where, r.Daemon)
	}
	if r.Role == "" {
		r.Role = "speaker"
	}
	if r.Role != "speaker" && r.Role != "reflector" {
		return fmt.Errorf("%s: role %q must be \"speaker\" or \"reflector\"", where, r.Role)
	}
	if r.RouterID != "" && net.ParseIP(r.RouterID) == nil {
		return fmt.Errorf("%s: router_id %q is not an IP address", where, r.RouterID)
	}
	if r.RouterID != "" && strings.Contains(r.RouterID, ":") {
		return fmt.Errorf("%s: router_id %q must be an IPv4 address", where, r.RouterID)
	}
	if r.Address != "" {
		ip := net.ParseIP(r.Address)
		if ip == nil || ip.To4() == nil {
			return fmt.Errorf("%s: address %q is not an IPv4 address (the peer-visible address, used only for topology checks)", where, r.Address)
		}
		r.Address = ip.To4().String()
	}
	hasFabric := len(r.Peers) > 0 || len(r.Originate) > 0
	if hasFabric && r.LocalAS == 0 {
		return fmt.Errorf("%s: local_as is required when peers or originate are declared", where)
	}
	if r.LocalAS < 0 || r.LocalAS > 4294967295 {
		return fmt.Errorf("%s: local_as %d out of range 1–4294967295", where, r.LocalAS)
	}
	seenPeers := make(map[string]bool)
	for i := range r.Peers {
		p := &r.Peers[i]
		if net.ParseIP(p.Address) == nil {
			return fmt.Errorf("%s: peer %d address %q is not an IP address", where, i, p.Address)
		}
		if seenPeers[p.Address] {
			return fmt.Errorf("%s: duplicate peer %q", where, p.Address)
		}
		seenPeers[p.Address] = true
		if p.RemoteAS <= 0 || p.RemoteAS > 4294967295 {
			return fmt.Errorf("%s: peer %q remote_as %d out of range 1–4294967295", where, p.Address, p.RemoteAS)
		}
		switch p.Role {
		case "", "reflector", "client", "peer":
		default:
			return fmt.Errorf("%s: peer %q role %q must be \"reflector\", \"client\" or \"peer\"", where, p.Address, p.Role)
		}
		if p.RemoteAS == r.LocalAS {
			// iBGP: a route reflector cluster needs every client dual-peered to
			// every reflector (BGP fabric finding B2) — recorded by the static
			// checks, not rejected here.
			continue
		}
	}
	seenPrefixes := make(map[string]bool)
	for i, raw := range r.Originate {
		_, ipnet, err := net.ParseCIDR(raw)
		if err != nil {
			return fmt.Errorf("%s: originate[%d] %q is not a CIDR: %w", where, i, raw, err)
		}
		canon := ipnet.String()
		if seenPrefixes[canon] {
			return fmt.Errorf("%s: duplicate originate prefix %q", where, canon)
		}
		seenPrefixes[canon] = true
		r.Originate[i] = canon
	}
	return nil
}

// RoutingDecl is one instance's routing declaration plus attribution.
type RoutingDecl struct {
	Instance string
	Config   *RoutingConfig
	File     string
	// Networks are the instance's declared NIC addresses, used by static
	// topology checks to place instances on segments.
	Networks []NetworkConfig
}

// CollectRouting returns every instance in the fleet that declares routing,
// keyed by instance name. Instances without routing intent are omitted.
func CollectRouting(configs []*Config) map[string]*RoutingDecl {
	out := make(map[string]*RoutingDecl)
	for _, conf := range configs {
		if conf == nil || conf.Routing == nil || conf.Status == "absent" {
			continue
		}
		file := conf.ConfigFile
		if file == "" {
			file = conf.ConfigBaseDir
		}
		out[conf.Name] = &RoutingDecl{
			Instance: conf.Name,
			Config:   conf.Routing,
			File:     file,
			Networks: slices.Clone(conf.Networks),
		}
	}
	return out
}

// CopyRouting deep-copies a routing declaration for safe inheritance merges.
func CopyRouting(r *RoutingConfig) *RoutingConfig {
	if r == nil {
		return nil
	}
	cp := &RoutingConfig{
		Daemon:    r.Daemon,
		Role:      r.Role,
		LocalAS:   r.LocalAS,
		RouterID:  r.RouterID,
		Address:   r.Address,
		Peers:     slices.Clone(r.Peers),
		Originate: slices.Clone(r.Originate),
	}
	return cp
}
