package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateHosts_Grammar(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		hosts   map[string]string
		wantErr string
	}{
		{name: "valid local", hosts: map[string]string{"lab": "local"}},
		{name: "valid ssh with user and port", hosts: map[string]string{"node2": "ssh://root@10.30.1.107:2222"}},
		{name: "valid ssh without user", hosts: map[string]string{"node2": "ssh://node2.example"}},
		{name: "nil map", hosts: nil},
		// The key grammar follows the Incus API-name rule: digit-leading,
		// dotted, underscored and 64-character member names are real cluster
		// names and must be authorable (P1-6).
		{name: "valid key leading digit", hosts: map[string]string{"2node": "local"}},
		{name: "valid key with dot and underscore", hosts: map[string]string{"node-2.lab_1": "local"}},
		{name: "valid 64-char key", hosts: map[string]string{strings.Repeat("a", 64): "local"}},
		{name: "invalid key spaces", hosts: map[string]string{"node 2": "local"}, wantErr: "invalid host name"},
		{name: "invalid key too long", hosts: map[string]string{strings.Repeat("a", 65): "local"}, wantErr: "invalid host name"},
		{name: "invalid key leading hyphen", hosts: map[string]string{"-node2": "local"}, wantErr: "invalid host name"},
		{name: "ssh with password userinfo", hosts: map[string]string{"node2": "ssh://root:secret@node2"}, wantErr: "carries a password"},
		{name: "ssh with empty user", hosts: map[string]string{"node2": "ssh://@node2"}, wantErr: "empty user"},
		{name: "ssh with out-of-range port", hosts: map[string]string{"node2": "ssh://root@node2:99999"}, wantErr: "invalid port"},
		{name: "invalid target scheme", hosts: map[string]string{"node2": "tcp://node2"}, wantErr: "must be 'local' or 'ssh://"},
		{name: "ssh without host", hosts: map[string]string{"node2": "ssh://"}, wantErr: "not a valid ssh://"},
		{name: "ssh with path", hosts: map[string]string{"node2": "ssh://root@node2/repo"}, wantErr: "must not carry a path"},
		{name: "empty value", hosts: map[string]string{"node2": ""}, wantErr: "must be 'local' or 'ssh://"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateHosts(tc.hosts)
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

func TestNormalizeOvs_AcceptsBridgeMemberFromFleetHosts(t *testing.T) {
	t.Parallel()
	ovs := &OvsConfig{Bridges: []OvsBridge{{Name: "br0", Member: "lab"}}}
	if err := NormalizeOvs(ovs, map[string]string{"lab": "local"}); err != nil {
		t.Fatalf("bridge member declared under top-level hosts: must be accepted: %v", err)
	}
	// Without the fleet registry the member is still rejected.
	ovs = &OvsConfig{Bridges: []OvsBridge{{Name: "br0", Member: "lab"}}}
	if err := NormalizeOvs(ovs); err == nil {
		t.Fatal("expected a member-resolution error")
	} else {
		mustContain(t, err.Error(), "ovs.hosts or hosts:")
	}
}

func TestCollectHosts_UnionAndConflicts(t *testing.T) {
	t.Parallel()
	base := &Config{ConfigFile: "/fleet/_base.yaml", Hosts: map[string]string{"lab": "local", "node2": "ssh://root@10.30.1.107"}}
	leaf := &Config{ConfigFile: "/fleet/node3.yaml", Hosts: map[string]string{"node2": "ssh://root@10.30.1.107", "node3": "ssh://root@10.30.1.149"}}

	merged, err := CollectHosts([]*Config{base, leaf})
	if err != nil {
		t.Fatalf("CollectHosts: %v", err)
	}
	want := map[string]string{"lab": "local", "node2": "ssh://root@10.30.1.107", "node3": "ssh://root@10.30.1.149"}
	if len(merged) != len(want) {
		t.Fatalf("hosts = %v, want %v", merged, want)
	}
	for name, target := range want {
		if merged[name] != target {
			t.Errorf("hosts[%s] = %q, want %q", name, merged[name], target)
		}
	}

	conflicting := &Config{ConfigFile: "/fleet/other.yaml", Hosts: map[string]string{"node2": "ssh://root@10.30.1.200"}}
	_, err = CollectHosts([]*Config{base, conflicting})
	if err == nil {
		t.Fatal("expected a conflict error")
	}
	mustContain(t, err.Error(), `"node2"`, "conflicting transports", "/fleet/_base.yaml", "/fleet/other.yaml")
}

func TestCollectHosts_Nil(t *testing.T) {
	t.Parallel()
	hosts, err := CollectHosts(nil)
	if err != nil || hosts != nil {
		t.Errorf("CollectHosts(nil) = %v, %v", hosts, err)
	}
}

func TestEffectiveHostTransports_MergesOvsFallback(t *testing.T) {
	t.Parallel()
	conf := &Config{
		ConfigFile: "/fleet/fleet.yaml",
		Hosts:      map[string]string{"lab": "local"},
		Ovs:        &OvsConfig{Hosts: map[string]string{"node2": "ssh://root@10.30.1.107"}},
	}
	merged, err := EffectiveHostTransports([]*Config{conf})
	if err != nil {
		t.Fatalf("EffectiveHostTransports: %v", err)
	}
	if merged["lab"] != "local" || merged["node2"] != "ssh://root@10.30.1.107" {
		t.Errorf("merged transports = %v", merged)
	}
}

func TestEffectiveHostTransports_CrossMapConflict(t *testing.T) {
	t.Parallel()
	conf := &Config{
		ConfigFile: "/fleet/fleet.yaml",
		Hosts:      map[string]string{"node2": "ssh://root@10.30.1.107"},
		Ovs:        &OvsConfig{Hosts: map[string]string{"node2": "ssh://root@10.30.1.200"}},
	}
	_, err := EffectiveHostTransports([]*Config{conf})
	if err == nil {
		t.Fatal("expected a cross-map conflict")
	}
	mustContain(t, err.Error(), `host "node2"`, "conflicting transports", "hosts:", "ovs.hosts", "/fleet/fleet.yaml")
}

func TestCollectOvs_FleetHostsMerged(t *testing.T) {
	t.Parallel()
	conf := &Config{
		ConfigFile: "/fleet/fleet.yaml",
		Hosts:      map[string]string{"lab": "local"},
		Ovs: &OvsConfig{
			CookiePrefix: DefaultOvsCookiePrefix,
			Hosts:        map[string]string{"node2": "ssh://root@10.30.1.107"},
			Bridges:      []OvsBridge{{Name: "br0", Member: "lab"}},
		},
	}
	ovs, err := CollectOvs([]*Config{conf})
	if err != nil {
		t.Fatalf("CollectOvs: %v", err)
	}
	if ovs.Hosts["lab"] != "local" || ovs.Hosts["node2"] != "ssh://root@10.30.1.107" {
		t.Errorf("collected OVS transports = %v", ovs.Hosts)
	}
}

func TestValidateHostTransportConflicts(t *testing.T) {
	t.Parallel()
	if err := ValidateHostTransportConflicts(
		map[string]string{"lab": "local"},
		map[string]string{"lab": "local"},
	); err != nil {
		t.Errorf("identical declarations must be accepted: %v", err)
	}
	err := ValidateHostTransportConflicts(
		map[string]string{"lab": "local"},
		map[string]string{"lab": "ssh://root@10.30.1.107"},
	)
	if err == nil {
		t.Fatal("expected a conflict")
	}
	mustContain(t, err.Error(), `"lab"`, "hosts:", "ovs.hosts:")
}

func TestMergeConfigs_HostsPresenceWins(t *testing.T) {
	t.Parallel()
	base := &Config{
		Hosts:    map[string]string{"lab": "local", "node2": "ssh://root@10.30.1.107"},
		presence: map[string]bool{"hosts": true},
	}
	overlay := &Config{Hosts: map[string]string{"node3": "ssh://root@10.30.1.149"}}
	overlay.presence = map[string]bool{"hosts": true}
	merged, err := MergeConfigs(base, overlay)
	if err != nil {
		t.Fatalf("MergeConfigs: %v", err)
	}
	if len(merged.Hosts) != 1 || merged.Hosts["node3"] != "ssh://root@10.30.1.149" {
		t.Errorf("hosts must be presence-wins: %v", merged.Hosts)
	}
	// Mutating the result must not leak into the input map.
	merged.Hosts["node3"] = "local"
	if overlay.Hosts["node3"] != "ssh://root@10.30.1.149" {
		t.Error("merged hosts shares state with the overlay")
	}

	inherited, err := MergeConfigs(base, &Config{})
	if err != nil {
		t.Fatalf("MergeConfigs: %v", err)
	}
	if inherited.Hosts["lab"] != "local" {
		t.Errorf("hosts must be inherited when the overlay omits them: %v", inherited.Hosts)
	}
}

func TestLoadConfig_HostsAndHostRoutes(t *testing.T) {
	dir := t.TempDir()
	basePath := filepath.Join(dir, "_base.yaml")
	base := `schema: lxm/config/v2
base: true
hosts:
  lab: local
  node2: ssh://root@10.30.1.107
host_routes:
  proto: 88
  entries:
    - member: lab
      destination: 10.99.13.0/24
      via: 10.30.1.107
    - member: node2
      destination: 10.99.11.0/24
      via: 10.30.1.149
      metric: 100
      device: eno1
      override: true
ovs:
  hosts:
    lab: local
  bridges:
    - name: ovslab0
      member: lab
`
	if err := os.WriteFile(basePath, []byte(base), 0o644); err != nil {
		t.Fatal(err)
	}
	leafPath := filepath.Join(dir, "box.yaml")
	leaf := `schema: lxm/config/v2
name: box
image: ubuntu:24.04
include:
  - _base.yaml
`
	if err := os.WriteFile(leafPath, []byte(leaf), 0o644); err != nil {
		t.Fatal(err)
	}
	conf, err := LoadConfig(leafPath)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if err := conf.Validate(dir); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if len(conf.Hosts) != 2 || conf.Hosts["lab"] != "local" {
		t.Errorf("hosts = %v", conf.Hosts)
	}
	if conf.HostRoutes == nil || conf.HostRoutes.Proto != 88 || len(conf.HostRoutes.Entries) != 2 {
		t.Fatalf("host_routes = %+v", conf.HostRoutes)
	}
	second := conf.HostRoutes.Entries[1]
	if second.Member != "node2" || second.Destination != "10.99.11.0/24" || second.Via != "10.30.1.149" ||
		second.Metric == nil || *second.Metric != 100 || second.Device != "eno1" || !second.Override {
		t.Errorf("second route = %+v", second)
	}
}

func TestLoadConfig_HostRoutesUnknownFieldRejected(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "_base.yaml")
	body := `schema: lxm/config/v2
base: true
host_routes:
  entries:
    - member: lab
      destination: 10.99.13.0/24
      via: 10.30.1.107
      gateway: 10.30.1.1
`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("expected the closed CUE schema to reject an unknown field")
	}
}

