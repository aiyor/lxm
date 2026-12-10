package apply_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/aiyor/lxm/internal/apply"
	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/plan"
	"github.com/aiyor/lxm/internal/provider"
	"github.com/aiyor/lxm/internal/provider/fake"
	"github.com/aiyor/lxm/internal/recipe"
)

// Readiness-gate tests for issue #48 R3 (F1/F2/F3/F5/F6).

// probeRecorder scripts ExecInstance by command prefix and counts probes.
type probeRecorder struct {
	mu     sync.Mutex
	probes []string
	handle func(cmd []string, call int) (provider.ExecResult, error)
}

func (p *probeRecorder) install(driver *fake.FakeDriver) {
	driver.ExecInstanceFunc = func(name string, cmd []string, uid uint32, env map[string]string) (provider.ExecResult, error) {
		p.mu.Lock()
		p.probes = append(p.probes, cmd[0])
		call := 0
		for _, existing := range p.probes {
			if existing == cmd[0] {
				call++
			}
		}
		p.mu.Unlock()
		return p.handle(cmd, call)
	}
}

func (p *probeRecorder) count(prefix string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, probe := range p.probes {
		if probe == prefix {
			n++
		}
	}
	return n
}

// cloudInitMissingHandler responds like an image without cloud-init and
// succeeds on specific exec probes.
func cloudInitMissingHandler(successCmd string) func(cmd []string, call int) (provider.ExecResult, error) {
	return func(cmd []string, call int) (provider.ExecResult, error) {
		if cmd[0] == "cloud-init" {
			return provider.ExecResult{ExitCode: 127, Stderr: "cloud-init: command not found"}, nil
		}
		return provider.ExecResult{ExitCode: 0}, nil
	}
}

func waitStep(container, action string, policy *config.WaitConfig) plan.Step {
	return plan.Step{Container: container, Action: action, Changed: action != "noop", WaitPolicy: policy}
}

func applyWaitStep(t *testing.T, driver *fake.FakeDriver, step plan.Step) *apply.ApplyReport {
	t.Helper()
	rep, err := apply.NewExecutor(driver).Apply(t.Context(), &plan.Plan{Steps: []plan.Step{step}}, apply.ApplyOpts{})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	return rep
}

func hasWarning(rep *apply.ApplyReport, substr string) bool {
	for _, warning := range rep.Warnings {
		if strings.Contains(warning, substr) {
			return true
		}
	}
	return false
}

func TestWait_CloudInitMissingFallsThroughToExec_Container(t *testing.T) {
	driver := fake.New()
	newRunningRecipeBox(t, driver, "ct")
	rec := &probeRecorder{handle: cloudInitMissingHandler("/bin/sh")}
	rec.install(driver)

	rep := applyWaitStep(t, driver, waitStep("ct", "update", &config.WaitConfig{
		CloudInit: "1s",
		Exec:      "500ms",
		Poll:      "10ms",
		Required:  true,
	}))
	if rep.ExitCode != 0 {
		t.Fatalf("exit = %d, want 0 (metadata fallback must pass): %+v", rep.ExitCode, rep.Errors)
	}
	if !hasWarning(rep, `cloud-init not installed on container "ct"`) || !hasWarning(rep, "falling back to exec readiness") {
		t.Errorf("missing cloud-init fallback warning: %v", rep.Warnings)
	}
	if !hasWarning(rep, `waiting for exec on "ct" (no cloud-init)`) {
		t.Errorf("missing exec-fallback-start warning: %v", rep.Warnings)
	}
	if rec.count("/bin/sh") == 0 {
		t.Errorf("exec readiness probe never ran")
	}
}

func TestWait_CloudInitMissingFallsThroughToExec_VM(t *testing.T) {
	driver := fake.New()
	if err := driver.CreateInstance(t.Context(), provider.InstanceCreateRequest{
		Name: "vm", Type: provider.InstanceTypeVirtualMachine,
		Config: map[string]string{"image.os": "ubuntu", "image.release": "24.04"},
	}); err != nil {
		t.Fatal(err)
	}
	driver.Instances["vm"].Status = "Running"
	driver.Instances["vm"].StatusCode = 103
	rec := &probeRecorder{handle: func(cmd []string, call int) (provider.ExecResult, error) {
		switch cmd[0] {
		case "systemctl":
			return provider.ExecResult{ExitCode: 0, Stdout: "running\n"}, nil
		case "cloud-init":
			return provider.ExecResult{ExitCode: 127, Stderr: "cloud-init: command not found"}, nil
		default:
			return provider.ExecResult{ExitCode: 0}, nil
		}
	}}
	rec.install(driver)

	rep := applyWaitStep(t, driver, waitStep("vm", "update", &config.WaitConfig{
		CloudInit: "1s",
		Exec:      "500ms",
		Poll:      "10ms",
		Required:  true,
	}))
	if rep.ExitCode != 0 {
		t.Fatalf("exit = %d, want 0: %+v", rep.ExitCode, rep.Errors)
	}
	if !hasWarning(rep, `cloud-init not installed on virtual machine "vm"`) {
		t.Errorf("wait message is not type-aware: %v", rep.Warnings)
	}
	if rec.count("/bin/sh") == 0 {
		t.Errorf("exec readiness probe never ran for the VM")
	}
}

