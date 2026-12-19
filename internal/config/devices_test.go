package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeDeviceFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return path
}

func TestLoadConfig_Devices(t *testing.T) {
	dir := t.TempDir()
	path := writeDeviceFile(t, dir, "builder.yaml", `schema: lxm/config/v2
name: android-builder
image: ubuntu:24.04
devices:
  - name: kvm
    type: unix-char
    path: /dev/kvm
    source: /dev/kvm
    mode: "0660"
    uid: 0
    gid: 0
    required: true
  - name: fuse
    type: unix-block
    path: /dev/fuse
`)
	conf, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if err := conf.Validate(dir); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if len(conf.Devices) != 2 {
		t.Fatalf("devices = %+v", conf.Devices)
	}
	kvm := conf.Devices[0]
	if kvm.Type != "unix-char" || kvm.Path != "/dev/kvm" || kvm.Source != "/dev/kvm" ||
		kvm.Mode != "0660" || kvm.UID == nil || *kvm.UID != 0 || kvm.Required == nil || !*kvm.Required {
		t.Errorf("kvm = %+v", kvm)
	}
}

func TestLoadConfig_DeviceErrors(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"unknown type", `devices:
  - {name: kvm, type: gpu, path: /dev/kvm}`, "type"},
		{"relative path", `devices:
  - {name: kvm, type: unix-char, path: dev/kvm}`, "path"},
		{"relative source", `devices:
  - {name: kvm, type: unix-char, path: /dev/kvm, source: dev/kvm}`, "source"},
		{"missing name", `devices:
  - {type: unix-char, path: /dev/kvm}`, "name"},
		{"unknown field", `devices:
  - {name: kvm, type: unix-char, path: /dev/kvm, major: 10}`, "field not allowed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := writeDeviceFile(t, dir, "bad.yaml", "schema: lxm/config/v2\nname: box\nimage: ubuntu:24.04\n"+tc.body+"\n")
			_, err := LoadConfig(path)
			if err == nil || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.want)) {
				t.Fatalf("error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestMergeDevices_ByNameReplaceAndRemove(t *testing.T) {
	base := []DeviceConfig{{Name: "kvm", Type: "unix-char", Path: "/dev/kvm"}}
	overlay := []DeviceConfig{
		{Name: "kvm", Type: "unix-char", Path: "/dev/kvm", Mode: "0666"},
		{Name: "fuse", Type: "unix-char", Path: "/dev/fuse"},
	}
	merged, err := mergeDevicesByName(base, overlay)
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if len(merged) != 2 || merged[0].Mode != "0666" {
		t.Fatalf("merged = %+v", merged)
	}
	removed, err := removeDevicesByName(merged, []string{"fuse"})
	if err != nil || len(removed) != 1 || removed[0].Name != "kvm" {
		t.Fatalf("removed = %+v, err=%v", removed, err)
	}
	if _, err := removeDevicesByName(removed, []string{"missing"}); err == nil {
		t.Fatal("expected remove.devices unmatched error")
	}
	if _, err := mergeDevicesByName(nil, []DeviceConfig{{Name: "kvm", Type: "unix-char", Path: "/dev/kvm"}, {Name: "kvm", Type: "unix-char", Path: "/dev/kvm"}}); err == nil {
		t.Fatal("expected duplicate device error")
	}
}

func TestValidateDevices_Structural(t *testing.T) {
	good := []DeviceConfig{{Name: "kvm", Type: "unix-char", Path: "/dev/kvm"}}
	if err := validateDevices(good); err != nil {
		t.Fatalf("good device rejected: %v", err)
	}
	uid := -1
	bad := [][]DeviceConfig{
		{{Name: "Bad Name", Type: "unix-char", Path: "/dev/kvm"}},
		{{Name: "kvm", Type: "unix-char", Path: "/"}},
		{{Name: "kvm", Type: "unix-char", Path: "/dev/kvm", UID: &uid}},
		{{Name: "kvm", Type: "unix-char", Path: "/dev/kvm"}, {Name: "kvm", Type: "unix-char", Path: "/dev/fuse"}},
	}
	for i, devices := range bad {
		if err := validateDevices(devices); err == nil {
			t.Errorf("case %d accepted: %+v", i, devices)
		}
	}
}

func TestDevicesInheritanceDirectives(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "_base.yaml"), []byte(`schema: lxm/config/v2
base: true
devices:
  - {name: kvm, type: unix-char, path: /dev/kvm}
  - {name: fuse, type: unix-char, path: /dev/fuse}
`), 0o644); err != nil {
		t.Fatalf("write base: %v", err)
	}
	leaf := writeDeviceFile(t, dir, "leaf.yaml", `schema: lxm/config/v2
name: box
image: ubuntu:24.04
include: [_base.yaml]
remove:
  devices: [fuse]
devices:
  - {name: kvm, type: unix-char, path: /dev/kvm, mode: "0660"}
  - {name: tty, type: unix-char, path: /dev/ttyS0}
`)
	conf, err := LoadConfig(leaf)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if len(conf.Devices) != 2 {
		t.Fatalf("devices = %+v", conf.Devices)
	}
	if conf.Devices[0].Name != "kvm" || conf.Devices[0].Mode != "0660" {
		t.Errorf("kvm not replaced: %+v", conf.Devices[0])
	}
	if conf.Devices[1].Name != "tty" {
		t.Errorf("unexpected devices: %+v", conf.Devices)
	}
}

