package config

import (
	"os"
	"strings"
	"testing"
)

func TestDefaultHostRouteProto(t *testing.T) {
	t.Parallel()
	if DefaultHostRouteProto != 88 {
		t.Fatalf("DefaultHostRouteProto = %d, want the reserved 88", DefaultHostRouteProto)
	}
	var nilConfig *HostRoutesConfig
	if got := nilConfig.EffectiveProto(); got != DefaultHostRouteProto {
		t.Errorf("nil EffectiveProto = %d", got)
	}
	if got := (&HostRoutesConfig{}).EffectiveProto(); got != DefaultHostRouteProto {
		t.Errorf("zero EffectiveProto = %d", got)
	}
	if got := (&HostRoutesConfig{Proto: 100}).EffectiveProto(); got != 100 {
		t.Errorf("declared EffectiveProto = %d", got)
	}
}

func TestNormalizeHostRoutes_DefaultsAndCanonicalisation(t *testing.T) {
	t.Parallel()
	metric := 100
	routes := &HostRoutesConfig{Entries: []HostRoute{
		{Member: "lab", Destination: "10.99.13.5/24", Via: "10.30.1.107"},
		{Member: "node2", Destination: "2001:DB8:99::1/64", Via: "2001:DB8:30::0001", Metric: &metric, Device: "eno1"},
	}}
	if err := NormalizeHostRoutes(routes); err != nil {
		t.Fatalf("NormalizeHostRoutes: %v", err)
	}
	if routes.Proto != DefaultHostRouteProto {
		t.Errorf("proto default = %d, want %d", routes.Proto, DefaultHostRouteProto)
	}
	if routes.Entries[0].Destination != "10.99.13.0/24" {
		t.Errorf("destination was not masked: %q", routes.Entries[0].Destination)
	}
	if routes.Entries[0].Via != "10.30.1.107" {
		t.Errorf("via was not canonicalised: %q", routes.Entries[0].Via)
	}
	if routes.Entries[1].Destination != "2001:db8:99::/64" {
		t.Errorf("v6 destination = %q", routes.Entries[1].Destination)
	}
	if routes.Entries[1].Via != "2001:db8:30::1" {
		t.Errorf("v6 via = %q", routes.Entries[1].Via)
	}
}

