package plan_test

import (
	"testing"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/plan"
)

func configManifest() *config.Config {
	return &config.Config{
		Name:   "nest-box",
		Image:  "ubuntu:24.04",
		Status: "present",
		Config: map[string]string{"security.nesting": "true", "raw.lxc": "lxc.cgroup2.devices.allow = c 10:232 rwm"},
	}
}

func TestReconciler_ProviderConfig_CreateAndUpdate(t *testing.T) {
	p, err := plan.NewReconciler().Compute(configManifest(), nil, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("Compute create: %v", err)
	}
	post := p.Steps[0].InstancesPost
	if post.Config["security.nesting"] != "true" || post.Config[config.ProviderConfigMarker] != "raw.lxc,security.nesting" {
		t.Fatalf("create config = %+v", post.Config)
	}

	live := map[string]*plan.InstanceSnapshot{
		"nest-box": {
			Name:   "nest-box",
			Status: "Running",
			Type:   "container",
			Config: map[string]string{
				"user.lxm.managed":          "true",
				"user.lxm.user":             "ubuntu",
				"user.lxm.image":            "ubuntu:24.04",
				"security.nesting":          "false",
				"raw.lxc":                   "old",
				config.ProviderConfigMarker: "raw.lxc,security.nesting",
			},
			Devices: map[string]map[string]string{"root": {"type": "disk", "path": "/"}},
		},
	}
	p, err = plan.NewReconciler().Compute(configManifest(), live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("Compute update: %v", err)
	}
	step := p.Steps[0]
	if step.Action != "update" || step.InstancePut == nil {
		t.Fatalf("expected update, got %+v", step)
	}
	if step.InstancePut.Config["security.nesting"] != "true" {
		t.Errorf("update config = %+v", step.InstancePut.Config)
	}
	found := false
	for _, diff := range step.Diff {
		if diff.Field == "config[security.nesting]" {
			found = true
		}
	}
	if !found {
		t.Errorf("missing config diff: %+v", step.Diff)
	}
}

func TestReconciler_ProviderConfig_IdempotentAndRemoval(t *testing.T) {
	live := map[string]*plan.InstanceSnapshot{
		"nest-box": {
			Name:   "nest-box",
			Status: "Running",
			Type:   "container",
			Config: map[string]string{
				"user.lxm.managed":          "true",
				"user.lxm.user":             "ubuntu",
				"user.lxm.image":            "ubuntu:24.04",
				"security.nesting":          "true",
				"raw.lxc":                   "lxc.cgroup2.devices.allow = c 10:232 rwm",
				config.ProviderConfigMarker: "raw.lxc,security.nesting",
			},
			Devices: map[string]map[string]string{"root": {"type": "disk", "path": "/"}},
		},
	}
	p, err := plan.NewReconciler().Compute(configManifest(), live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("Compute idempotent: %v", err)
	}
	if p.Steps[0].Action != "noop" {
		t.Errorf("matching config must be noop, got %q: %+v", p.Steps[0].Action, p.Steps[0].Diff)
	}

	// Removing the whole block retires only lxm-owned keys via the marker.
	conf := configManifest()
	conf.Config = nil
	p, err = plan.NewReconciler().Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("Compute removal: %v", err)
	}
	step := p.Steps[0]
	if step.Action != "update" || step.InstancePut == nil {
		t.Fatalf("config removal must update: %+v", step)
	}
	if _, ok := step.InstancePut.Config["security.nesting"]; ok {
		t.Errorf("retired key still in PUT: %+v", step.InstancePut.Config)
	}
	if _, ok := step.InstancePut.Config[config.ProviderConfigMarker]; ok {
		t.Errorf("marker still in PUT: %+v", step.InstancePut.Config)
	}
	if _, ok := step.InstancePut.Config["user.lxm.managed"]; !ok {
		t.Errorf("lxm-managed keys lost: %+v", step.InstancePut.Config)
	}
}

func TestReconciler_ProviderConfig_AdoptionClaimsMatchingValue(t *testing.T) {
	live := map[string]*plan.InstanceSnapshot{
		"nest-box": {
			Name:   "nest-box",
			Status: "Running",
			Type:   "container",
			Config: map[string]string{
				"user.lxm.managed": "true",
				"user.lxm.user":    "ubuntu",
				"user.lxm.image":   "ubuntu:24.04",
				"security.nesting": "true",
			},
			Devices: map[string]map[string]string{"root": {"type": "disk", "path": "/"}},
		},
	}
	conf := &config.Config{
		Name: "nest-box", Image: "ubuntu:24.04", Status: "present",
		Config: map[string]string{"security.nesting": "true"},
	}
	p, err := plan.NewReconciler().Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	step := p.Steps[0]
	if step.Action != "update" || step.InstancePut == nil {
		t.Fatalf("equal unmarked config must be claimed via update: %+v", step)
	}
	if step.InstancePut.Config[config.ProviderConfigMarker] != "security.nesting" {
		t.Errorf("marker not written: %+v", step.InstancePut.Config)
	}
	found := false
	for _, diff := range step.Diff {
		if diff.Field == "config[security.nesting].owned" {
			found = true
		}
	}
	if !found {
		t.Errorf("ownership claim diff missing: %+v", step.Diff)
	}
}
