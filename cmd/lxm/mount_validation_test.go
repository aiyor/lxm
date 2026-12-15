package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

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
			name: "targeted local endpoint is not trusted for identity",
			driver: func() provider.Driver {
				d := localFake()
				d.LocalMemberNameValue = "lab"
				return d.UseTarget("lab")
			}(),
			wantReason: "targeted at cluster member \"lab\"",
		},
		{
			name: "local endpoint targeted at another member skips",
			driver: func() provider.Driver {
				d := localFake()
				d.LocalMemberNameValue = "lab"
				return d.UseTarget("node2")
			}(),
			wantReason: "targeted at cluster member \"node2\"",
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