func TestNormalizeHostRoutes_Validation(t *testing.T) {
	t.Parallel()
	metric := 100
	negMetric := -1
	zeroMetric := 0
	hugeMetric := 4294967296
	cases := []struct {
		name    string
		config  *HostRoutesConfig
		wantErr string
	}{
		{
			// An entries-less block is valid: it enables the route plane so
			// removing the last declaration still cleans up orphans (P0-3).
			name:   "empty entries enable the plane",
			config: &HostRoutesConfig{},
		},
		{
			name:    "invalid proto range",
			config:  &HostRoutesConfig{Proto: 300, Entries: []HostRoute{{Member: "lab", Destination: "10.0.0.0/24", Via: "10.0.0.1"}}},
			wantErr: "out of range 1-255",
		},
		{
			name:    "reserved proto kernel",
			config:  &HostRoutesConfig{Proto: 2, Entries: []HostRoute{{Member: "lab", Destination: "10.0.0.0/24", Via: "10.0.0.1"}}},
			wantErr: "reserved for a known routing protocol",
		},
		{
			name:    "reserved proto dhcp",
			config:  &HostRoutesConfig{Proto: 16, Entries: []HostRoute{{Member: "lab", Destination: "10.0.0.0/24", Via: "10.0.0.1"}}},
			wantErr: "reserved",
		},
		{
			name:    "reserved proto bgp",
			config:  &HostRoutesConfig{Proto: 186, Entries: []HostRoute{{Member: "lab", Destination: "10.0.0.0/24", Via: "10.0.0.1"}}},
			wantErr: "reserved",
		},
		{
			name:    "IPv4-mapped IPv6 destination",
			config:  &HostRoutesConfig{Entries: []HostRoute{{Member: "lab", Destination: "::ffff:10.0.0.0/120", Via: "10.0.0.1"}}},
			wantErr: "IPv4-mapped IPv6 prefix",
		},
		{
			name:    "IPv4-mapped IPv6 via",
			config:  &HostRoutesConfig{Entries: []HostRoute{{Member: "lab", Destination: "10.0.0.0/24", Via: "::ffff:10.0.0.1"}}},
			wantErr: "IPv4-mapped IPv6 address",
		},
		{
			name:    "invalid member",
			config:  &HostRoutesConfig{Entries: []HostRoute{{Member: "lab node", Destination: "10.0.0.0/24", Via: "10.0.0.1"}}},
			wantErr: "invalid host name",
		},
		{
			name:    "explicit metric 0 on ipv6 rejected",
			config:  &HostRoutesConfig{Entries: []HostRoute{{Member: "lab", Destination: "2001:db8:99::/64", Via: "2001:db8:30::1", Metric: &zeroMetric}}},
			wantErr: "metric 0 on IPv6 destination",
		},
		{
			name:    "invalid destination",
			config:  &HostRoutesConfig{Entries: []HostRoute{{Member: "lab", Destination: "10.0.0.0", Via: "10.0.0.1"}}},
			wantErr: "invalid destination",
		},
		{
			name:    "default route rejected",
			config:  &HostRoutesConfig{Entries: []HostRoute{{Member: "lab", Destination: "0.0.0.0/0", Via: "10.0.0.1"}}},
			wantErr: "default route",
		},
		{
			name:    "ipv6 default route rejected",
			config:  &HostRoutesConfig{Entries: []HostRoute{{Member: "lab", Destination: "::/0", Via: "2001:db8::1"}}},
			wantErr: "default route",
		},
		{
			name:    "multicast destination rejected",
			config:  &HostRoutesConfig{Entries: []HostRoute{{Member: "lab", Destination: "239.0.0.0/8", Via: "10.0.0.1"}}},
			wantErr: "multicast",
		},
		{
			name:    "ipv4 broadcast rejected",
			config:  &HostRoutesConfig{Entries: []HostRoute{{Member: "lab", Destination: "255.255.255.255/32", Via: "10.0.0.1"}}},
			wantErr: "broadcast",
		},
		{
			name:    "hostname via rejected",
			config:  &HostRoutesConfig{Entries: []HostRoute{{Member: "lab", Destination: "10.99.13.0/24", Via: "gateway.example"}}},
			wantErr: "invalid via",
		},
		{
			name:    "zone via rejected",
			config:  &HostRoutesConfig{Entries: []HostRoute{{Member: "lab", Destination: "2001:db8:99::/64", Via: "fe80::1%eno1"}}},
			wantErr: "must not carry an IPv6 zone",
		},
		{
			name:    "family mismatch",
			config:  &HostRoutesConfig{Entries: []HostRoute{{Member: "lab", Destination: "10.99.13.0/24", Via: "2001:db8::1"}}},
			wantErr: "same address family",
		},
		{
			name:    "unspecified via",
			config:  &HostRoutesConfig{Entries: []HostRoute{{Member: "lab", Destination: "10.99.13.0/24", Via: "0.0.0.0"}}},
			wantErr: "unspecified address",
		},
		{
			name:    "negative metric",
			config:  &HostRoutesConfig{Entries: []HostRoute{{Member: "lab", Destination: "10.99.13.0/24", Via: "10.30.1.107", Metric: &negMetric}}},
			wantErr: "metric -1 out of range",
		},
		{
			name:    "metric over u32",
			config:  &HostRoutesConfig{Entries: []HostRoute{{Member: "lab", Destination: "10.99.13.0/24", Via: "10.30.1.107", Metric: &hugeMetric}}},
			wantErr: "out of range",
		},
		{
			name:    "device too long",
			config:  &HostRoutesConfig{Entries: []HostRoute{{Member: "lab", Destination: "10.99.13.0/24", Via: "10.30.1.107", Device: "averylonginterfacename"}}},
			wantErr: "invalid device",
		},
		{
			name:    "device with slash",
			config:  &HostRoutesConfig{Entries: []HostRoute{{Member: "lab", Destination: "10.99.13.0/24", Via: "10.30.1.107", Device: "eth0/1"}}},
			wantErr: "invalid device",
		},
		{
			name: "duplicate identity after canonicalisation",
			config: &HostRoutesConfig{Entries: []HostRoute{
				{Member: "lab", Destination: "10.99.13.0/24", Via: "10.30.1.107"},
				{Member: "lab", Destination: "10.99.13.7/24", Via: "10.30.1.107"},
			}},
			wantErr: "duplicate route",
		},
		{
			name: "same destination on two members is allowed",
			config: &HostRoutesConfig{Entries: []HostRoute{
				{Member: "lab", Destination: "10.99.13.0/24", Via: "10.30.1.107"},
				{Member: "node2", Destination: "10.99.13.0/24", Via: "10.30.1.149"},
			}},
		},
		{
			name: "overlapping prefixes are allowed",
			config: &HostRoutesConfig{Entries: []HostRoute{
				{Member: "lab", Destination: "10.99.0.0/16", Via: "10.30.1.107"},
				{Member: "lab", Destination: "10.99.13.0/24", Via: "10.30.1.108"},
			}},
		},
		{
			name: "valid metric 100",
			config: &HostRoutesConfig{Entries: []HostRoute{
				{Member: "lab", Destination: "10.99.13.0/24", Via: "10.30.1.107", Metric: &metric},
			}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := NormalizeHostRoutes(tc.config)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q", tc.wantErr)
			}
			mustContain(t, err.Error(), tc.wantErr)
		})
	}
}

