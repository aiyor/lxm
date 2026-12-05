package plan_test

import (
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/network"
	"github.com/aiyor/lxm/internal/plan"
	"github.com/aiyor/lxm/internal/provider"
)

func testFleet(t *testing.T, configs ...*config.Config) *network.Fleet {
	t.Helper()
	f, err := network.Union(configs)
	if err != nil {
		t.Fatalf("Union: %v", err)
	}
	return f
}

func fleetConfigs() []*config.Config {
	base := &config.Config{
		Schema: "lxm/config/v2",
		Base:   true,
		VSwitches: []config.VSwitchConfig{
			{Name: "vmbr0", IPv4: "10.30.0.1/24", Group: "vms"},
			{Name: "svcbr0", IPv4: "10.50.0.1/24", Group: "services"},
		},
		NetworkPolicy: &config.NetworkPolicy{
			Allow: []config.NetworkPolicyRule{{From: "vms", To: "services", Direction: "both"}},
		},
	}
	return []*config.Config{base}
}

func TestComputeNetworks_CreateFromScratch(t *testing.T) {
	f := testFleet(t, fleetConfigs()...)
	rec := plan.NewNetworkReconciler()
	np, err := rec.ComputeNetworks(f, &plan.NetworkLiveState{Networks: map[string]*provider.Network{}, ACLs: map[string]*provider.NetworkACL{}})
	if err != nil {
		t.Fatalf("ComputeNetworks: %v", err)
	}

	// ACL steps must precede vswitch steps (C8 / §7.4).
	var kinds []string
	for _, s := range np.Steps {
		kinds = append(kinds, s.Kind)
	}
	want := []string{"create_acl", "create_acl", "create_vswitch", "create_vswitch"}
	if strings.Join(kinds, ",") != strings.Join(want, ",") {
		t.Fatalf("step ordering mismatch: got %v want %v", kinds, want)
	}

	// vswitch create payload carries the ACL reference + reject defaults.
	var found bool
	for _, s := range np.Steps {
		if s.Kind == "create_vswitch" && s.Name == "vmbr0" {
			found = true
			if s.NetPost.Config["security.acls"] != "lxm-vmbr0" {
				t.Errorf("vmbr0 missing security.acls: %v", s.NetPost.Config)
			}
			if s.NetPost.Config["security.acls.default.egress.action"] != "reject" {
				t.Errorf("vmbr0 missing egress reject default")
			}
			if s.NetPost.Config["user.lxm.managed"] != "true" {
				t.Errorf("vmbr0 missing lxm managed marker")
			}
			if s.NetPost.Config["ipv4.address"] != "10.30.0.1/24" {
				t.Errorf("vmbr0 ipv4.address wrong: %v", s.NetPost.Config["ipv4.address"])
			}
		}
	}
	if !found {
		t.Fatalf("no create_vswitch for vmbr0: %v", kinds)
	}
}

// TestComputeNetworks_Create_ClusterStagingSurface pins the plan surface for the
// two-phase clustered network create (issue #23, NETWORK-SPEC §8.6): a bridge
// create step names the members staged in phase 1 and the config committed
// cluster-wide in phase 2. Today's vswitch fields are entirely cluster-wide, so
// the member-specific subset is empty and MemberConfig stays unset.
func TestComputeNetworks_Create_ClusterStagingSurface(t *testing.T) {
	f := testFleet(t, fleetConfigs()...)
	rec := plan.NewNetworkReconciler()
	np, err := rec.ComputeNetworks(f, &plan.NetworkLiveState{
		Networks:       map[string]*provider.Network{},
		ACLs:           map[string]*provider.NetworkACL{},
		Clustered:      true,
		ClusterMembers: []string{"node2", "node1"}, // daemon order is not guaranteed
	})
	if err != nil {
		t.Fatalf("ComputeNetworks: %v", err)
	}

	seen := map[string]bool{}
	for _, s := range np.Steps {
		if s.Kind != "create_vswitch" {
			continue
		}
		seen[s.Name] = true
		if got := strings.Join(s.StageMembers, ","); got != "node1,node2" {
			t.Errorf("vswitch %q: StageMembers = %v, want sorted [node1 node2]", s.Name, s.StageMembers)
		}
		if got := s.ClusterWide["bridge.driver"]; got != "native" {
			t.Errorf("vswitch %q: ClusterWide[bridge.driver] = %q, want native", s.Name, got)
		}
		if got := s.ClusterWide["user.lxm.managed"]; got != "true" {
			t.Errorf("vswitch %q: ClusterWide[user.lxm.managed] = %q, want true (issue #20: user.* is cluster-wide only)", s.Name, got)
		}
		if _, ok := s.ClusterWide["security.acls"]; !ok {
			t.Errorf("vswitch %q: ClusterWide missing security.acls: %v", s.Name, s.ClusterWide)
		}
		if len(s.MemberConfig) != 0 {
			t.Errorf("vswitch %q: MemberConfig must stay empty for today's field set, got %v", s.Name, s.MemberConfig)
		}
		// The commit payload must cover every key of the full create config:
		// staging carries the complement (empty today), the commit the rest.
		for key := range s.NetPost.Config {
			if _, ok := s.ClusterWide[key]; !ok {
				t.Errorf("vswitch %q: create config key %q missing from the cluster-wide commit", s.Name, key)
			}
		}
	}
	if !seen["vmbr0"] || !seen["svcbr0"] {
		t.Fatalf("expected create_vswitch steps for vmbr0 and svcbr0, got %v", seen)
	}
}

// TestComputeNetworks_Create_SingleNode_NoStagingSurface verifies that the
// staging surface is populated only on a cluster: without the clustered flag the
// plan is the plain single-phase create.
func TestComputeNetworks_Create_SingleNode_NoStagingSurface(t *testing.T) {
	f := testFleet(t, fleetConfigs()...)
	rec := plan.NewNetworkReconciler()
	np, err := rec.ComputeNetworks(f, &plan.NetworkLiveState{
		Networks:       map[string]*provider.Network{},
		ACLs:           map[string]*provider.NetworkACL{},
		Clustered:      false,
		ClusterMembers: []string{"node1", "node2"}, // ignored without the clustered flag
	})
	if err != nil {
		t.Fatalf("ComputeNetworks: %v", err)
	}
	for _, s := range np.Steps {
		if s.Kind != "create_vswitch" {
			continue
		}
		if len(s.StageMembers) != 0 || len(s.ClusterWide) != 0 || len(s.MemberConfig) != 0 {
			t.Errorf("vswitch %q: single-node create must not carry staging surface: %+v", s.Name, s)
		}
	}
}

