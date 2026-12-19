package plan_test

import (
	"testing"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/plan"
)

func deviceManifest() *config.Config {
	uid := 0
	required := true
	return &config.Config{
		Name:   "android-builder",
		Image:  "ubuntu:24.04",
		Status: "present",
		Devices: []config.DeviceConfig{
			{Name: "kvm", Type: "unix-char", Path: "/dev/kvm", UID: &uid, Required: &required},
		},
	}
}

func TestReconciler_Devices_CreatePayload(t *testing.T) {
	p, err := plan.NewReconciler().Compute(deviceManifest(), nil, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if len(p.Steps) != 1 || p.Steps[0].Action != "create" {
		t.Fatalf("steps = %+v", p.Steps)
	}
	dev, ok := p.Steps[0].InstancesPost.Devices["device-kvm"]
	if !ok {
		t.Fatalf("device-kvm missing from create payload: %+v", p.Steps[0].InstancesPost.Devices)
	}
	if dev["type"] != "unix-char" || dev["path"] != "/dev/kvm" || dev["uid"] != "0" || dev["required"] != "true" {
		t.Errorf("create device props = %+v", dev)
	}
}

func TestReconciler_Devices_AddIsInPlaceUpdate(t *testing.T) {
	conf := deviceManifest()
	live := map[string]*plan.InstanceSnapshot{
		"android-builder": {
			Name:    "android-builder",
			Status:  "Running",
			Type:    "container",
			Devices: map[string]map[string]string{"root": {"type": "disk", "path": "/"}},
		},
	}
	p, err := plan.NewReconciler().Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	step := p.Steps[0]
	if step.Action != "update" {
		t.Fatalf("device add must be an in-place update, got action %q", step.Action)
	}
	if step.InstancePut == nil || step.InstancePut.Devices["device-kvm"]["path"] != "/dev/kvm" {
		t.Fatalf("update payload missing device: %+v", step.InstancePut)
	}
	found := false
	for _, diff := range step.Diff {
		if diff.Field == "devices[kvm]" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected devices[kvm] diff, got %+v", step.Diff)
	}
}

func TestReconciler_Devices_IdempotentAndRemovable(t *testing.T) {
	conf := deviceManifest()
	live := map[string]*plan.InstanceSnapshot{
		"android-builder": {
			Name:   "android-builder",
			Status: "Running",
			Type:   "container",
			Devices: map[string]map[string]string{
				"root":       {"type": "disk", "path": "/"},
				"device-kvm": {"type": "unix-char", "path": "/dev/kvm", "source": "/dev/kvm", "uid": "0", "required": "true"},
			},
			Config: map[string]string{"user.lxm.managed": "true", "user.lxm.user": "ubuntu", "user.lxm.image": "ubuntu:24.04"},
		},
	}
	p, err := plan.NewReconciler().Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if p.Steps[0].Action != "noop" {
		t.Errorf("matching device must be idempotent, got action %q diff %+v", p.Steps[0].Action, p.Steps[0].Diff)
	}

	// Removing the device from the manifest retires the managed key via PUT.
	conf.Devices = nil
	p, err = plan.NewReconciler().Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("Compute removal: %v", err)
	}
	step := p.Steps[0]
	if step.Action != "update" || step.InstancePut == nil {
		t.Fatalf("device removal must be an update: %+v", step)
	}
	if _, ok := step.InstancePut.Devices["device-kvm"]; ok {
		t.Errorf("retired device still present in PUT: %+v", step.InstancePut.Devices)
	}
}

func TestReconciler_Devices_ForeignPreserved(t *testing.T) {
	conf := deviceManifest()
	live := map[string]*plan.InstanceSnapshot{
		"android-builder": {
			Name:   "android-builder",
			Status: "Running",
			Type:   "container",
			Devices: map[string]map[string]string{
				"root":       {"type": "disk", "path": "/"},
				"custom-nic": {"type": "nic", "network": "lxdbr0"},
				"manual-dev": {"type": "unix-char", "path": "/dev/fuse"},
			},
			Config: map[string]string{"user.lxm.managed": "true", "user.lxm.user": "ubuntu", "user.lxm.image": "ubuntu:24.04"},
		},
	}
	p, err := plan.NewReconciler().Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	step := p.Steps[0]
	if step.InstancePut == nil {
		t.Fatalf("expected update payload")
	}
	if _, ok := step.InstancePut.Devices["manual-dev"]; !ok {
		t.Errorf("foreign device was dropped from PUT: %+v", step.InstancePut.Devices)
	}
	if dev := step.InstancePut.Devices["device-kvm"]; dev == nil {
		t.Errorf("declared device missing from PUT")
	}
}

func TestReconciler_Devices_ChangedFieldsDiff(t *testing.T) {
	conf := deviceManifest()
	conf.Devices[0].Path = "/dev/kvm"
	conf.Devices[0].Mode = "0660"
	live := map[string]*plan.InstanceSnapshot{
		"android-builder": {
			Name:   "android-builder",
			Status: "Running",
			Type:   "container",
			Devices: map[string]map[string]string{
				"root":       {"type": "disk", "path": "/"},
				"device-kvm": {"type": "unix-char", "path": "/dev/kvm", "uid": "0", "required": "true"},
			},
			Config: map[string]string{"user.lxm.managed": "true", "user.lxm.user": "ubuntu", "user.lxm.image": "ubuntu:24.04"},
		},
	}
	p, err := plan.NewReconciler().Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if p.Steps[0].Action != "update" {
		t.Fatalf("mode change must update, got %q", p.Steps[0].Action)
	}
	if p.Steps[0].InstancePut.Devices["device-kvm"]["mode"] != "0660" {
		t.Errorf("mode missing from payload: %+v", p.Steps[0].InstancePut.Devices)
	}
}

func TestReconciler_Devices_RequiredProviderDefaultTrue(t *testing.T) {
	// Incus/LXD default `required` to true when unset; both sides must
	// canonicalise nil to true or every plan is a spurious update.
	conf := &config.Config{Name: "box", Image: "ubuntu:24.04", Status: "present", Devices: []config.DeviceConfig{
		{Name: "kvm", Type: "unix-char", Path: "/dev/kvm"},
	}}
	live := map[string]*plan.InstanceSnapshot{"box": {
		Name:   "box",
		Status: "Running",
		Type:   "container",
		Devices: map[string]map[string]string{
			"root":       {"type": "disk", "path": "/"},
			"device-kvm": {"type": "unix-char", "path": "/dev/kvm"},
		},
		Config: map[string]string{"user.lxm.managed": "true", "user.lxm.user": "ubuntu", "user.lxm.image": "ubuntu:24.04"},
	}}
	p, err := plan.NewReconciler().Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if p.Steps[0].Action != "noop" {
		t.Errorf("nil required must equal provider default true, got %q diff=%+v", p.Steps[0].Action, p.Steps[0].Diff)
	}

	// Explicit required:false is a real change against the true default.
	f := false
	conf.Devices[0].Required = &f
	p, err = plan.NewReconciler().Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("Compute required=false: %v", err)
	}
	if p.Steps[0].Action != "update" || p.Steps[0].InstancePut.Devices["device-kvm"]["required"] != "false" {
		t.Errorf("required=false not applied: %+v", p.Steps[0])
	}
}