func TestReservedProtoSet(t *testing.T) {
	t.Parallel()
	reserved := []int{0, 1, 2, 3, 4, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 42, 84, 99, 186, 187, 188, 189, 192}
	for _, proto := range reserved {
		if !reservedProto(proto) {
			t.Errorf("proto %d must be reserved", proto)
		}
	}
	for _, proto := range []int{5, 6, 7, 19, 41, 43, 85, 88, 100, 185, 190, 191, 193, 255} {
		if reservedProto(proto) {
			t.Errorf("proto %d must be available", proto)
		}
	}
}

func TestCopyHostRoutes_DeepCopy(t *testing.T) {
	t.Parallel()
	metric := 100
	original := &HostRoutesConfig{
		Proto: 88,
		Entries: []HostRoute{
			{Member: "lab", Destination: "10.99.13.0/24", Via: "10.30.1.107", Metric: &metric},
		},
	}
	copied := CopyHostRoutes(original)
	if copied == nil || len(copied.Entries) != 1 {
		t.Fatalf("copy = %+v", copied)
	}
	*copied.Entries[0].Metric = 200
	if *original.Entries[0].Metric != 100 {
		t.Error("CopyHostRoutes shares metric pointers")
	}
	copied.Entries[0].Via = "10.30.1.1"
	if original.Entries[0].Via != "10.30.1.107" {
		t.Error("CopyHostRoutes shares the entries slice")
	}
	if CopyHostRoutes(nil) != nil {
		t.Error("CopyHostRoutes(nil) must be nil")
	}
}

func TestCollectHostRoutes_UnionDedupeConflict(t *testing.T) {
	t.Parallel()
	metric := 100
	base := &Config{
		ConfigFile: "/fleet/_base.yaml",
		HostRoutes: &HostRoutesConfig{Proto: 88, Entries: []HostRoute{
			{Member: "lab", Destination: "10.99.13.0/24", Via: "10.30.1.107", Metric: &metric},
		}},
	}
	leafA := &Config{
		ConfigFile: "/fleet/a.yaml",
		HostRoutes: &HostRoutesConfig{Proto: 88, Entries: []HostRoute{
			{Member: "node2", Destination: "10.99.11.0/24", Via: "10.30.1.149"},
		}},
	}
	merged, err := CollectHostRoutes([]*Config{base, leafA})
	if err != nil {
		t.Fatalf("CollectHostRoutes: %v", err)
	}
	if merged.EffectiveProto() != 88 || len(merged.Entries) != 2 {
		t.Fatalf("merged = %+v", merged)
	}

	// Same declaration in a sibling dedupes.
	leafB := &Config{
		ConfigFile: "/fleet/b.yaml",
		HostRoutes: &HostRoutesConfig{Proto: 88, Entries: []HostRoute{
			{Member: "lab", Destination: "10.99.13.0/24", Via: "10.30.1.107", Metric: &metric},
		}},
	}
	merged, err = CollectHostRoutes([]*Config{base, leafB})
	if err != nil || len(merged.Entries) != 1 {
		t.Fatalf("identical duplicate must dedupe: %+v, %v", merged, err)
	}

	// A different gateway for the same identity is a conflict citing both files.
	conflicting := &Config{
		ConfigFile: "/fleet/c.yaml",
		HostRoutes: &HostRoutesConfig{Proto: 88, Entries: []HostRoute{
			{Member: "lab", Destination: "10.99.13.0/24", Via: "10.30.1.108"},
		}},
	}
	_, err = CollectHostRoutes([]*Config{base, conflicting})
	if err == nil {
		t.Fatal("expected a conflict error")
	}
	mustContain(t, err.Error(), `"lab"`, "10.99.13.0/24", "conflicting attributes", "/fleet/_base.yaml", "/fleet/c.yaml")

	// A different proto tag is a conflict too: one fleet, one ownership tag.
	protoConflict := &Config{
		ConfigFile: "/fleet/d.yaml",
		HostRoutes: &HostRoutesConfig{Proto: 100, Entries: []HostRoute{
			{Member: "node3", Destination: "10.99.9.0/24", Via: "10.30.1.5"},
		}},
	}
	_, err = CollectHostRoutes([]*Config{base, protoConflict})
	if err == nil {
		t.Fatal("expected a proto conflict")
	}
	mustContain(t, err.Error(), "proto 100", "conflicts with 88", "/fleet/d.yaml")
}

