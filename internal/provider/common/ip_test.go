package common

import (
	"testing"

	"github.com/aiyor/lxm/internal/provider"
)

func TestExtractAddresses_DeterministicAndStructured(t *testing.T) {
	networks := map[string]provider.InstanceStateNetwork{
		"lo": {
			Addresses: []provider.InstanceStateNetworkAddress{
				{Family: "inet", Address: "127.0.0.1", Netmask: "255.0.0.0", Scope: "host"},
				{Family: "inet6", Address: "::1", Netmask: "ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff", Scope: "host"},
			},
		},
		"eth1": {
			Addresses: []provider.InstanceStateNetworkAddress{
				{Family: "inet6", Address: "2001:db8::5", Netmask: "ffff:ffff:ffff:ffff::", Scope: "global"},
				{Family: "inet6", Address: "fe80::1", Netmask: "ffff:ffff:ffff:ffff::", Scope: "link"},
			},
		},
		"eth0": {
			Addresses: []provider.InstanceStateNetworkAddress{
				{Family: "inet", Address: "10.0.0.5", Netmask: "255.255.255.0", Scope: "global"},
				{Family: "inet", Address: "169.254.1.5", Netmask: "255.255.0.0", Scope: "link"},
			},
		},
	}

	addresses := ExtractAddresses(networks)
	if len(addresses) != 4 {
		t.Fatalf("expected 4 non-loopback addresses, got %+v", addresses)
	}
	wantOrder := []struct {
		iface string
		fam   string
		addr  string
		scope string
		pref  int
	}{
		{"eth0", "inet", "10.0.0.5", "global", 24},
		{"eth0", "inet", "169.254.1.5", "link", 16},
		{"eth1", "inet6", "2001:db8::5", "global", 64},
		{"eth1", "inet6", "fe80::1", "link", 64},
	}
	for i, want := range wantOrder {
		got := addresses[i]
		if got.Interface != want.iface || got.Family != want.fam || got.Address != want.addr ||
			got.Scope != want.scope || got.Prefix != want.pref {
			t.Errorf("address[%d] = %+v, want %+v", i, got, want)
		}
	}

	// Re-extracting from the same map must be byte-identical (map order must not
	// leak into the result).
	again := ExtractAddresses(networks)
	for i := range addresses {
		if addresses[i] != again[i] {
			t.Fatalf("address order is not deterministic: %+v vs %+v", addresses, again)
		}
	}
}

func TestExtractAddresses_Empty(t *testing.T) {
	if got := ExtractAddresses(nil); got != nil {
		t.Errorf("nil networks = %+v, want nil", got)
	}
	if got := ExtractAddresses(map[string]provider.InstanceStateNetwork{
		"lo": {Addresses: []provider.InstanceStateNetworkAddress{{Family: "inet", Address: "127.0.0.1"}}},
	}); len(got) != 0 {
		t.Errorf("loopback-only state = %+v, want empty", got)
	}
}

func TestPrefixLength(t *testing.T) {
	cases := []struct {
		family  string
		netmask string
		want    int
	}{
		{"inet", "24", 24}, // live Incus/LXD form (decimal CIDR)
		{"inet", "0", 0},   // valid /0; JSON omits the zero prefix
		{"inet", "32", 32},
		{"inet6", "64", 64},
		{"inet6", "128", 128},
		{"inet", "33", 0}, // out of range for the family
		{"inet6", "129", 0},
		{"inet", "255.255.255.0", 24}, // legacy/mock mask form
		{"inet", "255.255.255.255", 32},
		{"inet6", "ffff:ffff:ffff:ffff::", 64},
		{"inet6", "ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff", 128},
		{"inet", "", 0},
		{"inet", "not-a-mask", 0},
		{"inet", "255.0.255.0", 0}, // non-contiguous
	}
	for _, tc := range cases {
		if got := PrefixLength(tc.family, tc.netmask); got != tc.want {
			t.Errorf("PrefixLength(%q, %q) = %d, want %d", tc.family, tc.netmask, got, tc.want)
		}
	}
}

func TestPrimaryIPv4(t *testing.T) {
	addresses := []provider.InstanceAddress{
		{Family: "inet6", Address: "2001:db8::5", Scope: "global"},
		{Family: "inet", Address: "169.254.1.5", Scope: "link"},
		{Family: "inet", Address: "10.0.0.5", Scope: "global"},
	}
	if got := PrimaryIPv4(addresses); got != "10.0.0.5" {
		t.Errorf("PrimaryIPv4 = %q, want global 10.0.0.5", got)
	}
	if got := PrimaryIPv4(addresses[:2]); got != "169.254.1.5" {
		t.Errorf("PrimaryIPv4 fallback = %q, want first IPv4", got)
	}
	if got := PrimaryIPv4(nil); got != "" {
		t.Errorf("PrimaryIPv4(nil) = %q, want empty", got)
	}
}

func TestExtractIPv4_KeepsLegacyContract(t *testing.T) {
	networks := map[string]provider.InstanceStateNetwork{
		"eth0": {Addresses: []provider.InstanceStateNetworkAddress{
			{Family: "inet", Address: "10.0.0.5", Scope: "global"},
		}},
	}
	ip, err := ExtractIPv4(networks)
	if err != nil || ip != "10.0.0.5" {
		t.Fatalf("ExtractIPv4 = %q, %v", ip, err)
	}
	if _, err := ExtractIPv4(nil); err == nil {
		t.Fatal("expected an error when no IPv4 address exists")
	}
	linkLocal := map[string]provider.InstanceStateNetwork{
		"eth0": {Addresses: []provider.InstanceStateNetworkAddress{
			{Family: "inet", Address: "169.254.1.5", Scope: "link"},
		}},
	}
	if ip, err := ExtractIPv4(linkLocal); err == nil || ip != "" {
		t.Fatalf("ExtractIPv4 must keep the global-only contract, got %q, %v", ip, err)
	}
}
