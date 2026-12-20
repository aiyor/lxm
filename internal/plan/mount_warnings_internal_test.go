package plan

import (
	"testing"

	"github.com/aiyor/lxm/internal/config"
)

func TestMountShadowPrefix_Specificity(t *testing.T) {
	cases := map[string]string{
		"/run/lock/x":   "/run/lock",
		"/run/x":        "/run",
		"/var/lock/x":   "/var/lock",
		"/dev/shm/x":    "/dev/shm",
		"/dev/x":        "/dev",
		"/tmp/x":        "/tmp",
		"/runny":        "",
		"/run/../tmp/x": "/tmp",
	}
	for path, want := range cases {
		if got := mountShadowPrefix(path); got != want {
			t.Errorf("mountShadowPrefix(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestAppendMountShadowWarnings_AbsentGuard(t *testing.T) {
	p := &Plan{}
	appendMountShadowWarnings(p, &config.Config{
		Name:   "gone",
		Status: "absent",
		Mounts: config.Mounts{{Source: "/srv/x", Path: "/run/secrets"}},
	})
	if len(p.Warnings) != 0 {
		t.Fatalf("absent manifest produced warnings: %v", p.Warnings)
	}
}