func TestCollectHostRoutes_SameFileDuplicate(t *testing.T) {
	t.Parallel()
	conf := &Config{
		ConfigFile: "/fleet/fleet.yaml",
		HostRoutes: &HostRoutesConfig{Proto: 88, Entries: []HostRoute{
			{Member: "lab", Destination: "10.99.13.0/24", Via: "10.30.1.107"},
			{Member: "lab", Destination: "10.99.13.0/24", Via: "10.30.1.108"},
		}},
	}
	_, err := CollectHostRoutes([]*Config{conf})
	if err == nil {
		t.Fatal("expected a same-file duplicate error")
	}
	mustContain(t, err.Error(), "declared twice", "/fleet/fleet.yaml")
}

func TestCollectHostRoutes_Nil(t *testing.T) {
	t.Parallel()
	routes, err := CollectHostRoutes(nil)
	if err != nil || routes != nil {
		t.Errorf("CollectHostRoutes(nil) = %v, %v", routes, err)
	}
}

func TestMergeConfigs_HostRoutesPresenceWins(t *testing.T) {
	t.Parallel()
	base := &Config{
		HostRoutes: &HostRoutesConfig{Proto: 88, Entries: []HostRoute{{Member: "lab", Destination: "10.99.13.0/24", Via: "10.30.1.107"}}},
		presence:   map[string]bool{"host_routes": true},
	}
	overlay := &Config{
		HostRoutes: &HostRoutesConfig{Proto: 88, Entries: []HostRoute{{Member: "node2", Destination: "10.99.11.0/24", Via: "10.30.1.149"}}},
		presence:   map[string]bool{"host_routes": true},
	}
	merged, err := MergeConfigs(base, overlay)
	if err != nil {
		t.Fatalf("MergeConfigs: %v", err)
	}
	if len(merged.HostRoutes.Entries) != 1 || merged.HostRoutes.Entries[0].Member != "node2" {
		t.Errorf("host_routes must be presence-wins: %+v", merged.HostRoutes)
	}
	inherited, err := MergeConfigs(base, &Config{})
	if err != nil {
		t.Fatalf("MergeConfigs: %v", err)
	}
	if inherited.HostRoutes == nil || inherited.HostRoutes.Entries[0].Member != "lab" {
		t.Errorf("host_routes must be inherited: %+v", inherited.HostRoutes)
	}
	// Deep copy: mutating the merged value must not touch the base.
	inherited.HostRoutes.Entries[0].Via = "10.30.1.1"
	if base.HostRoutes.Entries[0].Via != "10.30.1.107" {
		t.Error("MergeConfigs shares host_routes state")
	}
}

func TestRoutesByMember(t *testing.T) {
	t.Parallel()
	routes := &HostRoutesConfig{Entries: []HostRoute{
		{Member: "node2", Destination: "10.99.11.0/24", Via: "10.30.1.149"},
		{Member: "lab", Destination: "10.99.13.0/24", Via: "10.30.1.107"},
		{Member: "lab", Destination: "10.99.12.0/24", Via: "10.30.1.108"},
	}}
	members, grouped := routes.RoutesByMember()
	if strings.Join(members, ",") != "lab,node2" {
		t.Errorf("members = %v", members)
	}
	if len(grouped["lab"]) != 2 || grouped["lab"][0].Destination != "10.99.13.0/24" {
		t.Errorf("grouped = %+v", grouped)
	}
}