// TestComputeNetworks_Update_NoStagingSurface pins "create only": an existing
// network is updated with a single cluster-wide call (phase 2 semantics for an
// existing object), so update_vswitch steps never carry the staging surface.
func TestComputeNetworks_Update_NoStagingSurface(t *testing.T) {
	f := testFleet(t, fleetConfigs()...)
	live := &plan.NetworkLiveState{
		Networks: map[string]*provider.Network{
			"vmbr0": {
				Name: "vmbr0",
				Config: map[string]string{
					"user.lxm.managed": "true",
					"ipv4.address":     "10.30.0.1/24",
					"bridge.driver":    "native",
					"ipv4.nat":         "false", // drift -> update_vswitch
				},
			},
		},
		ACLs:           map[string]*provider.NetworkACL{},
		Clustered:      true,
		ClusterMembers: []string{"node1", "node2"},
	}
	rec := plan.NewNetworkReconciler()
	np, err := rec.ComputeNetworks(f, live)
	if err != nil {
		t.Fatalf("ComputeNetworks: %v", err)
	}
	foundUpdate := false
	for _, s := range np.Steps {
		if s.Kind == "update_vswitch" && s.Name == "vmbr0" {
			foundUpdate = true
		}
		if s.Kind == "create_vswitch" {
			continue
		}
		if len(s.StageMembers) != 0 || len(s.ClusterWide) != 0 || len(s.MemberConfig) != 0 {
			t.Errorf("%s %q must not carry staging surface: %+v", s.Kind, s.Name, s)
		}
	}
	if !foundUpdate {
		t.Fatalf("expected update_vswitch for vmbr0, got %+v", np.Steps)
	}
}

// TestComputeNetworks_Create_OVN_NoStagingSurface verifies the OVN exemption:
// OVN networks are daemon-wide objects with no per-member staging phase, so even
// on a clustered provider their create step carries no staging surface.
func TestComputeNetworks_Create_OVN_NoStagingSurface(t *testing.T) {
	cfg := &config.Config{
		Schema: "lxm/config/v2",
		Base:   true,
		VSwitches: []config.VSwitchConfig{
			{Name: "ovnbr0", Type: "ovn", Parent: "lxdbr0", IPv4: "10.60.0.1/24"},
		},
	}
	f := testFleet(t, cfg)
	rec := plan.NewNetworkReconciler()
	np, err := rec.ComputeNetworks(f, &plan.NetworkLiveState{
		Networks:       map[string]*provider.Network{},
		ACLs:           map[string]*provider.NetworkACL{},
		Clustered:      true,
		ClusterMembers: []string{"node1", "node2"},
	})
	if err != nil {
		t.Fatalf("ComputeNetworks: %v", err)
	}
	if len(np.Steps) != 1 || np.Steps[0].Kind != "create_vswitch" {
		t.Fatalf("expected 1 create_vswitch step, got %+v", np.Steps)
	}
	step := np.Steps[0]
	if len(step.StageMembers) != 0 || len(step.ClusterWide) != 0 || len(step.MemberConfig) != 0 {
		t.Errorf("OVN create must not carry staging surface: %+v", step)
	}
}

func TestComputeNetworks_ImmutableDrift_Error(t *testing.T) {
	f := testFleet(t, fleetConfigs()...)
	live := &plan.NetworkLiveState{
		Networks: map[string]*provider.Network{
			"vmbr0": {Name: "vmbr0", Config: map[string]string{"user.lxm.managed": "true", "ipv4.address": "10.99.0.1/24", "bridge.driver": "native"}},
		},
		ACLs: map[string]*provider.NetworkACL{},
	}
	rec := plan.NewNetworkReconciler()
	_, err := rec.ComputeNetworks(f, live)
	if err == nil || !strings.Contains(err.Error(), "subnet change") {
		t.Fatalf("expected immutable subnet drift error, got: %v", err)
	}
	// The refusal must name both intents and the remediation (issue #33).
	for _, want := range []string{"10.99.0.1/24", "10.30.0.1/24", "would renumber attached instances", "new vswitch name", "drop the ipv4: field"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("subnet-change error missing %q: %v", want, err)
		}
	}
}

// TestComputeNetworks_ImmutableDrift_SubnetChange_Error is the issue #33
// renumbering case: two concrete, different subnets stay refused.
func TestComputeNetworks_ImmutableDrift_SubnetChange_Error(t *testing.T) {
	cfg := &config.Config{
		Schema: "lxm/config/v2",
		Base:   true,
		VSwitches: []config.VSwitchConfig{
			{Name: "vmbr0", IPv4: "10.30.5.1/24", Group: "vms"},
		},
	}
	f := testFleet(t, cfg)
	live := &plan.NetworkLiveState{
		Networks: map[string]*provider.Network{
			"vmbr0": {
				Name: "vmbr0",
				Type: "bridge",
				Config: map[string]string{
					"user.lxm.managed": "true",
					"ipv4.address":     "10.30.4.1/24",
					"bridge.driver":    "native",
				},
			},
		},
		ACLs: map[string]*provider.NetworkACL{},
	}
	rec := plan.NewNetworkReconciler()
	_, err := rec.ComputeNetworks(f, live)
	if err == nil {
		t.Fatal("expected a subnet-change refusal for two concrete different subnets")
	}
	if !strings.Contains(err.Error(), "10.30.4.1/24") || !strings.Contains(err.Error(), "10.30.5.1/24") {
		t.Fatalf("subnet-change error must name both subnets, got: %v", err)
	}
}

// TestComputeNetworks_Adopt_UnmanagedAddress_PlansUpdate is the issue #33
// adoption case: an existing bridge with no managed addressing (ipv4.address
// absent or "none", case-insensitive) has no subnet to renumber, so declaring a
// subnet adopts it via update_vswitch instead of being refused as immutable
// drift.
func TestComputeNetworks_Adopt_UnmanagedAddress_PlansUpdate(t *testing.T) {
	cases := []struct {
		name       string
		liveConfig map[string]string
	}{
		{name: "ipv4.address absent", liveConfig: map[string]string{"bridge.driver": "native"}},
		{name: "ipv4.address none", liveConfig: map[string]string{"bridge.driver": "native", "ipv4.address": "none"}},
		{name: "ipv4.address NONE", liveConfig: map[string]string{"bridge.driver": "native", "ipv4.address": "NONE"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := testFleet(t, fleetConfigs()...)
			live := &plan.NetworkLiveState{
				Networks: map[string]*provider.Network{
					// No lxm managed marker: this is an adoption.
					"vmbr0": {Name: "vmbr0", Type: "bridge", Config: tc.liveConfig},
				},
				ACLs: map[string]*provider.NetworkACL{},
			}
			rec := plan.NewNetworkReconciler()
			np, err := rec.ComputeNetworks(f, live)
			if err != nil {
				t.Fatalf("unmanaged-addressing adoption must not fail, got: %v", err)
			}
			var update *plan.NetworkStep
			for i := range np.Steps {
				if np.Steps[i].Kind == "update_vswitch" && np.Steps[i].Name == "vmbr0" {
					update = &np.Steps[i]
				}
			}
			if update == nil {
				t.Fatalf("expected update_vswitch for vmbr0, got steps: %+v", np.Steps)
			}
			if got := update.NetPut.Config["ipv4.address"]; got != "10.30.0.1/24" {
				t.Errorf("update_vswitch must set the declared subnet, got ipv4.address=%q", got)
			}
		})
	}
}

