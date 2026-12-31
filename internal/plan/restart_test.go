package plan_test

import (
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/plan"
)

// liveContainer returns a running container snapshot with the baseline image
// identity keys the reconciler compares against.
func liveContainer(name string) *plan.InstanceSnapshot {
	return &plan.InstanceSnapshot{
		Name:   name,
		Type:   "container",
		Status: "Running",
		Config: map[string]string{
			"image.os":      "ubuntu",
			"image.release": "24.04",
		},
	}
}

// TestRestartRequiredContainerConfigKeys_Classification pins the verified
// classification (issue #69): restart-required keys are reported, live and
// metadata keys are not, and ownership-only diffs never trigger.
func TestRestartRequiredContainerConfigKeys_Classification(t *testing.T) {
	tests := []struct {
		name string
		diff plan.FieldDiff
		want []string
	}{
		{"raw.lxc", plan.FieldDiff{Field: "config[raw.lxc]", Old: "", New: "lxc.cap.drop = sys_admin"}, []string{"raw.lxc"}},
		{"raw.idmap", plan.FieldDiff{Field: "config[raw.idmap]", New: "both 1000 1000"}, []string{"raw.idmap"}},
		{"security.privileged", plan.FieldDiff{Field: "config[security.privileged]", New: "true"}, []string{"security.privileged"}},
		{"security.nesting", plan.FieldDiff{Field: "config[security.nesting]", New: "true"}, []string{"security.nesting"}},
		{"security.idmap.isolated", plan.FieldDiff{Field: "config[security.idmap.isolated]", New: "true"}, []string{"security.idmap.isolated"}},
		{"security.syscalls.deny_default", plan.FieldDiff{Field: "config[security.syscalls.deny_default]", New: "true"}, []string{"security.syscalls.deny_default"}},
		{"security.seccomp", plan.FieldDiff{Field: "config[security.seccomp]", New: "false"}, []string{"security.seccomp"}},
		{"raw.seccomp", plan.FieldDiff{Field: "config[raw.seccomp]", New: "2"}, []string{"raw.seccomp"}},
		{"environment.FOO", plan.FieldDiff{Field: "config[environment.FOO]", New: "bar"}, []string{"environment.FOO"}},
		{"limits.kernel.nofile", plan.FieldDiff{Field: "config[limits.kernel.nofile]", New: "1024"}, []string{"limits.kernel.nofile"}},
		{"linux.sysctl.net.ipv4.ip_forward", plan.FieldDiff{Field: "config[linux.sysctl.net.ipv4.ip_forward]", New: "1"}, []string{"linux.sysctl.net.ipv4.ip_forward"}},
		// Unclassified provider keys are warning-only (no guessed restart).
		{"raw.dnsmasq", plan.FieldDiff{Field: "config[raw.dnsmasq]", New: "dhcp-range=..."}, nil},
		{"unknown security key", plan.FieldDiff{Field: "config[security.future_knob]", New: "1"}, nil},
		// Verified hot-applied by LXD 5.21.11 (and Incus source): must not restart.
		{"raw.apparmor", plan.FieldDiff{Field: "config[raw.apparmor]", New: "deny /tmp/x w,"}, nil},
		{"limits.cpu", plan.FieldDiff{Field: "config[limits.cpu]", New: "2"}, nil},
		{"boot.autostart", plan.FieldDiff{Field: "config[boot.autostart]", New: "true"}, nil},
		{"user.foo", plan.FieldDiff{Field: "config[user.foo]", New: "bar"}, nil},
		// Ownership-only diffs change no value: nothing is pending.
		{"owned raw.lxc", plan.FieldDiff{Field: "config[raw.lxc].owned", Old: false, New: true}, nil},
		// Non-config diffs are not considered.
		{"image", plan.FieldDiff{Field: "image", Old: "a", New: "b"}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := plan.RestartRequiredContainerConfigKeys([]plan.FieldDiff{tc.diff})
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("RestartRequiredContainerConfigKeys(%v) = %v, want %v", tc.diff, got, tc.want)
			}
		})
	}
}

// computeWithConfig runs the reconciler for one manifest carrying the supplied
// provider config on a live instance (or no live instance).
func computeWithConfig(t *testing.T, manifestType, liveStatus string, keys map[string]string) *plan.Plan {
	t.Helper()
	return computeWithConfigState(t, manifestType, liveStatus, "", keys)
}

