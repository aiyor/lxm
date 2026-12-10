package config_test

import (
	"os"
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/config"
)

func boolPtr(b bool) *bool { return &b }

func TestValidateVSwitch_Valid(t *testing.T) {
	c := &config.Config{
		Name:  "box1",
		Image: "ubuntu:24.04",
		VSwitches: []config.VSwitchConfig{
			{Name: "vmbr0", IPv4: "10.30.0.1/24", Group: "vms"},
		},
	}
	if err := c.Validate(""); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidateVSwitch_NotFirstUsableHost(t *testing.T) {
	// 10.10.50.1/16 matches the old ".1 suffix" regex but is not the first
	// usable host of 10.10.0.0/16 (§2.1 review finding).
	c := &config.Config{
		Name:  "box1",
		Image: "ubuntu:24.04",
		VSwitches: []config.VSwitchConfig{
			{Name: "vmbr0", IPv4: "10.10.50.1/16", Group: "vms"},
		},
	}
	err := c.Validate("")
	if err == nil || !strings.Contains(err.Error(), "first usable host") {
		t.Fatalf("expected first-usable-host error, got: %v", err)
	}
}

func TestValidateVSwitch_MaskBounds(t *testing.T) {
	for _, bad := range []string{"10.0.0.1/7", "10.0.0.1/30", "10.0.0.1/32"} {
		c := &config.Config{Name: "box1", VSwitches: []config.VSwitchConfig{{Name: "br", IPv4: bad, Group: "g"}}}
		if err := c.Validate(""); err == nil {
			t.Fatalf("expected mask-bound error for %s", bad)
		}
	}
	// /8 and /29 are accepted.
	for _, ok := range []string{"10.0.0.1/8", "10.0.0.1/29"} {
		c := &config.Config{Name: "box1", Image: "ubuntu:24.04", VSwitches: []config.VSwitchConfig{{Name: "br", IPv4: ok, Group: "g"}}}
		if err := c.Validate(""); err != nil {
			t.Fatalf("unexpected error for %s: %v", ok, err)
		}
	}
}

func TestValidateVSwitch_IdenticalDuplicate_Allowed(t *testing.T) {
	// Design §5/§7.2: identical redeclarations deduplicate at the fleet union;
	// they must not fail per-tree validation. Conflicting redeclarations are
	// likewise resolved (with file attribution) at the union — see
	// TestUnion_BaseLeafConflict.
	c := &config.Config{
		Name:  "box1",
		Image: "ubuntu:24.04",
		VSwitches: []config.VSwitchConfig{
			{Name: "vmbr0", IPv4: "10.30.0.1/24", Group: "vms"},
			{Name: "vmbr0", IPv4: "10.30.0.1/24", Group: "vms"},
		},
	}
	if err := c.Validate(""); err != nil {
		t.Fatalf("identical redeclaration must validate, got: %v", err)
	}
}

func TestValidateVSwitch_SubnetOverlap(t *testing.T) {
	c := &config.Config{
		Name:  "box1",
		Image: "ubuntu:24.04",
		VSwitches: []config.VSwitchConfig{
			{Name: "br0", IPv4: "10.30.0.1/24"},
			{Name: "br1", IPv4: "10.30.0.1/23"},
		},
	}
	if err := c.Validate(""); err == nil || !strings.Contains(err.Error(), "overlaps") {
		t.Fatalf("expected overlap error, got: %v", err)
	}
}

func TestValidateVSwitch_InternetWithoutGroup(t *testing.T) {
	c := &config.Config{
		Name:  "box1",
		Image: "ubuntu:24.04",
		VSwitches: []config.VSwitchConfig{
			{Name: "br0", IPv4: "10.30.0.1/24", Internet: boolPtr(false)},
		},
	}
	if err := c.Validate(""); err == nil || !strings.Contains(err.Error(), "requires a group") {
		t.Fatalf("expected internet-without-group error, got: %v", err)
	}
}

func TestValidateVSwitch_NATFalse_Allowed(t *testing.T) {
	// Regression for the code review finding: nat: false is a documented,
	// CUE-valid configuration (§2.1) and must not be rejected.
	c := &config.Config{
		Name:  "box1",
		Image: "ubuntu:24.04",
		VSwitches: []config.VSwitchConfig{
			{Name: "vmbr0", IPv4: "10.30.0.1/24", Group: "vms", NAT: boolPtr(false)},
		},
	}
	if err := c.Validate(""); err != nil {
		t.Fatalf("unexpected error for nat: false: %v", err)
	}
}

func TestValidateVSwitch_NATTrueAndNil_Allowed(t *testing.T) {
	for _, nat := range []*bool{boolPtr(true), nil} {
		c := &config.Config{
			Name:  "box1",
			Image: "ubuntu:24.04",
			VSwitches: []config.VSwitchConfig{
				{Name: "vmbr0", IPv4: "10.30.0.1/24", Group: "vms", NAT: nat},
			},
		}
		if err := c.Validate(""); err != nil {
			t.Fatalf("unexpected error for nat=%v: %v", nat, err)
		}
	}
}

func TestValidateNetworkPolicy_InvalidInternalCIDR(t *testing.T) {
	c := &config.Config{
		Name:  "box1",
		Image: "ubuntu:24.04",
		NetworkPolicy: &config.NetworkPolicy{
			InternalCIDRs: []string{"not-a-cidr"},
		},
	}
	if err := c.Validate(""); err == nil || !strings.Contains(err.Error(), "invalid CIDR") {
		t.Fatalf("expected invalid-CIDR error, got: %v", err)
	}
}

func TestValidateVSwitch_IPv6Rejected(t *testing.T) {
	c := &config.Config{
		Name:  "box1",
		Image: "ubuntu:24.04",
		VSwitches: []config.VSwitchConfig{
			{Name: "br0", IPv4: "2001:db8::1/64", Group: "g"},
		},
	}
	if err := c.Validate(""); err == nil {
		t.Fatalf("expected IPv6 rejection (v1 lock)")
	}
}

func TestLoadConfig_VSwitchDefaultsNormalized(t *testing.T) {
	dir := t.TempDir()
	base := `schema: lxm/config/v2
base: true
vswitches:
  - name: vmbr0
    ipv4: 10.30.0.1/24
    group: vms
`
	leaf := `schema: lxm/config/v2
include: [_base.yaml]
name: box1
`
	if err := writeFile(dir+"/_base.yaml", base); err != nil {
		t.Fatal(err)
	}
	if err := writeFile(dir+"/leaf.yaml", leaf); err != nil {
		t.Fatal(err)
	}

	conf, err := config.LoadConfig(dir + "/leaf.yaml")
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if len(conf.VSwitches) != 1 {
		t.Fatalf("expected 1 vswitch, got %d", len(conf.VSwitches))
	}
	vs := conf.VSwitches[0]
	if vs.Type != "bridge" {
		t.Errorf("expected default type bridge, got %q", vs.Type)
	}
	if vs.Driver != "native" {
		t.Errorf("expected default driver native, got %q", vs.Driver)
	}
	if vs.IPv6 != "none" {
		t.Errorf("expected default ipv6 none, got %q", vs.IPv6)
	}
	if vs.NAT == nil || !*vs.NAT {
		t.Errorf("expected default nat true")
	}
	if vs.Internet == nil || !*vs.Internet {
		t.Errorf("expected default internet true")
	}
	if vs.IPv4 != "10.30.0.1/24" {
		t.Errorf("expected ipv4 preserved as gateway form, got %q", vs.IPv4)
	}
}

func writeFile(path, content string) error {
	return os.WriteFile(path, []byte(content), 0644)
}

func TestLoadConfig_IdenticalRedeclaration_Dedups(t *testing.T) {
	// D1 end-to-end: base declares vmbr0, leaf redeclares it identically —
	// LoadConfig must succeed and the merged config must carry a single entry
	// that the fleet union then dedups.
	dir := t.TempDir()
	if err := writeFile(dir+"/_base.yaml", `schema: lxm/config/v2
base: true
vswitches:
  - name: vmbr0
    ipv4: 10.30.0.1/24
    group: vms
`); err != nil {
		t.Fatal(err)
	}
	if err := writeFile(dir+"/leaf.yaml", `schema: lxm/config/v2
include: [_base.yaml]
name: box1
image: ubuntu:22.04
vswitches:
  - name: vmbr0
    ipv4: 10.30.0.1/24
    group: vms
`); err != nil {
		t.Fatal(err)
	}
	conf, err := config.LoadConfig(dir + "/leaf.yaml")
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if err := conf.Validate(dir); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestValidateNetworkPolicy_DuplicateInternalCIDRs_Dedup(t *testing.T) {
	// D2: duplicate internal_cidrs deduplicate silently (§2.2), not exit 3.
	c := &config.Config{
		Name:  "box1",
		Image: "ubuntu:24.04",
		NetworkPolicy: &config.NetworkPolicy{
			InternalCIDRs: []string{"192.168.77.0/24", "192.168.77.0/24"},
		},
	}
	if err := c.Validate(""); err != nil {
		t.Fatalf("duplicate internal_cidrs must dedup silently, got: %v", err)
	}
}

func TestValidateVSwitch_OVN_Valid(t *testing.T) {
	c := &config.Config{
		Name:  "box1",
		Image: "ubuntu:24.04",
		VSwitches: []config.VSwitchConfig{
			{
				Name:   "ovnbr0",
				Type:   "ovn",
				Parent: "lxdbr0",
				IPv4:   "10.60.0.1/24",
				Group:  "ovnservices",
				MTU:    1442,
				Config: map[string]string{"ovn.ingress_mode": "routed"},
			},
		},
	}
	if err := c.Validate(""); err != nil {
		t.Fatalf("unexpected validation error on valid OVN vswitch: %v", err)
	}
}

func TestValidateVSwitch_OVN_MissingParent_Error(t *testing.T) {
	c := &config.Config{
		Name:  "box1",
		Image: "ubuntu:24.04",
		VSwitches: []config.VSwitchConfig{
			{
				Name:  "ovnbr0",
				Type:  "ovn",
				IPv4:  "10.60.0.1/24",
				Group: "ovnservices",
			},
		},
	}
	err := c.Validate("")
	if err == nil || !strings.Contains(err.Error(), "parent uplink network is required") {
		t.Fatalf("expected missing parent uplink error, got: %v", err)
	}
}

func TestValidateVSwitch_OVN_DriverForbidden_Error(t *testing.T) {
	c := &config.Config{
		Name:  "box1",
		Image: "ubuntu:24.04",
		VSwitches: []config.VSwitchConfig{
			{
				Name:   "ovnbr0",
				Type:   "ovn",
				Parent: "lxdbr0",
				Driver: "native",
				IPv4:   "10.60.0.1/24",
				Group:  "ovnservices",
			},
		},
	}
	err := c.Validate("")
	if err == nil || !strings.Contains(err.Error(), "driver is not supported on type: ovn") {
		t.Fatalf("expected driver forbidden error, got: %v", err)
	}
}

func TestValidateVSwitch_OVN_InvalidMTU_Error(t *testing.T) {
	for _, badMTU := range []int{-1, 100, 70000} {
		c := &config.Config{
			Name:  "box1",
			Image: "ubuntu:24.04",
			VSwitches: []config.VSwitchConfig{
				{
					Name:   "ovnbr0",
					Type:   "ovn",
					Parent: "lxdbr0",
					IPv4:   "10.60.0.1/24",
					Group:  "ovnservices",
					MTU:    badMTU,
				},
			},
		}
		err := c.Validate("")
		if err == nil || !strings.Contains(err.Error(), "mtu") {
			t.Fatalf("expected MTU out of range error for MTU %d, got: %v", badMTU, err)
		}
	}
}

// TestLoadConfig_VSwitchMemberHomed covers issue #45's authoring surface:
// `member:` is accepted on a vswitch, survives the resolved-schema check, and a
// malformed member name is rejected by the CUE authoring gate.
func TestLoadConfig_VSwitchMemberHomed(t *testing.T) {
	dir := t.TempDir()
	base := `schema: lxm/config/v2
base: true
vswitches:
  - name: l3-a
    ipv4: 10.99.11.1/24
    member: node3
`
	leaf := `schema: lxm/config/v2
include: [_base.yaml]
name: box1
`
	if err := writeFile(dir+"/_base.yaml", base); err != nil {
		t.Fatal(err)
	}
	if err := writeFile(dir+"/leaf.yaml", leaf); err != nil {
		t.Fatal(err)
	}
	conf, err := config.LoadConfig(dir + "/leaf.yaml")
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if len(conf.VSwitches) != 1 || conf.VSwitches[0].Member != "node3" {
		t.Fatalf("member not preserved: %+v", conf.VSwitches)
	}

	bad := `schema: lxm/config/v2
base: true
vswitches:
  - name: l3-a
    ipv4: 10.99.11.1/24
    member: "node 3"
`
	if err := writeFile(dir+"/bad.yaml", bad); err != nil {
		t.Fatal(err)
	}
	if _, err := config.LoadConfig(dir + "/bad.yaml"); err == nil {
		t.Fatal("expected a malformed member name to be rejected by the authoring schema")
	}
}

// TestLoadConfig_VSwitchVia covers the vswitch-level underlay override for
// member-homed segments (issue #45, P2-5): via: is authorable, survives the
// resolved schema check, and non-IPv4 values are rejected.
func TestLoadConfig_VSwitchVia(t *testing.T) {
	dir := t.TempDir()
	base := `schema: lxm/config/v2
base: true
vswitches:
  - name: l3-a
    ipv4: 10.99.11.1/24
    member: node3
    via: 10.30.1.107
`
	leaf := `schema: lxm/config/v2
include: [_base.yaml]
name: box1
`
	if err := os.WriteFile(dir+"/_base.yaml", []byte(base), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/leaf.yaml", []byte(leaf), 0o644); err != nil {
		t.Fatal(err)
	}
	conf, err := config.LoadConfig(dir + "/leaf.yaml")
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if len(conf.VSwitches) != 1 || conf.VSwitches[0].Via != "10.30.1.107" {
		t.Fatalf("via not preserved: %+v", conf.VSwitches)
	}

	for name, badVia := range map[string]string{
		"hostname": "not-an-ip",
		"ipv6":     "2001:db8::1",
	} {
		t.Run(name, func(t *testing.T) {
			bad := `schema: lxm/config/v2
base: true
vswitches:
  - name: l3-a
    ipv4: 10.99.11.1/24
    member: node3
    via: "` + badVia + `"
`
			if err := os.WriteFile(dir+"/bad.yaml", []byte(bad), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := config.LoadConfig(dir + "/bad.yaml"); err == nil {
				t.Fatalf("via %q must be rejected by the authoring schema", badVia)
			}
		})
	}
}

// TestValidateVSwitch_ViaRequiresMember covers issue #45's optional underlay
// pin: `via:` only means something when the segment has a home member, so a
// stray via is rejected instead of silently ignored.
func TestValidateVSwitch_ViaRequiresMember(t *testing.T) {
	conf := &config.Config{
		Base: true,
		VSwitches: []config.VSwitchConfig{{
			Name: "l3-a", Status: "present", IPv4: "10.99.11.1/24", Via: "10.30.1.149",
		}},
	}
	if err := conf.Validate(""); err == nil || !strings.Contains(err.Error(), "requires member") {
		t.Fatalf("expected via-without-member error, got %v", err)
	}
	conf.VSwitches[0].Member = "lab"
	if err := conf.Validate(""); err != nil {
		t.Fatalf("via with member must validate: %v", err)
	}
}