func TestMigrateManifest_HostRoutes(t *testing.T) {
	t.Parallel()
	migrated, warnings, err := MigrateManifest([]byte(`
schema: lxm/config/v2
base: true
hosts:
  lab: local
host_routes:
  entries:
    - member: lab
      destination: 10.99.13.7/24
      via: 10.30.1.107
`))
	if err != nil {
		t.Fatalf("MigrateManifest: %v", err)
	}
	for _, warning := range warnings {
		if strings.Contains(warning, "hosts") || strings.Contains(warning, "host_routes") {
			t.Errorf("known keys must not warn: %v", warnings)
		}
	}
	text := string(migrated)
	mustContain(t, text, "10.99.13.0/24")
	if strings.Contains(text, "10.99.13.7/24") {
		t.Errorf("compile must emit the canonical masked destination:\n%s", text)
	}
}

func TestMigrateManifest_HostRoutesReservedProtoRejected(t *testing.T) {
	t.Parallel()
	_, _, err := MigrateManifest([]byte(`
schema: lxm/config/v2
base: true
host_routes:
  proto: 2
  entries:
    - member: lab
      destination: 10.99.13.0/24
      via: 10.30.1.107
`))
	if err == nil {
		t.Fatal("expected the reserved proto to be rejected on the compile path")
	}
	mustContain(t, err.Error(), "reserved")
}

// TestLoadConfig_HostRoutesEmptyPlane proves the route-plane-enablement forms
// are authorable: a proto-only or entries-less host_routes: block is valid and
// yields a non-nil configuration with zero entries (P0-3/P2-1).
func TestLoadConfig_HostRoutesEmptyPlane(t *testing.T) {
	cases := map[string]struct {
		block       string
		wantProto   int
		wantMembers []string
		membersSet  bool
	}{
		"empty mapping":       {block: "host_routes: {}", wantProto: 88},
		"proto only":          {block: "host_routes:\n  proto: 100\n", wantProto: 100},
		"empty entries":       {block: "host_routes:\n  entries: []\n", wantProto: 88},
		"members only":        {block: "host_routes:\n  members: [lab]\n", wantProto: 88, wantMembers: []string{"lab"}, membersSet: true},
		"empty members list":  {block: "host_routes:\n  members: []\n", wantProto: 88, membersSet: true},
		"members and entries": {block: "host_routes:\n  members: [lab]\n  entries: []\n", wantProto: 88, wantMembers: []string{"lab"}, membersSet: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			base := "schema: lxm/config/v2\nbase: true\n" + tc.block
			leaf := "schema: lxm/config/v2\nname: box\nimage: ubuntu:24.04\ninclude: [_base.yaml]\n"
			if err := os.WriteFile(dir+"/_base.yaml", []byte(base), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(dir+"/leaf.yaml", []byte(leaf), 0o644); err != nil {
				t.Fatal(err)
			}
			conf, err := LoadConfig(dir + "/leaf.yaml")
			if err != nil {
				t.Fatalf("LoadConfig: %v", err)
			}
			if err := conf.Validate(dir); err != nil {
				t.Fatalf("Validate: %v", err)
			}
			if conf.HostRoutes == nil {
				t.Fatalf("host_routes block must enable the route plane")
			}
			if len(conf.HostRoutes.Entries) != 0 {
				t.Errorf("entries = %+v, want none", conf.HostRoutes.Entries)
			}
			if got := conf.HostRoutes.EffectiveProto(); got != tc.wantProto {
				t.Errorf("proto = %d, want %d", got, tc.wantProto)
			}
			if (conf.HostRoutes.Members != nil) != tc.membersSet {
				t.Errorf("members set = %v (list %v), want set=%v", conf.HostRoutes.Members != nil, conf.HostRoutes.Members, tc.membersSet)
			}
			if strings.Join(conf.HostRoutes.Members, ",") != strings.Join(tc.wantMembers, ",") {
				t.Errorf("members = %v, want %v", conf.HostRoutes.Members, tc.wantMembers)
			}
		})
	}
}