func TestWait_ExecTimeoutRequiredFailsClosed(t *testing.T) {
	driver := fake.New()
	newRunningRecipeBox(t, driver, "ct")
	rec := &probeRecorder{handle: func(cmd []string, call int) (provider.ExecResult, error) {
		if cmd[0] == "cloud-init" {
			return provider.ExecResult{ExitCode: 127, Stderr: "cloud-init: command not found"}, nil
		}
		return provider.ExecResult{ExitCode: 1}, nil
	}}
	rec.install(driver)

	rep := applyWaitStep(t, driver, waitStep("ct", "update", &config.WaitConfig{
		CloudInit: "1s",
		Exec:      "50ms",
		Poll:      "5ms",
		Required:  true,
	}))
	if rep.ExitCode != 7 {
		t.Fatalf("exit = %d, want 7 (WAIT_TIMEOUT): %+v", rep.ExitCode, rep.Errors)
	}
	if len(rep.Errors) == 0 || rep.Errors[0].Code != "WAIT_TIMEOUT" {
		t.Fatalf("error = %+v, want WAIT_TIMEOUT", rep.Errors)
	}
	msg := rep.Errors[0].Message
	if !strings.Contains(msg, "exec readiness probe timed out") || !strings.Contains(msg, "container") || !strings.Contains(msg, "(no cloud-init)") {
		t.Errorf("exec timeout message = %q", msg)
	}
}

func TestWait_ExecTimeoutNotRequiredWarns(t *testing.T) {
	driver := fake.New()
	newRunningRecipeBox(t, driver, "ct")
	rec := &probeRecorder{handle: func(cmd []string, call int) (provider.ExecResult, error) {
		if cmd[0] == "cloud-init" {
			return provider.ExecResult{ExitCode: 127, Stderr: "cloud-init: command not found"}, nil
		}
		return provider.ExecResult{ExitCode: 1}, nil
	}}
	rec.install(driver)

	rep := applyWaitStep(t, driver, waitStep("ct", "update", &config.WaitConfig{
		CloudInit: "1s",
		Exec:      "50ms",
		Poll:      "5ms",
		Required:  false,
	}))
	if rep.ExitCode != 0 {
		t.Fatalf("soft wait must not fail: %+v", rep.Errors)
	}
	if !hasWarning(rep, "exec readiness probe timed out") || !hasWarning(rep, "soft wait") {
		t.Errorf("expected a soft exec-timeout warning, got %v", rep.Warnings)
	}
}

func TestWait_ExecGateRunsWithoutCloudInitMissing(t *testing.T) {
	driver := fake.New()
	newRunningRecipeBox(t, driver, "ct")
	rec := &probeRecorder{handle: func(cmd []string, call int) (provider.ExecResult, error) {
		if cmd[0] == "cloud-init" {
			return provider.ExecResult{ExitCode: 0}, nil
		}
		return provider.ExecResult{ExitCode: 1}, nil
	}}
	rec.install(driver)

	rep := applyWaitStep(t, driver, waitStep("ct", "update", &config.WaitConfig{
		CloudInit: "1s",
		Exec:      "40ms",
		Poll:      "5ms",
		Required:  true,
	}))
	if rep.ExitCode != 7 {
		t.Fatalf("exit = %d, want 7", rep.ExitCode)
	}
	if len(rep.Errors) == 0 || !strings.Contains(rep.Errors[0].Message, "exec readiness probe timed out") {
		t.Fatalf("exec timeout message = %+v", rep.Errors)
	}
	if strings.Contains(rep.Errors[0].Message, "(no cloud-init)") {
		t.Errorf("message must not blame missing cloud-init when it is installed: %q", rep.Errors[0].Message)
	}
}

