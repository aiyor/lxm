package provider_test

import (
	"maps"
	"testing"

	"github.com/aiyor/lxm/internal/provider"
)

// TestSplitStagedNetworkConfig_ClusterWideKeys pins the key-classification rule
// behind clustered network staging (issue #20, issue #23, NETWORK-SPEC §8.6):
// bridge.*, ipv4.*, ipv6.*, dns.*, security.* and user.* keys are cluster-wide,
// everything else is member-specific.
func TestSplitStagedNetworkConfig_ClusterWideKeys(t *testing.T) {
	clusterWideKeys := []string{
		"bridge.driver",
		"bridge.mtu",
		"bridge.external_interfaces",
		"ipv4.address",
		"ipv4.nat",
		"ipv4.dhcp",
		"ipv6.address",
		"dns.domain",
		"dns.nameservers",
		"security.acls",
		"security.acls.default.ingress.action",
		"user.lxm.managed",
		"user.anything",
	}
	// Placeholders for future per-member overrides: anything outside the
	// cluster-wide namespaces classifies as member-specific. OVN networks are
	// exempt from staging altogether, so OVN-only keys are not classified here.
	memberSpecificKeys := []string{
		"member.specific.override",
		"future.member_key",
	}
	all := append(append([]string{}, clusterWideKeys...), memberSpecificKeys...)

	cfg := make(map[string]string, len(all))
	for _, key := range all {
		cfg[key] = "v-" + key
	}

	member, clusterWide := provider.SplitStagedNetworkConfig(provider.NetworkCreateRequest{
		Name:        "vmbr0",
		Type:        "bridge",
		Description: "lxm managed vswitch (group vms)",
		Config:      cfg,
	})

	for _, key := range clusterWideKeys {
		if got, ok := clusterWide[key]; !ok || got != cfg[key] {
			t.Errorf("key %q must be cluster-wide, got %q (present=%v)", key, got, ok)
		}
		if _, ok := member[key]; ok {
			t.Errorf("key %q must not be member-specific", key)
		}
	}
	for _, key := range memberSpecificKeys {
		if got, ok := member[key]; !ok || got != cfg[key] {
			t.Errorf("key %q must be member-specific, got %q (present=%v)", key, got, ok)
		}
		if _, ok := clusterWide[key]; ok {
			t.Errorf("key %q must not be cluster-wide", key)
		}
	}
}

// TestSplitStagedNetworkConfig_UserKeysAlwaysClusterWide is the direct
// regression for issue #20: `user.lxm.managed` (and every user.* key) may never
// be staged as a member-specific key — Incus rejects it with
// `Config key "..." may not be used as member-specific key`.
func TestSplitStagedNetworkConfig_UserKeysAlwaysClusterWide(t *testing.T) {
	for _, key := range []string{"user.lxm.managed", "user.foo", "user."} {
		member, clusterWide := provider.SplitStagedNetworkConfig(provider.NetworkCreateRequest{
			Config: map[string]string{key: "true"},
		})
		if _, ok := member[key]; ok {
			t.Errorf("user.* key %q leaked into the member-specific staging subset", key)
		}
		if clusterWide[key] != "true" {
			t.Errorf("user.* key %q missing from cluster-wide commit subset: %v", key, clusterWide)
		}
	}
}

// TestSplitStagedNetworkConfig_CurrentVSwitchConfigIsFullyClusterWide documents
// the phase-1 payload for today's vswitch field set: the member-specific subset
// is empty, so a staging request carries only name/type and an empty config map
// (the description is cluster-wide and stays out of the per-member request).
func TestSplitStagedNetworkConfig_CurrentVSwitchConfigIsFullyClusterWide(t *testing.T) {
	full := map[string]string{
		"bridge.driver":                        "openvswitch",
		"bridge.mtu":                           "1442",
		"ipv4.address":                         "10.30.30.1/24",
		"ipv4.nat":                             "false",
		"ipv4.dhcp":                            "true",
		"ipv6.address":                         "none",
		"dns.domain":                           "lxd",
		"security.acls":                        "lxm-vmbr0",
		"security.acls.default.ingress.action": "reject",
		"security.acls.default.egress.action":  "reject",
		"user.lxm.managed":                     "true",
	}

	member, clusterWide := provider.SplitStagedNetworkConfig(provider.NetworkCreateRequest{
		Name:        "vmbr0",
		Type:        "bridge",
		Description: "lxm managed vswitch (group vms)",
		Config:      full,
	})

	if len(member) != 0 {
		t.Fatalf("member-specific subset must be empty for today's vswitch fields, got %v", member)
	}
	if member == nil {
		t.Fatal("member-specific config map must be non-nil (empty) for the staging request")
	}
	if !maps.Equal(clusterWide, full) {
		t.Fatalf("cluster-wide subset must equal the full config:\n got %v\nwant %v", clusterWide, full)
	}
}

// TestSplitStagedNetworkConfig_NilConfig verifies the split tolerates a nil
// config and still returns assignable empty maps.
func TestSplitStagedNetworkConfig_NilConfig(t *testing.T) {
	member, clusterWide := provider.SplitStagedNetworkConfig(provider.NetworkCreateRequest{Name: "vmbr0", Type: "bridge"})
	if member == nil || len(member) != 0 {
		t.Errorf("member map = %v, want non-nil empty", member)
	}
	if clusterWide == nil || len(clusterWide) != 0 {
		t.Errorf("clusterWide map = %v, want non-nil empty", clusterWide)
	}
}

// TestSplitStagedNetworkConfig_PrefixBoundary ensures the classification is
// prefix-based on the namespace boundary rather than on bare substrings.
func TestSplitStagedNetworkConfig_PrefixBoundary(t *testing.T) {
	// Keys that merely contain a cluster-wide namespace must stay member-specific.
	for _, key := range []string{"mybridge.driver", "xipv4.address", "dnsx.domain", "securityx.acls", "theuser.name"} {
		member, clusterWide := provider.SplitStagedNetworkConfig(provider.NetworkCreateRequest{
			Config: map[string]string{key: "v"},
		})
		if _, ok := clusterWide[key]; ok {
			t.Errorf("key %q wrongly classified cluster-wide", key)
		}
		if member[key] != "v" {
			t.Errorf("key %q must be member-specific, got %v", key, member)
		}
	}
}