func TestComputeNetworks_Adoption_RefusesForeignACL(t *testing.T) {
	f := testFleet(t, fleetConfigs()...)
	live := &plan.NetworkLiveState{
		Networks: map[string]*provider.Network{
			// No user.lxm.managed marker -> adoption path; foreign ACL present.
			"vmbr0": {Name: "vmbr0", Config: map[string]string{"ipv4.address": "10.30.0.1/24", "bridge.driver": "native", "security.acls": "handwritten"}},
		},
		ACLs: map[string]*provider.NetworkACL{},
	}
	rec := plan.NewNetworkReconciler()
	_, err := rec.ComputeNetworks(f, live)
	if err == nil || !strings.Contains(err.Error(), "foreign security.acls") {
		t.Fatalf("expected foreign-ACL adoption refusal, got: %v", err)
	}
}

func TestComputeNetworks_Update_NATDrift(t *testing.T) {
	f := testFleet(t, fleetConfigs()...)
	live := &plan.NetworkLiveState{
		Networks: map[string]*provider.Network{
			"vmbr0": {Name: "vmbr0", Config: map[string]string{"user.lxm.managed": "true", "ipv4.address": "10.30.0.1/24", "bridge.driver": "native", "ipv4.nat": "false"}},
		},
		ACLs: map[string]*provider.NetworkACL{},
	}
	rec := plan.NewNetworkReconciler()
	np, err := rec.ComputeNetworks(f, live)
	if err != nil {
		t.Fatalf("ComputeNetworks: %v", err)
	}
	found := false
	for _, s := range np.Steps {
		if s.Kind == "update_vswitch" && s.Name == "vmbr0" {
			found = true
			if s.NetPut.Config["ipv4.nat"] != "true" {
				t.Errorf("expected ipv4.nat reconciled to true, got %v", s.NetPut.Config["ipv4.nat"])
			}
		}
	}
	if !found {
		t.Fatalf("expected update_vswitch for vmbr0")
	}
}

func TestComputeNetworks_GroupRemoval_DetachesACL(t *testing.T) {
	base := &config.Config{
		Schema:    "lxm/config/v2",
		Base:      true,
		VSwitches: []config.VSwitchConfig{{Name: "br0", IPv4: "10.30.0.1/24"}}, // no group
	}
	f := testFleet(t, base)
	live := &plan.NetworkLiveState{
		Networks: map[string]*provider.Network{
			"br0": {Name: "br0", Config: map[string]string{
				"user.lxm.managed":                    "true",
				"ipv4.address":                        "10.30.0.1/24",
				"bridge.driver":                       "native",
				"security.acls":                       "lxm-br0",
				"security.acls.default.egress.action": "reject",
			}},
		},
		ACLs: map[string]*provider.NetworkACL{},
	}
	rec := plan.NewNetworkReconciler()
	np, err := rec.ComputeNetworks(f, live)
	if err != nil {
		t.Fatalf("ComputeNetworks: %v", err)
	}
	found := false
	for _, s := range np.Steps {
		if s.Kind == "update_vswitch" && s.Name == "br0" {
			found = true
			if _, still := s.NetPut.Config["security.acls"]; still {
				t.Errorf("group removal must clear security.acls, got %v", s.NetPut.Config["security.acls"])
			}
			if _, still := s.NetPut.Config["security.acls.default.egress.action"]; still {
				t.Errorf("group removal must clear default egress action")
			}
		}
	}
	if !found {
		t.Fatalf("expected update_vswitch detach for br0")
	}
}

func TestComputeNetworks_UnmanageWarning(t *testing.T) {
	f := testFleet(t, fleetConfigs()...)
	live := &plan.NetworkLiveState{
		Networks: map[string]*provider.Network{
			"ghostbr0": {Name: "ghostbr0", Config: map[string]string{"user.lxm.managed": "true"}},
		},
		ACLs: map[string]*provider.NetworkACL{},
	}
	rec := plan.NewNetworkReconciler()
	np, err := rec.ComputeNetworks(f, live)
	if err != nil {
		t.Fatalf("ComputeNetworks: %v", err)
	}
	if len(np.Warnings) == 0 || !strings.Contains(np.Warnings[0], "left unmanaged") {
		t.Fatalf("expected unmanage warning, got: %v", np.Warnings)
	}
}

func TestComputeNetworks_ACLRuleDrift_Updates(t *testing.T) {
	f := testFleet(t, fleetConfigs()...)
	live := &plan.NetworkLiveState{
		Networks: map[string]*provider.Network{
			"vmbr0": {Name: "vmbr0", Config: map[string]string{"user.lxm.managed": "true", "ipv4.address": "10.30.0.1/24", "bridge.driver": "native"}},
		},
		ACLs: map[string]*provider.NetworkACL{
			// Stale: a rule that no longer belongs.
			"lxm-vmbr0": {
				Name:   "lxm-vmbr0",
				Config: map[string]string{"user.lxm.managed": "true"},
				Egress: []provider.NetworkACLRule{
					{Action: "reject", Source: "10.30.0.0/24", Destination: "10.9.9.0/24", State: "enabled"},
				},
			},
		},
	}
	rec := plan.NewNetworkReconciler()
	np, err := rec.ComputeNetworks(f, live)
	if err != nil {
		t.Fatalf("ComputeNetworks: %v", err)
	}
	found := false
	for _, s := range np.Steps {
		if s.Kind == "update_acl" && s.Name == "lxm-vmbr0" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected update_acl for lxm-vmbr0")
	}
}

func TestComputeNetworks_Noop(t *testing.T) {
	f := testFleet(t, fleetConfigs()...)
	// Build the desired ACL from the compiler so live == desired.
	acls := map[string]*provider.NetworkACL{}
	for _, acl := range network.Compile(f) {
		ingress, egress := network.ACLToAPIRules(acl)
		acls[acl.Name] = &provider.NetworkACL{
			Name:        acl.Name,
			Description: acl.Description,
			Config:      map[string]string{"user.lxm.managed": "true"},
			Ingress:     ingress,
			Egress:      egress,
		}
	}
	live := &plan.NetworkLiveState{
		Networks: map[string]*provider.Network{
			"vmbr0": {Name: "vmbr0", Description: "lxm managed vswitch (group vms)", Config: map[string]string{
				"user.lxm.managed":                     "true",
				"ipv4.address":                         "10.30.0.1/24",
				"bridge.driver":                        "native",
				"ipv4.nat":                             "true",
				"ipv4.dhcp":                            "true",
				"ipv6.address":                         "none",
				"dns.domain":                           "lxd",
				"security.acls":                        "lxm-vmbr0",
				"security.acls.default.ingress.action": "reject",
				"security.acls.default.egress.action":  "reject",
			}},
			"svcbr0": {Name: "svcbr0", Description: "lxm managed vswitch (group services)", Config: map[string]string{
				"user.lxm.managed":                     "true",
				"ipv4.address":                         "10.50.0.1/24",
				"bridge.driver":                        "native",
				"ipv4.nat":                             "true",
				"ipv4.dhcp":                            "true",
				"ipv6.address":                         "none",
				"dns.domain":                           "lxd",
				"security.acls":                        "lxm-svcbr0",
				"security.acls.default.ingress.action": "reject",
				"security.acls.default.egress.action":  "reject",
			}},
		},
		ACLs: acls,
	}
	rec := plan.NewNetworkReconciler()
	np, err := rec.ComputeNetworks(f, live)
	if err != nil {
		t.Fatalf("ComputeNetworks: %v", err)
	}
	if len(np.Steps) != 0 {
		t.Fatalf("expected noop plan, got %d steps: %+v", len(np.Steps), np.Steps)
	}
}

