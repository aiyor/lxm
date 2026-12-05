package ovs

import (
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/config"
)

const testPrefix = "0x6c78"

func intPtr(n int) *int { return &n }

func symbol(action string) config.OvsAction { return config.OvsAction{Symbol: action} }

func testFlow(id string, priority int, match *config.OvsMatch, actions ...config.OvsAction) config.OvsFlow {
	return config.OvsFlow{ID: id, Priority: priority, Match: match, Actions: actions}
}

func testPrefixValue(t *testing.T) uint16 {
	t.Helper()
	prefix, err := ParseCookiePrefix(testPrefix)
	if err != nil {
		t.Fatalf("ParseCookiePrefix: %v", err)
	}
	return prefix
}

// Real dump-flows lines quoted by the prototype README (ovs-prototype/README.md
// §"Reconciliation behaviour") and lxm_flows.py's docstring. The declared form
// must canonicalise identically, or every plan reports phantom drift.
func TestCanonicalMatchesPrototypeFixtures(t *testing.T) {
	t.Parallel()
	prefix := testPrefixValue(t)
	denySSHCookie := FormatCookie(CookieFor(prefix, "deny-ssh"))
	defaultNormalCookie := FormatCookie(CookieFor(prefix, "default-normal"))
	dropICMPCookie := FormatCookie(CookieFor(prefix, "drop-icmp"))

	cases := []struct {
		name          string
		line          string
		flow          config.OvsFlow
		ports         portMap
		wantCanonical string
	}{
		{
			name: "tcp port shorthand",
			line: "cookie=" + denySSHCookie + ", duration=0.006s, table=0, n_packets=0, n_bytes=0, idle_age=0, priority=100,tcp,tp_dst=22 actions=drop",
			flow: testFlow("deny-ssh", 100,
				&config.OvsMatch{IPProto: "6", TCPDst: intPtr(22)},
				symbol("drop")),
			wantCanonical: "cookie=" + denySSHCookie + "|priority=100|tcp|tp_dst=22|actions=DROP",
		},
		{
			name:          "wildcard normal",
			line:          "cookie=" + defaultNormalCookie + ", duration=1.250s, table=0, n_packets=3, n_bytes=180, priority=10 actions=NORMAL",
			flow:          testFlow("default-normal", 10, nil, symbol("normal")),
			wantCanonical: "cookie=" + defaultNormalCookie + "|priority=10|actions=NORMAL",
		},
		{
			name: "icmp keyword",
			line: "cookie=" + dropICMPCookie + ", duration=2.000s, table=0, n_packets=0, n_bytes=0, priority=100,icmp actions=drop",
			flow: testFlow("drop-icmp", 100,
				&config.OvsMatch{ICMP: true},
				symbol("drop")),
			wantCanonical: "cookie=" + dropICMPCookie + "|priority=100|icmp|actions=DROP",
		},
		{
			name:          "non-zero table is printed",
			line:          "cookie=" + denySSHCookie + ", duration=2.000s, table=1, n_packets=0, n_bytes=0, priority=50,ip actions=drop",
			flow:          config.OvsFlow{ID: "deny-ssh", Priority: 50, Table: intPtr(1), Match: &config.OvsMatch{IP: true}, Actions: []config.OvsAction{symbol("drop")}},
			wantCanonical: "cookie=" + denySSHCookie + "|table=1|priority=50|ip|actions=DROP",
		},
		{
			name: "installed in_port number resolves to declared name",
			line: "cookie=" + denySSHCookie + ", duration=4.000s, table=0, n_packets=0, n_bytes=0, priority=100,in_port=1,tcp actions=drop",
			flow: testFlow("deny-ssh", 100,
				&config.OvsMatch{InPort: "p1", TCP: true},
				symbol("drop")),
			ports:         newPortMap([]string{"p1"}, map[string]int{"p1": 1}),
			wantCanonical: "cookie=" + denySSHCookie + "|priority=100|in_port=p1|tcp|actions=DROP",
		},
		{
			name: "ct actions round-trip",
			line: "cookie=" + denySSHCookie + ", duration=4.000s, table=0, n_packets=0, n_bytes=0, priority=90,ct_state=-trk,ip actions=ct(table=0)",
			flow: testFlow("deny-ssh", 90,
				&config.OvsMatch{CTState: "-trk", IP: true},
				symbol("ct.table=0")),
			wantCanonical: "cookie=" + denySSHCookie + "|priority=90|ct_state=-trk|ip|actions=CT(TABLE=0)",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			installed, cookie, err := canonicalInstalled(tc.line, tc.ports)
			if err != nil {
				t.Fatalf("canonicalInstalled: %v", err)
			}
			if cookie != CookieFor(prefix, tc.flow.ID) {
				t.Errorf("parsed cookie = %s, want %s", FormatCookie(cookie), FormatCookie(CookieFor(prefix, tc.flow.ID)))
			}
			desired, err := canonicalDesired(tc.flow, prefix, tc.ports)
			if err != nil {
				t.Fatalf("canonicalDesired: %v", err)
			}
			if installed != tc.wantCanonical {
				t.Errorf("installed canonical = %q, want %q", installed, tc.wantCanonical)
			}
			if desired != tc.wantCanonical {
				t.Errorf("desired canonical = %q, want %q", desired, tc.wantCanonical)
			}
		})
	}
}

