package config_test

import (
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/config"
)

// TestNormalizeOvs_HostsLocalIsExact: only the exact token "local" selects the
// local host; a value like "localhost" must be rejected at load time instead of
// becoming a confusing runner error (hostexec has no local-prefix heuristic).
func TestNormalizeOvs_HostsLocalIsExact(t *testing.T) {
	cfg := &config.OvsConfig{
		Hosts:   map[string]string{"lab": "localhost"},
		Bridges: []config.OvsBridge{{Name: "lab0", Member: "lab"}},
	}
	if err := config.NormalizeOvs(cfg); err == nil || !strings.Contains(err.Error(), "exactly 'local'") {
		t.Fatalf("expected exact-local validation error, got %v", err)
	}
	cfg.Hosts["lab"] = "local"
	if err := config.NormalizeOvs(cfg); err != nil {
		t.Fatalf("exact local must validate: %v", err)
	}
}