func TestWait_VMAgentGateRejectsStarting(t *testing.T) {
	driver := fake.New()
	if err := driver.CreateInstance(t.Context(), provider.InstanceCreateRequest{
		Name: "vm", Type: provider.InstanceTypeVirtualMachine,
		Config: map[string]string{"image.os": "ubuntu", "image.release": "24.04"},
	}); err != nil {
		t.Fatal(err)
	}
	driver.Instances["vm"].Status = "Running"
	driver.Instances["vm"].StatusCode = 103
	rec := &probeRecorder{handle: func(cmd []string, call int) (provider.ExecResult, error) {
		switch cmd[0] {
		case "systemctl":
			if call <= 2 {
				return provider.ExecResult{ExitCode: 1, Stdout: "starting\n"}, nil
			}
			return provider.ExecResult{ExitCode: 0, Stdout: "running\n"}, nil
		case "cloud-init":
			return provider.ExecResult{ExitCode: 0}, nil
		default:
			return provider.ExecResult{ExitCode: 0}, nil
		}
	}}
	rec.install(driver)

	rep := applyWaitStep(t, driver, waitStep("vm", "update", &config.WaitConfig{
		Agent:     "1s",
		CloudInit: "1s",
		Poll:      "10ms",
		Required:  true,
	}))
	if rep.ExitCode != 0 {
		t.Fatalf("exit = %d, want 0 after boot completed: %+v", rep.ExitCode, rep.Errors)
	}
	if got := rec.count("systemctl"); got < 3 {
		t.Errorf("systemctl probes = %d, want >= 3 (starting must not be ready)", got)
	}
}

func TestWait_VMAgentGateAcceptsDegraded(t *testing.T) {
	driver := fake.New()
	if err := driver.CreateInstance(t.Context(), provider.InstanceCreateRequest{
		Name: "vm", Type: provider.InstanceTypeVirtualMachine,
		Config: map[string]string{"image.os": "ubuntu", "image.release": "24.04"},
	}); err != nil {
		t.Fatal(err)
	}
	driver.Instances["vm"].Status = "Running"
	driver.Instances["vm"].StatusCode = 103
	rec := &probeRecorder{handle: func(cmd []string, call int) (provider.ExecResult, error) {
		switch cmd[0] {
		case "systemctl":
			return provider.ExecResult{ExitCode: 1, Stdout: "degraded\n"}, nil
		case "cloud-init":
			return provider.ExecResult{ExitCode: 0}, nil
		default:
			return provider.ExecResult{ExitCode: 0}, nil
		}
	}}
	rec.install(driver)

	rep := applyWaitStep(t, driver, waitStep("vm", "update", &config.WaitConfig{
		Agent:     "500ms",
		CloudInit: "1s",
		Poll:      "10ms",
		Required:  true,
	}))
	if rep.ExitCode != 0 {
		t.Fatalf("degraded must be accepted deliberately: %+v", rep.Errors)
	}
	if got := rec.count("systemctl"); got != 1 {
		t.Errorf("systemctl probes = %d, want 1 (degraded is ready)", got)
	}
}

func TestWait_VMAgentTimeoutOnStarting(t *testing.T) {
	driver := fake.New()
	if err := driver.CreateInstance(t.Context(), provider.InstanceCreateRequest{
		Name: "vm", Type: provider.InstanceTypeVirtualMachine,
		Config: map[string]string{"image.os": "ubuntu", "image.release": "24.04"},
	}); err != nil {
		t.Fatal(err)
	}
	driver.Instances["vm"].Status = "Running"
	driver.Instances["vm"].StatusCode = 103
	rec := &probeRecorder{handle: func(cmd []string, call int) (provider.ExecResult, error) {
		switch cmd[0] {
		case "systemctl":
			return provider.ExecResult{ExitCode: 1, Stdout: "starting\n"}, nil
		default:
			return provider.ExecResult{ExitCode: 0}, nil
		}
	}}
	rec.install(driver)

	rep := applyWaitStep(t, driver, waitStep("vm", "update", &config.WaitConfig{
		Agent:    "50ms",
		Poll:     "5ms",
		Required: true,
	}))
	if rep.ExitCode != 7 {
		t.Fatalf("exit = %d, want 7 while systemd stays starting: %+v", rep.ExitCode, rep.Errors)
	}
	if len(rep.Errors) == 0 || !strings.Contains(rep.Errors[0].Message, "agent wait timed out") || !strings.Contains(rep.Errors[0].Message, "virtual machine") {
		t.Errorf("agent timeout message = %+v", rep.Errors)
	}
}

