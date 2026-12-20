package plan_test

import (
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/plan"
)

func shadowPlan(t *testing.T, mounts config.Mounts, status string) *plan.Plan {
	t.Helper()
	conf := &config.Config{
		Name:   "shadow-box",
		Image:  "ubuntu:24.04",
		Status: status,
		Mounts: mounts,
	}
	p, err := plan.NewReconciler().Compute(conf, nil, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	return p
}

func TestMountShadowWarnings(t *testing.T) {
	cases := []struct {
		path   string
		prefix string // "" = no warning
	}{
		{"/run/secrets", "/run"},
		{"/run", "/run"},
		{"/run/lock/foo", "/run/lock"},
		{"/var/lock/foo", "/var/lock"},
		{"/run/../run/keys", "/run"},
		{"/var/run/secrets", "/var/run"},
		{"/tmp/work", "/tmp"},
		{"/dev/shm/x", "/dev/shm"},
		{"/dev/pts/1", "/dev/pts"},
		{"/dev/kvm", "/dev"},
		{"/proc/self/x", "/proc"},
		{"/sys/fs/x", "/sys"},
		{"/srv/secrets", ""},
		{"/runny", ""},
		{"/tmpfoo/x", ""},
	}
	for _, tc := range cases {
		p := shadowPlan(t, config.Mounts{{Source: "/srv/src", Path: tc.path}}, "present")
		has := len(p.Warnings) > 0
		if tc.prefix == "" {
			if has {
				t.Errorf("%s: unexpected warning %v", tc.path, p.Warnings)
			}
			continue
		}
		if !has {
			t.Errorf("%s: missing shadow warning", tc.path)
			continue
		}
		if !strings.Contains(p.Warnings[0], "at or under \""+tc.prefix+"\"") || !strings.Contains(p.Warnings[0], tc.path) {
			t.Errorf("%s: warning %q missing exact prefix %q/path", tc.path, p.Warnings[0], tc.prefix)
		}
	}
}

func TestMountShadowWarnings_AbsentAndOrder(t *testing.T) {
	p := shadowPlan(t, config.Mounts{{Source: "/srv/a", Path: "/run/keys"}}, "absent")
	if len(p.Warnings) != 0 {
		t.Errorf("status: absent must not warn: %v", p.Warnings)
	}

	p = shadowPlan(t, config.Mounts{
		{Source: "/srv/a", Path: "/opt/data"},
		{Source: "/srv/b", Path: "/run/keys"},
		{Source: "/srv/c", Path: "/tmp/work"},
	}, "present")
	if len(p.Warnings) != 2 {
		t.Fatalf("warnings = %v", p.Warnings)
	}
	if !strings.Contains(p.Warnings[0], "/run/keys") || !strings.Contains(p.Warnings[1], "/tmp/work") {
		t.Errorf("warning order is not mount order: %v", p.Warnings)
	}
}

func TestMountShadowWarnings_VMNotWarned(t *testing.T) {
	// VM host paths are virtiofs-mounted by the guest lxd-agent after boot, so
	// the pre-init tmpfs shadowing mechanism does not apply.
	conf := &config.Config{
		Name:   "vm-box",
		Type:   "virtual-machine",
		Image:  "ubuntu:24.04",
		Status: "present",
		Mounts: config.Mounts{{Source: "/srv/src", Path: "/run/secrets"}},
	}
	p, err := plan.NewReconciler().Compute(conf, nil, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	for _, warning := range p.Warnings {
		if strings.Contains(warning, "shadowed") {
			t.Fatalf("VM mount must not produce the container shadow warning: %v", p.Warnings)
		}
	}
}

func TestMountShadowWarnings_DevicesUnaffected(t *testing.T) {
	conf := &config.Config{
		Name:    "dev-box",
		Image:   "ubuntu:24.04",
		Status:  "present",
		Devices: []config.DeviceConfig{{Name: "kvm", Type: "unix-char", Path: "/dev/kvm"}},
	}
	p, err := plan.NewReconciler().Compute(conf, nil, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	for _, warning := range p.Warnings {
		if strings.Contains(warning, "shadowed") {
			t.Fatalf("device passthrough must not trigger mount-shadow warning: %v", p.Warnings)
		}
	}
}