func TestComputeNetworks_NATFalse_FlowsToCreatePayload(t *testing.T) {
	// Regression for the code review finding: nat: false must be accepted and
	// rendered as ipv4.nat=false on the created vswitch.
	boolPtr := func(b bool) *bool { return &b }
	f := testFleet(t, &config.Config{
		Schema:    "lxm/config/v2",
		Base:      true,
		VSwitches: []config.VSwitchConfig{{Name: "routed0", IPv4: "10.30.0.1/24", Group: "routed", NAT: boolPtr(false)}},
	})
	rec := plan.NewNetworkReconciler()
	np, err := rec.ComputeNetworks(f, &plan.NetworkLiveState{Networks: map[string]*provider.Network{}, ACLs: map[string]*provider.NetworkACL{}})
	if err != nil {
		t.Fatalf("ComputeNetworks: %v", err)
	}
	for _, s := range np.Steps {
		if s.Kind == "create_vswitch" && s.Name == "routed0" {
			if s.NetPost.Config["ipv4.nat"] != "false" {
				t.Fatalf("expected ipv4.nat=false, got %q", s.NetPost.Config["ipv4.nat"])
			}
			return
		}
	}
	t.Fatalf("no create_vswitch for routed0")
}

func TestComputeNetworks_ExtensionNotRequiredForUngrouped(t *testing.T) {
	// computeNetworkPlan gates on grouped vswitches; the reconciler itself has
	// no extension dependency. Ungrouped vswitches produce only create_vswitch.
	f := testFleet(t, &config.Config{Schema: "lxm/config/v2", Base: true, VSwitches: []config.VSwitchConfig{{Name: "open0", IPv4: "10.20.0.1/24"}}})
	rec := plan.NewNetworkReconciler()
	np, err := rec.ComputeNetworks(f, &plan.NetworkLiveState{Networks: map[string]*provider.Network{}, ACLs: map[string]*provider.NetworkACL{}})
	if err != nil {
		t.Fatalf("ComputeNetworks: %v", err)
	}
	if len(np.Steps) != 1 || np.Steps[0].Kind != "create_vswitch" {
		t.Fatalf("expected single create_vswitch, got %v", np.Steps)
	}
}

func TestComputeNetworks_Tightened_OnlyWhenAllowsRemoved(t *testing.T) {
	f := testFleet(t, fleetConfigs()...)
	rec := plan.NewNetworkReconciler()

	// Live ACL has the full mutual-policy allow set; desired removes one allow
	// (simulate tightening by making the live ACL richer).
	liveACL := &provider.NetworkACL{
		Name:   "lxm-vmbr0",
		Config: map[string]string{"user.lxm.managed": "true"},
		Egress: []provider.NetworkACLRule{
			{Action: "allow", Source: "10.30.0.0/24", Destination: "10.31.0.0/24", State: "enabled"},
			{Action: "allow", Source: "10.30.0.0/24", Destination: "10.50.0.0/24", State: "enabled"},
			{Action: "reject", Source: "10.30.0.0/24", Destination: "10.9.9.0/24", State: "enabled"},
		},
	}
	np, err := rec.ComputeNetworks(f, &plan.NetworkLiveState{
		Networks: map[string]*provider.Network{
			"vmbr0": {Name: "vmbr0", Description: "lxm managed vswitch (group vms)", Config: map[string]string{"user.lxm.managed": "true", "ipv4.address": "10.30.0.1/24", "bridge.driver": "native"}},
		},
		ACLs: map[string]*provider.NetworkACL{"lxm-vmbr0": liveACL},
	})
	if err != nil {
		t.Fatalf("ComputeNetworks: %v", err)
	}
	for _, s := range np.Steps {
		if s.Kind == "update_acl" && s.Name == "lxm-vmbr0" {
			if !s.Tightened {
				t.Fatalf("expected Tightened=true when an allow was removed")
			}
			return
		}
	}
	t.Fatalf("expected update_acl step")
}

func TestComputeNetworks_NotTightened_OnWidening(t *testing.T) {
	f := testFleet(t, fleetConfigs()...)
	rec := plan.NewNetworkReconciler()

	// Live ACL is missing an allow that desired adds -> widening, not tightening.
	liveACL := &provider.NetworkACL{
		Name:   "lxm-vmbr0",
		Config: map[string]string{"user.lxm.managed": "true"},
		Egress: []provider.NetworkACLRule{
			{Action: "allow", Source: "10.30.0.0/24", Destination: "0.0.0.0/0", State: "enabled"},
		},
	}
	np, err := rec.ComputeNetworks(f, &plan.NetworkLiveState{
		Networks: map[string]*provider.Network{
			"vmbr0": {Name: "vmbr0", Description: "lxm managed vswitch (group vms)", Config: map[string]string{"user.lxm.managed": "true", "ipv4.address": "10.30.0.1/24", "bridge.driver": "native"}},
		},
		ACLs: map[string]*provider.NetworkACL{"lxm-vmbr0": liveACL},
	})
	if err != nil {
		t.Fatalf("ComputeNetworks: %v", err)
	}
	for _, s := range np.Steps {
		if s.Kind == "update_acl" && s.Name == "lxm-vmbr0" {
			if s.Tightened {
				t.Fatalf("expected Tightened=false for a widening update")
			}
			return
		}
	}
	t.Fatalf("expected update_acl step")
}

func TestComputeNetworks_UnmanagedACL_OverwriteWarning(t *testing.T) {
	f := testFleet(t, fleetConfigs()...)
	rec := plan.NewNetworkReconciler()
	// Hand-created ACL (no lxm marker) with stale rules.
	liveACL := &provider.NetworkACL{
		Name:   "lxm-vmbr0",
		Config: map[string]string{},
		Egress: []provider.NetworkACLRule{{Action: "reject", Source: "10.30.0.0/24", Destination: "10.9.9.0/24", State: "enabled"}},
	}
	np, err := rec.ComputeNetworks(f, &plan.NetworkLiveState{
		Networks: map[string]*provider.Network{
			"vmbr0": {Name: "vmbr0", Description: "lxm managed vswitch (group vms)", Config: map[string]string{"user.lxm.managed": "true", "ipv4.address": "10.30.0.1/24", "bridge.driver": "native"}},
		},
		ACLs: map[string]*provider.NetworkACL{"lxm-vmbr0": liveACL},
	})
	if err != nil {
		t.Fatalf("ComputeNetworks: %v", err)
	}
	found := false
	for _, w := range np.Warnings {
		if strings.Contains(w, "without the lxm managed marker") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected overwrite warning for unmanaged ACL, got: %v", np.Warnings)
	}
}