func TestVolumesInheritanceAndRemove(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "_base.yaml"), []byte(`schema: lxm/config/v2
base: true
volumes:
  acme:
    source: /srv/acme
  old:
    source: /srv/old
`), 0o644); err != nil {
		t.Fatalf("write base: %v", err)
	}
	leaf := writeDeviceFile(t, dir, "leaf.yaml", `schema: lxm/config/v2
name: box
image: ubuntu:24.04
include: [_base.yaml]
remove:
  volumes: [old]
`)
	conf, err := LoadConfig(leaf)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if len(conf.Volumes) != 1 || conf.Volumes["acme"].Source != "/srv/acme" {
		t.Errorf("volumes = %+v", conf.Volumes)
	}
	bad := writeDeviceFile(t, dir, "bad.yaml", `schema: lxm/config/v2
name: box
image: ubuntu:24.04
include: [_base.yaml]
remove:
  volumes: [missing]
`)
	if _, err := LoadConfig(bad); err == nil || !strings.Contains(err.Error(), "remove.volumes") {
		t.Fatalf("missing remove.volumes error: %v", err)
	}
}

func TestDeviceValidation_VMAndDuplicatePaths(t *testing.T) {
	vm := &Config{Name: "vm1", Type: "virtual-machine", Status: "absent", Devices: []DeviceConfig{{Name: "kvm", Type: "unix-char", Path: "/dev/kvm"}}}
	if err := vm.Validate(""); err == nil || !strings.Contains(err.Error(), "only supported for containers") {
		t.Fatalf("VM device error = %v", err)
	}
	dup := []DeviceConfig{
		{Name: "kvm", Type: "unix-char", Path: "/dev/kvm"},
		{Name: "kvm2", Type: "unix-char", Path: "/dev/../dev/kvm"},
	}
	if err := validateDevices(dup); err == nil || !strings.Contains(err.Error(), "share path") {
		t.Fatalf("duplicate device path error = %v", err)
	}
}

func TestProviderConfigEmptyValueRejected(t *testing.T) {
	if err := validateProviderConfig(map[string]string{"security.nesting": ""}); err == nil || !strings.Contains(err.Error(), "empty value") {
		t.Fatalf("empty config value error = %v", err)
	}
	for _, key := range []string{"security.secureboot", "security.csm"} {
		if err := validateProviderConfig(map[string]string{key: "true"}); err == nil {
			t.Errorf("reserved VM boot key %q accepted", key)
		}
	}
}

func TestDeviceStringAndJSON(t *testing.T) {
	uid := 0
	req := false
	d := DeviceConfig{Name: "kvm", Type: "unix-char", Path: "/dev/kvm", Source: "/dev/kvm", Mode: "0660", UID: &uid, Required: &req}
	text := d.String()
	if strings.Contains(text, "0xc") || !strings.Contains(text, "uid=0") || !strings.Contains(text, "required=false") {
		t.Errorf("device String = %q", text)
	}
	encoded, err := json.Marshal(d)
	if err != nil {
		t.Fatalf("marshal device: %v", err)
	}
	for _, key := range []string{`"name"`, `"type"`, `"path"`, `"uid"`, `"required"`} {
		if !strings.Contains(string(encoded), key) {
			t.Errorf("device JSON missing %s: %s", key, encoded)
		}
	}
	if strings.Contains(string(encoded), `"Name"`) {
		t.Errorf("device JSON uses Go-cased fields: %s", encoded)
	}
}

func TestDevicePathCollidesWithMount(t *testing.T) {
	conf := &Config{
		Name:    "box",
		Image:   "ubuntu:24.04",
		Devices: []DeviceConfig{{Name: "dev", Type: "unix-char", Path: "/work"}},
		Mounts:  Mounts{{Source: "/srv/work", Path: "/work"}},
	}
	if err := conf.Validate(""); err == nil || !strings.Contains(err.Error(), "shares container path") {
		t.Fatalf("device/mount collision accepted: %v", err)
	}
}
