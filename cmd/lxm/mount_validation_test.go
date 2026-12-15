package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/output"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/provider"
	"github.com/aiyor/lxm/internal/provider/fake"
)

// mountManifest returns a one-instance fleet whose mount source exists or not on
// the local test host depending on source.
func mountManifest(t *testing.T, source string) string {
	t.Helper()
	return writeFleet(t, map[string]string{
		"dev.yaml": `schema: lxm/config/v2
name: dev-box
image: ubuntu:24.04
status: present
mounts:
  - source: "` + source + `"
    path: /work
`,
	})
}

func localFake() *fake.FakeDriver {
	return fake.New() // default: host-local Unix endpoint, untargeted, standalone
}

func remoteFake() *fake.FakeDriver {
	driver := fake.New()
	remote := false
	driver.LocalEndpointValue = &remote
	return driver
}

func placementConfigs(t *testing.T) []*config.Config {
	t.Helper()
	return []*config.Config{{Name: "dev-box", Status: "present"}}
}

func TestResolveMountPlacement(t *testing.T) {
	ctx := context.Background()
	opts := &cmdOptions{}

	cases := []struct {
		name       string
		driver     provider.Driver
		wantLocal  bool
		wantReason string
	}{
		{
			name:      "standalone local daemon validates locally",
			driver:    localFake(),
			wantLocal: true,
		},
		{
			name:       "remote endpoint cannot validate locally",
			driver:     remoteFake(),
			wantReason: "remote provider endpoint",
		},
		{
			name: "local endpoint targeted at this member validates (untargeted identity probe)",
			driver: func() provider.Driver {
				d := localFake()
				d.LocalMemberNameValue = "lab"
				return d.UseTarget("lab")
			}(),
			wantLocal: true,
		},
		{
			name: "local endpoint targeted at another member skips",
			driver: func() provider.Driver {
				d := localFake()
				d.LocalMemberNameValue = "lab"
				return d.UseTarget("node2")
			}(),
			wantReason: `targets cluster member "node2", but this machine is cluster member "lab"`,
		},
		{
			name: "clustered untargeted placement is scheduler-chosen",
			driver: func() provider.Driver {
				d := localFake()
				d.Clustered = true
				d.LocalMemberNameValue = "lab"
				d.Members["lab"] = &provider.ClusterMember{ServerName: "lab"}
				d.Members["node2"] = &provider.ClusterMember{ServerName: "node2"}
				return d
			}(),
			wantReason: "scheduler chooses",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveMountPlacement(ctx, tc.driver, opts, placementConfigs(t))
			if got.validateLocally != tc.wantLocal {
				t.Fatalf("validateLocally = %v, want %v (reason %q)", got.validateLocally, tc.wantLocal, got.reason)
			}
			if tc.wantReason != "" && !strings.Contains(got.reason, tc.wantReason) {
				t.Errorf("reason %q does not contain %q", got.reason, tc.wantReason)
			}
		})
	}

	if got := resolveMountPlacement(ctx, nil, opts, placementConfigs(t)); got.validateLocally {
		t.Errorf("offline plan must not validate local mount sources: %+v", got)
	}

	// Manifest target: no --target flag, but the configuration carries the
	// effective target. The local identity probe decides.
	confTarget := []*config.Config{{Name: "dev-box", Status: "present", Target: "lab"}}
	localLab := localFake()
	localLab.LocalMemberNameValue = "lab"
	if got := resolveMountPlacement(ctx, localLab, opts, confTarget); !got.validateLocally {
		t.Errorf("manifest target equal to the local member must validate: %+v", got)
	}
	localNode2 := localFake()
	localNode2.LocalMemberNameValue = "node2"
	if got := resolveMountPlacement(ctx, localNode2, opts, confTarget); got.validateLocally {
		t.Errorf("manifest target on another member must not validate: %+v", got)
	}

	// CLI --target is equivalent.
	optsTarget := &cmdOptions{target: "lab"}
	if got := resolveMountPlacement(ctx, localLab, optsTarget, placementConfigs(t)); !got.validateLocally {
		t.Errorf("--target equal to the local member must validate: %+v", got)
	}

	// The untargeted identity probe must fail safe: an error or an empty
	// member name means "unknown", never "local".
	probeErr := localFake()
	probeErr.LocalMemberNameFunc = func() (string, error) { return "", errors.New("daemon did not report a member name") }
	if got := resolveMountPlacement(ctx, probeErr.UseTarget("lab"), optsTarget, placementConfigs(t)); got.validateLocally {
		t.Errorf("a failed identity probe must not validate locally: %+v", got)
	} else if !strings.Contains(got.reason, "daemon did not report a member name") {
		t.Errorf("probe failure reason should include the error: %q", got.reason)
	}

	emptyProbe := localFake()
	emptyProbe.LocalMemberNameFunc = func() (string, error) { return "", nil }
	if got := resolveMountPlacement(ctx, emptyProbe.UseTarget("lab"), optsTarget, placementConfigs(t)); got.validateLocally {
		t.Errorf("an empty identity probe must not validate locally: %+v", got)
	} else if strings.Contains(got.reason, "<nil>") || !strings.Contains(got.reason, "did not report a member name") {
		t.Errorf("empty probe reason should be human-readable: %q", got.reason)
	}
}