// TestMigrateManifest_HostRoutesProtoOnly proves the compile path accepts a
// proto-only (entries-less) host_routes: block: it enables the route plane, so
// compile must not reject or drop it.
func TestMigrateManifest_HostRoutesProtoOnly(t *testing.T) {
	t.Parallel()
	migrated, _, err := MigrateManifest([]byte(`
schema: lxm/config/v2
base: true
hosts:
  lab: local
host_routes:
  proto: 100
`))
	if err != nil {
		t.Fatalf("MigrateManifest: %v", err)
	}
	mustContain(t, string(migrated), "host_routes")
	mustContain(t, string(migrated), "proto: 100")
}

// TestNormalizeHostRoutes_MembersScope covers the R2-P1-1 ownership scope:
// members are validated, deduplicated and sorted; a declared route member
// outside the explicit scope is a CONFIG_ERROR.
func TestNormalizeHostRoutes_MembersScope(t *testing.T) {
	t.Parallel()
	t.Run("dedupe and sort", func(t *testing.T) {
		t.Parallel()
		routes := &HostRoutesConfig{
			Members: []string{"node2", "lab", "node2"},
			Entries: []HostRoute{hostRoute("lab", "10.99.13.0/24", "10.30.1.107")},
		}
		if err := NormalizeHostRoutes(routes); err != nil {
			t.Fatalf("NormalizeHostRoutes: %v", err)
		}
		if strings.Join(routes.Members, ",") != "lab,node2" {
			t.Errorf("members = %v, want sorted/deduped [lab node2]", routes.Members)
		}
	})
	t.Run("invalid member name", func(t *testing.T) {
		t.Parallel()
		routes := &HostRoutesConfig{Members: []string{"not a member"}}
		err := NormalizeHostRoutes(routes)
		if err == nil {
			t.Fatal("expected an invalid member-name error")
		}
		mustContain(t, err.Error(), "host_routes.members[0]", "invalid host name")
	})
	t.Run("entry member outside members", func(t *testing.T) {
		t.Parallel()
		routes := &HostRoutesConfig{
			Members: []string{"lab"},
			Entries: []HostRoute{hostRoute("node2", "10.99.13.0/24", "10.30.1.107")},
		}
		err := NormalizeHostRoutes(routes)
		if err == nil {
			t.Fatal("expected an entry-outside-members error")
		}
		mustContain(t, err.Error(), `member "node2" is not listed in host_routes.members (lab)`)
	})
	t.Run("derived entry outside members", func(t *testing.T) {
		t.Parallel()
		routes := &HostRoutesConfig{
			Members: []string{"lab"},
			Entries: []HostRoute{{Member: "node2", Destination: "10.99.13.0/24", Via: "10.30.1.107", Derived: "vswitch:l3-a"}},
		}
		err := NormalizeHostRoutes(routes)
		if err == nil {
			t.Fatal("expected a derived-entry-outside-members error")
		}
		mustContain(t, err.Error(), "derived from vswitch:l3-a", "not listed in host_routes.members")
	})
	t.Run("omitted members derive scope from entries", func(t *testing.T) {
		t.Parallel()
		routes := &HostRoutesConfig{Entries: []HostRoute{
			hostRoute("node2", "10.99.11.0/24", "10.30.1.149"),
			hostRoute("lab", "10.99.13.0/24", "10.30.1.107"),
			hostRoute("node2", "10.99.12.0/24", "10.30.1.149"),
		}}
		if err := NormalizeHostRoutes(routes); err != nil {
			t.Fatalf("NormalizeHostRoutes: %v", err)
		}
		if routes.Members != nil {
			t.Errorf("omitted members must stay nil, got %v", routes.Members)
		}
		if got := strings.Join(routes.ScopeMembers(), ","); got != "lab,node2" {
			t.Errorf("ScopeMembers = %q, want the entry-member union", got)
		}
	})
	t.Run("explicit empty members stays distinct", func(t *testing.T) {
		t.Parallel()
		routes := &HostRoutesConfig{Members: []string{}}
		if err := NormalizeHostRoutes(routes); err != nil {
			t.Fatalf("NormalizeHostRoutes: %v", err)
		}
		if routes.Members == nil {
			t.Fatal("explicit members: [] must stay non-nil (cleanup-only empty scope)")
		}
		if len(routes.ScopeMembers()) != 0 {
			t.Errorf("ScopeMembers = %v, want empty", routes.ScopeMembers())
		}
	})
}

