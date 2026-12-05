package config

import (
	"fmt"
	"net"
	"regexp"
	"strings"
	"time"
)

// ----------------------------------------------------------------------------
// Fleet-scoped data-plane assertions (ROUTING-SPEC, issue #32).
//
// One coherent block instead of seven one-off checks: `plan` evaluates what is
// statically knowable from the manifest, and `apply` / `lxm verify` run the
// live probes. Failures are drift reports, never configuration generation.
// ----------------------------------------------------------------------------

// Assertion types.
const (
	AssertionReachability  = "reachability"
	AssertionPathMTU       = "path-mtu"
	AssertionBGPPeer       = "bgp-peer"
	AssertionBGPOriginate  = "bgp-originate"
	AssertionBGPRIBFail    = "bgp-rib-failure"
	AssertionPathDiversity = "path-diversity"
)

// Assertion severities.
const (
	AssertionSeverityError = "error"
	AssertionSeverityWarn  = "warn"
)

var assertionNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$`)

// AssertionConfig is one declared data-plane assertion.
type AssertionConfig struct {
	Name        string `yaml:"name" json:"name"`
	Type        string `yaml:"type,omitempty" json:"type,omitempty"`
	From        string `yaml:"from,omitempty" json:"from,omitempty"`
	To          string `yaml:"to,omitempty" json:"to,omitempty"`
	Protocol    string `yaml:"protocol,omitempty" json:"protocol,omitempty"`
	Port        int    `yaml:"port,omitempty" json:"port,omitempty"`
	MTU         int    `yaml:"mtu,omitempty" json:"mtu,omitempty"`
	Size        int    `yaml:"size,omitempty" json:"size,omitempty"`
	Peer        string `yaml:"peer,omitempty" json:"peer,omitempty"`
	RemoteAS    int64  `yaml:"remote_as,omitempty" json:"remote_as,omitempty"`
	MinPrefixes int    `yaml:"min_prefixes,omitempty" json:"min_prefixes,omitempty"`
	Prefix      string `yaml:"prefix,omitempty" json:"prefix,omitempty"`
	MinPaths    int    `yaml:"min_paths,omitempty" json:"min_paths,omitempty"`
	Severity    string `yaml:"severity,omitempty" json:"severity,omitempty"`
	Timeout     string `yaml:"timeout,omitempty" json:"timeout,omitempty"`
}

// EffectiveSeverity returns the assertion severity (default "error").
func (a AssertionConfig) EffectiveSeverity() string {
	if a.Severity == "" {
		return AssertionSeverityError
	}
	return a.Severity
}

// EffectiveTimeout returns the probe timeout (default 10s).
func (a AssertionConfig) EffectiveTimeout() time.Duration {
	if a.Timeout == "" {
		return 10 * time.Second
	}
	if d, err := time.ParseDuration(a.Timeout); err == nil && d > 0 {
		return d
	}
	return 10 * time.Second
}

// EffectivePayload returns the ICMP payload size for a payload probe: the
// explicit size, else MTU minus the 28-byte IPv4/ICMP overhead.
func (a AssertionConfig) EffectivePayload() int {
	if a.Size > 0 {
		return a.Size
	}
	if a.MTU > 28 {
		return a.MTU - 28
	}
	return 0
}

// ValidateAssertion normalises and validates one assertion in place. The type
// may be omitted: it is inferred from the declared fields (ROUTING-SPEC §4).
func ValidateAssertion(a *AssertionConfig) error {
	if !assertionNameRe.MatchString(a.Name) {
		return fmt.Errorf("assertion name %q must match %s", a.Name, assertionNameRe.String())
	}
	where := fmt.Sprintf("assertion %q", a.Name)
	if a.Type == "" {
		a.Type = inferAssertionType(a)
	}
	switch a.Type {
	case "":
		return fmt.Errorf("%s: cannot infer the assertion type from its fields; set type: explicitly (reachability, path-mtu, bgp-peer, bgp-originate, bgp-rib-failure, path-diversity)", where)
	case AssertionReachability:
		if a.From == "" || a.To == "" {
			return fmt.Errorf("%s: reachability requires both a from: instance and a to: target", where)
		}
		if a.Protocol == "" {
			a.Protocol = "icmp"
		}
		if a.Protocol != "icmp" && a.Protocol != "tcp" {
			return fmt.Errorf("%s: protocol %q must be \"icmp\" or \"tcp\"", where, a.Protocol)
		}
		if a.Protocol == "tcp" && (a.Port < 1 || a.Port > 65535) {
			return fmt.Errorf("%s: tcp reachability requires port: (1–65535)", where)
		}
	case AssertionPathMTU:
		if a.From == "" || a.To == "" {
			return fmt.Errorf("%s: path-mtu requires both a from: instance and a to: target", where)
		}
		if a.MTU == 0 && a.Size == 0 {
			return fmt.Errorf("%s: path-mtu requires mtu: (declared Link MTU) or size: (payload bytes)", where)
		}
		if a.MTU != 0 && a.Size != 0 {
			return fmt.Errorf("%s: path-mtu accepts mtu: or size:, not both", where)
		}
		if a.MTU != 0 && (a.MTU < 68 || a.MTU > 65535) {
			return fmt.Errorf("%s: mtu %d out of range 68–65535", where, a.MTU)
		}
	case AssertionBGPPeer:
		if a.From == "" {
			a.From = a.To
		}
		if a.From == "" || a.Peer == "" {
			return fmt.Errorf("%s: bgp-peer requires from: (the instance) and peer: (the neighbour address)", where)
		}
		if net.ParseIP(a.Peer) == nil {
			return fmt.Errorf("%s: peer %q is not an IP address", where, a.Peer)
		}
		if a.MinPrefixes < 0 {
			return fmt.Errorf("%s: min_prefixes must be >= 0", where)
		}
	case AssertionBGPOriginate, AssertionBGPRIBFail:
		if a.From == "" {
			a.From = a.To
		}
		if a.From == "" || a.Prefix == "" {
			return fmt.Errorf("%s: %s requires a from: instance and a prefix: value", where, a.Type)
		}
		_, ipnet, err := net.ParseCIDR(a.Prefix)
		if err != nil {
			return fmt.Errorf("%s: prefix %q is not a CIDR: %w", where, a.Prefix, err)
		}
		a.Prefix = ipnet.String()
	case AssertionPathDiversity:
		if a.From == "" {
			a.From = a.To
		}
		if a.From == "" || a.Prefix == "" {
			return fmt.Errorf("%s: path-diversity requires a from: vantage instance and a prefix: value", where)
		}
		_, ipnet, err := net.ParseCIDR(a.Prefix)
		if err != nil {
			return fmt.Errorf("%s: prefix %q is not a CIDR: %w", where, a.Prefix, err)
		}
		a.Prefix = ipnet.String()
		if a.MinPaths <= 0 {
			a.MinPaths = 2
		}
		if a.MinPaths < 2 {
			return fmt.Errorf("%s: min_paths must be >= 2 for a meaningful diversity check", where)
		}
	default:
		return fmt.Errorf("%s: unknown type %q (expected reachability, path-mtu, bgp-peer, bgp-originate, bgp-rib-failure, path-diversity)", where, a.Type)
	}
	switch a.Severity {
	case "", AssertionSeverityError, AssertionSeverityWarn:
	default:
		return fmt.Errorf("%s: severity %q must be \"error\" or \"warn\"", where, a.Severity)
	}
	if a.Timeout != "" {
		d, err := time.ParseDuration(a.Timeout)
		if err != nil || d <= 0 {
			return fmt.Errorf("%s: timeout %q is not a positive duration (e.g. \"10s\")", where, a.Timeout)
		}
	}
	return nil
}

// inferAssertionType derives the check type from the fields present, mirroring
// the shape proposed in issue #32 (`peer`+`min_prefixes`, `prefix`+`min_paths`,
// `from`/`to` payload probes, …). Ambiguous shapes return "" so validation
// can ask for an explicit type.
func inferAssertionType(a *AssertionConfig) string {
	switch {
	case a.Peer != "":
		return AssertionBGPPeer
	case a.Prefix != "" && a.MinPaths > 0:
		return AssertionPathDiversity
	case a.Prefix != "":
		return AssertionBGPOriginate
	case a.From != "" && a.To != "" && (a.MTU > 0 || a.Size > 0):
		return AssertionPathMTU
	case a.From != "" && a.To != "":
		return AssertionReachability
	}
	return ""
}

// CollectAssertions unions the fleet-scoped assertions block across all loaded
// manifests. Identical declarations dedupe silently; a name declared twice with
// different specs is a config error (attributed to both files).
func CollectAssertions(configs []*Config) ([]AssertionConfig, error) {
	var out []AssertionConfig
	index := make(map[string]AssertionConfig)
	attrib := make(map[string]string)
	for _, conf := range configs {
		if conf == nil {
			continue
		}
		file := conf.ConfigFile
		if file == "" {
			file = conf.ConfigBaseDir
		}
		for i := range conf.Assertions {
			a := conf.Assertions[i]
			if err := ValidateAssertion(&a); err != nil {
				if file != "" {
					return nil, fmt.Errorf("manifest %q: %w", file, err)
				}
				return nil, err
			}
			if prev, ok := index[a.Name]; ok {
				if !assertionEqual(prev, a) {
					return nil, fmt.Errorf("assertion %q declared with conflicting specs in %q and %q", a.Name, attrib[a.Name], file)
				}
				continue
			}
			index[a.Name] = a
			attrib[a.Name] = file
			out = append(out, a)
		}
	}
	return out, nil
}

func assertionEqual(a, b AssertionConfig) bool {
	return a == b
}

// ResolveAssertionTarget resolves an assertion target that names an instance
// to that instance's declared first IPv4 address. Literal IPs pass through.
// A name that is neither an IP nor a declared instance (with an address) is an
// error, reported at plan time rather than silently skipped at apply time.
func ResolveAssertionTarget(target string, instances map[string]*Config) (string, error) {
	if net.ParseIP(target) != nil {
		return target, nil
	}
	conf, ok := instances[target]
	if !ok {
		return "", fmt.Errorf("target %q is neither an IP address nor a declared instance", target)
	}
	for _, n := range conf.Networks {
		if n.IPv4 != "" {
			return n.IPv4, nil
		}
	}
	return "", fmt.Errorf("instance %q has no declared IPv4 address to target", target)
}

// AssertionReferences returns the instance names an assertion refers to (from
// and/or to when they name instances rather than IP addresses).
func (a AssertionConfig) AssertionReferences() []string {
	var refs []string
	for _, field := range []string{a.From, a.To} {
		if field == "" || net.ParseIP(field) != nil || strings.Contains(field, "/") {
			continue
		}
		refs = append(refs, field)
	}
	return refs
}
