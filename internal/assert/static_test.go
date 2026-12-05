package assert

import (
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/plan"
)

// ----------------------------------------------------------------------------
// Test fixtures: manifests are built as *config.Config values directly, so each
// rule is tested against exactly the topology it reasons about.
// ----------------------------------------------------------------------------

func testConfig(name string, opts ...func(*config.Config)) *config.Config {
	conf := &config.Config{Name: name}
	for _, opt := range opts {
		opt(conf)
	}
	return conf
}

func withNIC(ipv4, parent string) func(*config.Config) {
	return func(c *config.Config) {
		c.Networks = append(c.Networks, config.NetworkConfig{Name: "eth0", IPv4: ipv4, Parent: parent})
	}
}

func withRouting(r *config.RoutingConfig) func(*config.Config) {
	return func(c *config.Config) { c.Routing = r }
}

func withVSwitches(vs ...config.VSwitchConfig) func(*config.Config) {
	return func(c *config.Config) { c.VSwitches = append(c.VSwitches, vs...) }
}

func withAssertions(a ...config.AssertionConfig) func(*config.Config) {
	return func(c *config.Config) { c.Assertions = append(c.Assertions, a...) }
}

func peer(address string, remoteAS int64, role string, nextHopSelf bool) config.RoutingPeer {
	return config.RoutingPeer{Address: address, RemoteAS: remoteAS, Role: role, NextHopSelf: nextHopSelf}
}

func routing(role string, localAS int64, originate []string, peers ...config.RoutingPeer) *config.RoutingConfig {
	return &config.RoutingConfig{Daemon: "frr", Role: role, LocalAS: localAS, Peers: peers, Originate: originate}
}

// findCheck returns the first check with the given name, or nil.
func findCheck(checks []plan.CheckResult, name string) *plan.CheckResult {
	for i := range checks {
		if checks[i].Name == name {
			return &checks[i]
		}
	}
	return nil
}

func requireWarning(t *testing.T, checks []plan.CheckResult, name, wantSubstring string) {
	t.Helper()
	check := findCheck(checks, name)
	if check == nil {
		t.Fatalf("expected a %q warning, got checks: %+v", name, checks)
	}
	if check.Status != plan.CheckWarn {
		t.Errorf("%s status = %q, want %q", name, check.Status, plan.CheckWarn)
	}
	if check.Static != true {
		t.Errorf("%s Static = false, want true", name)
	}
	if !strings.Contains(check.Message, wantSubstring) {
		t.Errorf("%s message = %q, want substring %q", name, check.Message, wantSubstring)
	}
}

func requireNoWarning(t *testing.T, checks []plan.CheckResult, name string) {
	t.Helper()
	if check := findCheck(checks, name); check != nil {
		t.Errorf("unexpected %q warning: %s", name, check.Message)
	}
}

// ----------------------------------------------------------------------------
// R1 — single route reflector SPOF
// ----------------------------------------------------------------------------

func TestStaticChecksSingleReflector(t *testing.T) {
	// One reflector and two clients: exactly the SPOF the check exists for.
	spof := []*config.Config{
		testConfig("rr-01", withNIC("10.0.0.2", "transit"), withRouting(routing("reflector", 65000, nil,
			peer("10.0.0.3", 65000, "client", true),
			peer("10.0.0.4", 65000, "client", true)))),
		testConfig("speaker-01", withNIC("10.0.0.3", "transit"), withRouting(routing("speaker", 65000, nil,
			peer("10.0.0.2", 65000, "reflector", false)))),
		testConfig("speaker-02", withNIC("10.0.0.4", "transit"), withRouting(routing("speaker", 65000, nil,
			peer("10.0.0.2", 65000, "reflector", false)))),
	}
	checks := StaticChecks(spof)
	requireWarning(t, checks, "routing/single-reflector", "single route reflector rr-01 is a control-plane SPOF for 2 client(s)")

	// Two routing instances is below the 3-node fabric threshold.
	small := spof[:2]
	requireNoWarning(t, StaticChecks(small), "routing/single-reflector")

	// A full mesh of two reflectors is redundant; no client depends on one.
	redundant := []*config.Config{
		testConfig("rr-01", withNIC("10.0.0.2", "transit"), withRouting(routing("reflector", 65000, nil,
			peer("10.0.0.3", 65000, "client", true)))),
		testConfig("rr-02", withNIC("10.0.0.5", "transit"), withRouting(routing("reflector", 65000, nil,
			peer("10.0.0.3", 65000, "client", true)))),
		testConfig("speaker-01", withNIC("10.0.0.3", "transit"), withRouting(routing("speaker", 65000, nil,
			peer("10.0.0.2", 65000, "reflector", false),
			peer("10.0.0.5", 65000, "reflector", false)))),
	}
	requireNoWarning(t, StaticChecks(redundant), "routing/single-reflector")
}