func TestComputeNetworks_OrphanedACL_AnnotatedAndWarned(t *testing.T) {
	// Group removed: the orphaned lxm ACL's description must be annotated, and
	// an lxm ACL whose vswitch vanished entirely must be surfaced as a warning.
	ungrouped := testFleet(t, &config.Config{
		Schema:    "lxm/config/v2",
		Base:      true,
		VSwitches: []config.VSwitchConfig{{Name: "br0", IPv4: "10.30.0.1/24"}}, // group removed
	})
	rec := plan.NewNetworkReconciler()
	np, err := rec.ComputeNetworks(ungrouped, &plan.NetworkLiveState{
		Networks: map[string]*provider.Network{
			"br0": {Name: "br0", Description: "lxm managed vswitch (group vms)", Config: map[string]string{"user.lxm.managed": "true", "ipv4.address": "10.30.0.1/24", "bridge.driver": "native", "security.acls": "lxm-br0"}},
		},
		ACLs: map[string]*provider.NetworkACL{
			"lxm-br0":   {Name: "lxm-br0", Config: map[string]string{"user.lxm.managed": "true"}, Description: "lxm managed policy for vswitch br0 (group vms)"},
			"lxm-ghost": {Name: "lxm-ghost", Config: map[string]string{"user.lxm.managed": "true"}},
		},
	})
	if err != nil {
		t.Fatalf("ComputeNetworks: %v", err)
	}
	annotated := false
	for _, s := range np.Steps {
		if s.Kind == "update_acl" && s.Name == "lxm-br0" {
			if !strings.Contains(s.ACLPut.Description, "unattached") {
				t.Fatalf("orphaned ACL description not annotated: %q", s.ACLPut.Description)
			}
			annotated = true
		}
	}
	if !annotated {
		t.Fatalf("expected update_acl annotation for orphaned lxm-br0")
	}
	ghostWarned := false
	for _, w := range np.Warnings {
		if strings.Contains(w, "lxm-ghost") && strings.Contains(w, "left unmanaged") {
			ghostWarned = true
		}
	}
	if !ghostWarned {
		t.Fatalf("expected orphaned-ACL warning, got: %v", np.Warnings)
	}
}

func TestComputeNetworks_SecurityACLs_OrderInsensitive(t *testing.T) {
	// The live security.acls may be ordered differently from lxm's sorted
	// desired form (foreign ACL appended by an operator, or LXD reordering);
	// this must NOT cause a perpetual update_vswitch churn.
	f := testFleet(t, fleetConfigs()...)
	rec := plan.NewNetworkReconciler()
	np, err := rec.ComputeNetworks(f, &plan.NetworkLiveState{
		Networks: map[string]*provider.Network{
			"vmbr0": {Name: "vmbr0", Description: "lxm managed vswitch (group vms)", Config: map[string]string{
				"user.lxm.managed":                     "true",
				"ipv4.address":                         "10.30.0.1/24",
				"bridge.driver":                        "native",
				"ipv4.nat":                             "true",
				"ipv4.dhcp":                            "true",
				"ipv6.address":                         "none",
				"dns.domain":                           "lxd",
				"security.acls":                        "handwritten,lxm-vmbr0", // foreign first
				"security.acls.default.ingress.action": "reject",
				"security.acls.default.egress.action":  "reject",
			}},
		},
		ACLs: map[string]*provider.NetworkACL{},
	})
	if err != nil {
		t.Fatalf("ComputeNetworks: %v", err)
	}
	for _, s := range np.Steps {
		if s.Kind == "update_vswitch" && s.Name == "vmbr0" {
			t.Fatalf("security.acls order must not cause update churn")
		}
	}
}

func TestPlan_VSwitch_OVN_CreationAndParentUplink(t *testing.T) {
	ovnCfg := &config.Config{
		Schema: "lxm/config/v2",
		Base:   true,
		VSwitches: []config.VSwitchConfig{
			{
				Name:   "ovnbr0",
				Type:   "ovn",
				Parent: "uplinkbr0",
				IPv4:   "10.60.0.1/24",
				Group:  "ovnservices",
			},
		},
	}
	f := testFleet(t, ovnCfg)
	rec := plan.NewNetworkReconciler()
	np, err := rec.ComputeNetworks(f, &plan.NetworkLiveState{
		Networks: map[string]*provider.Network{},
		ACLs:     map[string]*provider.NetworkACL{},
	})
	if err != nil {
		t.Fatalf("ComputeNetworks OVN: %v", err)
	}

	var foundOVN bool
	for _, s := range np.Steps {
		if s.Kind == "create_vswitch" && s.Name == "ovnbr0" {
			foundOVN = true
			if s.NetPost.Type != "ovn" {
				t.Errorf("expected NetPost.Type=ovn, got %q", s.NetPost.Type)
			}
			if s.NetPost.Config["network"] != "uplinkbr0" {
				t.Errorf("expected NetPost.Config[network]=uplinkbr0, got %q", s.NetPost.Config["network"])
			}
			if s.NetPost.Config["ipv4.address"] != "10.60.0.1/24" {
				t.Errorf("expected NetPost.Config[ipv4.address]=10.60.0.1/24, got %q", s.NetPost.Config["ipv4.address"])
			}
			if s.NetPost.Config["security.acls"] != "lxm-ovnbr0" {
				t.Errorf("expected NetPost.Config[security.acls]=lxm-ovnbr0, got %q", s.NetPost.Config["security.acls"])
			}
		}
	}
	if !foundOVN {
		t.Fatalf("expected create_vswitch step for ovnbr0")
	}
}

func TestPlan_VSwitch_OVN_ImmutableDrift(t *testing.T) {
	// If live network is type 'bridge' but desired is 'ovn', network type cannot be changed in-place
	ovnCfg := &config.Config{
		Schema: "lxm/config/v2",
		Base:   true,
		VSwitches: []config.VSwitchConfig{
			{
				Name:   "ovnbr0",
				Type:   "ovn",
				Parent: "uplinkbr0",
				IPv4:   "10.60.0.1/24",
				Group:  "ovnservices",
			},
		},
	}
	f := testFleet(t, ovnCfg)
	rec := plan.NewNetworkReconciler()
	_, err := rec.ComputeNetworks(f, &plan.NetworkLiveState{
		Networks: map[string]*provider.Network{
			"ovnbr0": {
				Name:   "ovnbr0",
				Type:   "bridge", // Live is bridge, desired is OVN
				Config: map[string]string{"user.lxm.managed": "true"},
			},
		},
		ACLs: map[string]*provider.NetworkACL{},
	})
	if err == nil {
		t.Fatal("expected error on immutable network type change from bridge to ovn, got nil")
	}
	if !strings.Contains(err.Error(), "type change") && !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("unexpected error message: %v", err)
	}
}