func TestWait_NoopConvergedRecipeSkipsProbes(t *testing.T) {
	dir := t.TempDir()
	a := writeApplyScript(t, dir, "a.sh", "echo a\n")
	driver := fake.New()
	newRunningRecipeBox(t, driver, "ct")
	captureRecipeExecs(driver)
	groups := []config.RecipeGroup{{RunAs: "root", Scripts: []string{a}}}

	// First apply stores the digest and order key.
	runApply(t, driver, computeApplyPlan(t, driver, "ct", dir, "ubuntu:24.04", groups), apply.ApplyOpts{})

	rec := &probeRecorder{handle: func(cmd []string, call int) (provider.ExecResult, error) {
		return provider.ExecResult{ExitCode: 0, Stdout: "ok"}, nil
	}}
	rec.install(driver)

	p := computeApplyPlan(t, driver, "ct", dir, "ubuntu:24.04", groups)
	// Restore a realistic wait policy: F6 must skip it because nothing runs.
	p.Steps[0].WaitPolicy = &config.WaitConfig{CloudInit: "1s", Network: "1s", Poll: "10ms", Required: true}
	rep := runApply(t, driver, p, apply.ApplyOpts{})
	if rep.ExitCode != 0 {
		t.Fatalf("converged noop apply failed: %+v", rep.Errors)
	}
	if total := len(rec.probes); total != 0 {
		t.Errorf("converged noop apply probed the guest %d time(s): %v", total, rec.probes)
	}
}

func TestWait_NoopWithRecipeWorkRunsGate(t *testing.T) {
	dir := t.TempDir()
	a := writeApplyScript(t, dir, "a.sh", "echo a\n")
	driver := fake.New()
	newRunningRecipeBox(t, driver, "ct")
	rec := captureRecipeExecs(driver)

	p := computeApplyPlan(t, driver, "ct", dir, "ubuntu:24.04", []config.RecipeGroup{{RunAs: "root", Scripts: []string{a}}})
	p.Steps[0].WaitPolicy = &config.WaitConfig{CloudInit: "1s", Network: "1s", Poll: "10ms", Required: true}
	rep := runApply(t, driver, p, apply.ApplyOpts{})
	if rep.ExitCode != 0 {
		t.Fatalf("apply failed: %+v", rep.Errors)
	}
	if got := rec.take(); len(got) != 1 {
		t.Errorf("expected the new recipe to run, got %v", got)
	}
}

func TestWait_CreateCloudInitlessFallsThroughToNetwork(t *testing.T) {
	driver := fake.New()
	rec := &probeRecorder{handle: func(cmd []string, call int) (provider.ExecResult, error) {
		switch cmd[0] {
		case "cloud-init":
			return provider.ExecResult{ExitCode: 127, Stderr: "cloud-init: command not found"}, nil
		case "hostname":
			return provider.ExecResult{ExitCode: 0, Stdout: "10.0.0.5\n"}, nil
		default:
			return provider.ExecResult{ExitCode: 0}, nil
		}
	}}
	rec.install(driver)

	step := plan.Step{
		Container: "fresh",
		Action:    "create",
		Changed:   true,
		InstancesPost: &provider.InstanceCreateRequest{
			Name: "fresh", Type: provider.InstanceTypeContainer,
		},
		PowerTransition: "start",
		WaitPolicy: &config.WaitConfig{
			CloudInit: "1s",
			Network:   "1s",
			Poll:      "10ms",
			Required:  true,
			// The fall-through network gate only runs when it was explicitly
			// declared (issue #34 contract, review P2-1).
			Presence: map[string]bool{"cloud_init": true, "network": true, "required": true},
		},
	}
	rep := applyWaitStep(t, driver, step)
	if rep.ExitCode != 0 {
		t.Fatalf("create with no cloud-init must fall through to the network gate: %+v", rep.Errors)
	}
	if !hasWarning(rep, "falling back to exec readiness") {
		t.Errorf("missing fallback warning: %v", rep.Warnings)
	}
	if rec.count("hostname") == 0 {
		t.Errorf("network fallback probe never ran")
	}
}