func computeWithConfigState(t *testing.T, manifestType, liveStatus, desiredState string, keys map[string]string) *plan.Plan {
	t.Helper()
	rec := plan.NewReconciler()
	conf := &config.Config{
		Name:   "box1",
		Type:   manifestType,
		Image:  "ubuntu:24.04",
		User:   "ubuntu",
		State:  desiredState,
		Config: keys,
	}
	var live map[string]*plan.InstanceSnapshot
	if liveStatus != "" {
		snap := liveContainer("box1")
		snap.Status = liveStatus
		if manifestType != "" {
			snap.Type = manifestType
		}
		live = map[string]*plan.InstanceSnapshot{"box1": snap}
	}
	p, err := rec.Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if len(p.Steps) != 1 {
		t.Fatalf("expected 1 step, got %d", len(p.Steps))
	}
	return p
}

func TestReconciler_RestartRequiredConfig_SchedulesRestart(t *testing.T) {
	tests := []struct {
		name       string
		key        string
		value      string
		wantRestar bool
	}{
		{"raw.lxc", "raw.lxc", "lxc.cap.drop = sys_admin", true},
		{"raw.idmap", "raw.idmap", "both 1000 1000", true},
		{"security.privileged", "security.privileged", "true", true},
		{"security.nesting", "security.nesting", "true", true},
		{"security.idmap.isolated", "security.idmap.isolated", "true", true},
		{"security.syscalls.deny_default", "security.syscalls.deny_default", "true", true},
		{"raw.apparmor is live", "raw.apparmor", "deny /tmp/x w,", false},
		{"environment is start-only", "environment.FOO", "bar", true},
		{"limits.kernel is start-only", "limits.kernel.nofile", "1024", true},
		{"linux.sysctl is start-only", "linux.sysctl.net.ipv4.ip_forward", "1", true},
		{"limits.cpu is live", "limits.cpu", "2", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := computeWithConfig(t, "container", "Running", map[string]string{tc.key: tc.value})
			step := p.Steps[0]
			if step.Action != "update" {
				t.Fatalf("expected update action, got %q", step.Action)
			}
			if got := step.PowerTransition == "restart"; got != tc.wantRestar {
				t.Fatalf("PowerTransition = %q, want restart=%v", step.PowerTransition, tc.wantRestar)
			}
			warned := false
			for _, w := range p.Warnings {
				if strings.Contains(w, tc.key) && strings.Contains(w, "requires a container restart") {
					warned = true
				}
			}
			if warned != tc.wantRestar {
				t.Fatalf("restart warning present = %v, want %v (warnings: %v)", warned, tc.wantRestar, p.Warnings)
			}
		})
	}
}

func TestReconciler_RestartRequiredConfig_StoppedContainerNoRestart(t *testing.T) {
	// A stopped container applies the config on its next normal start: no
	// restart transition. With `state: stopped` declared there is no power
	// transition at all; without it the only transition is the planned start.
	for _, tc := range []struct {
		name, state, want string
	}{
		{"explicit stopped state", "stopped", ""},
		{"default running state", "", "start"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := computeWithConfigState(t, "container", "Stopped", tc.state, map[string]string{"raw.lxc": "lxc.cap.drop = sys_admin"})
			step := p.Steps[0]
			if step.PowerTransition == "restart" {
				t.Fatalf("stopped container must not schedule a restart")
			}
			if step.PowerTransition != tc.want {
				t.Fatalf("PowerTransition = %q, want %q", step.PowerTransition, tc.want)
			}
		})
	}
}

func TestReconciler_RestartRequiredConfig_VMGetsNoContainerRestart(t *testing.T) {
	p := computeWithConfig(t, "virtual-machine", "Running", map[string]string{"raw.lxc": "lxc.cap.drop = sys_admin"})
	step := p.Steps[0]
	if step.PowerTransition != "" {
		t.Fatalf("VM must not take the container restart path, got %q", step.PowerTransition)
	}
}