func TestPlan_VSwitch_OVN_ParentDrift_Error(t *testing.T) {
	ovnCfg := &config.Config{
		Schema: "lxm/config/v2",
		Base:   true,
		VSwitches: []config.VSwitchConfig{
			{
				Name:   "ovnbr0",
				Type:   "ovn",
				Parent: "uplinkbr1", // Desired parent changed
				IPv4:   "10.60.0.1/24",
				Group:  "ovnservices",
			},
		},
	}
	f := testFleet(t, ovnCfg)
	rec := plan.NewNetworkReconciler()
	_, err := rec.ComputeNetworks(f, &plan.NetworkLiveState{
		Networks: map[string]*provider.Network{
			"ovnbr0": {
				Name: "ovnbr0",
				Type: "ovn",
				Config: map[string]string{
					"user.lxm.managed": "true",
					"network":          "uplinkbr0", // Live parent
					"ipv4.address":     "10.60.0.1/24",
				},
			},
		},
		ACLs: map[string]*provider.NetworkACL{},
	})
	if err == nil || !strings.Contains(err.Error(), "uplink parent change") {
		t.Fatalf("expected immutable uplink parent drift error, got: %v", err)
	}
}

func TestPlan_VSwitch_OVN_MTU_Update(t *testing.T) {
	ovnCfg := &config.Config{
		Schema: "lxm/config/v2",
		Base:   true,
		VSwitches: []config.VSwitchConfig{
			{
				Name:   "ovnbr0",
				Type:   "ovn",
				Parent: "uplinkbr0",
				IPv4:   "10.60.0.1/24",
				Group:  "ovnservices",
				MTU:    1400,
			},
		},
	}
	f := testFleet(t, ovnCfg)
	rec := plan.NewNetworkReconciler()
	np, err := rec.ComputeNetworks(f, &plan.NetworkLiveState{
		Networks: map[string]*provider.Network{
			"ovnbr0": {
				Name:        "ovnbr0",
				Type:        "ovn",
				Description: "lxm managed vswitch (group ovnservices)",
				Config: map[string]string{
					"user.lxm.managed": "true",
					"network":          "uplinkbr0",
					"ipv4.address":     "10.60.0.1/24",
					"bridge.mtu":       "1442", // Live MTU
					"security.acls":    "lxm-ovnbr0",
				},
			},
		},
		ACLs: map[string]*provider.NetworkACL{
			"lxm-ovnbr0": {Name: "lxm-ovnbr0"},
		},
	})
	if err != nil {
		t.Fatalf("ComputeNetworks: %v", err)
	}

	var foundUpdate bool
	for _, s := range np.Steps {
		if s.Kind == "update_vswitch" && s.Name == "ovnbr0" {
			foundUpdate = true
			if s.NetPut.Config["bridge.mtu"] != "1400" {
				t.Errorf("expected updated bridge.mtu=1400, got %q", s.NetPut.Config["bridge.mtu"])
			}
		}
	}
	if !foundUpdate {
		t.Fatalf("expected update_vswitch step for MTU change: %+v", np.Steps)
	}
}

func TestPlan_VSwitch_Bridge_MTU(t *testing.T) {
	bridgeCfg := &config.Config{
		Schema: "lxm/config/v2",
		Base:   true,
		VSwitches: []config.VSwitchConfig{
			{
				Name: "br0",
				Type: "bridge",
				IPv4: "10.30.0.1/24",
				MTU:  1400,
			},
		},
	}
	f := testFleet(t, bridgeCfg)
	rec := plan.NewNetworkReconciler()
	np, err := rec.ComputeNetworks(f, &plan.NetworkLiveState{})
	if err != nil {
		t.Fatalf("ComputeNetworks: %v", err)
	}

	if len(np.Steps) != 1 || np.Steps[0].Kind != "create_vswitch" {
		t.Fatalf("expected 1 create_vswitch step, got: %+v", np.Steps)
	}
	if np.Steps[0].NetPost.Config["bridge.mtu"] != "1400" {
		t.Errorf("expected bridge.mtu=1400 on bridge create, got %q", np.Steps[0].NetPost.Config["bridge.mtu"])
	}
}

func TestPlan_VSwitch_MTU_Removal_ClearsConfig(t *testing.T) {
	ovnCfg := &config.Config{
		Schema: "lxm/config/v2",
		Base:   true,
		VSwitches: []config.VSwitchConfig{
			{
				Name:   "ovnbr0",
				Type:   "ovn",
				Parent: "uplinkbr0",
				IPv4:   "10.60.0.1/24",
				Group:  "ovnservices",
				// MTU omitted (0)
			},
		},
	}
	f := testFleet(t, ovnCfg)
	rec := plan.NewNetworkReconciler()
	np, err := rec.ComputeNetworks(f, &plan.NetworkLiveState{
		Networks: map[string]*provider.Network{
			"ovnbr0": {
				Name:        "ovnbr0",
				Type:        "ovn",
				Description: "lxm managed vswitch (group ovnservices)",
				Config: map[string]string{
					"user.lxm.managed": "true",
					"network":          "uplinkbr0",
					"ipv4.address":     "10.60.0.1/24",
					"bridge.mtu":       "1400", // Stale live MTU
					"security.acls":    "lxm-ovnbr0",
				},
			},
		},
		ACLs: map[string]*provider.NetworkACL{
			"lxm-ovnbr0": {Name: "lxm-ovnbr0"},
		},
	})
	if err != nil {
		t.Fatalf("ComputeNetworks: %v", err)
	}

	var foundUpdate bool
	for _, s := range np.Steps {
		if s.Kind == "update_vswitch" && s.Name == "ovnbr0" {
			foundUpdate = true
			if _, exists := s.NetPut.Config["bridge.mtu"]; exists {
				t.Errorf("expected bridge.mtu to be deleted from desired config, but found %q", s.NetPut.Config["bridge.mtu"])
			}
		}
	}
	if !foundUpdate {
		t.Fatalf("expected update_vswitch step to clear stale MTU: %+v", np.Steps)
	}
}

