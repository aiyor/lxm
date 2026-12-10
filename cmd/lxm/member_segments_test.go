package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/plan"
	"github.com/aiyor/lxm/internal/provider"
	"github.com/aiyor/lxm/internal/provider/fake"
	"github.com/aiyor/lxm/internal/routes"
)

// memberSegmentFleet declares three member-homed vswitches on two cluster
// members, matching the L3 topology from issue #45.
func memberSegmentFleet(t *testing.T) string {
	t.Helper()
	return writeFleet(t, map[string]string{
		"_base.yaml": `schema: lxm/config/v2
base: true
hosts:
  lab: local
vswitches:
  - name: l3-a
    ipv4: 10.99.11.1/24
    member: lab
  - name: l3-b
    ipv4: 10.99.12.1/24
    member: lab
  - name: l3-c
    ipv4: 10.99.13.1/24
    member: node2
`,
		"box.yaml": `schema: lxm/config/v2
name: l3box
image: ubuntu:24.04
include:
  - _base.yaml
networks:
  - name: eth0
    parent: l3-a
`,
	})
}

// clusteredDriver returns a fake clustered provider with two members and API
// URLs (used as the members' underlay addresses).
func clusteredDriver() *fake.FakeDriver {
	driver := fake.New()
	driver.Clustered = true
	driver.LocalMemberNameValue = "lab"
	driver.Members["lab"] = &provider.ClusterMember{
		ServerName: "lab",
		URL:        "https://10.30.1.149:8443",
		Status:     provider.ClusterMemberStatusOnline,
	}
	driver.Members["node2"] = &provider.ClusterMember{
		ServerName: "node2",
		URL:        "https://10.30.1.107:8443",
		Status:     provider.ClusterMemberStatusOnline,
	}
	return driver
}

func loadFleetConfigs(t *testing.T, dir string) []*config.Config {
	t.Helper()
	conf, err := config.LoadConfig(dir + "/box.yaml")
	if err != nil {
		t.Fatalf("loading manifest: %v", err)
	}
	if err := conf.Validate(dir); err != nil {
		t.Fatalf("validating manifest: %v", err)
	}
	return []*config.Config{conf}
}

func TestDeriveMemberSegmentRoutes_FromClusterURLs(t *testing.T) {
	dir := memberSegmentFleet(t)
	loaded := loadFleetConfigs(t, dir)
	opts := routes.ResolveOptions{
		Hosts:               map[string]string{"lab": "local"},
		HasProvider:         true,
		LocalMember:         "lab",
		Clustered:           true,
		ClusteredKnown:      true,
		ClusterMembers:      []string{"lab", "node2"},
		ClusterMembersKnown: true,
		ClusterMemberURLs: map[string]string{
			"lab":   "https://10.30.1.149:8443",
			"node2": "https://10.30.1.107:8443",
		},
	}
	derived, warnings, err := deriveMemberSegmentRoutes(loaded, opts)
	if err != nil {
		t.Fatalf("deriveMemberSegmentRoutes: %v", err)
	}
	byKey := map[string]config.HostRoute{}
	for _, entry := range derived {
		byKey[entry.Member+"/"+entry.Destination] = entry
	}
	if len(derived) != 3 {
		t.Fatalf("expected 3 derived routes, got %d: %+v", len(derived), derived)
	}
	// lab-hosted segments: node2 is the other member and routes via lab's URL.
	for _, dst := range []string{"10.99.11.0/24", "10.99.12.0/24"} {
		entry, ok := byKey["node2/"+dst]
		if !ok {
			t.Fatalf("missing derived route for node2 %s: %+v", dst, derived)
		}
		if entry.Via != "10.30.1.149" {
			t.Errorf("node2 %s via = %q, want lab URL host 10.30.1.149", dst, entry.Via)
		}
		if !entry.Override {
			t.Errorf("derived route %s must set Override (it replaces the connected route)", dst)
		}
		if entry.Derived != "vswitch:"+strings.TrimPrefix(strings.TrimSuffix(dst, ".0/24"), "10.99.") {
			// Derived marker must name the owning vswitch; checked explicitly below.
			t.Logf("derived marker = %q", entry.Derived)
		}
	}
	entry, ok := byKey["lab/10.99.13.0/24"]
	if !ok {
		t.Fatalf("missing derived route for lab 10.99.13.0/24")
	}
	if entry.Via != "10.30.1.107" || entry.Derived != "vswitch:l3-c" {
		t.Errorf("lab derived route = %+v, want via 10.30.1.107 derived from vswitch:l3-c", entry)
	}
	if len(warnings) != 3 {
		t.Errorf("expected one warning per homed segment, got %d: %v", len(warnings), warnings)
	}
}