func TestValidateFleetMountSources(t *testing.T) {
	conf := &config.Config{
		Name:       "dev-box",
		ConfigFile: "/tmp/dev.yaml",
		Status:     "present",
		Mounts:     []config.Mount{{Source: "/nonexistent/mount", Path: "/work"}},
	}

	if _, err := validateFleetMountSources([]*config.Config{conf}, mountPlacement{validateLocally: true}); err == nil {
		t.Fatal("expected a local validation error")
	} else {
		var exit *exitError
		if !errors.As(err, &exit) || exit.code != 3 {
			t.Fatalf("local validation error = %v, want exitError(3)", err)
		}
	}

	warnings, err := validateFleetMountSources([]*config.Config{conf}, mountPlacement{reason: "placement host is remote"})
	if err != nil {
		t.Fatalf("remote placement must warn, not fail: %v", err)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "/nonexistent/mount") || !strings.Contains(warnings[0], "not validated") {
		t.Fatalf("warnings = %v", warnings)
	}

	// A deleted instance has no mount use; deletion must work from anywhere.
	conf.Status = "absent"
	warnings, err = validateFleetMountSources([]*config.Config{conf}, mountPlacement{reason: "remote"})
	if err != nil || len(warnings) != 0 {
		t.Fatalf("status: absent must skip mount validation, got %v / %v", warnings, err)
	}
}