func TestLoadConfig_HostRoutesInvalidProtoRejected(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "_base.yaml")
	body := `schema: lxm/config/v2
base: true
host_routes:
  proto: 300
  entries:
    - member: lab
      destination: 10.99.13.0/24
      via: 10.30.1.107
`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("expected the CUE schema to reject proto > 255")
	}
}

func TestDeclaresFleetScopedState_HostsAndHostRoutes(t *testing.T) {
	t.Parallel()
	if !(&Config{Hosts: map[string]string{"lab": "local"}}).declaresFleetScopedState() {
		t.Error("hosts: must count as fleet-scoped state")
	}
	if !(&Config{HostRoutes: &HostRoutesConfig{Entries: []HostRoute{{}}}}).declaresFleetScopedState() {
		t.Error("host_routes: must count as fleet-scoped state")
	}
	if (&Config{}).declaresFleetScopedState() {
		t.Error("an instance-only manifest is not fleet-scoped")
	}
}

func TestDeclaresFleetScopedState_ErrorHint(t *testing.T) {
	t.Parallel()
	conf := &Config{Hosts: map[string]string{"lab": "local"}}
	err := conf.Validate("")
	if err == nil {
		t.Fatal("expected a base-manifest hint")
	}
	mustContain(t, err.Error(), "fleet-scoped", "base: true")
}

func mustContain(t *testing.T, s string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(s, want) {
			t.Errorf("%q missing %q", s, want)
		}
	}
}