func TestStaticChecksReflectorRoleAnnotation(t *testing.T) {
	// The far side is treated as a reflector because the client annotates the
	// peer entry role: reflector, even if its own decl only says speaker.
	configs := []*config.Config{
		testConfig("rr-01", withNIC("10.0.0.2", "transit"), withRouting(routing("speaker", 65000, nil))),
		testConfig("speaker-01", withNIC("10.0.0.3", "transit"), withRouting(routing("speaker", 65000, nil,
			peer("10.0.0.2", 65000, "reflector", false)))),
		testConfig("speaker-02", withNIC("10.0.0.4", "transit"), withRouting(routing("speaker", 65000, nil,
			peer("10.0.0.2", 65000, "reflector", false)))),
	}
	requireWarning(t, StaticChecks(configs), "routing/single-reflector", "single route reflector rr-01")
}

// ----------------------------------------------------------------------------
// R2 — partial reflector redundancy
// ----------------------------------------------------------------------------

func TestStaticChecksReflectorRedundancy(t *testing.T) {
	configs := []*config.Config{
		testConfig("rr-01", withNIC("10.0.0.2", "transit"), withRouting(routing("reflector", 65000, nil))),
		testConfig("rr-02", withNIC("10.0.0.5", "transit"), withRouting(routing("reflector", 65000, nil))),
		// Partial: misses rr-02.
		testConfig("speaker-01", withNIC("10.0.0.3", "transit"), withRouting(routing("speaker", 65000, nil,
			peer("10.0.0.2", 65000, "reflector", false)))),
		// Complete: peers with every reflector.
		testConfig("speaker-02", withNIC("10.0.0.4", "transit"), withRouting(routing("speaker", 65000, nil,
			peer("10.0.0.2", 65000, "reflector", false),
			peer("10.0.0.5", 65000, "reflector", false)))),
	}
	checks := StaticChecks(configs)
	requireWarning(t, checks, "routing/reflector-redundancy", "client speaker-01 peers with 1 of 2 reflectors (rr-02 missing)")

	// Only one client warning: speaker-02 peers with every reflector.
	var redundancy []plan.CheckResult
	for _, c := range checks {
		if c.Name == "routing/reflector-redundancy" {
			redundancy = append(redundancy, c)
		}
	}
	if len(redundancy) != 1 {
		t.Fatalf("got %d redundancy warnings, want 1: %+v", len(redundancy), redundancy)
	}
}

// ----------------------------------------------------------------------------
// R3 — originated-prefix overlap
// ----------------------------------------------------------------------------

