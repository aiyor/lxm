package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeVolumeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return path
}

func TestVolumeMountResolution(t *testing.T) {
	dir := t.TempDir()
	writeVolumeFile(t, dir, "_base.yaml", `schema: lxm/config/v2
base: true
volumes:
  acme-secrets:
    source: /srv/clients/acme/secrets
    readonly: true
    recursive: true
  acme-work:
    source: /srv/clients/acme/work
    shift: false
    scope: acme
`)
	leaf := writeVolumeFile(t, dir, "acme.yaml", `schema: lxm/config/v2
name: acme-mobile
image: ubuntu:24.04
groups: [acme]
include:
  - _base.yaml
mounts:
  - volume: acme-secrets
    path: /run/secrets
  - volume: acme-work
    path: /work
`)
	conf, err := LoadConfig(leaf)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if err := conf.Validate(dir); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if len(conf.Mounts) != 2 {
		t.Fatalf("mounts = %+v", conf.Mounts)
	}
	secrets := conf.Mounts[0]
	if secrets.Source != "/srv/clients/acme/secrets" || !secrets.Readonly || !secrets.Recursive {
		t.Errorf("secrets mount not resolved: %+v", secrets)
	}
	work := conf.Mounts[1]
	if work.Source != "/srv/clients/acme/work" || work.Shift == nil || *work.Shift {
		t.Errorf("work mount not resolved: %+v", work)
	}
}

func TestVolumeScopeMismatch(t *testing.T) {
	dir := t.TempDir()
	writeVolumeFile(t, dir, "_base.yaml", `schema: lxm/config/v2
base: true
volumes:
  beta-secrets:
    source: /srv/clients/beta/secrets
    scope: beta
`)
	leaf := writeVolumeFile(t, dir, "acme.yaml", `schema: lxm/config/v2
name: acme-mobile
image: ubuntu:24.04
groups: [acme]
include:
  - _base.yaml
mounts:
  - volume: beta-secrets
    path: /run/secrets
`)
	_, err := LoadConfig(leaf)
	if err == nil {
		t.Fatal("expected a scope mismatch error")
	}
	for _, want := range []string{`instance "acme-mobile"`, "groups: [acme]", `volume "beta-secrets"`, `scope "beta"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err, want)
		}
	}
}

func TestVolumeUnknownAndMutualExclusion(t *testing.T) {
	conf := &Config{
		Name:   "box",
		Groups: []string{"acme"},
		Mounts: Mounts{{Volume: "missing", Path: "/work"}},
	}
	if err := ResolveVolumeMounts(conf); err == nil || !strings.Contains(err.Error(), `volume "missing" is not declared`) {
		t.Fatalf("unknown volume error = %v", err)
	}

	vol := VolumeConfig{Source: "/srv/acme", Scope: "acme"}
	conf = &Config{
		Name:    "box",
		Groups:  []string{"acme"},
		Volumes: map[string]VolumeConfig{"acme": vol},
		Mounts:  Mounts{{Volume: "acme", Source: "/srv/acme", Path: "/work"}},
	}
	if err := ResolveVolumeMounts(conf); err == nil || !strings.Contains(err.Error(), "cannot set source") {
		t.Fatalf("source+volume error = %v", err)
	}
}

func TestLiteralMountUnderScopedVolumeGuard(t *testing.T) {
	base := func() *Config {
		return &Config{
			Name:   "acme-mobile",
			Groups: []string{"acme"},
			Volumes: map[string]VolumeConfig{
				"beta-secrets": {Source: "/srv/clients/beta/secrets", Scope: "beta"},
			},
		}
	}

	bad := base()
	bad.Mounts = Mounts{{Source: "/srv/clients/beta/secrets", Path: "/run/secrets"}}
	err := ResolveVolumeMounts(bad)
	if err == nil {
		t.Fatal("expected literal cross-scope mount to fail")
	}
	for _, want := range []string{`source "/srv/clients/beta/secrets"`, `volume "beta-secrets"`, `scope "beta"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err, want)
		}
	}

	// A subpath of the scoped root is the same boundary.
	sub := base()
	sub.Mounts = Mounts{{Source: "/srv/clients/beta/secrets/keys", Path: "/keys"}}
	if err := ResolveVolumeMounts(sub); err == nil {
		t.Fatal("expected literal subpath under another scope to fail")
	}

	// Same-scope literal mounts remain allowed (backward compatible).
	ok := base()
	ok.Groups = []string{"beta"}
	ok.Mounts = Mounts{{Source: "/srv/clients/beta/secrets", Path: "/run/secrets"}}
	if err := ResolveVolumeMounts(ok); err != nil {
		t.Fatalf("matching-group literal mount rejected: %v", err)
	}

	// Sources outside all registered scoped roots are untouched.
	outside := base()
	outside.Mounts = Mounts{{Source: "/srv/shared/tools", Path: "/tools"}}
	if err := ResolveVolumeMounts(outside); err != nil {
		t.Fatalf("unrelated literal mount rejected: %v", err)
	}
}

func TestSharedWritableMountWarnings(t *testing.T) {
	configs := []*Config{
		{Name: "b-box", Status: "present", Mounts: Mounts{{Source: "/srv/shared", Path: "/w"}}},
		{Name: "a-box", Status: "present", Mounts: Mounts{{Source: "/srv/shared", Path: "/w"}}},
		{Name: "ro-box", Status: "present", Mounts: Mounts{{Source: "/srv/shared", Path: "/w", Readonly: true}}},
		{Name: "deleted", Status: "absent", Mounts: Mounts{{Source: "/srv/shared", Path: "/w"}}},
		{Name: "unique", Status: "present", Mounts: Mounts{{Source: "/srv/unique", Path: "/u"}}},
	}
	warnings := SharedWritableMountWarnings(configs)
	if len(warnings) != 1 {
		t.Fatalf("warnings = %+v", warnings)
	}
	want := `instances a-box, b-box mount "/srv/shared" read-write; concurrent writes are not coordinated by the filesystem`
	if warnings[0] != want {
		t.Errorf("warning = %q, want %q", warnings[0], want)
	}
	// Deterministic across input order.
	first := SharedWritableMountWarnings([]*Config{configs[1], configs[0]})
	if !reflect.DeepEqual(first, warnings) {
		t.Errorf("warning order not deterministic: %v vs %v", first, warnings)
	}
}

func TestValidateFleetVolumes(t *testing.T) {
	same := map[string]VolumeConfig{"acme": {Source: "/srv/acme", Scope: "acme"}}
	if err := ValidateFleetVolumes([]*Config{{ConfigFile: "a", Volumes: same}, {ConfigFile: "b", Volumes: map[string]VolumeConfig{"acme": {Source: "/srv/acme", Scope: "acme"}}}}); err != nil {
		t.Fatalf("identical definitions rejected: %v", err)
	}
	err := ValidateFleetVolumes([]*Config{
		{ConfigFile: "a", Volumes: same},
		{ConfigFile: "b", Volumes: map[string]VolumeConfig{"acme": {Source: "/srv/other", Scope: "acme"}}},
	})
	if err == nil || !strings.Contains(err.Error(), `volume "acme" is declared with different definitions`) {
		t.Fatalf("conflict error = %v", err)
	}
}
