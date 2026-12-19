package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProviderConfigPassthrough(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nest.yaml")
	body := `schema: lxm/config/v2
name: android-builder
image: ubuntu:24.04
config:
  security.nesting: "true"
  raw.lxc: |
    lxc.cgroup2.devices.allow = c 10:232 rwm
`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	conf, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if conf.Config["security.nesting"] != "true" || !strings.Contains(conf.Config["raw.lxc"], "c 10:232") {
		t.Errorf("config = %+v", conf.Config)
	}
	if err := conf.Validate(dir); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestProviderConfigReservedKeys(t *testing.T) {
	reserved := []string{
		"user.lxm.managed",
		"user.lxm.config.keys",
		"volatile.base_image",
		"image.os",
		"limits.cpu",
		"user.user-data",
		"boot.mode",
	}
	for _, key := range reserved {
		if err := validateProviderConfig(map[string]string{key: "x"}); err == nil {
			t.Errorf("reserved key %q accepted", key)
		}
	}
	if err := validateProviderConfig(map[string]string{"": "x"}); err == nil {
		t.Error("empty key accepted")
	}
	if err := validateProviderConfig(map[string]string{"security.nesting": "true", "raw.lxc": "x"}); err != nil {
		t.Errorf("valid passthrough rejected: %v", err)
	}
}