// Volatile dump-flows state must never influence drift detection (prototype
// finding #3).
func TestCanonicalIgnoresVolatileFields(t *testing.T) {
	t.Parallel()
	prefix := testPrefixValue(t)
	cookie := FormatCookie(CookieFor(prefix, "deny-ssh"))
	first := "cookie=" + cookie + ", duration=0.006s, table=0, n_packets=0, n_bytes=0, idle_age=0, priority=100,tcp,tp_dst=22 actions=drop"
	second := "cookie=" + cookie + ", duration=991.5s, table=0, n_packets=1234, n_bytes=987654, idle_age=12, hard_age=99, packets=7, bytes=700, priority=100,tcp,tp_dst=22 actions=drop"
	firstCanonical, _, err := canonicalInstalled(first, portMap{})
	if err != nil {
		t.Fatalf("canonicalInstalled: %v", err)
	}
	secondCanonical, _, err := canonicalInstalled(second, portMap{})
	if err != nil {
		t.Fatalf("canonicalInstalled: %v", err)
	}
	if firstCanonical != secondCanonical {
		t.Errorf("volatile state changed the canonical form:\n first=%q\nsecond=%q", firstCanonical, secondCanonical)
	}
}

func TestCanonicalDetectsActionAndMatchChanges(t *testing.T) {
	t.Parallel()
	prefix := testPrefixValue(t)
	base := testFlow("deny-ssh", 100, &config.OvsMatch{IPProto: "tcp", TCPDst: intPtr(22)}, symbol("drop"))
	baseForm, err := canonicalDesired(base, prefix, portMap{})
	if err != nil {
		t.Fatalf("canonicalDesired: %v", err)
	}
	changed := base
	changed.Actions = []config.OvsAction{symbol("normal")}
	changedForm, err := canonicalDesired(changed, prefix, portMap{})
	if err != nil {
		t.Fatalf("canonicalDesired: %v", err)
	}
	if baseForm == changedForm {
		t.Error("action change did not change the canonical form")
	}
	matchChanged := base
	matchChanged.Match = &config.OvsMatch{IPProto: "udp", UDPDst: intPtr(53)}
	matchForm, err := canonicalDesired(matchChanged, prefix, portMap{})
	if err != nil {
		t.Fatalf("canonicalDesired: %v", err)
	}
	if baseForm == matchForm {
		t.Error("match change did not change the canonical form")
	}
}

func TestCanonicalTableZeroIsNotPrinted(t *testing.T) {
	t.Parallel()
	prefix := testPrefixValue(t)
	flow := testFlow("default-normal", 10, nil, symbol("normal"))
	canonical, err := canonicalDesired(flow, prefix, portMap{})
	if err != nil {
		t.Fatalf("canonicalDesired: %v", err)
	}
	if strings.Contains(canonical, "table=") {
		t.Errorf("table=0 must not be rendered (prototype finding #4), got %q", canonical)
	}
}