func TestWait_CreateCloudInitlessExecTimeoutExits7(t *testing.T) {
	driver := fake.New()
	rec := &probeRecorder{handle: func(cmd []string, call int) (provider.ExecResult, error) {
		if cmd[0] == "cloud-init" {
			return provider.ExecResult{ExitCode: 127, Stderr: "cloud-init: command not found"}, nil
		}
		return provider.ExecResult{ExitCode: 1}, nil
	}}
	rec.install(driver)

	step := plan.Step{
		Container: "fresh",
		Action:    "create",
		Changed:   true,
		InstancesPost: &provider.InstanceCreateRequest{
			Name: "fresh", Type: provider.InstanceTypeContainer,
		},
		PowerTransition: "start",
		WaitPolicy: &config.WaitConfig{
			CloudInit: "1s",
			Exec:      "40ms",
			Poll:      "5ms",
			Required:  true,
		},
	}
	rep := applyWaitStep(t, driver, step)
	if rep.ExitCode != 7 {
		t.Fatalf("exit = %d, want 7 for a required exec gate timeout: %+v", rep.ExitCode, rep.Errors)
	}
	if len(rep.Errors) == 0 || !strings.Contains(rep.Errors[0].Message, "exec readiness probe timed out") {
		t.Errorf("error = %+v", rep.Errors)
	}
}