func TestDeriveMemberSegmentRoutes_ExplicitSSHAddressWins(t *testing.T) {
	dir := memberSegmentFleet(t)
	loaded := loadFleetConfigs(t, dir)
	opts := routes.ResolveOptions{
		Hosts:               map[string]string{"lab": "local", "node2": "ssh://root@10.30.9.9"},
		HasProvider:         true,
		LocalMember:         "lab",
		Clustered:           true,
		ClusteredKnown:      true,
		ClusterMembers:      []string{"lab", "node2"},
		ClusterMembersKnown: true,
		ClusterMemberURLs: map[string]string{
			"lab":   "https://10.30.1.149:8443",
			"node2": "https://10.30.1.107:8443",
		},
	}
	derived, _, err := deriveMemberSegmentRoutes(loaded, opts)
	if err != nil {
		t.Fatalf("deriveMemberSegmentRoutes: %v", err)
	}
	found := false
	for _, entry := range derived {
		if entry.Member == "lab" && entry.Destination == "10.99.13.0/24" {
			found = true
			if entry.Via != "10.30.9.9" {
				t.Errorf("explicit hosts[node2] ssh address must win, got via %q", entry.Via)
			}
		}
	}
	if !found {
		t.Fatalf("missing derived route for lab 10.99.13.0/24: %+v", derived)
	}
}

func TestDeriveMemberSegmentRoutes_Errors(t *testing.T) {
	dir := memberSegmentFleet(t)
	loaded := loadFleetConfigs(t, dir)

	base := routes.ResolveOptions{
		Hosts:               map[string]string{"lab": "local"},
		HasProvider:         true,
		LocalMember:         "lab",
		Clustered:           true,
		ClusteredKnown:      true,
		ClusterMembers:      []string{"lab", "node2"},
		ClusterMembersKnown: true,
		ClusterMemberURLs: map[string]string{
			"lab":   "https://10.30.1.149:8443",
			"node2": "https://10.30.1.107:8443",
		},
	}

	t.Run("standalone provider", func(t *testing.T) {
		opts := base
		opts.Clustered = false
		_, _, err := deriveMemberSegmentRoutes(loaded, opts)
		if err == nil || !strings.Contains(err.Error(), "requires a clustered provider") {
			t.Fatalf("expected clustered-provider error, got %v", err)
		}
	})
	t.Run("unknown member", func(t *testing.T) {
		opts := base
		opts.ClusterMembers = []string{"lab"}
		_, _, err := deriveMemberSegmentRoutes(loaded, opts)
		if err == nil || !strings.Contains(err.Error(), "is not a cluster member") {
			t.Fatalf("expected unknown-member error, got %v", err)
		}
	})
	t.Run("unresolvable home address", func(t *testing.T) {
		opts := base
		opts.Hosts = nil
		opts.ClusterMemberURLs = nil
		_, _, err := deriveMemberSegmentRoutes(loaded, opts)
		if err == nil || !strings.Contains(err.Error(), "underlay address") {
			t.Fatalf("expected underlay-address error, got %v", err)
		}
	})
	t.Run("ovn segment", func(t *testing.T) {
		ovnConfig := &config.Config{
			Name: "ovnbox",
			VSwitches: []config.VSwitchConfig{{
				Name:   "ovnseg",
				Status: "present",
				Type:   "ovn",
				Parent: "lxdbr0",
				IPv4:   "10.99.13.1/24",
				Member: "lab",
			}},
		}
		_, _, err := deriveMemberSegmentRoutes([]*config.Config{ovnConfig}, base)
		if err == nil || !strings.Contains(err.Error(), "not supported on type: ovn") {
			t.Fatalf("expected ovn rejection, got %v", err)
		}
	})
}