func TestStaticChecksPrefixOverlap(t *testing.T) {
	tests := []struct {
		name      string
		a, b      []string
		wantWarn  bool
		wantMatch string
	}{
		{
			name:      "nested IPv4",
			a:         []string{"10.0.0.0/16"},
			b:         []string{"10.0.0.0/24"},
			wantWarn:  true,
			wantMatch: "10.0.0.0/24 ⊂ 10.0.0.0/16",
		},
		{
			name:      "equal prefixes",
			a:         []string{"10.255.0.0/24"},
			b:         []string{"10.255.0.0/24"},
			wantWarn:  true,
			wantMatch: "10.255.0.0/24 ≈ 10.255.0.0/24",
		},
		{
			name:      "nested IPv6",
			a:         []string{"2001:db8::/32"},
			b:         []string{"2001:db8:1::/48"},
			wantWarn:  true,
			wantMatch: "⊂",
		},
		{
			name:     "disjoint",
			a:        []string{"10.0.0.0/24"},
			b:        []string{"10.0.1.0/24"},
			wantWarn: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			configs := []*config.Config{
				testConfig("origin-a", withRouting(routing("speaker", 65000, tc.a))),
				testConfig("origin-b", withRouting(routing("speaker", 65001, tc.b))),
			}
			checks := StaticChecks(configs)
			if tc.wantWarn {
				requireWarning(t, checks, "routing/prefix-overlap", "instances origin-a and origin-b originate overlapping prefixes")
				requireWarning(t, checks, "routing/prefix-overlap", tc.wantMatch)
			} else {
				requireNoWarning(t, checks, "routing/prefix-overlap")
			}
		})
	}
}

// ----------------------------------------------------------------------------
// R4 — degenerate policy-test topology
// ----------------------------------------------------------------------------

func TestStaticChecksDegenerateTopology(t *testing.T) {
	configs := []*config.Config{
		testConfig("vantage", withNIC("10.0.0.2", "transit"), withRouting(routing("speaker", 65000,
			[]string{"10.0.0.0/24"}, peer("10.0.0.3", 65000, "peer", false)))),
		testConfig("peer", withNIC("10.0.0.3", "transit"), withRouting(routing("speaker", 65000,
			[]string{"10.0.0.128/25"}))),
	}
	checks := StaticChecks(configs)
	requireWarning(t, checks, "routing/degenerate-topology", "instance vantage both originates 10.0.0.0/24 and peers with peer which originates overlapping 10.0.0.128/25")

	// A disjoint origin cannot be hidden by the peer's best path.
	disjoint := []*config.Config{
		testConfig("vantage", withNIC("10.0.0.2", "transit"), withRouting(routing("speaker", 65000,
			[]string{"10.0.0.0/24"}, peer("10.0.0.3", 65000, "peer", false)))),
		testConfig("peer", withNIC("10.0.0.3", "transit"), withRouting(routing("speaker", 65000,
			[]string{"10.9.0.0/24"}))),
	}
	requireNoWarning(t, StaticChecks(disjoint), "routing/degenerate-topology")
}

// ----------------------------------------------------------------------------
// R5 — next-hop topology
// ----------------------------------------------------------------------------

func TestStaticChecksNextHop(t *testing.T) {
	crossSegment := []*config.Config{
		testConfig("rr-01", withNIC("10.0.0.2", "transit"), withRouting(routing("reflector", 65000, nil,
			peer("10.1.0.3", 65000, "client", false)))),
		testConfig("speaker-01", withNIC("10.1.0.3", "compute"), withRouting(routing("speaker", 65000, nil,
			peer("10.0.0.2", 65000, "reflector", false)))),
	}
	checks := StaticChecks(crossSegment)
	requireWarning(t, checks, "topology/next-hop", "reflector rr-01 and client speaker-01 are on different segments (transit vs compute)")

	// next_hop_self on the RR-client session makes the next hop reachable.
	withNextHopSelf := []*config.Config{
		testConfig("rr-01", withNIC("10.0.0.2", "transit"), withRouting(routing("reflector", 65000, nil,
			peer("10.1.0.3", 65000, "client", true)))),
		testConfig("speaker-01", withNIC("10.1.0.3", "compute"), withRouting(routing("speaker", 65000, nil,
			peer("10.0.0.2", 65000, "reflector", false)))),
	}
	requireNoWarning(t, StaticChecks(withNextHopSelf), "topology/next-hop")

	// Same segment: the origin next-hop is directly reachable.
	sameSegment := []*config.Config{
		testConfig("rr-01", withNIC("10.0.0.2", "transit"), withRouting(routing("reflector", 65000, nil,
			peer("10.0.0.3", 65000, "client", false)))),
		testConfig("speaker-01", withNIC("10.0.0.3", "transit"), withRouting(routing("speaker", 65000, nil,
			peer("10.0.0.2", 65000, "reflector", false)))),
	}
	requireNoWarning(t, StaticChecks(sameSegment), "topology/next-hop")
}

