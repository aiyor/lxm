package network

import (
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/config"
)

// egressRule builds the expected compiled egress-allow rule for a bridge
// vswitch subnet.
func egressRule(source, destination, protocol, ports string) Rule {
	return Rule{Direction: "egress", Action: "allow", Source: source, Destination: destination, Protocol: protocol, DestinationPort: ports}
}

func TestCompile_EgressAllowOnInternetFalseBridge(t *testing.T) {
	conf := &config.Config{
		Schema: "lxm/config/v2",
		VSwitches: []config.VSwitchConfig{
			{Name: "isolated", IPv4: "10.250.0.1/24", Group: "workers", Internet: boolPtr(false)},
			{Name: "open", IPv4: "10.251.0.1/24", Group: "openers"},
		},
		NetworkPolicy: &config.NetworkPolicy{
			EgressAllow: []config.EgressAllowRule{
				{From: "workers", Destination: "192.0.2.10/32", Protocol: "tcp", Ports: []string{"443", "3128"}},
				{From: "workers", Destination: "198.51.100.0/24", Protocol: "udp"},
			},
		},
	}
	f := ingressFleet(t, conf)
	compiled := Compile(f)

	isolated := findCompiledACL(t, compiled, "lxm-isolated")
	wantTCP := egressRule("10.250.0.0/24", "192.0.2.10/32", "tcp", "443,3128")
	if !hasRule(isolated, wantTCP) {
		t.Fatalf("missing egress allow %+v in %+v", wantTCP, isolated.Rules)
	}
	wantUDP := egressRule("10.250.0.0/24", "198.51.100.0/24", "udp", "")
	if !hasRule(isolated, wantUDP) {
		t.Fatalf("missing egress allow %+v in %+v", wantUDP, isolated.Rules)
	}
	// The internet:true vswitch must not receive the rule (G8 rejects outrank
	// allows, and Union warns that the rule is ineffective there).
	open := findCompiledACL(t, compiled, "lxm-open")
	for _, r := range open.Rules {
		if r.Direction == "egress" && r.Action == "allow" && r.Destination == "192.0.2.10/32" {
			t.Fatalf("egress_allow must not compile into an internet: true vswitch ACL: %+v", open.Rules)
		}
	}
}

func TestUnion_EgressAllowValidation(t *testing.T) {
	base := func() *config.Config {
		return &config.Config{
			Schema: "lxm/config/v2",
			VSwitches: []config.VSwitchConfig{
				{Name: "br0", IPv4: "10.30.0.1/24", Group: "g1", Internet: boolPtr(false)},
				{Name: "br1", IPv4: "10.31.0.1/24", Group: "g2", Internet: boolPtr(false)},
			},
		}
	}
	tests := []struct {
		name string
		rule config.EgressAllowRule
		want string
	}{
		{"unknown group", config.EgressAllowRule{From: "nope", Destination: "192.0.2.1/32"}, "has no vswitches assigned"},
		{"managed subnet overlap", config.EgressAllowRule{From: "g1", Destination: "10.31.0.0/24"}, "overlaps managed vswitch"},
		{"wildcard rejected", config.EgressAllowRule{From: "g1", Destination: "0.0.0.0/0"}, "wildcard"},
		{"too-broad /1 rejected", config.EgressAllowRule{From: "g1", Destination: "0.0.0.0/1"}, "too broad"},
		{"too-broad /4 rejected", config.EgressAllowRule{From: "g1", Destination: "128.0.0.0/4"}, "too broad"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			conf := base()
			conf.NetworkPolicy = &config.NetworkPolicy{EgressAllow: []config.EgressAllowRule{tc.rule}}
			_, err := Union([]*config.Config{conf})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Union error = %v, want contains %q", err, tc.want)
			}
		})
	}
}

func TestUnion_EgressAllowWarnings(t *testing.T) {
	conf := &config.Config{
		Schema: "lxm/config/v2",
		VSwitches: []config.VSwitchConfig{
			{Name: "open", IPv4: "10.30.0.1/24", Group: "openers"}, // default internet: true
		},
		NetworkPolicy: &config.NetworkPolicy{
			EgressAllow: []config.EgressAllowRule{
				{From: "openers", Destination: "192.0.2.10/32"},
			},
		},
	}
	f, err := Union([]*config.Config{conf})
	if err != nil {
		t.Fatalf("Union: %v", err)
	}
	sawIneffective := false
	for _, w := range f.Warnings {
		if strings.Contains(w, "internet: true") && strings.Contains(w, "redundant") {
			sawIneffective = true
		}
	}
	if !sawIneffective {
		t.Fatalf("expected a redundancy warning for an internet:true group, got %v", f.Warnings)
	}

	// The cloud-metadata range must be rejected outright (issue #75 security
	// review): an isolation feature must not be able to re-open it.
	bad := &config.Config{
		Schema: "lxm/config/v2",
		VSwitches: []config.VSwitchConfig{
			{Name: "iso", IPv4: "10.31.0.1/24", Group: "iso", Internet: boolPtr(false)},
		},
		NetworkPolicy: &config.NetworkPolicy{
			EgressAllow: []config.EgressAllowRule{{From: "iso", Destination: "169.254.169.254/32"}},
		},
	}
	if _, err := Union([]*config.Config{bad}); err == nil || !strings.Contains(err.Error(), "cloud-metadata") {
		t.Fatalf("expected cloud-metadata destination to be rejected, got %v", err)
	}
}

func TestCompile_NoEgressGrantsWhenOmitted(t *testing.T) {
	conf := &config.Config{
		Schema:    "lxm/config/v2",
		VSwitches: []config.VSwitchConfig{{Name: "br0", IPv4: "10.30.0.1/24", Group: "g1", Internet: boolPtr(false)}},
	}
	f := ingressFleet(t, conf)
	acl := findCompiledACL(t, Compile(f), "lxm-br0")
	for _, r := range acl.Rules {
		if r.Direction == "egress" && r.Action == "allow" {
			t.Fatalf("no egress allow rules expected when egress_allow is omitted, got %+v", acl.Rules)
		}
	}
}

func TestCompile_EgressAllowOnOVN(t *testing.T) {
	conf := &config.Config{
		Schema: "lxm/config/v2",
		VSwitches: []config.VSwitchConfig{
			{Name: "ovnbr0", Type: "ovn", Parent: "lxdbr0", IPv4: "10.40.0.1/24", Group: "g1", Internet: boolPtr(false)},
		},
		NetworkPolicy: &config.NetworkPolicy{
			EgressAllow: []config.EgressAllowRule{{From: "g1", Destination: "192.0.2.0/24", Protocol: "tcp", Ports: []string{"443"}}},
		},
	}
	f := ingressFleet(t, conf)
	acl := findCompiledACL(t, Compile(f), "lxm-ovnbr0")
	want := egressRule("10.40.0.0/24", "192.0.2.0/24", "tcp", "443")
	if !hasRule(acl, want) {
		t.Fatalf("missing OVN egress allow %+v in %+v", want, acl.Rules)
	}
}