// TestWait_RecipeMetadataHashIsUsed ensures the fake fixture path used by the
// readiness tests matches the real operation: a recipe metadata file is
// executed once and then skipped.
func TestWait_RecipeMetadataHashIsUsed(t *testing.T) {
	dir := t.TempDir()
	writeApplyScript(t, dir, "run.sh", "echo run\n")
	if err := os.WriteFile(filepath.Join(dir, "run.yaml"), []byte("schema: lxm/recipe/v1\nname: run\nsnapshot: false\nscripts:\n  - run.sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	driver := fake.New()
	newRunningRecipeBox(t, driver, "ct")
	rec := captureRecipeExecs(driver)
	groups := []config.RecipeGroup{{RunAs: "root", Scripts: []string{"run.yaml"}}}
	runApply(t, driver, computeApplyPlan(t, driver, "ct", dir, "ubuntu:24.04", groups), apply.ApplyOpts{})
	if got := rec.take(); len(got) != 1 {
		t.Fatalf("metadata recipe executed %d times, want 1", len(got))
	}
	if instanceConfig(t, driver, "ct")["user.lxm.recipe.run.hash"] == "" {
		t.Fatalf("metadata recipe digest not stored")
	}
	if !strings.HasPrefix(instanceConfig(t, driver, "ct")["user.lxm.recipe.run.hash"], recipe.DigestV2Prefix) {
		t.Errorf("metadata recipe digest is not v2")
	}
}

// TestWait_CloudInitlessDefaultPolicySkipsNetworkGate covers the issue-#34
// contract restored in review P2-1: with the default wait policy (network 60s)
// an image without cloud-init must not fail a successful create because of the
// implicit network gate. When no fallback gate was declared, the gate is
// skipped with an explicit "nothing was waited on" warning.
func TestWait_CloudInitlessDefaultPolicySkipsNetworkGate(t *testing.T) {
	driver := fake.New()
	newRunningRecipeBox(t, driver, "ct")
	rec := &probeRecorder{handle: func(cmd []string, call int) (provider.ExecResult, error) {
		if cmd[0] == "cloud-init" {
			return provider.ExecResult{ExitCode: 127, Stderr: "cloud-init: command not found"}, nil
		}
		return provider.ExecResult{ExitCode: 0, Stdout: "10.0.0.5\n"}, nil
	}}
	rec.install(driver)

	rep := applyWaitStep(t, driver, waitStep("ct", "update", &config.WaitConfig{
		CloudInit: "1s",
		Network:   "60s",
		Poll:      "5ms",
		Required:  true,
	}))
	if rep.ExitCode != 0 {
		t.Fatalf("cloud-init-less image with the default policy must not fail: %+v", rep.Errors)
	}
	if !hasWarning(rep, `cloud-init not installed on container "ct"`) {
		t.Errorf("missing cloud-init warning: %v", rep.Warnings)
	}
	if !hasWarning(rep, `no readiness gate available on container "ct" (no cloud-init; declare wait.exec to fail closed)`) {
		t.Errorf("missing no-readiness-gate warning: %v", rep.Warnings)
	}
	if got := rec.count("hostname"); got != 0 {
		t.Errorf("implicit network gate ran %d time(s); the default network timeout must not gate a cloud-init-less image", got)
	}
}

// TestWait_CloudInitlessExplicitNetworkStillGates keeps the opt-in loud path:
// when wait.network is explicitly declared, a missing cloud-init falls through
// to the network gate as documented.
func TestWait_CloudInitlessExplicitNetworkStillGates(t *testing.T) {
	driver := fake.New()
	newRunningRecipeBox(t, driver, "ct")
	rec := &probeRecorder{handle: func(cmd []string, call int) (provider.ExecResult, error) {
		switch cmd[0] {
		case "cloud-init":
			return provider.ExecResult{ExitCode: 127, Stderr: "cloud-init: command not found"}, nil
		case "hostname":
			return provider.ExecResult{ExitCode: 0, Stdout: "10.0.0.5\n"}, nil
		default:
			return provider.ExecResult{ExitCode: 0}, nil
		}
	}}
	rec.install(driver)

	rep := applyWaitStep(t, driver, waitStep("ct", "update", &config.WaitConfig{
		CloudInit: "1s",
		Network:   "1s",
		Poll:      "5ms",
		Required:  true,
		Presence:  map[string]bool{"cloud_init": true, "network": true, "required": true},
	}))
	if rep.ExitCode != 0 {
		t.Fatalf("explicit network gate must pass: %+v", rep.Errors)
	}
	if rec.count("hostname") == 0 {
		t.Errorf("explicitly declared network gate never ran")
	}
	if hasWarning(rep, "no readiness gate available") {
		t.Errorf("unexpected no-gate warning when network is explicitly declared: %v", rep.Warnings)
	}
}

// TestWait_CloudInitlessExecDeclaredRunsNetworkToo covers the "wait.exec set"
// half of the P2-1 fall-through: declaring the exec gate also keeps the network
// gate active (the image can now be expected to satisfy it).
func TestWait_CloudInitlessExecDeclaredRunsNetworkToo(t *testing.T) {
	driver := fake.New()
	newRunningRecipeBox(t, driver, "ct")
	rec := &probeRecorder{handle: func(cmd []string, call int) (provider.ExecResult, error) {
		switch cmd[0] {
		case "cloud-init":
			return provider.ExecResult{ExitCode: 127, Stderr: "cloud-init: command not found"}, nil
		case "/bin/sh":
			return provider.ExecResult{ExitCode: 0}, nil
		default: // hostname: never assigns an address
			return provider.ExecResult{ExitCode: 0, Stdout: ""}, nil
		}
	}}
	rec.install(driver)

	rep := applyWaitStep(t, driver, waitStep("ct", "update", &config.WaitConfig{
		CloudInit: "1s",
		Exec:      "500ms",
		Network:   "50ms",
		Poll:      "5ms",
		Required:  true,
		Presence:  map[string]bool{"cloud_init": true, "exec": true, "network": false, "required": true},
	}))
	if rep.ExitCode != 7 {
		t.Fatalf("network gate declared-by-exec must time out: exit=%d errors=%+v", rep.ExitCode, rep.Errors)
	}
	if len(rep.Errors) == 0 || !strings.Contains(rep.Errors[0].Message, "network wait timed out") {
		t.Errorf("error = %+v, want network wait timeout", rep.Errors)
	}
	if hasWarning(rep, "no readiness gate available") {
		t.Errorf("unexpected no-gate warning when wait.exec is set: %v", rep.Warnings)
	}
}

// TestWait_NetworkGateMissingHostnameExecErrorSkips covers review P2-2: the
// daemon reports a missing `hostname` binary as an exec error, not exit 127.
// The documented warning must be emitted and the gate skipped instead of
// polling to the timeout.
func TestWait_NetworkGateMissingHostnameExecErrorSkips(t *testing.T) {
	driver := fake.New()
	newRunningRecipeBox(t, driver, "ct")
	rec := &probeRecorder{handle: func(cmd []string, call int) (provider.ExecResult, error) {
		if cmd[0] == "hostname" {
			return provider.ExecResult{}, errors.New("Command not found")
		}
		return provider.ExecResult{ExitCode: 0}, nil
	}}
	rec.install(driver)

	rep := applyWaitStep(t, driver, waitStep("ct", "update", &config.WaitConfig{
		Network:  "10s",
		Poll:     "5ms",
		Required: true,
		Presence: map[string]bool{"network": true, "required": true},
	}))
	if rep.ExitCode != 0 {
		t.Fatalf("missing hostname binary must skip the network gate, not fail: %+v", rep.Errors)
	}
	if !hasWarning(rep, `hostname not installed on container "ct" (skipping network wait)`) {
		t.Errorf("missing-binary warning not emitted: %v", rep.Warnings)
	}
}