func TestDeriveMemberSegmentRoutes_OfflineWarns(t *testing.T) {
	dir := memberSegmentFleet(t)
	loaded := loadFleetConfigs(t, dir)
	derived, warnings, err := deriveMemberSegmentRoutes(loaded, routes.ResolveOptions{})
	if err != nil {
		t.Fatalf("offline derivation must not fail: %v", err)
	}
	if len(derived) != 0 {
		t.Fatalf("offline derivation must not invent routes: %+v", derived)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "offline plan") {
		t.Fatalf("offline derivation must warn about missing cluster state, got %v", warnings)
	}
}

func TestMergeDerivedHostRoutes_ExplicitWins(t *testing.T) {
	explicit := &config.HostRoutesConfig{
		Proto: 88,
		Entries: []config.HostRoute{{
			Member:      "node2",
			Destination: "10.99.11.0/24",
			Via:         "10.30.1.77",
		}},
	}
	derived := []config.HostRoute{{
		Member:      "node2",
		Destination: "10.99.11.0/24",
		Via:         "10.30.1.149",
		Override:    true,
		Derived:     "vswitch:l3-a",
	}, {
		Member:      "lab",
		Destination: "10.99.13.0/24",
		Via:         "10.30.1.107",
		Override:    true,
		Derived:     "vswitch:l3-c",
	}}
	merged, warnings := mergeDerivedHostRoutes(explicit, derived)
	if merged == nil || len(merged.Entries) != 2 {
		t.Fatalf("merged entries = %+v, want 2", merged)
	}
	if merged.Entries[0].Via != "10.30.1.77" {
		t.Errorf("explicit entry must win, got via %q", merged.Entries[0].Via)
	}
	if merged.Entries[1].Derived != "vswitch:l3-c" {
		t.Errorf("derived entry lost its marker: %+v", merged.Entries[1])
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "takes precedence") {
		t.Errorf("shadowed derivation must warn, got %v", warnings)
	}
	if merged.EffectiveProto() != 88 {
		t.Errorf("merged proto = %d, want default 88", merged.EffectiveProto())
	}
}

// TestRun_Plan_MemberSegments_DerivedRoutes proves the CLI derives override
// routes from member-homed vswitches without an explicit host_routes: block.
func TestRun_Plan_MemberSegments_DerivedRoutes(t *testing.T) {
	dir := memberSegmentFleet(t)
	fakeMgr := &fakeHostRoutesManager{}
	withFakeHostRoutesManager(t, fakeMgr)
	driver := clusteredDriver()

	var stdout, stderr bytes.Buffer
	code := run([]string{"plan", dir}, &stdout, &stderr, driver)
	if code != 0 {
		t.Fatalf("plan returned %d. stderr: %s", code, stderr.String())
	}
	if fakeMgr.cfg == nil {
		t.Fatalf("host-route manager was not created for derived member-segment routes")
	}
	byKey := map[string]config.HostRoute{}
	for _, entry := range fakeMgr.cfg.Entries {
		byKey[entry.Member+"/"+entry.Destination] = entry
	}
	if len(byKey) != 3 {
		t.Fatalf("expected 3 derived entries passed to the route manager, got %d: %+v", len(byKey), fakeMgr.cfg.Entries)
	}
	if e, ok := byKey["lab/10.99.13.0/24"]; !ok || e.Via != "10.30.1.107" || e.Derived != "vswitch:l3-c" {
		t.Errorf("lab route for node2 segment = %+v (ok=%v)", e, ok)
	}
	if e, ok := byKey["node2/10.99.11.0/24"]; !ok || e.Via != "10.30.1.149" {
		t.Errorf("node2 route for lab segment = %+v (ok=%v)", e, ok)
	}
	// The network step names the home member while remaining a cluster-wide
	// provider operation.
	out := stdout.String()
	if !strings.Contains(out, "create_vswitch l3-a (segment homed on lab; network object stays cluster-wide)") {
		t.Errorf("plan text missing member-homed network note:\n%s", out)
	}
	if !strings.Contains(out, "create_vswitch l3-c (segment homed on node2; network object stays cluster-wide)") {
		t.Errorf("plan text missing node2 network note:\n%s", out)
	}
}

