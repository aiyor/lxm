package plan_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/plan"
)

// writeRecipeFixture creates a runnable recipe script in a fresh temp dir and
// returns the dir plus the manifest-relative script path. Plan reads declared
// recipe files at plan time (issue #48 R1), so every recipe fixture must exist.
func writeRecipeFixture(t *testing.T, name string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("writing recipe fixture %s: %v", name, err)
	}
	return dir, name
}

func TestReconciler_NilManifest_Error(t *testing.T) {
	r := plan.NewReconciler()
	_, err := r.Compute(nil, nil, nil, nil, config.BuiltinImageRemotes(), false)
	if err == nil {
		t.Fatalf("expected error for nil manifest")
	}
}

func TestReconciler_Compute_Create(t *testing.T) {
	rec := plan.NewReconciler()
	baseDir, script := writeRecipeFixture(t, "setup.sh")

	conf := &config.Config{
		Name:          "box1",
		Image:         "ubuntu:24.04",
		User:          "ubuntu",
		ConfigBaseDir: baseDir,
		Recipes: []config.RecipeGroup{
			{RunAs: "root", Scripts: []string{script}},
		},
	}

	p, err := rec.Compute(conf, nil, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(p.Steps) != 1 {
		t.Fatalf("expected 1 step, got %d", len(p.Steps))
	}

	step := p.Steps[0]
	if step.Action != "create" {
		t.Errorf("expected action 'create', got %q", step.Action)
	}
	if !step.Changed {
		t.Errorf("expected changed=true")
	}
	if len(step.Recipes) != 1 {
		t.Errorf("expected 1 recipe step attached")
	}
	if step.InstancesPost.Config["user.lxm.managed"] != "true" {
		t.Errorf("expected user.lxm.managed=true in InstancesPost payload")
	}
}

func TestReconciler_Compute_AbsentStatus(t *testing.T) {
	rec := plan.NewReconciler()

	conf := &config.Config{
		Name:   "box1",
		Status: "absent",
	}

	// Absent status when instance doesn't exist -> noop
	p, err := rec.Compute(conf, nil, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p.Steps[0].Action != "noop" {
		t.Errorf("expected action 'noop' for absent status when non-existent, got %q", p.Steps[0].Action)
	}

	// Absent status when instance exists -> delete
	live := map[string]*plan.InstanceSnapshot{
		"box1": {Name: "box1", Status: "Running", ETag: "etag1"},
	}
	p2, err := rec.Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p2.Steps[0].Action != "delete" {
		t.Errorf("expected action 'delete', got %q", p2.Steps[0].Action)
	}
}

func TestReconciler_Compute_Update_UserGroupsMountsNetworks(t *testing.T) {
	rec := plan.NewReconciler()
	baseDir, script := writeRecipeFixture(t, "app.sh")

	conf := &config.Config{
		Name:          "box1",
		Image:         "ubuntu:24.04",
		User:          "devuser",
		ConfigBaseDir: baseDir,
		Groups:        []string{"dev", "staging"},
		Mounts: []config.Mount{
			{Source: "/tmp/data", Path: "/mnt/data"},
		},
		Networks: []config.NetworkConfig{
			{Name: "eth0", IPv4: "10.0.0.10", Parent: "lxdbr0"},
		},
		Recipes: []config.RecipeGroup{
			{Scripts: []string{script}},
		},
	}

	live := map[string]*plan.InstanceSnapshot{
		"box1": {
			Name:   "box1",
			Status: "Running",
			Config: map[string]string{
				"image.os":        "ubuntu",
				"image.release":   "24.04",
				"user.lxm.user":   "ubuntu",
				"user.lxm.groups": "oldgroup",
			},
			Devices: map[string]map[string]string{
				"olddisk": {"type": "disk", "source": "/old", "path": "/mnt/old"},
				"eth0":    {"type": "nic", "ipv4.address": "10.0.0.99", "parent": "lxdbr0"},
			},
		},
	}

	p, err := rec.Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if p.Steps[0].Action != "update" {
		t.Errorf("expected action 'update', got %q", p.Steps[0].Action)
	}
	if len(p.Steps[0].Diff) == 0 {
		t.Errorf("expected field diffs for user, groups, mounts, networks")
	}
	if len(p.Steps[0].Recipes) != 1 {
		t.Errorf("expected recipe attached")
	}
}

// B2/B3: mount devices must carry shift=true (idmapping) and NIC devices must
// carry nictype=bridged on both create and update payloads, matching the
// SPEC_MANIFEST contract.
func TestReconciler_Compute_MountAndNicDeviceProps(t *testing.T) {
	rec := plan.NewReconciler()

	conf := &config.Config{
		Name:  "box1",
		Image: "ubuntu:24.04",
		User:  "ubuntu",
		Mounts: []config.Mount{
			{Source: "/tmp/data", Path: "/mnt/data"},
		},
		Networks: []config.NetworkConfig{
			{Name: "eth0", Parent: "lxdbr0"},
		},
	}

	// Create path
	p, err := rec.Compute(conf, nil, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	post := p.Steps[0].InstancesPost
	mountDev, ok := post.Devices["mount0"]
	if !ok {
		t.Fatalf("expected mount0 device in create payload, got %v", post.Devices)
	}
	if mountDev["shift"] != "true" {
		t.Errorf("expected shift=true on mount0, got %q", mountDev["shift"])
	}
	nicDev, ok := post.Devices["eth0"]
	if !ok {
		t.Fatalf("expected eth0 device in create payload, got %v", post.Devices)
	}
	if nicDev["network"] != "lxdbr0" {
		t.Errorf("expected network=lxdbr0 on eth0, got %q", nicDev["network"])
	}

	// Update path (live image matches manifest, but user differs -> update)
	live := map[string]*plan.InstanceSnapshot{
		"box1": {
			Name:   "box1",
			Status: "Running",
			Config: map[string]string{
				"image.os":      "ubuntu",
				"image.release": "24.04",
				"user.lxm.user": "olduser",
			},
			Devices: map[string]map[string]string{
				"root":   {"type": "disk", "path": "/", "pool": "default"},
				"mount0": {"type": "disk", "source": "/tmp/data", "path": "/mnt/data", "shift": "true"},
				"eth0":   {"type": "nic", "name": "eth0", "network": "lxdbr0"},
			},
		},
	}
	p2, err := rec.Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p2.Steps[0].Action != "update" {
		t.Fatalf("expected action 'update', got %q", p2.Steps[0].Action)
	}
	put := p2.Steps[0].InstancePut
	putMount := put.Devices["mount0"]
	if putMount["shift"] != "true" {
		t.Errorf("expected shift=true on mount0 in update payload, got %q", putMount["shift"])
	}
	putNic := put.Devices["eth0"]
	if putNic["network"] != "lxdbr0" {
		t.Errorf("expected network=lxdbr0 on eth0 in update payload, got %q", putNic["network"])
	}
}

// B5: network-config must be emitted as user.network-config on create and
// config update, and a drift must trigger an update (not silently inert).
func TestReconciler_Compute_NetworkConfig_EmittedAndDiffed(t *testing.T) {
	rec := plan.NewReconciler()

	const netCfg = "version: 2\nethernets:\n  eth0:\n    dhcp4: true\n"
	conf := &config.Config{
		Name:          "box1",
		Image:         "ubuntu:24.04",
		User:          "ubuntu",
		NetworkConfig: netCfg,
	}

	// Create path: user.network-config present in the create payload.
	p, err := rec.Compute(conf, nil, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := p.Steps[0].InstancesPost.Config["user.network-config"]; got != netCfg {
		t.Errorf("expected user.network-config on create payload, got %q", got)
	}

	// Update path: live has a different network-config -> update with the new value.
	live := map[string]*plan.InstanceSnapshot{
		"box1": {
			Name:   "box1",
			Status: "Running",
			Config: map[string]string{
				"image.os":            "ubuntu",
				"image.release":       "24.04",
				"user.lxm.user":       "ubuntu",
				"user.network-config": "version: 2\nethernets:\n  eth0:\n    dhcp4: false\n",
			},
		},
	}
	p2, err := rec.Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p2.Steps[0].Action != "update" {
		t.Fatalf("expected action 'update' on network-config drift, got %q", p2.Steps[0].Action)
	}
	if got := p2.Steps[0].InstancePut.Config["user.network-config"]; got != netCfg {
		t.Errorf("expected updated user.network-config in update payload, got %q", got)
	}

	// Noop path: live network-config already matches.
	liveMatch := map[string]*plan.InstanceSnapshot{
		"box1": {
			Name:   "box1",
			Status: "Running",
			Config: map[string]string{
				"image.os":            "ubuntu",
				"image.release":       "24.04",
				"user.lxm.user":       "ubuntu",
				"user.network-config": netCfg,
			},
		},
	}
	p3, err := rec.Compute(conf, liveMatch, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p3.Steps[0].Action != "noop" {
		t.Errorf("expected action 'noop' when network-config matches, got %q", p3.Steps[0].Action)
	}

	// Drop path: a manifest without network-config, applied to a container
	// with a stale user.network-config, must clear the key on the next update.
	confNoNet := &config.Config{
		Name:  "box1",
		Image: "ubuntu:24.04",
		User:  "newuser", // different user forces an update
	}
	liveStale := map[string]*plan.InstanceSnapshot{
		"box1": {
			Name:   "box1",
			Status: "Running",
			Config: map[string]string{
				"image.os":            "ubuntu",
				"image.release":       "24.04",
				"user.lxm.user":       "ubuntu",
				"user.network-config": "version: 2\nethernets:\n  eth0:\n    dhcp4: false\n",
			},
		},
	}
	p4, err := rec.Compute(confNoNet, liveStale, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p4.Steps[0].Action != "update" {
		t.Fatalf("expected action 'update' for user drift, got %q", p4.Steps[0].Action)
	}
	if _, exists := p4.Steps[0].InstancePut.Config["user.network-config"]; exists {
		t.Errorf("expected stale user.network-config to be cleared in update payload, got %q",
			p4.Steps[0].InstancePut.Config["user.network-config"])
	}
}

func TestReconciler_Compute_Recreate_ImageChange(t *testing.T) {
	rec := plan.NewReconciler()
	baseDir, script := writeRecipeFixture(t, "setup.sh")

	conf := &config.Config{
		Name:          "box1",
		Image:         "ubuntu:24.04",
		User:          "ubuntu",
		ConfigBaseDir: baseDir,
		Recipes: []config.RecipeGroup{
			{RunAs: "root", Scripts: []string{script}},
		},
	}

	live := map[string]*plan.InstanceSnapshot{
		"box1": {
			Name:         "box1",
			Status:       "Running",
			HasSnapshots: true,
			Config: map[string]string{
				"image.os":      "ubuntu",
				"image.release": "22.04",
			},
		},
	}

	// Without LXD rebuild extension -> RebuildFallback = true
	p, err := rec.Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	step := p.Steps[0]
	if step.Action != "recreate" {
		t.Errorf("expected action 'recreate', got %q", step.Action)
	}
	if !step.RebuildFallback {
		t.Errorf("expected RebuildFallback=true when rebuild extension missing")
	}
	if !step.PurgeSnapshots {
		t.Errorf("expected PurgeSnapshots=true when instance has snapshots")
	}

	// With LXD rebuild extension -> RebuildFallback = false
	p2, _ := rec.Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), true)
	if p2.Steps[0].RebuildFallback {
		t.Errorf("expected RebuildFallback=false when rebuild extension present")
	}
}

// Regression (lxm_mount_bug.md §6.1): config.Mounts is now the named Mounts
// type; reflect.DeepEqual against the []config.Mount live list must not
// produce spurious mount diffs when the live devices match the manifest.
func TestReconciler_Compute_NoSpuriousMountDiff(t *testing.T) {
	rec := plan.NewReconciler()

	conf := &config.Config{
		Name:  "box1",
		Image: "ubuntu:24.04",
		User:  "ubuntu",
		Mounts: []config.Mount{
			{Source: "/tmp/data", Path: "/mnt/data"},
		},
	}

	live := map[string]*plan.InstanceSnapshot{
		"box1": {
			Name:   "box1",
			Status: "Running",
			Config: map[string]string{
				"image.os":      "ubuntu",
				"image.release": "24.04",
				"user.lxm.user": "ubuntu",
			},
			Devices: map[string]map[string]string{
				"root":   {"type": "disk", "source": "ubuntu-24.04", "path": "/"},
				"mount0": {"type": "disk", "source": "/tmp/data", "path": "/mnt/data"},
			},
		},
	}

	p, err := rec.Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p.Steps[0].Action != "noop" {
		t.Fatalf("expected action 'noop' when mounts match, got %q (diffs=%+v)", p.Steps[0].Action, p.Steps[0].Diff)
	}
}

func TestReconciler_Compute_PowerStateStop(t *testing.T) {
	rec := plan.NewReconciler()

	conf := &config.Config{
		Name:  "box1",
		Image: "ubuntu:24.04",
		State: "stopped",
	}

	live := map[string]*plan.InstanceSnapshot{
		"box1": {
			Name:   "box1",
			Status: "Running",
			Config: map[string]string{
				"image.os":      "ubuntu",
				"image.release": "24.04",
			},
		},
	}

	p, err := rec.Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p.Steps[0].Action != "stop" {
		t.Errorf("expected action 'stop', got %q", p.Steps[0].Action)
	}
}

func TestReconciler_Compute_CreateStoppedContainer_SetsStopPowerTransition(t *testing.T) {
	rec := plan.NewReconciler()

	conf := &config.Config{
		Name:  "box1",
		Image: "ubuntu:22.04",
		State: "stopped",
	}

	p, err := rec.Compute(conf, nil, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p.Steps[0].Action != "create" {
		t.Errorf("expected action 'create', got %q", p.Steps[0].Action)
	}
	if p.Steps[0].PowerTransition != "stop" {
		t.Errorf("expected PowerTransition 'stop' for state: stopped create, got %q", p.Steps[0].PowerTransition)
	}
}

func TestReconciler_Compute_RecreatePowerTransitions(t *testing.T) {
	rec := plan.NewReconciler()

	confRunning := &config.Config{
		Name:  "box1",
		Image: "ubuntu:24.04",
		State: "running",
	}

	confStopped := &config.Config{
		Name:  "box2",
		Image: "ubuntu:24.04",
		State: "stopped",
	}

	liveRunning := map[string]*plan.InstanceSnapshot{
		"box1": {
			Name:   "box1",
			Status: "Running",
			Config: map[string]string{"image.os": "ubuntu", "image.release": "22.04"},
		},
	}
	liveStopped := map[string]*plan.InstanceSnapshot{
		"box2": {
			Name:   "box2",
			Status: "Stopped",
			Config: map[string]string{"image.os": "ubuntu", "image.release": "22.04"},
		},
	}

	pRun, err := rec.Compute(confRunning, liveRunning, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil || pRun.Steps[0].PowerTransition != "start" {
		t.Errorf("expected PowerTransition 'start' for running recreate, got %q", pRun.Steps[0].PowerTransition)
	}

	pStop, err := rec.Compute(confStopped, liveStopped, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil || pStop.Steps[0].PowerTransition != "stop" {
		t.Errorf("expected PowerTransition 'stop' for stopped recreate, got %q", pStop.Steps[0].PowerTransition)
	}
}

func TestReconciler_Compute_ImageDescriptionFallback(t *testing.T) {
	rec := plan.NewReconciler()

	conf := &config.Config{
		Name:  "box1",
		Image: "Ubuntu 22.04 LTS server",
	}

	// Live snapshot with image.description instead of image.os
	live := map[string]*plan.InstanceSnapshot{
		"box1": {
			Name:   "box1",
			Status: "Running",
			Config: map[string]string{
				"image.description": "Ubuntu 22.04 LTS server",
			},
		},
	}

	p, err := rec.Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p.Steps[0].Action != "noop" {
		t.Errorf("expected action 'noop' when image description matches, got %q", p.Steps[0].Action)
	}
}

// B4: a container created from alias ubuntu:22.04 reports its live image as
// os:release (ubuntu:jammy, the codename). Re-planning must be a no-op, not a
// recreate — and an alias for a different OS must still recreate.
func TestReconciler_Compute_AliasImage_ReplanNoop(t *testing.T) {
	rec := plan.NewReconciler()

	conf := &config.Config{
		Name:  "box1",
		Image: "ubuntu:22.04",
		User:  "ubuntu",
	}

	live := map[string]*plan.InstanceSnapshot{
		"box1": {
			Name:   "box1",
			Status: "Running",
			Config: map[string]string{
				"image.os":            "ubuntu",
				"image.release":       "jammy",
				"image.version":       "22.04",
				"image.description":   "ubuntu 22.04 LTS amd64 (release) (20240111_07:42)",
				"volatile.base_image": "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
				"user.lxm.user":       "ubuntu",
			},
		},
	}

	p, err := rec.Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p.Steps[0].Action != "noop" {
		t.Errorf("expected action 'noop' for alias-created container on re-plan, got %q", p.Steps[0].Action)
	}

	// Same alias against a live container from a different OS must recreate.
	liveAlpine := map[string]*plan.InstanceSnapshot{
		"box1": {
			Name:   "box1",
			Status: "Running",
			Config: map[string]string{
				"image.os":      "alpine",
				"image.release": "3.19",
				"image.version": "3.19.1",
			},
		},
	}
	p2, err := rec.Compute(conf, liveAlpine, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p2.Steps[0].Action != "recreate" {
		t.Errorf("expected action 'recreate' for image OS mismatch, got %q", p2.Steps[0].Action)
	}
}

// B4: fingerprint manifests match the live volatile.base_image, so re-planning
// a container created from a fingerprint is a no-op.
func TestReconciler_Compute_FingerprintImage_ReplanNoop(t *testing.T) {
	rec := plan.NewReconciler()

	const fp = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	conf := &config.Config{
		Name:  "box1",
		Image: fp,
		User:  "ubuntu",
	}

	live := map[string]*plan.InstanceSnapshot{
		"box1": {
			Name:   "box1",
			Status: "Running",
			Config: map[string]string{
				"volatile.base_image": fp,
				"user.lxm.user":       "ubuntu",
			},
		},
	}

	p, err := rec.Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p.Steps[0].Action != "noop" {
		t.Errorf("expected action 'noop' for fingerprint-created container on re-plan, got %q", p.Steps[0].Action)
	}

	// A fingerprint prefix (12 hex chars, per the #Fingerprint schema) must
	// match the same live instance.
	confPrefix := &config.Config{
		Name:  "box1",
		Image: fp[:12],
		User:  "ubuntu",
	}
	pPrefix, err := rec.Compute(confPrefix, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if pPrefix.Steps[0].Action != "noop" {
		t.Errorf("expected action 'noop' for fingerprint-prefix re-plan, got %q", pPrefix.Steps[0].Action)
	}
}

func TestReconciler_Compute_NilConfigSnapshot(t *testing.T) {
	rec := plan.NewReconciler()

	conf := &config.Config{
		Name:  "box1",
		Image: "ubuntu:24.04",
	}

	live := map[string]*plan.InstanceSnapshot{
		"box1": {
			Name:   "box1",
			Status: "Running",
		},
	}

	p, err := rec.Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p.Steps[0].Action != "update" && p.Steps[0].Action != "noop" {
		t.Errorf("unexpected action: %q", p.Steps[0].Action)
	}
}

func TestPlan_ToJSON(t *testing.T) {
	p := &plan.Plan{
		Schema: "lxm/plan/v1",
		Steps: []plan.Step{
			{Container: "box1", Action: "create", Changed: true},
		},
	}

	jsonStr, err := p.ToJSON()
	if err != nil {
		t.Fatalf("unexpected error serializing plan to JSON: %v", err)
	}
	if jsonStr == "" {
		t.Errorf("expected non-empty JSON output")
	}
}

func TestReconciler_Compute_CloudInitError_ReturnsError(t *testing.T) {
	rec := plan.NewReconciler()

	// CloudInit set to non-existent file path
	conf := &config.Config{
		Name:      "box1",
		Image:     "ubuntu:22.04",
		CloudInit: "nonexistent_file_path_12345.yaml",
	}

	_, err := rec.Compute(conf, nil, nil, nil, config.BuiltinImageRemotes(), false)
	if err == nil {
		t.Fatalf("expected error when CloudInit file resolution fails")
	}

	live := map[string]*plan.InstanceSnapshot{
		"box1": {
			Name:   "box1",
			Status: "Running",
			Config: map[string]string{"image.os": "ubuntu", "image.release": "22.04"},
		},
	}
	confUpdate := &config.Config{
		Name:      "box1",
		Image:     "ubuntu:22.04",
		User:      "newuser",
		CloudInit: "nonexistent_file_path_12345.yaml",
	}
	_, err = rec.Compute(confUpdate, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err == nil {
		t.Fatalf("expected error when CloudInit file resolution fails on existing container update")
	}
}

func TestReconciler_Compute_MountsAndNetworksDiff(t *testing.T) {
	rec := plan.NewReconciler()

	conf := &config.Config{
		Name:  "box1",
		Image: "ubuntu:24.04",
		Mounts: []config.Mount{
			{Source: "/host/data", Path: "/mnt/data", Recursive: true, Readonly: true},
		},
		Networks: []config.NetworkConfig{
			{Name: "eth0", IPv4: "10.0.0.20", Parent: "lxdbr0"},
		},
	}

	// Live has different mount and network
	live := map[string]*plan.InstanceSnapshot{
		"box1": {
			Name:   "box1",
			Status: "Running",
			Config: map[string]string{"image.os": "ubuntu", "image.release": "24.04"},
			Devices: map[string]map[string]string{
				"mount0": {"type": "disk", "source": "/host/old", "path": "/mnt/data"},
				"eth0":   {"type": "nic", "ipv4.address": "10.0.0.10", "parent": "lxdbr0"},
			},
		},
	}

	p, err := rec.Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if p.Steps[0].Action != "update" {
		t.Fatalf("expected action 'update', got %q", p.Steps[0].Action)
	}
}

func TestReconciler_Compute_RecipeYAML(t *testing.T) {
	tmpDir := t.TempDir()
	recipeFile := filepath.Join(tmpDir, "test_recipe.yaml")
	_ = os.WriteFile(recipeFile, []byte("schema: lxm/recipe/v1\nname: custom-recipe\nrun_as: appuser\nscripts: [setup.sh]\n"), 0644)
	if err := os.WriteFile(filepath.Join(tmpDir, "setup.sh"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("writing script: %v", err)
	}

	rec := plan.NewReconciler()
	conf := &config.Config{
		Name:          "box1",
		Image:         "ubuntu:24.04",
		ConfigBaseDir: tmpDir,
		Recipes: []config.RecipeGroup{
			{RunAs: "overridden-user", Scripts: []string{"test_recipe.yaml"}},
		},
	}

	p, err := rec.Compute(conf, nil, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(p.Steps[0].Recipes) != 1 {
		t.Fatalf("expected 1 recipe step")
	}
	if p.Steps[0].Recipes[0].Name != "custom-recipe" {
		t.Errorf("expected recipe name 'custom-recipe', got %q", p.Steps[0].Recipes[0].Name)
	}
}

func TestReconciler_Compute_AllSummaryActions(t *testing.T) {
	rec := plan.NewReconciler()

	// Test recreate
	confRecreate := &config.Config{Name: "box1", Image: "ubuntu:24.04"}
	liveRecreate := map[string]*plan.InstanceSnapshot{
		"box1": {Name: "box1", Status: "Running", Config: map[string]string{"image.os": "ubuntu", "image.release": "22.04"}},
	}
	p1, _ := rec.Compute(confRecreate, liveRecreate, nil, nil, config.BuiltinImageRemotes(), false)
	if p1.Summary.Recreate != 1 {
		t.Errorf("expected summary Recreate=1, got %d", p1.Summary.Recreate)
	}

	// Test delete
	confDelete := &config.Config{Name: "box1", Status: "absent"}
	p2, _ := rec.Compute(confDelete, liveRecreate, nil, nil, config.BuiltinImageRemotes(), false)
	if p2.Summary.Delete != 1 {
		t.Errorf("expected summary Delete=1, got %d", p2.Summary.Delete)
	}

	// Test start / stop
	confStart := &config.Config{Name: "box1", Image: "ubuntu:22.04", State: "running"}
	liveStopped := map[string]*plan.InstanceSnapshot{
		"box1": {Name: "box1", Status: "Stopped", Config: map[string]string{"image.os": "ubuntu", "image.release": "22.04"}},
	}
	p3, _ := rec.Compute(confStart, liveStopped, nil, nil, config.BuiltinImageRemotes(), false)
	if p3.Summary.Start != 1 {
		t.Errorf("expected summary Start=1, got %d", p3.Summary.Start)
	}
}

func TestReconciler_Compute_RecreateBuildPayloadError(t *testing.T) {
	rec := plan.NewReconciler()

	conf := &config.Config{
		Name:      "box1",
		Image:     "ubuntu:24.04",
		CloudInit: "invalid_cloud_init_file_9999.yaml",
	}

	live := map[string]*plan.InstanceSnapshot{
		"box1": {
			Name:   "box1",
			Status: "Running",
			Config: map[string]string{"image.os": "ubuntu", "image.release": "22.04"},
		},
	}

	_, err := rec.Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err == nil {
		t.Fatalf("expected error when building recreate payload fails due to cloud-init error")
	}
}

func TestReconciler_Compute_EmptyGroupsClearsKey(t *testing.T) {
	rec := plan.NewReconciler()

	conf := &config.Config{
		Name:   "box1",
		Image:  "ubuntu:22.04",
		Groups: []string{},
	}

	live := map[string]*plan.InstanceSnapshot{
		"box1": {
			Name:   "box1",
			Status: "Running",
			Config: map[string]string{
				"image.os":        "ubuntu",
				"image.release":   "22.04",
				"user.lxm.groups": "oldgroup",
			},
		},
	}

	p, err := rec.Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, ok := p.Steps[0].InstancePut.Config["user.lxm.groups"]; ok {
		t.Errorf("expected user.lxm.groups to be removed when manifest groups is empty")
	}
}

func TestReconciler_Compute_UpdateWithPowerStateTransition(t *testing.T) {
	rec := plan.NewReconciler()

	conf := &config.Config{
		Name:  "box1",
		Image: "ubuntu:24.04",
		User:  "newuser",
		State: "stopped",
	}

	live := map[string]*plan.InstanceSnapshot{
		"box1": {
			Name:   "box1",
			Status: "Running",
			Config: map[string]string{"image.os": "ubuntu", "image.release": "24.04", "user.lxm.user": "olduser"},
		},
	}

	p, err := rec.Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p.Steps[0].Action != "update" {
		t.Errorf("expected action 'update', got %q", p.Steps[0].Action)
	}
	if p.Steps[0].PowerTransition != "stop" {
		t.Errorf("expected PowerTransition 'stop', got %q", p.Steps[0].PowerTransition)
	}

	confStart := &config.Config{
		Name:  "box1",
		Image: "ubuntu:24.04",
		User:  "newuser",
		State: "running",
	}
	liveStopped := map[string]*plan.InstanceSnapshot{
		"box1": {
			Name:   "box1",
			Status: "Stopped",
			Config: map[string]string{"image.os": "ubuntu", "image.release": "24.04", "user.lxm.user": "olduser"},
		},
	}
	pStart, err := rec.Compute(confStart, liveStopped, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil || pStart.Steps[0].PowerTransition != "start" {
		t.Errorf("expected PowerTransition 'start', got %q", pStart.Steps[0].PowerTransition)
	}
}

func TestReconciler_NilManifestAndRebuildExtension(t *testing.T) {
	rec := plan.NewReconciler()

	// Nil manifest error
	if _, err := rec.Compute(nil, nil, nil, nil, config.BuiltinImageRemotes(), false); err == nil {
		t.Errorf("expected error for nil manifest")
	}

	// Recreate with rebuild extension vs fallback
	confRecreate := &config.Config{
		Name:  "box1",
		Image: "ubuntu:24.04",
	}
	liveSnap := map[string]*plan.InstanceSnapshot{
		"box1": {
			Name:         "box1",
			Status:       "Running",
			Config:       map[string]string{"image.os": "ubuntu", "image.release": "22.04"},
			HasSnapshots: true,
		},
	}

	// hasRebuildExt = true
	pExt, err := rec.Compute(confRecreate, liveSnap, nil, nil, config.BuiltinImageRemotes(), true)
	if err != nil {
		t.Fatalf("Compute failed: %v", err)
	}
	if pExt.Steps[0].Action != "recreate" || pExt.Steps[0].RebuildFallback {
		t.Errorf("expected recreate action with RebuildFallback false, got %v", pExt.Steps[0])
	}
	if !pExt.Steps[0].PurgeSnapshots {
		t.Errorf("expected PurgeSnapshots true when live container has snapshots")
	}

	// hasRebuildExt = false
	pFallback, err := rec.Compute(confRecreate, liveSnap, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("Compute failed: %v", err)
	}
	if !pFallback.Steps[0].RebuildFallback {
		t.Errorf("expected RebuildFallback true when hasRebuildExt is false")
	}

	// Live image description fallback
	liveDesc := map[string]*plan.InstanceSnapshot{
		"box1": {
			Name:   "box1",
			Status: "Running",
			Config: map[string]string{"image.description": "ubuntu 24.04 lts"},
		},
	}
	pDesc, err := rec.Compute(confRecreate, liveDesc, nil, nil, config.BuiltinImageRemotes(), true)
	if err != nil {
		t.Fatalf("Compute failed: %v", err)
	}
	if pDesc.Steps[0].Action != "noop" {
		t.Errorf("expected image match via description to yield action noop, got %q", pDesc.Steps[0].Action)
	}

	// YAML recipe file loading in buildRecipeSteps
	dir := t.TempDir()
	recipeMetaFile := filepath.Join(dir, "setup.yaml")
	_ = os.WriteFile(recipeMetaFile, []byte("schema: lxm/recipe/v1\nname: setup-tool\nrun_as: ubuntu\nscripts:\n  - setup.sh\n"), 0644)
	if err := os.WriteFile(filepath.Join(dir, "setup.sh"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("writing script: %v", err)
	}
	confYAMLRecipe := &config.Config{
		Name:          "box1",
		Image:         "ubuntu:24.04",
		ConfigBaseDir: dir,
		Recipes: []config.RecipeGroup{
			{RunAs: "root", Scripts: []string{"setup.yaml"}},
		},
	}
	pYAMLRecipe, err := rec.Compute(confYAMLRecipe, nil, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("Compute failed: %v", err)
	}
	if len(pYAMLRecipe.Steps[0].Recipes) != 1 || pYAMLRecipe.Steps[0].Recipes[0].Name != "setup-tool" {
		t.Errorf("expected YAML recipe metadata to be loaded into step recipes, got %v", pYAMLRecipe.Steps[0].Recipes)
	}

	// Plan.ToJSON test
	pJSON, err := pYAMLRecipe.ToJSON()
	if err != nil || !strings.Contains(pJSON, `"schema": "lxm/plan/v1"`) {
		t.Fatalf("Plan.ToJSON failed: %v, output: %s", err, pJSON)
	}

	// Pure power state change (stop action)
	confStop := &config.Config{
		Name:  "box1",
		Image: "ubuntu:24.04",
		User:  "ubuntu",
		State: "stopped",
	}
	liveRunning := map[string]*plan.InstanceSnapshot{
		"box1": {
			Name:   "box1",
			Status: "Running",
			Config: map[string]string{"image.os": "ubuntu", "image.release": "24.04", "user.lxm.user": "ubuntu"},
		},
	}
	pStop, err := rec.Compute(confStop, liveRunning, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil || pStop.Steps[0].Action != "stop" {
		t.Errorf("expected action 'stop' for pure power state change, got %v, err %v", pStop, err)
	}

	// Build error handling for cloud-init error in create
	confBadCloudInit := &config.Config{
		Name:             "box1",
		Image:            "ubuntu:24.04",
		CloudInitInclude: []string{"nonexistent_file_9999.yaml"},
	}
	if _, err := rec.Compute(confBadCloudInit, nil, nil, nil, config.BuiltinImageRemotes(), false); err == nil {
		t.Errorf("expected error when cloud-init resolution fails during create")
	}

	// Mounts options & network properties in buildInstancesPost & buildInstancePut
	confFullProps := &config.Config{
		Name:   "full-box",
		Image:  "ubuntu:24.04",
		User:   "ubuntu",
		Groups: []string{"sudo", "docker"},
		Mounts: []config.Mount{
			{Source: "/tmp/src", Path: "/mnt/dst", Recursive: true, Readonly: true},
		},
		Networks: []config.NetworkConfig{
			{IPv4: "10.0.0.50", Parent: "custombr0"},
		},
	}
	pFull, err := rec.Compute(confFullProps, nil, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("Compute failed: %v", err)
	}
	devs := pFull.Steps[0].InstancesPost.Devices
	if devs["mount0"]["recursive"] != "true" || devs["mount0"]["readonly"] != "true" {
		t.Errorf("expected recursive and readonly mount options in InstancesPost, got %v", devs["mount0"])
	}
	if devs["eth0"]["ipv4.address"] != "10.0.0.50" || devs["eth0"]["network"] != "custombr0" {
		t.Errorf("expected network properties in InstancesPost, got %v", devs["eth0"])
	}
}

func TestReconciler_Compute_VM_Create(t *testing.T) {
	rec := plan.NewReconciler()
	shiftFalse := false

	conf := &config.Config{
		Name:  "vm1",
		Type:  "virtual-machine",
		Image: "ubuntu:24.04",
		User:  "ubuntu",
		Limits: &config.LimitsConfig{
			CPU:    "4",
			Memory: "8GiB",
			Disk:   "50GiB",
		},
		VM: &config.VMConfig{
			BootMode:  "uefi-nosecureboot",
			Hugepages: true,
			RawQEMU:   "-cpu host",
		},
		Mounts: []config.Mount{
			{Source: "/tmp/data", Path: "/mnt/data", Shift: &shiftFalse},
		},
	}

	p, err := rec.Compute(conf, nil, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("Compute failed: %v", err)
	}

	if len(p.Steps) != 1 {
		t.Fatalf("expected 1 step, got %d", len(p.Steps))
	}
	step := p.Steps[0]
	if step.Action != "create" {
		t.Errorf("expected create action, got %q", step.Action)
	}
	if step.InstancesPost.Type != "virtual-machine" {
		t.Errorf("expected type virtual-machine, got %q", step.InstancesPost.Type)
	}
	if step.InstancesPost.Config["limits.cpu"] != "4" {
		t.Errorf("expected limits.cpu 4, got %q", step.InstancesPost.Config["limits.cpu"])
	}
	if step.InstancesPost.Config["limits.memory"] != "8GiB" {
		t.Errorf("expected limits.memory 8GiB, got %q", step.InstancesPost.Config["limits.memory"])
	}
	if step.InstancesPost.Config["boot.mode"] != "uefi-nosecureboot" {
		t.Errorf("expected boot.mode uefi-nosecureboot, got %q", step.InstancesPost.Config["boot.mode"])
	}
	if step.InstancesPost.Config["limits.memory.hugepages"] != "true" {
		t.Errorf("expected hugepages true, got %q", step.InstancesPost.Config["limits.memory.hugepages"])
	}
	if step.InstancesPost.Devices["root"]["size"] != "50GiB" || step.InstancesPost.Devices["root"]["pool"] != "default" {
		t.Errorf("expected root disk 50GiB on default pool, got %+v", step.InstancesPost.Devices["root"])
	}
	if step.InstancesPost.Devices["mount0"]["shift"] != "false" {
		t.Errorf("expected mount shift false, got %+v", step.InstancesPost.Devices["mount0"])
	}
	if len(p.Warnings) != 1 || !strings.Contains(p.Warnings[0], "raw.qemu") {
		t.Errorf("expected raw_qemu warning, got %+v", p.Warnings)
	}
}

func TestReconciler_Compute_TypeChange_ForcesRebuildFallback(t *testing.T) {
	rec := plan.NewReconciler()

	conf := &config.Config{
		Name:  "box1",
		Type:  "virtual-machine",
		Image: "ubuntu:24.04",
		User:  "ubuntu",
	}

	live := map[string]*plan.InstanceSnapshot{
		"box1": {
			Name:   "box1",
			Type:   "container",
			Status: "Running",
			Config: map[string]string{
				"image.os":      "ubuntu",
				"image.release": "24.04",
				"user.lxm.user": "ubuntu",
			},
		},
	}

	p, err := rec.Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), true) // hasRebuildExt = true
	if err != nil {
		t.Fatalf("Compute failed: %v", err)
	}

	step := p.Steps[0]
	if step.Action != "recreate" {
		t.Errorf("expected action recreate, got %q", step.Action)
	}
	if !step.RebuildFallback {
		t.Errorf("expected RebuildFallback=true for type change even when hasRebuildExt is true")
	}
}

func TestReconciler_Compute_BootMode_RunningRestart(t *testing.T) {
	rec := plan.NewReconciler()

	conf := &config.Config{
		Name:  "vm1",
		Type:  "virtual-machine",
		Image: "ubuntu:24.04",
		User:  "ubuntu",
		VM: &config.VMConfig{
			BootMode: "uefi-nosecureboot",
		},
	}

	live := map[string]*plan.InstanceSnapshot{
		"vm1": {
			Name:   "vm1",
			Type:   "virtual-machine",
			Status: "Running",
			Config: map[string]string{
				"image.os":      "ubuntu",
				"image.release": "24.04",
				"user.lxm.user": "ubuntu",
				"boot.mode":     "uefi-secureboot",
			},
		},
	}

	p, err := rec.Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("Compute failed: %v", err)
	}

	step := p.Steps[0]
	if step.Action != "update" {
		t.Errorf("expected action update, got %q", step.Action)
	}
	if step.PowerTransition != "restart" {
		t.Errorf("expected PowerTransition restart for boot.mode change on running VM, got %q", step.PowerTransition)
	}
}

func TestReconciler_Compute_DiskShrink_Recreate(t *testing.T) {
	rec := plan.NewReconciler()

	conf := &config.Config{
		Name:  "box1",
		Image: "ubuntu:24.04",
		User:  "ubuntu",
		Limits: &config.LimitsConfig{
			Disk: "20GiB",
		},
	}

	live := map[string]*plan.InstanceSnapshot{
		"box1": {
			Name:   "box1",
			Type:   "container",
			Status: "Running",
			Config: map[string]string{
				"image.os":      "ubuntu",
				"image.release": "24.04",
				"user.lxm.user": "ubuntu",
			},
			ExpandedDevices: map[string]map[string]string{
				"root": {"type": "disk", "path": "/", "size": "50GiB"},
			},
		},
	}

	p, err := rec.Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("Compute failed: %v", err)
	}

	step := p.Steps[0]
	if step.Action != "recreate" {
		t.Errorf("expected recreate action for disk shrink (50GiB -> 20GiB), got %q", step.Action)
	}
}

func TestReconciler_Compute_VM_HugepagesAndRawQEMU_DiffAndRestart(t *testing.T) {
	rec := plan.NewReconciler()

	conf := &config.Config{
		Name:  "vm1",
		Type:  "virtual-machine",
		Image: "ubuntu:24.04",
		User:  "ubuntu",
		VM: &config.VMConfig{
			Hugepages: true,
			RawQEMU:   "-cpu host,kvm=off",
		},
	}

	live := map[string]*plan.InstanceSnapshot{
		"vm1": {
			Name:   "vm1",
			Type:   "virtual-machine",
			Status: "Running",
			Config: map[string]string{
				"image.os":      "ubuntu",
				"image.release": "24.04",
				"user.lxm.user": "ubuntu",
				"boot.mode":     "uefi-secureboot",
			},
		},
	}

	p, err := rec.Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("Compute failed: %v", err)
	}

	step := p.Steps[0]
	if step.Action != "update" {
		t.Fatalf("expected action update, got %q", step.Action)
	}
	if step.PowerTransition != "restart" {
		t.Errorf("expected PowerTransition restart for VM hypervisor config changes on running instance, got %q", step.PowerTransition)
	}

	hasHugepagesDiff := false
	hasRawQEMUDiff := false
	for _, d := range step.Diff {
		if d.Field == "limits.memory.hugepages" && d.New == "true" {
			hasHugepagesDiff = true
		}
		if d.Field == "raw.qemu" && d.New == "-cpu host,kvm=off" {
			hasRawQEMUDiff = true
		}
	}
	if !hasHugepagesDiff {
		t.Errorf("expected diff for limits.memory.hugepages, got diffs: %+v", step.Diff)
	}
	if !hasRawQEMUDiff {
		t.Errorf("expected diff for raw.qemu, got diffs: %+v", step.Diff)
	}
}

func TestReconciler_Compute_ProviderAwareDefaultBridge(t *testing.T) {
	conf := &config.Config{
		Name:  "box1",
		Image: "ubuntu:24.04",
		Networks: []config.NetworkConfig{
			{Name: "eth0"}, // no parent specified, no provider specified
		},
	}

	// 1. Incus reconciler defaults to incusbr0 on create
	recIncus := plan.NewReconcilerWithProvider("incus")
	pIncus, err := recIncus.Compute(conf, nil, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("Compute failed: %v", err)
	}
	devIncus := pIncus.Steps[0].InstancesPost.Devices["eth0"]
	if devIncus["network"] != "incusbr0" {
		t.Errorf("expected network incusbr0 on incus provider, got %q", devIncus["network"])
	}

	// 2. Default/LXD reconciler defaults to lxdbr0 on create
	recLXD := plan.NewReconciler()
	pLXD, err := recLXD.Compute(conf, nil, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("Compute failed: %v", err)
	}
	devLXD := pLXD.Steps[0].InstancesPost.Devices["eth0"]
	if devLXD["network"] != "lxdbr0" {
		t.Errorf("expected network lxdbr0 on lxd provider, got %q", devLXD["network"])
	}

	// 3. Explicit manifest provider overrides reconciler provider
	confExplicitLXD := &config.Config{
		Name:     "box1",
		Image:    "ubuntu:24.04",
		Provider: "lxd",
		Networks: []config.NetworkConfig{
			{Name: "eth0"},
		},
	}
	pExplicit, err := recIncus.Compute(confExplicitLXD, nil, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("Compute failed: %v", err)
	}
	devExplicit := pExplicit.Steps[0].InstancesPost.Devices["eth0"]
	if devExplicit["network"] != "lxdbr0" {
		t.Errorf("expected explicit lxd manifest to override incus reconciler, got %q", devExplicit["network"])
	}

	// 4. Update on Incus with live having incusbr0 produces no spurious network diff
	live := map[string]*plan.InstanceSnapshot{
		"box1": {
			Name:   "box1",
			Status: "Running",
			Config: map[string]string{
				"image.os":      "ubuntu",
				"image.release": "24.04",
			},
			Devices: map[string]map[string]string{
				"root": {"type": "disk", "path": "/", "pool": "default"},
				"eth0": {"type": "nic", "network": "incusbr0"},
			},
		},
	}
	pUpdate, err := recIncus.Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("Compute failed: %v", err)
	}
	for _, d := range pUpdate.Steps[0].Diff {
		if d.Field == "networks" {
			t.Errorf("unexpected networks diff on Incus: %+v", d)
		}
	}
}

// TestReconciler_Compute_AdoptionUserAbsent covers issue #33 finding 1: a
// manifest that omits user: must not force the default onto an adopted
// instance whose live user.lxm.user is unset, so adoption reaches a clean noop.
func TestReconciler_Compute_AdoptionUserAbsent(t *testing.T) {
	rec := plan.NewReconciler()

	conf := &config.Config{
		Name:       "frr-r1",
		Image:      "Ubuntu:noble",
		User:       "ubuntu", // materialized default
		UserAbsent: true,     // ...but the manifest did not declare user:
		Networks: []config.NetworkConfig{
			{Name: "eth0", IPv4: "10.30.16.1", Parent: "fab0"},
		},
	}

	live := map[string]*plan.InstanceSnapshot{
		"frr-r1": {
			Name:   "frr-r1",
			Status: "Running",
			Config: map[string]string{
				// Adopted container: daemon-derived image identity, no lxm user.
				"image.os":      "Ubuntu",
				"image.release": "noble",
			},
			Devices: map[string]map[string]string{
				"eth0": {"type": "nic", "nictype": "bridged", "parent": "fab0", "ipv4.address": "10.30.16.1"},
			},
		},
	}

	p, err := rec.Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(p.Steps) != 1 {
		t.Fatalf("expected 1 step, got %d", len(p.Steps))
	}
	if p.Steps[0].Action != "noop" {
		t.Fatalf("adopted instance should be a noop, got action %q with diffs %+v", p.Steps[0].Action, p.Steps[0].Diff)
	}
	for _, d := range p.Steps[0].Diff {
		if d.Field == "user" {
			t.Errorf("absent user: must not produce a user diff, got %+v", d)
		}
	}
}

// TestReconciler_Compute_ExplicitUserStillDiffs guards the other half of the
// adoption rule: an explicitly declared user: still reconciles.
func TestReconciler_Compute_ExplicitUserStillDiffs(t *testing.T) {
	rec := plan.NewReconciler()

	conf := &config.Config{
		Name:  "box1",
		Image: "ubuntu:24.04",
		User:  "devuser", // UserAbsent=false: explicitly declared
	}

	live := map[string]*plan.InstanceSnapshot{
		"box1": {
			Name:   "box1",
			Status: "Running",
			Config: map[string]string{
				"image.os":      "ubuntu",
				"image.release": "24.04",
				"user.lxm.user": "olduser",
			},
		},
	}

	p, err := rec.Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p.Steps[0].Action != "update" {
		t.Fatalf("expected update, got %q", p.Steps[0].Action)
	}
	found := false
	for _, d := range p.Steps[0].Diff {
		if d.Field == "user" && d.Old == "olduser" && d.New == "devuser" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected user diff olduser -> devuser, got %+v", p.Steps[0].Diff)
	}
	if p.Steps[0].InstancePut == nil || p.Steps[0].InstancePut.Config["user.lxm.user"] != "devuser" {
		t.Errorf("expected user.lxm.user=devuser in update payload")
	}
}

// TestReconciler_ProviderLocalImage covers issue #21: a local: reference is
// never planned as a fetch and resolves to a plain fingerprint/alias source.
func TestReconciler_ProviderLocalImage(t *testing.T) {
	rec := plan.NewReconciler()

	t.Run("fingerprint form", func(t *testing.T) {
		conf := &config.Config{
			Name:  "offline-box",
			Image: "local:afa7339f0b6f",
			User:  "ubuntu",
		}
		p, err := rec.Compute(conf, nil, nil, nil, config.BuiltinImageRemotes(), false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(p.Steps) != 1 || p.Steps[0].Action != "create" {
			t.Fatalf("expected one create step, got %+v", p.Steps)
		}
		if len(p.Steps[0].ImageOps) != 0 {
			t.Errorf("provider-local reference must never plan a fetch, got %+v", p.Steps[0].ImageOps)
		}
		src := p.Steps[0].InstancesPost.Source
		if src.Fingerprint != "afa7339f0b6f" || src.Alias != "" || src.Server != "" {
			t.Errorf("unexpected source for local: fingerprint: %+v", src)
		}
	})

	t.Run("alias form", func(t *testing.T) {
		conf := &config.Config{
			Name:  "offline-alias",
			Image: "local:lab/ubuntu-24.04",
			User:  "ubuntu",
		}
		p, err := rec.Compute(conf, nil, nil, nil, config.BuiltinImageRemotes(), false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(p.Steps[0].ImageOps) != 0 {
			t.Errorf("provider-local alias must never plan a fetch, got %+v", p.Steps[0].ImageOps)
		}
		src := p.Steps[0].InstancesPost.Source
		if src.Alias != "lab/ubuntu-24.04" || src.Fingerprint != "" {
			t.Errorf("unexpected source for local: alias: %+v", src)
		}
	})
}