// ----------------------------------------------------------------------------
// R6 — mixed-MTU paths
// ----------------------------------------------------------------------------

func TestStaticChecksMixedMTU(t *testing.T) {
	mtuConfigs := []*config.Config{
		testConfig("multi-homed",
			withVSwitches(
				config.VSwitchConfig{Name: "fast", IPv4: "10.10.0.1/24", MTU: 9000},
				config.VSwitchConfig{Name: "slow", IPv4: "10.11.0.1/24", MTU: 1500},
			),
			func(c *config.Config) {
				c.Networks = []config.NetworkConfig{
					{Name: "eth0", IPv4: "10.10.0.2", Parent: "fast"},
					{Name: "eth1", IPv4: "10.11.0.2", Parent: "slow"},
				}
			}),
	}
	checks := StaticChecks(mtuConfigs)
	requireWarning(t, checks, "mtu/mixed-path", "instance multi-homed spans vswitches fast (mtu 9000) and slow (mtu 1500); cross-segment traffic caps at 1500")

	// Routing peers on declared vswitches with different MTUs.
	peerMTU := []*config.Config{
		testConfig("rr-01",
			withNIC("10.10.0.2", "fast"),
			withVSwitches(config.VSwitchConfig{Name: "fast", IPv4: "10.10.0.1/24", MTU: 9000}),
			withRouting(routing("reflector", 65000, nil, peer("10.11.0.3", 65000, "client", true)))),
		testConfig("speaker-01",
			withNIC("10.11.0.3", "slow"),
			withVSwitches(config.VSwitchConfig{Name: "slow", IPv4: "10.11.0.1/24", MTU: 1500}),
			withRouting(routing("speaker", 65000, nil, peer("10.10.0.2", 65000, "reflector", false)))),
	}
	requireWarning(t, StaticChecks(peerMTU), "mtu/mixed-path", "routing peers rr-01 (vswitch fast, mtu 9000) and speaker-01 (vswitch slow, mtu 1500)")

	// Same declared MTU: no finding.
	sameMTU := []*config.Config{
		testConfig("rr-01",
			withNIC("10.0.0.2", "transit"),
			withVSwitches(
				config.VSwitchConfig{Name: "transit", IPv4: "10.0.0.1/24"},
				config.VSwitchConfig{Name: "compute", IPv4: "10.1.0.1/24"},
			),
			withRouting(routing("reflector", 65000, nil, peer("10.1.0.3", 65000, "client", true)))),
		testConfig("speaker-01",
			withNIC("10.1.0.3", "compute"),
			withRouting(routing("speaker", 65000, nil, peer("10.0.0.2", 65000, "reflector", false)))),
	}
	requireNoWarning(t, StaticChecks(sameMTU), "mtu/mixed-path")
}

// ----------------------------------------------------------------------------
// R7 — assertion sanity statics
// ----------------------------------------------------------------------------

