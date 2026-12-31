package plan_test

import (
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/plan"
)

// containerDiskConf returns a container manifest with one managed filesystem
// data disk, normalized the way config.LoadConfig would normalize it.
func containerDiskConf(diskPath string) *config.Config {
	return &config.Config{
		Name:  "archive-01",
		Type:  "container",
		Image: "ubuntu:24.04",
		User:  "ubuntu",
		Disks: []config.DiskConfig{
			{Name: "data", Status: "present", Size: "50GiB", Pool: "tank", Path: diskPath, Source: "archive-01-data", Managed: true},
		},
	}
}

// TestReconciler_ContainerFilesystemDisk_CreateShape pins issue #72: a
// container filesystem disk is attached with a path (no bus) and its managed
// volume is provisioned as a filesystem custom volume.
func TestReconciler_ContainerFilesystemDisk_CreateShape(t *testing.T) {
	rec := plan.NewReconciler()
	p, err := rec.Compute(containerDiskConf("/var/lib/archive"), nil, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	step := p.Steps[0]
	if step.Action != "create" || step.InstancesPost == nil {
		t.Fatalf("expected create with payload, got %+v", step)
	}
	dev := step.InstancesPost.Devices["disk-data"]
	if dev == nil {
		t.Fatalf("missing disk-data device: %+v", step.InstancesPost.Devices)
	}
	if dev["type"] != "disk" || dev["pool"] != "tank" || dev["source"] != "archive-01-data" || dev["path"] != "/var/lib/archive" {
		t.Fatalf("unexpected container disk device: %v", dev)
	}
	if dev["io.bus"] != "" {
		t.Fatalf("container filesystem disk must not carry io.bus: %v", dev)
	}
	if len(step.VolumeOps) != 1 {
		t.Fatalf("expected one volume op, got %+v", step.VolumeOps)
	}
	op := step.VolumeOps[0]
	if op.Op != "create" || op.Name != "archive-01-data" || op.Pool != "tank" || op.ContentType != "filesystem" || op.Size != "50GiB" {
		t.Fatalf("unexpected volume op: %+v", op)
	}
}

// TestReconciler_ContainerFilesystemDisk_ShadowWarning pins the issue #72
// requirement that container disk paths participate in the container tmpfs
// shadow advisory.
func TestReconciler_ContainerFilesystemDisk_ShadowWarning(t *testing.T) {
	rec := plan.NewReconciler()
	p, err := rec.Compute(containerDiskConf("/run/data"), nil, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	found := false
	for _, w := range p.Warnings {
		if strings.Contains(w, `disk "data"`) && strings.Contains(w, "shadowed") && strings.Contains(w, "/run") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected a tmpfs-shadow warning for the container disk path, got %v", p.Warnings)
	}
}

// TestReconciler_VMBlockDisk_UnaffectedByContainerRules guards the VM-only
// block mode against the #72 change.
func TestReconciler_VMBlockDisk_UnaffectedByContainerRules(t *testing.T) {
	rec := plan.NewReconciler()
	conf := &config.Config{
		Name:  "db-vm",
		Type:  "virtual-machine",
		Image: "ubuntu:24.04",
		User:  "ubuntu",
		VM:    &config.VMConfig{BootMode: "uefi-nosecureboot"},
		Disks: []config.DiskConfig{
			{Name: "wal", Status: "present", Size: "20GiB", Pool: "default", Bus: "virtio-scsi", Source: "db-vm-wal", Managed: true},
		},
	}
	p, err := rec.Compute(conf, nil, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	step := p.Steps[0]
	if step.VolumeOps[0].ContentType != "block" {
		t.Fatalf("VM block disk must keep block content type, got %+v", step.VolumeOps)
	}
	if step.InstancesPost.Devices["disk-wal"]["path"] != "" {
		t.Fatalf("VM block device must not carry a path: %+v", step.InstancesPost.Devices["disk-wal"])
	}
}