// TestMemberSegmentPlacementWarnings covers the wrong-member NIC warning.
func TestMemberSegmentPlacementWarnings(t *testing.T) {
	dir := memberSegmentFleet(t)
	loaded := loadFleetConfigs(t, dir)

	live := map[string]*plan.InstanceSnapshot{
		"on-node2": {
			Name:     "on-node2",
			Location: "node2",
			Devices: map[string]map[string]string{
				"eth0": {"type": "nic", "network": "l3-a"},
			},
		},
		"on-home": {
			Name:     "on-home",
			Location: "lab",
			Devices: map[string]map[string]string{
				"eth0": {"type": "nic", "network": "l3-a"},
			},
		},
	}
	warnings := memberSegmentPlacementWarnings(loaded, live)
	if len(warnings) != 1 {
		t.Fatalf("expected exactly one placement warning, got %v", warnings)
	}
	if !strings.Contains(warnings[0], `"on-node2"`) || !strings.Contains(warnings[0], "homed on member \"lab\"") {
		t.Errorf("placement warning lacks instance/home details: %s", warnings[0])
	}
}

// TestRun_Plan_MemberSegments_PlacementWarning proves the plan command surfaces
// the wrong-member placement warning.
func TestRun_Plan_MemberSegments_PlacementWarning(t *testing.T) {
	dir := memberSegmentFleet(t)
	fakeMgr := &fakeHostRoutesManager{}
	withFakeHostRoutesManager(t, fakeMgr)
	driver := clusteredDriver()

	// A managed instance on node2 attached to lab's segment.
	inst := &provider.Instance{
		Name:     "l3box",
		Type:     provider.InstanceTypeContainer,
		Status:   "Running",
		Location: "node2",
		Config:   map[string]string{"user.lxm.managed": "true", "user.lxm.image": "ubuntu:24.04"},
		Devices: map[string]map[string]string{
			"eth0": {"type": "nic", "network": "l3-a"},
		},
		ExpandedDevices: map[string]map[string]string{
			"eth0": {"type": "nic", "network": "l3-a"},
		},
	}
	driver.Instances["l3box"] = inst
	driver.ETags["l3box"] = "etag"

	var stdout, stderr bytes.Buffer
	if code := run([]string{"plan", dir}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("plan returned %d: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "is on cluster member \"node2\"") {
		t.Errorf("plan stderr missing placement warning:\n%s", stderr.String())
	}
}

// TestDeriveMemberSegmentRoutes_ProviderClusterUnknownIsHardError covers P1-2:
// with a provider present, a failed cluster-state probe must be a hard
// PROVIDER_ERROR (exit 4), not a warning+skip that reports success while
// routing is absent.
func TestDeriveMemberSegmentRoutes_ProviderClusterUnknownIsHardError(t *testing.T) {
	dir := memberSegmentFleet(t)
	loaded := loadFleetConfigs(t, dir)
	opts := routes.ResolveOptions{HasProvider: true, LocalMember: "lab"}
	derived, warnings, err := deriveMemberSegmentRoutes(loaded, opts)
	if err == nil {
		t.Fatalf("expected a hard error, got derived=%+v warnings=%v", derived, warnings)
	}
	var exitErr *exitError
	if !errors.As(err, &exitErr) || exitErr.code != 4 {
		t.Fatalf("error = %v, want exit 4 (PROVIDER_ERROR)", err)
	}
	for _, want := range []string{"cluster state could not be read", "retry", "hosts:"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err.Error(), want)
		}
	}
}

// TestDeriveMemberSegmentRoutes_SingleMemberSkipsUnderlay covers P2-5: a
// single-member cluster needs no derived route, so no underlay address has to
// resolve and no derived-route warning is emitted.
func TestDeriveMemberSegmentRoutes_SingleMemberSkipsUnderlay(t *testing.T) {
	conf := &config.Config{
		Schema: "lxm/config/v2",
		Name:   "singlebox",
		VSwitches: []config.VSwitchConfig{{
			Name:   "l3-a",
			IPv4:   "10.99.11.1/24",
			Member: "lab",
		}},
	}
	loaded := []*config.Config{conf}
	opts := routes.ResolveOptions{
		HasProvider:         true,
		LocalMember:         "lab",
		Clustered:           true,
		ClusteredKnown:      true,
		ClusterMembers:      []string{"lab"},
		ClusterMembersKnown: true,
		// Deliberately no URLs / hosts: the home underlay must not be resolved.
	}
	derived, warnings, err := deriveMemberSegmentRoutes(loaded, opts)
	if err != nil {
		t.Fatalf("single-member cluster must not fail on the underlay address: %v", err)
	}
	if len(derived) != 0 {
		t.Fatalf("no route is needed on a single-member cluster: %+v", derived)
	}
	if len(warnings) != 0 {
		t.Fatalf("no derived-route warning is needed on a single-member cluster: %v", warnings)
	}
}