// TestCopyHostRoutes_Members proves the members scope survives include-tree
// merging and deep copies, including the nil/empty distinction.
func TestCopyHostRoutes_Members(t *testing.T) {
	t.Parallel()
	src := &HostRoutesConfig{Proto: 100, Members: []string{"lab"}, Entries: []HostRoute{hostRoute("lab", "10.99.13.0/24", "10.30.1.107")}}
	cp := CopyHostRoutes(src)
	if cp == nil || strings.Join(cp.Members, ",") != "lab" {
		t.Fatalf("copy = %+v", cp)
	}
	cp.Members[0] = "node2"
	if src.Members[0] != "lab" {
		t.Error("CopyHostRoutes shares the members slice")
	}
	if got := CopyHostRoutes(&HostRoutesConfig{}); got.Members != nil {
		t.Errorf("omitted members must copy as nil, got %v", got.Members)
	}
	empty := &HostRoutesConfig{Members: []string{}}
	if got := CopyHostRoutes(empty); got.Members == nil {
		t.Error("explicit empty members must copy as non-nil")
	}
}

// TestCollectHostRoutes_Members proves the fleet union unions members scopes and
// re-checks every entry against the unioned explicit scope.
func TestCollectHostRoutes_Members(t *testing.T) {
	t.Parallel()
	t.Run("union and validation", func(t *testing.T) {
		t.Parallel()
		cfg, err := CollectHostRoutes([]*Config{
			{HostRoutes: &HostRoutesConfig{Members: []string{"node2"}}},
			{HostRoutes: &HostRoutesConfig{Members: []string{"lab"}, Entries: []HostRoute{hostRoute("lab", "10.99.13.0/24", "10.30.1.107")}}},
		})
		if err != nil {
			t.Fatalf("CollectHostRoutes: %v", err)
		}
		if strings.Join(cfg.Members, ",") != "lab,node2" {
			t.Errorf("members = %v, want the sorted union", cfg.Members)
		}
		if err := ValidateHostRoutesMembers(cfg); err != nil {
			t.Errorf("unioned config must validate: %v", err)
		}
	})
	t.Run("entry outside sibling members scope", func(t *testing.T) {
		t.Parallel()
		_, err := CollectHostRoutes([]*Config{
			{HostRoutes: &HostRoutesConfig{Members: []string{"lab"}}},
			{HostRoutes: &HostRoutesConfig{Entries: []HostRoute{hostRoute("node2", "10.99.11.0/24", "10.30.1.149")}}},
		})
		if err == nil {
			t.Fatal("expected the fleet union to reject an entry outside the members scope")
		}
		mustContain(t, err.Error(), "not listed in host_routes.members")
	})
}

// TestMigrateManifest_HostRoutesMembers proves `lxm compile` canonicalises the
// members scope (sorted, deduplicated) and rejects an entry outside it.
func TestMigrateManifest_HostRoutesMembers(t *testing.T) {
	t.Parallel()
	migrated, _, err := MigrateManifest([]byte(`
schema: lxm/config/v2
base: true
host_routes:
  members:
    - node2
    - lab
    - node2
  entries:
    - member: lab
      destination: 10.99.13.0/24
      via: 10.30.1.107
`))
	if err != nil {
		t.Fatalf("MigrateManifest: %v", err)
	}
	text := string(migrated)
	mustContain(t, text, "members:", "- lab", "- node2")
	if strings.Count(text, "- lab\n") != 1 || strings.Count(text, "- node2\n") != 1 {
		t.Errorf("compile must dedupe members:\n%s", text)
	}
	if strings.Index(text, "- lab") > strings.Index(text, "- node2") {
		t.Errorf("compile must sort members:\n%s", text)
	}

	_, _, err = MigrateManifest([]byte(`
schema: lxm/config/v2
base: true
host_routes:
  members:
    - lab
  entries:
    - member: node2
      destination: 10.99.13.0/24
      via: 10.30.1.107
`))
	if err == nil {
		t.Fatal("compile must reject an entry member outside host_routes.members")
	}
	mustContain(t, err.Error(), "not listed in host_routes.members")
}

// hostRoute is a compact HostRoute constructor for the members-scope tests.
func hostRoute(member, destination, via string) HostRoute {
	return HostRoute{Member: member, Destination: destination, Via: via}
}