func TestCompileMatchRejectsConflictingProtocolPorts(t *testing.T) {
	t.Parallel()
	match := &config.OvsMatch{TCPDst: intPtr(22), UDPDst: intPtr(53)}
	if _, err := compileMatch(match); err == nil {
		t.Fatal("compileMatch accepted tcp_dst with udp_dst")
	}
}

func TestCompileMatchInfersProtocolFromPort(t *testing.T) {
	t.Parallel()
	tokens, err := compileMatch(&config.OvsMatch{TCPDst: intPtr(22)})
	if err != nil {
		t.Fatalf("compileMatch: %v", err)
	}
	want := []string{"tcp", "tp_dst=22"}
	if strings.Join(tokens, ",") != strings.Join(want, ",") {
		t.Errorf("compileMatch tokens = %v, want %v", tokens, want)
	}
}

func TestCanonicalInPortWithoutPortMap(t *testing.T) {
	t.Parallel()
	prefix := testPrefixValue(t)
	line := "cookie=" + FormatCookie(CookieFor(prefix, "x")) + ", duration=1s, table=0, n_packets=0, n_bytes=0, priority=100,in_port=3,ip actions=drop"
	canonical, _, err := canonicalInstalled(line, portMap{})
	if err != nil {
		t.Fatalf("canonicalInstalled: %v", err)
	}
	if !strings.Contains(canonical, "in_port=3") {
		t.Errorf("unknown port number must be kept: %q", canonical)
	}
}

func TestFlowSpecUsesPlaceholdersAndOwnCookie(t *testing.T) {
	t.Parallel()
	prefix := testPrefixValue(t)
	flow := config.OvsFlow{
		ID:       "deny-ssh",
		Priority: 100,
		Match:    &config.OvsMatch{InPort: "p1", IPProto: "tcp", TCPDst: intPtr(22)},
		Actions:  []config.OvsAction{symbol("drop")},
	}
	spec, err := flowSpec(flow, prefix)
	if err != nil {
		t.Fatalf("flowSpec: %v", err)
	}
	for _, want := range []string{
		"cookie=" + FormatCookie(CookieFor(prefix, "deny-ssh")),
		"priority=100",
		"in_port=" + ofPortPlaceholder("p1"),
		"tcp",
		"tp_dst=22",
		"actions=drop",
	} {
		if !strings.Contains(spec, want) {
			t.Errorf("flowSpec %q does not contain %q", spec, want)
		}
	}
}

func TestCompileMatchInjectsRequiredPrerequisites(t *testing.T) {
	t.Parallel()
	tokens, err := compileMatch(&config.OvsMatch{NwSrc: "10.0.0.0/24"})
	if err != nil {
		t.Fatalf("compileMatch: %v", err)
	}
	if strings.Join(tokens, ",") != "ip,nw_src=10.0.0.0/24" {
		t.Errorf("nw_src tokens = %v, want ip,nw_src=10.0.0.0/24", tokens)
	}
	tokens, err = compileMatch(&config.OvsMatch{VlanVid: intPtr(100)})
	if err != nil {
		t.Fatalf("compileMatch: %v", err)
	}
	if strings.Join(tokens, ",") != "vlan,vlan_vid=100" {
		t.Errorf("vlan_vid tokens = %v, want vlan,vlan_vid=100", tokens)
	}
}

func TestCompileMatchRejectsProtocolShorthandWithNonIPv4Base(t *testing.T) {
	t.Parallel()
	if _, err := compileMatch(&config.OvsMatch{DlType: "vlan", TCP: true}); err == nil {
		t.Fatal("compileMatch accepted tcp with an 802.1Q base")
	}
	if _, err := compileMatch(&config.OvsMatch{ARP: true, ICMP: true}); err == nil {
		t.Fatal("compileMatch accepted icmp with an ARP base")
	}
}