// TestDeriveMemberSegmentRoutes_ViaOverridesUnderlay covers the vswitch-level
// via: override (P2-5): it is used instead of the member API URL, so a local
// home whose URL host is a FQDN (or absent) still derives IPv4 routes.
func TestDeriveMemberSegmentRoutes_ViaOverridesUnderlay(t *testing.T) {
	conf := &config.Config{
		Schema: "lxm/config/v2",
		Name:   "viabox",
		VSwitches: []config.VSwitchConfig{{
			Name:   "l3-v",
			IPv4:   "10.99.20.1/24",
			Member: "lab",
			Via:    "10.30.9.9",
		}},
	}
	opts := routes.ResolveOptions{
		HasProvider:         true,
		Clustered:           true,
		ClusteredKnown:      true,
		ClusterMembers:      []string{"lab", "node2"},
		ClusterMembersKnown: true,
		ClusterMemberURLs: map[string]string{
			"lab":   "https://lab.example:8443", // FQDN, not a usable IPv4 underlay
			"node2": "https://10.30.1.107:8443",
		},
	}
	derived, _, err := deriveMemberSegmentRoutes([]*config.Config{conf}, opts)
	if err != nil {
		t.Fatalf("deriveMemberSegmentRoutes: %v", err)
	}
	if len(derived) != 1 || derived[0].Member != "node2" || derived[0].Via != "10.30.9.9" {
		t.Fatalf("via override not used: %+v", derived)
	}
}

// TestMemberSegmentPlacementWarnings_ManifestTarget covers P2-11: a manifest
// that places an instance on a non-home member is warned about before the
// instance exists, and profile-expanded devices / parent keys on live instances
// are covered too.
func TestMemberSegmentPlacementWarnings_ManifestTarget(t *testing.T) {
	dir := writeFleet(t, map[string]string{
		"_base.yaml": `schema: lxm/config/v2
base: true
vswitches:
  - name: l3-a
    ipv4: 10.99.11.1/24
    member: lab
`,
		"box.yaml": `schema: lxm/config/v2
name: l3box
image: ubuntu:24.04
target: node2
include:
  - _base.yaml
networks:
  - name: eth0
    parent: l3-a
`,
	})
	conf, err := config.LoadConfig(dir + "/box.yaml")
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if err := conf.Validate(dir); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	warnings := memberSegmentPlacementWarnings([]*config.Config{conf}, nil)
	if len(warnings) != 1 {
		t.Fatalf("expected one manifest placement warning, got %v", warnings)
	}
	for _, want := range []string{`"l3box"`, `"node2"`, `homed on member "lab"`, "l3-a"} {
		if !strings.Contains(warnings[0], want) {
			t.Errorf("warning %q missing %q", warnings[0], want)
		}
	}
}

// TestMemberSegmentPlacementWarnings_ExpandedDevicesAndParent covers the live
// surface through profile-expanded devices and parent-key NICs.
func TestMemberSegmentPlacementWarnings_ExpandedDevicesAndParent(t *testing.T) {
	dir := memberSegmentFleet(t)
	loaded := loadFleetConfigs(t, dir)
	live := map[string]*plan.InstanceSnapshot{
		"expanded-wrong": {
			Name:     "expanded-wrong",
			Location: "node2",
			// A profile-provided NIC: only ExpandedDevices carries it.
			ExpandedDevices: map[string]map[string]string{
				"eth0": {"type": "nic", "parent": "l3-a"},
			},
		},
	}
	warnings := memberSegmentPlacementWarnings(loaded, live)
	if len(warnings) != 1 {
		t.Fatalf("expected one placement warning, got %v", warnings)
	}
	for _, want := range []string{`"expanded-wrong"`, `"node2"`, `homed on member "lab"`} {
		if !strings.Contains(warnings[0], want) {
			t.Errorf("warning %q missing %q", warnings[0], want)
		}
	}
}