func TestPlan_VSwitch_OVN_AutoResolve_DNS(t *testing.T) {
	ovnCfg := &config.Config{
		Schema: "lxm/config/v2",
		Base:   true,
		VSwitches: []config.VSwitchConfig{
			{
				Name:   "ovnbr0",
				Type:   "ovn",
				Parent: "lxdbr0",
				IPv4:   "10.70.0.1/24",
				Group:  "web",
			},
		},
	}
	f := testFleet(t, ovnCfg)
	rec := plan.NewNetworkReconciler()
	np, err := rec.ComputeNetworks(f, &plan.NetworkLiveState{
		Networks: map[string]*provider.Network{
			"lxdbr0": {
				Name: "lxdbr0",
				Type: "bridge",
				Config: map[string]string{
					"ipv4.address": "10.171.13.1/24",
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("ComputeNetworks: %v", err)
	}

	// Verify that ACL was compiled with the DNS resolver port guards
	if len(np.Steps) == 0 {
		t.Fatalf("expected steps, got none")
	}

	// Observation 4.2: Verify input fleet was not mutated
	if len(f.VSwitches[0].DNSResolvers) != 0 {
		t.Errorf("expected input fleet vswitch DNSResolvers to remain unmutated (len 0), got %v", f.VSwitches[0].DNSResolvers)
	}

	for _, s := range np.Steps {
		if s.Kind == "create_acl" && s.Name == "lxm-ovnbr0" {
			hasTCPGuard := false
			for _, r := range s.ACLPost.Egress {
				if r.Destination == "10.171.13.1/32" && r.Protocol == "tcp" && r.DestinationPort == "1-52,54-65535" {
					hasTCPGuard = true
				}
			}
			if !hasTCPGuard {
				t.Errorf("expected DNS port guard in created ACL for 10.171.13.1/32, got egress: %+v", s.ACLPost.Egress)
			}
		}
	}
}

func TestPlan_VSwitch_Adopted_Preserves_Foreign_Bridge_MTU(t *testing.T) {
	ovnCfg := &config.Config{
		Schema: "lxm/config/v2",
		Base:   true,
		VSwitches: []config.VSwitchConfig{
			{
				Name:  "br0",
				Type:  "bridge",
				IPv4:  "10.60.0.1/24",
				Group: "services",
				// MTU omitted (0)
			},
		},
	}
	f := testFleet(t, ovnCfg)
	rec := plan.NewNetworkReconciler()
	np, err := rec.ComputeNetworks(f, &plan.NetworkLiveState{
		Networks: map[string]*provider.Network{
			"br0": {
				Name:        "br0",
				Type:        "bridge",
				Description: "external adopted bridge",
				Config: map[string]string{
					// user.lxm.managed NOT true (adopted network)
					"bridge.driver": "native",
					"ipv4.address":  "10.60.0.1/24",
					"ipv4.dhcp":     "true",
					"ipv4.nat":      "true",
					"ipv6.address":  "none",
					"dns.domain":    "lxd",
					"bridge.mtu":    "9000", // Foreign MTU
					"security.acls": "lxm-br0",
				},
			},
		},
		ACLs: map[string]*provider.NetworkACL{
			"lxm-br0": {Name: "lxm-br0"},
		},
	})
	if err != nil {
		t.Fatalf("ComputeNetworks: %v", err)
	}

	for _, s := range np.Steps {
		if s.Kind == "update_vswitch" && s.Name == "br0" {
			if s.NetPut.Config["bridge.mtu"] != "9000" {
				t.Errorf("expected foreign bridge.mtu 9000 to be preserved, got %q", s.NetPut.Config["bridge.mtu"])
			}
		}
	}
}

func TestPlan_VSwitch_OVN_DNS_Derivation_Nameservers_And_Volatile(t *testing.T) {
	t.Run("derived from vswitch dns.nameservers config", func(t *testing.T) {
		cfg := &config.Config{
			Schema: "lxm/config/v2",
			Base:   true,
			VSwitches: []config.VSwitchConfig{
				{
					Name:   "ovnbr0",
					Type:   "ovn",
					Parent: "lxdbr0",
					IPv4:   "10.70.0.1/24",
					Group:  "web",
					Config: map[string]string{
						"dns.nameservers": "10.20.0.53, 10.20.0.54",
					},
				},
			},
		}
		f := testFleet(t, cfg)
		rec := plan.NewNetworkReconciler()
		np, err := rec.ComputeNetworks(f, &plan.NetworkLiveState{
			Networks: map[string]*provider.Network{
				"lxdbr0": {
					Name: "lxdbr0",
					Type: "bridge",
					Config: map[string]string{
						"ipv4.address": "10.171.13.1/24",
					},
				},
			},
		})
		if err != nil {
			t.Fatalf("ComputeNetworks: %v", err)
		}

		for _, s := range np.Steps {
			if s.Kind == "create_acl" && s.Name == "lxm-ovnbr0" {
				has53 := false
				has54 := false
				for _, r := range s.ACLPost.Egress {
					if r.Destination == "10.20.0.53/32" && r.Protocol == "tcp" {
						has53 = true
					}
					if r.Destination == "10.20.0.54/32" && r.Protocol == "tcp" {
						has54 = true
					}
				}
				if !has53 || !has54 {
					t.Errorf("expected DNS port guards for both nameservers, got: %+v", s.ACLPost.Egress)
				}
			}
		}
	})

	t.Run("derived from parent volatile.network.ipv4.address when auto", func(t *testing.T) {
		cfg := &config.Config{
			Schema: "lxm/config/v2",
			Base:   true,
			VSwitches: []config.VSwitchConfig{
				{
					Name:   "ovnbr0",
					Type:   "ovn",
					Parent: "dynamicbr0",
					IPv4:   "10.70.0.1/24",
					Group:  "web",
				},
			},
		}
		f := testFleet(t, cfg)
		rec := plan.NewNetworkReconciler()
		np, err := rec.ComputeNetworks(f, &plan.NetworkLiveState{
			Networks: map[string]*provider.Network{
				"dynamicbr0": {
					Name: "dynamicbr0",
					Type: "bridge",
					Config: map[string]string{
						"ipv4.address":                  "auto",
						"volatile.network.ipv4.address": "10.99.0.1/24",
					},
				},
			},
		})
		if err != nil {
			t.Fatalf("ComputeNetworks: %v", err)
		}

		for _, s := range np.Steps {
			if s.Kind == "create_acl" && s.Name == "lxm-ovnbr0" {
				hasGuard := false
				for _, r := range s.ACLPost.Egress {
					if r.Destination == "10.99.0.1/32" && r.Protocol == "tcp" {
						hasGuard = true
					}
				}
				if !hasGuard {
					t.Errorf("expected DNS port guard for 10.99.0.1/32, got: %+v", s.ACLPost.Egress)
				}
			}
		}
	})

	t.Run("internet:false warning when unable to derive uplink resolver", func(t *testing.T) {
		fls := false
		m := &config.Config{
			Schema: "lxm/config/v2",
			Base:   true,
			VSwitches: []config.VSwitchConfig{
				{
					Name:     "ovn-isolated",
					Type:     "ovn",
					Parent:   "unknownbr0",
					IPv4:     "10.80.0.1/24",
					Group:    "isolated",
					Internet: &fls,
				},
			},
		}

		f := testFleet(t, m)
		rec := plan.NewNetworkReconciler()
		np, err := rec.ComputeNetworks(f, &plan.NetworkLiveState{
			Networks: map[string]*provider.Network{},
		})
		if err != nil {
			t.Fatalf("ComputeNetworks: %v", err)
		}

		hasWarn := false
		for _, w := range np.Warnings {
			if strings.Contains(w, "internet: false on OVN but unable to derive uplink DNS resolver") {
				hasWarn = true
				break
			}
		}
		if !hasWarn {
			t.Errorf("expected warning for unresolvable uplink on internet:false OVN, got: %v", np.Warnings)
		}
	})

	t.Run("ovn config passthrough preserves dns.nameservers and custom keys", func(t *testing.T) {
		m := &config.Config{
			Schema: "lxm/config/v2",
			VSwitches: []config.VSwitchConfig{
				{
					Name:   "ovn-passthrough",
					Type:   "ovn",
					Parent: "lxdbr0",
					IPv4:   "10.80.0.1/24",
					Group:  "iso",
					Config: map[string]string{
						"dns.nameservers": "10.80.0.10,10.80.0.11",
						"custom.key":      "custom-val",
					},
				},
			},
		}

		f := testFleet(t, m)
		rec := plan.NewNetworkReconciler()
		np, err := rec.ComputeNetworks(f, &plan.NetworkLiveState{
			Networks: map[string]*provider.Network{},
		})
		if err != nil {
			t.Fatalf("ComputeNetworks: %v", err)
		}

		var createStep *plan.NetworkStep
		for i := range np.Steps {
			if np.Steps[i].Kind == "create_vswitch" && np.Steps[i].Name == "ovn-passthrough" {
				createStep = &np.Steps[i]
				break
			}
		}
		if createStep == nil {
			t.Fatal("expected create_vswitch step for ovn-passthrough")
		}
		if createStep.NetPost == nil || createStep.NetPost.Config == nil {
			t.Fatal("expected non-nil NetPost.Config")
		}

		if got := createStep.NetPost.Config["dns.nameservers"]; got != "10.80.0.10,10.80.0.11" {
			t.Errorf("expected dns.nameservers to be preserved, got %q", got)
		}
		if got := createStep.NetPost.Config["custom.key"]; got != "custom-val" {
			t.Errorf("expected custom.key to be preserved, got %q", got)
		}
	})

	t.Run("vswitch update reconciles config passthrough additively", func(t *testing.T) {
		m := &config.Config{
			Schema: "lxm/config/v2",
			VSwitches: []config.VSwitchConfig{
				{
					Name:  "webbr0",
					IPv4:  "10.70.0.1/24",
					Group: "web",
					Config: map[string]string{
						"dns.nameservers": "10.80.0.10",
						"custom.new":      "new-val",
					},
				},
			},
		}

		f := testFleet(t, m)
		rec := plan.NewNetworkReconciler()
		np, err := rec.ComputeNetworks(f, &plan.NetworkLiveState{
			Networks: map[string]*provider.Network{
				"webbr0": {
					Name:    "webbr0",
					Type:    "bridge",
					Managed: true,
					Status:  "Created",
					Config: map[string]string{
						"ipv4.address":     "10.70.0.1/24",
						"ipv4.nat":         "true",
						"ipv6.address":     "none",
						"dns.domain":       "lxd",
						"user.lxm.managed": "true",
						"security.acls":    "lxm-webbr0",
						"dns.nameservers":  "1.1.1.1",
						"custom.unmanaged": "keep-this",
					},
				},
			},
			ACLs: map[string]*provider.NetworkACL{
				"lxm-webbr0": {
					Name: "lxm-webbr0",
				},
			},
		})
		if err != nil {
			t.Fatalf("ComputeNetworks: %v", err)
		}

		var updateStep *plan.NetworkStep
		for i := range np.Steps {
			if np.Steps[i].Kind == "update_vswitch" && np.Steps[i].Name == "webbr0" {
				updateStep = &np.Steps[i]
				break
			}
		}
		if updateStep == nil {
			t.Fatal("expected update_vswitch step for webbr0")
		}
		if updateStep.NetPut == nil || updateStep.NetPut.Config == nil {
			t.Fatal("expected non-nil NetPut.Config")
		}

		// Config in NetPut should have updated dns.nameservers, added custom.new, and kept custom.unmanaged
		if got := updateStep.NetPut.Config["dns.nameservers"]; got != "10.80.0.10" {
			t.Errorf("expected dns.nameservers to be updated to 10.80.0.10, got %q", got)
		}
		if got := updateStep.NetPut.Config["custom.new"]; got != "new-val" {
			t.Errorf("expected custom.new to be new-val, got %q", got)
		}
		if got := updateStep.NetPut.Config["custom.unmanaged"]; got != "keep-this" {
			t.Errorf("expected custom.unmanaged to be preserved, got %q", got)
		}
	})
}

func TestComputeNetworks_AbsentVSwitchInSameGroup_NoNilCIDRRules(t *testing.T) {
	// An active OVN vswitch needing DNS auto-derivation sharing a group with an absent vswitch
	conf := &config.Config{
		Schema: "lxm/config/v2",
		Base:   true,
		VSwitches: []config.VSwitchConfig{
			{Name: "ovn-active", Type: "ovn", IPv4: "10.70.0.1/24", Group: "shared-grp", Parent: "incusbr0"},
			{Name: "ovn-absent", Status: "absent", Group: "shared-grp"},
		},
	}
	f, err := network.Union([]*config.Config{conf})
	if err != nil {
		t.Fatalf("Union error: %v", err)
	}

	live := &plan.NetworkLiveState{
		Networks: map[string]*provider.Network{
			"incusbr0": {
				Name: "incusbr0",
				Config: map[string]string{
					"ipv4.address": "10.0.3.1/24",
				},
			},
		},
		ACLs: map[string]*provider.NetworkACL{},
	}

	rec := plan.NewNetworkReconciler()
	np, err := rec.ComputeNetworks(f, live)
	if err != nil {
		t.Fatalf("ComputeNetworks error: %v", err)
	}

	var aclRulesChecked int
	for _, step := range np.Steps {
		var egress, ingress []provider.NetworkACLRule
		if step.ACLPost != nil {
			egress = step.ACLPost.Egress
			ingress = step.ACLPost.Ingress
		} else if step.ACLPut != nil {
			egress = step.ACLPut.Egress
			ingress = step.ACLPut.Ingress
		}
		for _, rule := range egress {
			aclRulesChecked++
			if strings.Contains(rule.Source, "<nil>") || strings.Contains(rule.Destination, "<nil>") {
				t.Fatalf("found <nil> in egress ACL rule: %+v", rule)
			}
		}
		for _, rule := range ingress {
			aclRulesChecked++
			if strings.Contains(rule.Source, "<nil>") || strings.Contains(rule.Destination, "<nil>") {
				t.Fatalf("found <nil> in ingress ACL rule: %+v", rule)
			}
		}
	}
	if aclRulesChecked == 0 {
		t.Fatalf("expected to check ACL rules, but none were found in plan steps")
	}
}