func TestStaticChecksAssertionStatics(t *testing.T) {
	configs := []*config.Config{
		testConfig("rr-01",
			withNIC("10.80.0.2", "transit"),
			withVSwitches(config.VSwitchConfig{Name: "transit", IPv4: "10.80.0.1/24", MTU: 1500}),
			withRouting(routing("reflector", 65000, []string{"10.255.0.1/32"}))),
		testConfig("speaker-01",
			withNIC("10.81.0.3", "compute"),
			withVSwitches(config.VSwitchConfig{Name: "compute", IPv4: "10.81.0.1/24", MTU: 1500})),
		testConfig("speaker-02", withNIC("10.81.0.4", "compute")),
	}
	base := config.Config{
		Assertions: []config.AssertionConfig{
			// Unknown instance reference.
			{Name: "bad-ref", Type: config.AssertionReachability, From: "ghost", To: "speaker-01"},
			// Declared MTU above the smallest segment MTU on the path.
			{Name: "too-big-mtu", Type: config.AssertionPathMTU, From: "rr-01", To: "speaker-01", MTU: 9000},
			// bgp-peer on an instance with no routing declaration.
			{Name: "no-routing", Type: config.AssertionBGPPeer, From: "speaker-01", Peer: "10.80.0.2"},
			// Healthy: resolves, MTU fits, instance declares routing.
			{Name: "healthy-mtu", Type: config.AssertionPathMTU, From: "rr-01", To: "speaker-01", MTU: 1400},
			{Name: "healthy-peer", Type: config.AssertionBGPPeer, From: "rr-01", Peer: "10.80.0.2"},
		},
	}
	configs = append(configs, &base)

	checks := StaticChecks(configs)
	requireWarning(t, checks, "assertion/bad-ref", "assertion bad-ref: from/to ghost is not a declared instance")
	requireWarning(t, checks, "assertion/too-big-mtu", "declared path MTU 9000 exceeds the minimum declared segment MTU 1500")
	requireWarning(t, checks, "assertion/no-routing", "instance speaker-01 has no routing: declaration (daemon state is unknown)")
	requireNoWarning(t, checks, "assertion/healthy-mtu")
	requireNoWarning(t, checks, "assertion/healthy-peer")
}

func TestStaticChecksInvalidAssertionIsWarning(t *testing.T) {
	// A conflicting duplicate assertion makes CollectAssertions fail; static
	// checks must stay total and report it as a warning.
	configs := []*config.Config{
		testConfig("a", withAssertions(config.AssertionConfig{Name: "dup", Type: config.AssertionReachability, From: "a", To: "10.0.0.1"})),
		testConfig("b", withAssertions(config.AssertionConfig{Name: "dup", Type: config.AssertionReachability, From: "b", To: "10.0.0.2"})),
	}
	checks := StaticChecks(configs)
	check := findCheck(checks, "assertion/invalid")
	if check == nil {
		t.Fatalf("expected assertion/invalid warning, got %+v", checks)
	}
	if !strings.Contains(check.Message, "conflicting specs") {
		t.Errorf("message = %q, want a conflict explanation", check.Message)
	}
}

// ----------------------------------------------------------------------------
// Output contract
// ----------------------------------------------------------------------------

func TestStaticChecksDeterministicAndSorted(t *testing.T) {
	configs := []*config.Config{
		testConfig("rr-01", withNIC("10.0.0.2", "transit"), withRouting(routing("reflector", 65000, nil,
			peer("10.0.0.3", 65000, "client", false),
			peer("10.0.0.4", 65000, "client", false)))),
		testConfig("speaker-01", withNIC("10.0.0.3", "transit"), withRouting(routing("speaker", 65000,
			[]string{"10.0.0.0/24"}, peer("10.0.0.2", 65000, "reflector", false)))),
		testConfig("speaker-02", withNIC("10.0.0.4", "transit"), withRouting(routing("speaker", 65000,
			[]string{"10.0.0.128/25"}, peer("10.0.0.2", 65000, "reflector", false)))),
	}
	first := StaticChecks(configs)
	second := StaticChecks(configs)
	if len(first) != len(second) {
		t.Fatalf("non-deterministic result count: %d vs %d", len(first), len(second))
	}
	for i := range first {
		if first[i] != second[i] {
			t.Fatalf("non-deterministic check %d: %+v vs %+v", i, first[i], second[i])
		}
	}
	for i := 1; i < len(first); i++ {
		if first[i-1].Name > first[i].Name {
			t.Fatalf("checks not sorted by name: %q before %q", first[i-1].Name, first[i].Name)
		}
	}
	// This topology triggers several rules; none may duplicate exactly.
	seen := make(map[plan.CheckResult]bool, len(first))
	for _, check := range first {
		if seen[check] {
			t.Errorf("duplicate check result: %+v", check)
		}
		seen[check] = true
	}
}