// TestRun_Plan_MountMissingLocally_Exit3 reproduces the issue from the local
// side: on a host-local untargeted daemon the strict early check is preserved.
func TestRun_Plan_MountMissingLocally_Exit3(t *testing.T) {
	dir := mountManifest(t, "/definitely/not/a/local/mount")
	var stdout, stderr bytes.Buffer
	code := run([]string{"plan", dir}, &stdout, &stderr, localFake())
	if code != 3 {
		t.Fatalf("plan returned %d, want 3. stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "does not exist on the placement host") {
		t.Errorf("error does not say where the path was checked: %s", stderr.String())
	}
}

// TestRun_Plan_MountRemotePlacement_Warns proves the fix for #53: a remote
// placement is not validated against the lxm host, and plan continues with a
// visible warning.
func TestRun_Plan_MountRemotePlacement_Warns(t *testing.T) {
	dir := mountManifest(t, "/srv/lab-harness/workspace")
	driver := remoteFake()
	var stdout, stderr bytes.Buffer
	code := run([]string{"plan", dir}, &stdout, &stderr, driver)
	if code != 0 {
		t.Fatalf("plan returned %d, want 0. stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "was not validated") || !strings.Contains(stderr.String(), "remote provider endpoint") {
		t.Errorf("plan must warn that the remote mount source was not validated:\n%s", stderr.String())
	}
	if !strings.Contains(stdout.String(), "Plan:") {
		t.Errorf("plan output missing headline:\n%s", stdout.String())
	}
}

// TestRun_Apply_MountRemotePlacement_DoesNotReject ensures apply is not blocked
// by the controller's filesystem; the provider remains the authority.
func TestRun_Apply_MountRemotePlacement_DoesNotReject(t *testing.T) {
	dir := mountManifest(t, "/srv/lab-harness/workspace")
	driver := remoteFake()
	var stdout, stderr bytes.Buffer
	code := run([]string{"apply", dir}, &stdout, &stderr, driver)
	if code != 0 {
		t.Fatalf("apply returned %d, want 0. stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "was not validated") {
		t.Errorf("apply must warn that the mount source was not validated:\n%s", stderr.String())
	}
	if _, _, err := driver.GetInstance(t.Context(), "dev-box"); err != nil {
		t.Errorf("expected fake provider to create the instance: %v", err)
	}
}

// TestRun_Apply_MountRemoteProviderFailure_WarnsAndHints proves that a skipped
// placement validation is still visible when the provider rejects the mount at
// create time (issue #53 review P1-2).
func TestRun_Apply_MountRemoteProviderFailure_WarnsAndHints(t *testing.T) {
	dir := mountManifest(t, "/srv/lab-harness/workspace")
	driver := remoteFake()
	driver.CreateInstanceFunc = func(req provider.InstanceCreateRequest) error {
		return errors.New("Failed to start device mount0: source path unavailable")
	}
	var stdout, stderr bytes.Buffer
	code := run([]string{"apply", dir}, &stdout, &stderr, driver)
	if code == 0 {
		t.Fatalf("apply returned 0, want failure. stderr: %s", stderr.String())
	}
	for _, want := range []string{
		"was not validated",
		"/srv/lab-harness/workspace",
		"member that runs the instance",
	} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("apply failure output missing %q:\n%s", want, stderr.String())
		}
	}
}

func TestRun_Plan_MountRemotePlacement_WarningInJSON(t *testing.T) {
	dir := mountManifest(t, "/srv/lab-harness/workspace")
	driver := remoteFake()
	var stdout, stderr bytes.Buffer
	if code := run([]string{"plan", dir, "--format", "json"}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("plan returned %d: %s", code, stderr.String())
	}
	var env output.Envelope
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	found := false
	for _, warning := range env.Warnings {
		if strings.Contains(warning, "was not validated") {
			found = true
		}
	}
	if !found {
		t.Errorf("JSON warnings must include the unverified mount warning: %v", env.Warnings)
	}
}

func TestRun_Plan_MountRemotePlacement_QuietWarnings(t *testing.T) {
	dir := mountManifest(t, "/srv/lab-harness/workspace")
	driver := remoteFake()
	var stdout, stderr bytes.Buffer
	if code := run([]string{"plan", dir, "--quiet-warnings"}, &stdout, &stderr, driver); code != 0 {
		t.Fatalf("plan returned %d: %s", code, stderr.String())
	}
	if strings.Contains(stderr.String(), "was not validated") {
		t.Errorf("--quiet-warnings must suppress the text warning: %s", stderr.String())
	}
}

func TestRun_Diff_MountRemotePlacement_Warns(t *testing.T) {
	dir := mountManifest(t, "/srv/lab-harness/workspace")
	// The diff command needs a manifest and an instance name; the fake provider
	// plans a create because no live instance exists.
	driver := remoteFake()
	var stdout, stderr bytes.Buffer
	code := run([]string{"diff", dir + "/dev.yaml", "dev-box"}, &stdout, &stderr, driver)
	if code != 0 {
		t.Fatalf("diff returned %d: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "was not validated") {
		t.Errorf("diff must print the unverified mount warning: %s", stderr.String())
	}
}

func TestRun_Plan_AbsentMountSourceSkipsValidation(t *testing.T) {
	dir := mountManifest(t, "/definitely/not/a/local/mount")
	// Rewrite the manifest as a deletion: no instance will use the mount.
	writeFleetFile(t, dir, "dev.yaml", `schema: lxm/config/v2
name: dev-box
status: absent
mounts:
  - source: "/definitely/not/a/local/mount"
    path: /work
`)
	var stdout, stderr bytes.Buffer
	if code := run([]string{"plan", dir}, &stdout, &stderr, localFake()); code != 0 {
		t.Fatalf("plan returned %d for status: absent: %s", code, stderr.String())
	}
}

func writeFleetFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatalf("writing %s: %v", name, err)
	}
}