func TestReconciler_RestartRequiredConfig_OwnershipOnlyNoRestart(t *testing.T) {
	rec := plan.NewReconciler()
	conf := &config.Config{
		Name:   "box1",
		Image:  "ubuntu:24.04",
		User:   "ubuntu",
		Config: map[string]string{"raw.lxc": "lxc.cap.drop = sys_admin"},
	}
	snap := liveContainer("box1")
	snap.Config["raw.lxc"] = "lxc.cap.drop = sys_admin" // already matches: adoption-only diff
	live := map[string]*plan.InstanceSnapshot{"box1": snap}
	p, err := rec.Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	step := p.Steps[0]
	if step.Action != "update" {
		t.Fatalf("expected update (ownership adoption), got %q", step.Action)
	}
	if step.PowerTransition != "" {
		t.Fatalf("ownership-only adoption must not restart, got %q", step.PowerTransition)
	}
}

// TestReconciler_PendingIdmapChange_Warns asserts the migration/trap detection:
// when the daemon already recorded a pending idmap change (volatile.idmap.next
// differs from current) but the config matches the manifest, plan stays noop
// and warns instead of claiming the runtime is converged.
func TestReconciler_PendingIdmapChange_Warns(t *testing.T) {
	rec := plan.NewReconciler()
	conf := &config.Config{
		Name:  "box1",
		Image: "ubuntu:24.04",
		User:  "ubuntu",
	}
	snap := liveContainer("box1")
	snap.Config["user.lxm.image"] = "ubuntu:24.04"
	snap.Config["user.lxm.user"] = "ubuntu"
	snap.Config["volatile.idmap.current"] = `[{"Isuid":true,"Isgid":false,"Hostid":1000000,"Nsid":0,"Maprange":1000000000}]`
	snap.Config["volatile.idmap.next"] = `[]`
	live := map[string]*plan.InstanceSnapshot{"box1": snap}

	p, err := rec.Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	step := p.Steps[0]
	if step.Action != "noop" {
		t.Fatalf("expected noop action (config converged), got %q", step.Action)
	}
	if step.PowerTransition != "" {
		t.Fatalf("a config-converged instance must not schedule a transition, got %q", step.PowerTransition)
	}
	found := false
	for _, w := range p.Warnings {
		if strings.Contains(w, "pending idmap change") && strings.Contains(w, "restart the container") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected pending-idmap restart warning, got %v", p.Warnings)
	}
}

// TestReconciler_PendingIdmapChange_NoDuplicateWarningWhenRestartScheduled
// asserts one reason is reported once: when the config diff already schedules
// the restart, no separate pending-idmap warning is added.
func TestReconciler_PendingIdmapChange_NoDuplicateWarningWhenRestartScheduled(t *testing.T) {
	rec := plan.NewReconciler()
	conf := &config.Config{
		Name:   "box1",
		Image:  "ubuntu:24.04",
		User:   "ubuntu",
		Config: map[string]string{"security.privileged": "true"},
	}
	snap := liveContainer("box1")
	snap.Config["volatile.idmap.current"] = `[{"Isuid":true,"Isgid":false,"Hostid":1000000,"Nsid":0,"Maprange":1000000000}]`
	snap.Config["volatile.idmap.next"] = `[]`
	live := map[string]*plan.InstanceSnapshot{"box1": snap}

	p, err := rec.Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if p.Steps[0].PowerTransition != "restart" {
		t.Fatalf("expected restart from the config diff, got %q", p.Steps[0].PowerTransition)
	}
	for _, w := range p.Warnings {
		if strings.Contains(w, "pending idmap change") {
			t.Fatalf("did not expect a duplicate pending-idmap warning: %v", p.Warnings)
		}
	}
}

// TestReconciler_UnclassifiedRawConfig_WarnsWithoutRestart asserts the review
// outcome for unknown provider keys (issue #69): lxm never guesses a restart,
// but it warns that the provider may only apply the key at start.
func TestReconciler_UnclassifiedRawConfig_WarnsWithoutRestart(t *testing.T) {
	p := computeWithConfig(t, "container", "Running", map[string]string{"raw.dnsmasq": "dhcp-range=10.0.0.10,10.0.0.20"})
	step := p.Steps[0]
	if step.Action != "update" {
		t.Fatalf("expected update, got %q", step.Action)
	}
	if step.PowerTransition != "" {
		t.Fatalf("unclassified key must not schedule a guessed restart, got %q", step.PowerTransition)
	}
	found := false
	for _, w := range p.Warnings {
		if strings.Contains(w, "raw.dnsmasq") && strings.Contains(w, "not classified") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected an unclassified-key advisory, got %v", p.Warnings)
	}
}