func TestStaticChecksEmptyFleet(t *testing.T) {
	if checks := StaticChecks(nil); checks == nil || len(checks) != 0 {
		t.Fatalf("StaticChecks(nil) = %#v, want empty non-nil slice", checks)
	}
	if checks := StaticChecks([]*config.Config{nil}); len(checks) != 0 {
		t.Fatalf("StaticChecks(nil config) = %+v, want empty", checks)
	}
}

// F3 (PR review): peer resolution must not depend on which addressing
// convention the manifest happened to use. routing.address is the explicit
// per-instance peer-visible address used by the topology checks.
func TestStaticChecksPeerResolutionByRoutingAddress(t *testing.T) {
	rr := testConfig("rr-01", withRouting(&config.RoutingConfig{
		Daemon: "frr", Role: "reflector", LocalAS: 65000, Address: "10.0.0.2",
		Peers: []config.RoutingPeer{peer("10.0.0.3", 65000, "client", true)},
	}))
	// Clients declare no NIC addresses; only routing.address identifies them.
	speaker := func(name, address string) *config.Config {
		return testConfig(name, withRouting(&config.RoutingConfig{
			Daemon: "frr", Role: "speaker", LocalAS: 65000, Address: address,
			Peers: []config.RoutingPeer{peer("10.0.0.2", 65000, "reflector", false)},
		}))
	}
	checks := StaticChecks([]*config.Config{rr, speaker("speaker-01", "10.0.0.3"), speaker("speaker-02", "10.0.0.4")})
	requireWarning(t, checks, "routing/single-reflector",
		"single route reflector rr-01 is a control-plane SPOF for 2 client(s)")
	requireNoWarning(t, checks, "routing/unresolved-peer")
}

// F3 (PR review): an unresolvable iBGP topology must never pass silently. When
// no instance declares the peer-visible address, report it — and still detect
// the SPOF structurally from the reflector role annotation.
func TestStaticChecksUnresolvedIBGPPeers(t *testing.T) {
	base := func(name, role string, peers ...config.RoutingPeer) *config.Config {
		return testConfig(name, withRouting(routing(role, 65000, nil, peers...)))
	}
	checks := StaticChecks([]*config.Config{
		base("rr-01", "reflector"),
		base("speaker-01", "speaker", peer("10.0.0.2", 65000, "reflector", false)),
		base("speaker-02", "speaker", peer("10.0.0.2", 65000, "reflector", false)),
	})
	// No address is declared anywhere: the peer is unresolved...
	requireWarning(t, checks, "routing/unresolved-peer",
		"iBGP peer 10.0.0.2 (declared by speaker-01, speaker-02) cannot be resolved to a declared instance")
	// ...but the SPOF is still detectable from the role annotation, using the
	// opaque address as the reflector identity.
	requireWarning(t, checks, "routing/single-reflector",
		"single route reflector 10.0.0.2 is a control-plane SPOF for 2 client(s)")
	// The partial-redundancy rule needs per-instance identities; it must not
	// invent a second reflector out of the same unresolved address.
	requireNoWarning(t, checks, "routing/reflector-redundancy")
}

// eBGP neighbours are commonly off-fleet: an unresolved eBGP peer is expected
// and must not produce the iBGP resolution warning.
func TestStaticChecksUnresolvedEBGPExcluded(t *testing.T) {
	checks := StaticChecks([]*config.Config{
		testConfig("border-01", withNIC("10.0.0.2", "transit"), withRouting(routing("speaker", 65000, nil,
			peer("192.0.2.1", 65001, "peer", false)))),
		testConfig("border-02", withNIC("10.0.0.3", "transit"), withRouting(routing("speaker", 65000, nil,
			peer("192.0.2.5", 65002, "peer", false)))),
		testConfig("speaker-01", withNIC("10.0.0.4", "transit"), withRouting(routing("speaker", 65000, nil,
			peer("10.0.0.2", 65000, "peer", false)))),
	})
	requireNoWarning(t, checks, "routing/unresolved-peer")
}
