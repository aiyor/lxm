package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/provider"
	"github.com/aiyor/lxm/internal/provider/fake"
)

const (
	// testPublishFingerprint / testOldFingerprint are full 64-hex fingerprints
	// so text output shows the documented 12-character short form.
	testPublishFingerprint = "d34b6f14d2b9c8e0f7a6b5c4d3e2f1a0b9c8d7e6f5a4b3c2d1e0f9a8b7c6d5e4"
	testOldFingerprint     = "f19fe9743646aa11bb22cc33dd44ee55ff66aa77bb88cc99dd00ee11ff22aa33"
)

// imageTestEnvelope mirrors the lxm/result/v1 fields these commands populate.
type imageTestEnvelope struct {
	Schema  string `json:"schema"`
	Command string `json:"command"`
	OK      bool   `json:"ok"`
	Target  string `json:"target"`
	Results []struct {
		Container string `json:"container"`
		Type      string `json:"type"`
		Action    string `json:"action"`
		Changed   bool   `json:"changed"`
		OK        bool   `json:"ok"`
	} `json:"results"`
	Images []struct {
		Fingerprint  string   `json:"fingerprint"`
		Type         string   `json:"type"`
		Architecture string   `json:"architecture"`
		Aliases      []string `json:"aliases"`
		OS           string   `json:"os"`
		Release      string   `json:"release"`
	} `json:"images"`
	Warnings []string `json:"warnings"`
	Errors   []struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"errors"`
	ExitCode int `json:"exit_code"`
}

// decodeImageEnvelope parses stdout as exactly one lxm/result/v1 document; a
// second document (a raw write before the envelope) is a test failure.
func decodeImageEnvelope(t *testing.T, stdout string) imageTestEnvelope {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(stdout))
	var env imageTestEnvelope
	if err := dec.Decode(&env); err != nil {
		t.Fatalf("stdout is not a JSON envelope: %v\n%s", err, stdout)
	}
	var extra any
	if err := dec.Decode(&extra); err == nil {
		t.Fatalf("stdout holds more than one JSON document:\n%s", stdout)
	}
	return env
}

// seedPublishInstance registers a container instance in the requested state.
func seedPublishInstance(driver *fake.FakeDriver, name string, running bool, config map[string]string) {
	status, statusCode := "Stopped", 102
	if running {
		status, statusCode = "Running", 103
	}
	cfg := make(map[string]string, len(config))
	for k, v := range config {
		cfg[k] = v
	}
	driver.Instances[name] = &provider.Instance{
		Name:       name,
		Type:       provider.InstanceTypeContainer,
		Status:     status,
		StatusCode: statusCode,
		Config:     cfg,
	}
}

// seedLocalImage registers an image and any aliases pointing at it directly in
// the fake store (AddImage always records one alias, which would gate delete).
func seedLocalImage(driver *fake.FakeDriver, fingerprint string, instType provider.InstanceType, aliases ...string) {
	img := &provider.Image{
		Fingerprint:  fingerprint,
		Type:         instType,
		Architecture: "x86_64",
		Properties:   map[string]string{"os": "Ubuntu", "release": "24.04"},
	}
	for _, alias := range aliases {
		img.Aliases = append(img.Aliases, provider.ImageAlias{Name: alias, Target: fingerprint})
		driver.Aliases[alias] = &provider.ImageAlias{Name: alias, Target: fingerprint}
	}
	driver.Images[fingerprint] = img
}

// TestRun_ImagePublish_Ordering verifies the publish-before-alias ordering: the
// image is published without aliases, and only then are aliases written,
// targeting the published fingerprint.
func TestRun_ImagePublish_Ordering(t *testing.T) {
	driver := fake.New()
	driver.Extensions["image_compression_algorithm"] = true
	seedPublishInstance(driver, "web-01", false, nil)

	var calls []string
	var publishReq provider.ImagePublishRequest
	var aliasReqs []provider.ImageAliasRequest
	driver.PublishImageFunc = func(req provider.ImagePublishRequest) (*provider.Image, error) {
		calls = append(calls, "publish")
		publishReq = req
		return &provider.Image{
			Fingerprint:  testPublishFingerprint,
			Type:         provider.InstanceTypeContainer,
			Architecture: "x86_64",
			Properties:   req.Properties,
		}, nil
	}
	driver.SetImageAliasFunc = func(req provider.ImageAliasRequest) (provider.ImageAlias, bool, error) {
		calls = append(calls, "alias:"+req.Name)
		aliasReqs = append(aliasReqs, req)
		return provider.ImageAlias{Name: req.Name, Target: req.Target, Description: req.Description}, true, nil
	}

	var stdout, stderr bytes.Buffer
	code := run([]string{"image", "publish", "web-01", "--alias", "golden/web", "--property", "os=Ubuntu", "--compression", "gzip", "--format", "json"}, &stdout, &stderr, driver)
	if code != 0 {
		t.Fatalf("image publish returned %d, want 0. Stderr: %s", code, stderr.String())
	}
	if len(calls) != 2 || calls[0] != "publish" || calls[1] != "alias:golden/web" {
		t.Fatalf("expected publish then alias, got calls %v", calls)
	}
	if publishReq.Instance != "web-01" || publishReq.Compression != "gzip" {
		t.Errorf("unexpected publish request: %+v", publishReq)
	}
	if got := publishReq.Properties; len(got) != 1 || got["os"] != "Ubuntu" {
		t.Errorf("publish request properties must carry only metadata (no aliases), got %+v", got)
	}
	if len(aliasReqs) != 1 {
		t.Fatalf("expected one alias write, got %+v", aliasReqs)
	}
	if aliasReqs[0].Target != testPublishFingerprint || aliasReqs[0].Replace || aliasReqs[0].Type != "container" {
		t.Errorf("alias write must target the published fingerprint without replace, got %+v", aliasReqs[0])
	}

	env := decodeImageEnvelope(t, stdout.String())
	if env.Schema != "lxm/result/v1" || env.Command != "publish" || env.Target != "web-01" {
		t.Errorf("unexpected envelope identity: %+v", env)
	}
	if len(env.Results) != 1 || env.Results[0].Container != "web-01" || env.Results[0].Action != "published" || !env.Results[0].Changed || !env.Results[0].OK {
		t.Errorf("unexpected publish result item: %+v", env.Results)
	}
	if len(env.Images) != 1 {
		t.Fatalf("expected one published image, got %+v", env.Images)
	}
	img := env.Images[0]
	if img.Fingerprint != testPublishFingerprint || img.Type != "container" || img.Architecture != "x86_64" {
		t.Errorf("unexpected image info: %+v", img)
	}
	if len(img.Aliases) != 1 || img.Aliases[0] != "golden/web" {
		t.Errorf("post-alias image view must list the requested alias, got %+v", img.Aliases)
	}
	if img.OS != "Ubuntu" {
		t.Errorf("image info must expose the os property, got %+v", img)
	}
}

// TestRun_ImagePublish_FailurePreservesAlias covers the core safety contract: a
// failed publish leaves the previous alias untouched and writes no alias.
func TestRun_ImagePublish_FailurePreservesAlias(t *testing.T) {
	driver := fake.New()
	seedPublishInstance(driver, "web-01", false, nil)
	seedLocalImage(driver, testOldFingerprint, provider.InstanceTypeContainer, "golden/web")
	driver.PublishImageFunc = func(req provider.ImagePublishRequest) (*provider.Image, error) {
		return nil, errors.New("Cannot export a running instance as an image")
	}

	var stdout, stderr bytes.Buffer
	code := run([]string{"image", "publish", "web-01", "--alias", "golden/web", "--replace-alias"}, &stdout, &stderr, driver)
	if code != 4 {
		t.Fatalf("failed publish returned %d, want 4. Stderr: %s", code, stderr.String())
	}
	alias, ok := driver.Aliases["golden/web"]
	if !ok || alias.Target != testOldFingerprint {
		t.Fatalf("failed publish must leave the previous alias intact, got %+v", driver.Aliases)
	}
	if len(driver.AliasCalls) != 0 {
		t.Errorf("failed publish must not write aliases, got %+v", driver.AliasCalls)
	}
	if !strings.Contains(stderr.String(), "Cannot export a running instance") {
		t.Errorf("stderr must carry the provider error: %q", stderr.String())
	}
}

// TestRun_ImagePublish_AliasCollisionExits2BeforePublish covers the preflight:
// an existing alias without --replace-alias is a usage error before anything is
// published, naming the current target.
func TestRun_ImagePublish_AliasCollisionExits2BeforePublish(t *testing.T) {
	driver := fake.New()
	seedPublishInstance(driver, "web-01", false, nil)
	seedLocalImage(driver, testOldFingerprint, provider.InstanceTypeContainer, "golden/web")

	var stdout, stderr bytes.Buffer
	code := run([]string{"image", "publish", "web-01", "--alias", "golden/web"}, &stdout, &stderr, driver)
	if code != 2 {
		t.Fatalf("alias collision returned %d, want 2. Stderr: %s", code, stderr.String())
	}
	if len(driver.PublishRecords) != 0 {
		t.Errorf("alias collision must be detected before publish, got %+v", driver.PublishRecords)
	}
	if alias := driver.Aliases["golden/web"]; alias == nil || alias.Target != testOldFingerprint {
		t.Errorf("alias must be untouched, got %+v", driver.Aliases)
	}
	errText := stderr.String()
	if !strings.Contains(errText, `already exists`) || !strings.Contains(errText, "f19fe9743646") {
		t.Errorf("stderr must name the alias and its current target: %q", errText)
	}
}

// TestRun_ImagePublish_ReplaceAliasPreservesDescription verifies --replace-alias
// repoints the alias while keeping its description unless --description is
// given.
func TestRun_ImagePublish_ReplaceAliasPreservesDescription(t *testing.T) {
	driver := fake.New()
	seedPublishInstance(driver, "web-01", false, nil)
	seedLocalImage(driver, testOldFingerprint, provider.InstanceTypeContainer, "golden/web")
	driver.Aliases["golden/web"].Description = "last known good"
	driver.Extensions["image_compression_algorithm"] = true

	var stdout, stderr bytes.Buffer
	code := run([]string{"image", "publish", "web-01", "--alias", "golden/web", "--replace-alias"}, &stdout, &stderr, driver)
	if code != 0 {
		t.Fatalf("replace alias returned %d, want 0. Stderr: %s", code, stderr.String())
	}
	if len(driver.AliasCalls) != 1 || !driver.AliasCalls[0].Replace {
		t.Fatalf("expected one replace alias call, got %+v", driver.AliasCalls)
	}
	if got := driver.AliasCalls[0].Description; got != "last known good" {
		t.Errorf("description must be preserved on repoint, got %q", got)
	}
	alias := driver.Aliases["golden/web"]
	if alias == nil || alias.Target == testOldFingerprint || alias.Description != "last known good" {
		t.Fatalf("alias must be repointed with its description preserved, got %+v", alias)
	}
	if !strings.Contains(stdout.String(), "repointed from f19fe9743646") {
		t.Errorf("text output must report the repoint source:\n%s", stdout.String())
	}
	if !strings.Contains(stderr.String(), "repointed from f19fe9743646") {
		t.Errorf("text warnings must report the repoint:\n%s", stderr.String())
	}

	// --description explicitly replaces the alias description (and is stored
	// as the image property).
	driver2 := fake.New()
	seedPublishInstance(driver2, "web-01", false, nil)
	seedLocalImage(driver2, testOldFingerprint, provider.InstanceTypeContainer, "golden/web")
	driver2.Aliases["golden/web"].Description = "last known good"
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"image", "publish", "web-01", "--alias", "golden/web", "--replace-alias", "--description", "fresh build"}, &stdout, &stderr, driver2)
	if code != 0 {
		t.Fatalf("replace alias with description returned %d, want 0. Stderr: %s", code, stderr.String())
	}
	if got := driver2.AliasCalls[0].Description; got != "fresh build" {
		t.Errorf("--description must replace the alias description, got %q", got)
	}
	if got := driver2.PublishRecords[0].Properties["description"]; got != "fresh build" {
		t.Errorf("--description must be stored as the image description property, got %q", got)
	}
}

// TestRun_ImagePublish_CompressionAndPropertyValidation covers the flag
// allowlist and the extension gate.
func TestRun_ImagePublish_CompressionAndPropertyValidation(t *testing.T) {
	newDriver := func() *fake.FakeDriver {
		driver := fake.New()
		seedPublishInstance(driver, "web-01", false, nil)
		return driver
	}

	cases := []struct {
		name       string
		args       []string
		extensions bool
		wantCode   int
		wantStderr string
	}{
		{
			name:       "unknown compression",
			args:       []string{"image", "publish", "web-01", "--compression", "lz4"},
			wantCode:   2,
			wantStderr: "invalid --compression",
		},
		{
			name:       "compression without extension",
			args:       []string{"image", "publish", "web-01", "--compression", "gzip"},
			wantCode:   4,
			wantStderr: "image_compression_algorithm",
		},
		{
			name:       "malformed property",
			args:       []string{"image", "publish", "web-01", "--property", "os"},
			wantCode:   2,
			wantStderr: "expected key=value",
		},
		{
			name:       "empty alias",
			args:       []string{"image", "publish", "web-01", "--alias", ""},
			wantCode:   2,
			wantStderr: "--alias must not be empty",
		},
		{
			name:       "colon alias",
			args:       []string{"image", "publish", "web-01", "--alias", "golden:web"},
			wantCode:   2,
			wantStderr: "must not contain",
		},
		{
			name:       "duplicate alias",
			args:       []string{"image", "publish", "web-01", "--alias", "a", "--alias", "a"},
			wantCode:   2,
			wantStderr: "duplicate --alias",
		},
		{
			name:       "replace without alias",
			args:       []string{"image", "publish", "web-01", "--replace-alias"},
			wantCode:   2,
			wantStderr: "requires at least one --alias",
		},
		{
			name:       "stop and force-stop",
			args:       []string{"image", "publish", "web-01", "--stop", "--force-stop"},
			wantCode:   2,
			wantStderr: "mutually exclusive",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			driver := newDriver()
			if tc.extensions {
				driver.Extensions["image_compression_algorithm"] = true
			}
			var stdout, stderr bytes.Buffer
			code := run(tc.args, &stdout, &stderr, driver)
			if code != tc.wantCode {
				t.Fatalf("run(%v) returned %d, want %d. Stderr: %s", tc.args, code, tc.wantCode, stderr.String())
			}
			if !strings.Contains(stderr.String(), tc.wantStderr) {
				t.Errorf("stderr missing %q: %s", tc.wantStderr, stderr.String())
			}
			if len(driver.PublishRecords) != 0 {
				t.Errorf("a rejected publish must not reach the provider: %+v", driver.PublishRecords)
			}
		})
	}
}

// TestRun_ImagePublish_MissingInstanceExits5 covers the GetInstance pre-check.
func TestRun_ImagePublish_MissingInstanceExits5(t *testing.T) {
	driver := fake.New()
	var stdout, stderr bytes.Buffer
	code := run([]string{"image", "publish", "ghost"}, &stdout, &stderr, driver)
	if code != 5 {
		t.Fatalf("publish of a missing instance returned %d, want 5. Stderr: %s", code, stderr.String())
	}
	if len(driver.PublishRecords) != 0 {
		t.Errorf("missing instance must not publish, got %+v", driver.PublishRecords)
	}
}

// TestRun_ImagePublish_RunningInstance covers the running-instance refusal and
// the --stop / --force-stop paths, including the "left stopped" warning.
func TestRun_ImagePublish_RunningInstance(t *testing.T) {
	t.Run("refused without stop flag", func(t *testing.T) {
		driver := fake.New()
		seedPublishInstance(driver, "web-01", true, nil)
		var stdout, stderr bytes.Buffer
		code := run([]string{"image", "publish", "web-01"}, &stdout, &stderr, driver)
		if code != 2 {
			t.Fatalf("running publish returned %d, want 2. Stderr: %s", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "is running") || !strings.Contains(stderr.String(), "--stop") {
			t.Errorf("stderr must be actionable: %s", stderr.String())
		}
		if len(driver.PublishRecords) != 0 || driver.Instances["web-01"].Status != "Running" {
			t.Errorf("refused publish must not mutate: records=%+v status=%s", driver.PublishRecords, driver.Instances["web-01"].Status)
		}
	})

	t.Run("stop then publish leaves instance stopped", func(t *testing.T) {
		driver := fake.New()
		seedPublishInstance(driver, "web-01", true, nil)
		var stdout, stderr bytes.Buffer
		code := run([]string{"image", "publish", "web-01", "--stop", "--format", "json"}, &stdout, &stderr, driver)
		if code != 0 {
			t.Fatalf("publish --stop returned %d, want 0. Stderr: %s", code, stderr.String())
		}
		if got := driver.Instances["web-01"].Status; got != "Stopped" {
			t.Errorf("instance must be left stopped, got %q", got)
		}
		if len(driver.PublishRecords) != 1 {
			t.Errorf("expected one publish after the stop, got %+v", driver.PublishRecords)
		}
		env := decodeImageEnvelope(t, stdout.String())
		if len(env.Warnings) != 1 || !strings.Contains(env.Warnings[0], "was stopped to publish and is left stopped") {
			t.Errorf("envelope must warn the instance is left stopped, got %+v", env.Warnings)
		}
	})

	t.Run("force-stop passes force", func(t *testing.T) {
		driver := fake.New()
		seedPublishInstance(driver, "web-01", true, nil)
		var gotForce bool
		driver.UpdateInstanceStateFunc = func(name, action string, force bool) error {
			gotForce = force
			driver.Instances[name].Status = "Stopped"
			driver.Instances[name].StatusCode = 102
			return nil
		}
		var stdout, stderr bytes.Buffer
		code := run([]string{"image", "publish", "web-01", "--force-stop"}, &stdout, &stderr, driver)
		if code != 0 {
			t.Fatalf("publish --force-stop returned %d, want 0. Stderr: %s", code, stderr.String())
		}
		if !gotForce {
			t.Error("--force-stop must pass force=true to UpdateInstanceState")
		}
		if !strings.Contains(stderr.String(), "was stopped to publish and is left stopped") {
			t.Errorf("text warnings must report the stop: %s", stderr.String())
		}
	})
}

// TestRun_ImagePublish_IdempotentRepublish verifies the second publish of an
// unchanged instance reports the same fingerprint and changed:false.
func TestRun_ImagePublish_IdempotentRepublish(t *testing.T) {
	driver := fake.New()
	seedPublishInstance(driver, "web-01", false, nil)

	var stdout, stderr bytes.Buffer
	code := run([]string{"image", "publish", "web-01", "--alias", "lab/base", "--format", "json"}, &stdout, &stderr, driver)
	if code != 0 {
		t.Fatalf("first publish returned %d, want 0. Stderr: %s", code, stderr.String())
	}
	first := decodeImageEnvelope(t, stdout.String())
	if first.ExitCode != 0 || len(first.Images) != 1 || !first.Results[0].Changed {
		t.Fatalf("unexpected first publish envelope: %+v", first)
	}
	fingerprint := first.Images[0].Fingerprint

	stdout.Reset()
	stderr.Reset()
	code = run([]string{"image", "publish", "web-01", "--alias", "lab/base", "--replace-alias", "--format", "json"}, &stdout, &stderr, driver)
	if code != 0 {
		t.Fatalf("second publish returned %d, want 0. Stderr: %s", code, stderr.String())
	}
	second := decodeImageEnvelope(t, stdout.String())
	if len(second.Images) != 1 || second.Images[0].Fingerprint != fingerprint {
		t.Fatalf("unchanged republish must report the same fingerprint: first=%s second=%+v", fingerprint, second.Images)
	}
	if second.Results[0].Changed {
		t.Errorf("unchanged republish must report changed:false, got %+v", second.Results)
	}
	if len(second.Warnings) != 0 {
		t.Errorf("clean idempotent republish must not warn, got %+v", second.Warnings)
	}
}

// TestRun_ImagePublish_AliasFailureReportsFingerprint covers the partial-failure
// contract: the published fingerprint is reported, the image is not deleted,
// and the failure is exit 4.
func TestRun_ImagePublish_AliasFailureReportsFingerprint(t *testing.T) {
	driver := fake.New()
	seedPublishInstance(driver, "web-01", false, nil)
	driver.PublishImageFunc = func(req provider.ImagePublishRequest) (*provider.Image, error) {
		return &provider.Image{Fingerprint: testPublishFingerprint, Type: provider.InstanceTypeContainer, Architecture: "x86_64"}, nil
	}
	driver.SetImageAliasFunc = func(req provider.ImageAliasRequest) (provider.ImageAlias, bool, error) {
		return provider.ImageAlias{}, false, errors.New("alias write rejected")
	}
	deleted := false
	driver.DeleteImageFunc = func(fingerprint string) error {
		deleted = true
		return nil
	}

	var stdout, stderr bytes.Buffer
	code := run([]string{"image", "publish", "web-01", "--alias", "golden/web", "--format", "json"}, &stdout, &stderr, driver)
	if code != 4 {
		t.Fatalf("alias failure returned %d, want 4. Stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "d34b6f14d2b9") || !strings.Contains(stderr.String(), "alias write rejected") {
		t.Errorf("stderr must carry the published fingerprint and the alias error: %s", stderr.String())
	}
	env := decodeImageEnvelope(t, stdout.String())
	if len(env.Errors) != 1 || env.Errors[0].Code != "PROVIDER_ERROR" {
		t.Errorf("unexpected errors: %+v", env.Errors)
	}
	if len(env.Images) != 1 || env.Images[0].Fingerprint != testPublishFingerprint {
		t.Errorf("envelope must report the published fingerprint: %+v", env.Images)
	}
	if len(env.Warnings) != 1 || !strings.Contains(env.Warnings[0], "could not be set") {
		t.Errorf("envelope must warn callers to clean up: %+v", env.Warnings)
	}
	if deleted {
		t.Error("an alias failure must never auto-delete the published image")
	}
}

// TestRun_ImagePublish_DryRunNoMutation validates the preview and that a
// running instance is not stopped by --dry-run.
func TestRun_ImagePublish_DryRunNoMutation(t *testing.T) {
	driver := fake.New()
	seedPublishInstance(driver, "web-01", true, nil)
	seedLocalImage(driver, testOldFingerprint, provider.InstanceTypeContainer, "golden/web")

	var stdout, stderr bytes.Buffer
	code := run([]string{"image", "publish", "web-01", "--alias", "golden/web", "--replace-alias", "--stop", "--dry-run"}, &stdout, &stderr, driver)
	if code != 0 {
		t.Fatalf("dry-run publish returned %d, want 0. Stderr: %s", code, stderr.String())
	}
	if got := driver.Instances["web-01"].Status; got != "Running" {
		t.Errorf("--dry-run must not stop the instance, got %q", got)
	}
	if len(driver.PublishRecords) != 0 || len(driver.AliasCalls) != 0 {
		t.Errorf("--dry-run must not mutate: publish=%+v aliases=%+v", driver.PublishRecords, driver.AliasCalls)
	}
	if !strings.Contains(stdout.String(), "Dry-run: would publish") {
		t.Errorf("text preview missing:\n%s", stdout.String())
	}
	if !strings.Contains(stderr.String(), "would stop it") {
		t.Errorf("dry-run must warn about the pending stop: %s", stderr.String())
	}

	// JSON preview: one would-publish result, no images (fingerprint unknown).
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"image", "publish", "web-01", "--alias", "golden/web", "--replace-alias", "--stop", "--dry-run", "--format", "json"}, &stdout, &stderr, driver)
	if code != 0 {
		t.Fatalf("dry-run publish --format json returned %d, want 0. Stderr: %s", code, stderr.String())
	}
	env := decodeImageEnvelope(t, stdout.String())
	if len(env.Results) != 1 || env.Results[0].Action != "would-publish" || !env.Results[0].Changed {
		t.Errorf("unexpected dry-run result: %+v", env.Results)
	}
	if len(env.Images) != 0 {
		t.Errorf("dry-run must not claim a fingerprint, got %+v", env.Images)
	}
}

// TestRun_ImagePublish_NoAlias checks a publish without --alias writes no alias
// and reports no alias in images[].
func TestRun_ImagePublish_NoAlias(t *testing.T) {
	driver := fake.New()
	seedPublishInstance(driver, "web-01", false, nil)
	var stdout, stderr bytes.Buffer
	code := run([]string{"image", "publish", "web-01", "--format", "json"}, &stdout, &stderr, driver)
	if code != 0 {
		t.Fatalf("publish without alias returned %d, want 0. Stderr: %s", code, stderr.String())
	}
	if len(driver.AliasCalls) != 0 {
		t.Errorf("no --alias must write no alias, got %+v", driver.AliasCalls)
	}
	env := decodeImageEnvelope(t, stdout.String())
	if len(env.Images) != 1 || len(env.Images[0].Aliases) != 0 {
		t.Errorf("unexpected image info: %+v", env.Images)
	}
}

// TestRun_ImagePublish_TextOutput covers the documented text-mode lines.
func TestRun_ImagePublish_TextOutput(t *testing.T) {
	driver := fake.New()
	seedPublishInstance(driver, "web-01", false, nil)

	var stdout, stderr bytes.Buffer
	code := run([]string{"image", "publish", "web-01", "--alias", "golden/web"}, &stdout, &stderr, driver)
	if code != 0 {
		t.Fatalf("image publish returned %d, want 0. Stderr: %s", code, stderr.String())
	}
	var fingerprint string
	for fp := range driver.Images {
		fingerprint = fp
	}
	if fingerprint == "" || len(fingerprint) != 64 {
		t.Fatalf("expected one published 64-hex image, got %q", fingerprint)
	}
	out := stdout.String()
	if !strings.Contains(out, fmt.Sprintf(`Published instance "web-01" as image %s (container/x86_64)`, shortFingerprint(fingerprint))) {
		t.Errorf("text output missing the publish line:\n%s", out)
	}
	if !strings.Contains(out, fmt.Sprintf(`Alias "golden/web" -> %s (created)`, shortFingerprint(fingerprint))) {
		t.Errorf("text output missing the created alias line:\n%s", out)
	}
	if strings.Contains(out, "lxm/result/v1") {
		t.Errorf("text mode must not emit the JSON envelope:\n%s", out)
	}
}

// TestRun_ImageDelete_ByReference covers resolution by full fingerprint, unique
// prefix, alias and local: form.
func TestRun_ImageDelete_ByReference(t *testing.T) {
	t.Run("fingerprint", func(t *testing.T) {
		driver := fake.New()
		seedLocalImage(driver, testPublishFingerprint, provider.InstanceTypeContainer)
		var stdout, stderr bytes.Buffer
		code := run([]string{"image", "delete", testPublishFingerprint}, &stdout, &stderr, driver)
		if code != 0 {
			t.Fatalf("delete by fingerprint returned %d, want 0. Stderr: %s", code, stderr.String())
		}
		if len(driver.Images) != 0 {
			t.Errorf("image must be deleted, store: %+v", driver.Images)
		}
		if !strings.Contains(stdout.String(), "Deleted image d34b6f14d2b9 (container/x86_64)") {
			t.Errorf("text output missing delete line:\n%s", stdout.String())
		}
	})

	t.Run("unique prefix", func(t *testing.T) {
		driver := fake.New()
		seedLocalImage(driver, testPublishFingerprint, provider.InstanceTypeContainer)
		var stdout, stderr bytes.Buffer
		code := run([]string{"image", "delete", "d34b6f14d2b9"}, &stdout, &stderr, driver)
		if code != 0 {
			t.Fatalf("delete by prefix returned %d, want 0. Stderr: %s", code, stderr.String())
		}
		if len(driver.Images) != 0 {
			t.Errorf("image must be deleted, store: %+v", driver.Images)
		}
	})

	t.Run("local prefix", func(t *testing.T) {
		driver := fake.New()
		seedLocalImage(driver, testPublishFingerprint, provider.InstanceTypeContainer)
		var stdout, stderr bytes.Buffer
		code := run([]string{"image", "delete", "local:" + testPublishFingerprint}, &stdout, &stderr, driver)
		if code != 0 {
			t.Fatalf("delete by local: ref returned %d, want 0. Stderr: %s", code, stderr.String())
		}
		if len(driver.Images) != 0 {
			t.Errorf("image must be deleted, store: %+v", driver.Images)
		}
	})

	t.Run("alias requires force then deletes", func(t *testing.T) {
		driver := fake.New()
		seedLocalImage(driver, testPublishFingerprint, provider.InstanceTypeContainer, "golden/web")

		var stdout, stderr bytes.Buffer
		code := run([]string{"image", "delete", "golden/web"}, &stdout, &stderr, driver)
		if code != 2 {
			t.Fatalf("unforced aliased delete returned %d, want 2. Stderr: %s", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "golden/web") || !strings.Contains(stderr.String(), "--force") {
			t.Errorf("refusal must name the alias and --force: %s", stderr.String())
		}
		if len(driver.Images) != 1 {
			t.Errorf("refused delete must not remove the image: %+v", driver.Images)
		}

		stdout.Reset()
		stderr.Reset()
		code = run([]string{"image", "delete", "golden/web", "--force"}, &stdout, &stderr, driver)
		if code != 0 {
			t.Fatalf("forced aliased delete returned %d, want 0. Stderr: %s", code, stderr.String())
		}
		if len(driver.Images) != 0 || len(driver.Aliases) != 0 {
			t.Errorf("forced delete must cascade aliases: images=%+v aliases=%+v", driver.Images, driver.Aliases)
		}
		if !strings.Contains(stdout.String(), "Cascaded aliases: golden/web") {
			t.Errorf("text output must report cascaded aliases:\n%s", stdout.String())
		}
	})
}

// TestRun_ImageDelete_InUseByInstance covers the volatile.base_image usage gate.
func TestRun_ImageDelete_InUseByInstance(t *testing.T) {
	driver := fake.New()
	seedLocalImage(driver, testPublishFingerprint, provider.InstanceTypeContainer)
	driver.Instances["web-01"] = &provider.Instance{
		Name:   "web-01",
		Status: "Running",
		Config: map[string]string{"volatile.base_image": testPublishFingerprint},
	}

	var stdout, stderr bytes.Buffer
	code := run([]string{"image", "delete", testPublishFingerprint}, &stdout, &stderr, driver)
	if code != 2 {
		t.Fatalf("in-use delete returned %d, want 2. Stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "web-01") || !strings.Contains(stderr.String(), "--force") {
		t.Errorf("refusal must name the instance and --force: %s", stderr.String())
	}
	if len(driver.Images) != 1 {
		t.Errorf("refused delete must not remove the image")
	}

	stdout.Reset()
	stderr.Reset()
	code = run([]string{"image", "delete", testPublishFingerprint, "--force"}, &stdout, &stderr, driver)
	if code != 0 {
		t.Fatalf("forced in-use delete returned %d, want 0. Stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "base image of instances: web-01") {
		t.Errorf("forced delete must warn about instance usage: %s", stderr.String())
	}
}

// TestRun_ImageDelete_NotFound covers the TARGET_NOT_FOUND mapping.
func TestRun_ImageDelete_NotFound(t *testing.T) {
	driver := fake.New()
	var stdout, stderr bytes.Buffer
	code := run([]string{"image", "delete", "deadbeef"}, &stdout, &stderr, driver)
	if code != 5 {
		t.Fatalf("missing image delete returned %d, want 5. Stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "not found") {
		t.Errorf("stderr must explain the miss: %s", stderr.String())
	}
}

// TestRun_ImageDelete_DryRunNoMutation validates the delete preview.
func TestRun_ImageDelete_DryRunNoMutation(t *testing.T) {
	driver := fake.New()
	seedLocalImage(driver, testPublishFingerprint, provider.InstanceTypeContainer, "golden/web")

	var stdout, stderr bytes.Buffer
	code := run([]string{"image", "delete", "golden/web", "--dry-run"}, &stdout, &stderr, driver)
	if code != 0 {
		t.Fatalf("dry-run delete returned %d, want 0. Stderr: %s", code, stderr.String())
	}
	if len(driver.Images) != 1 || len(driver.Aliases) != 1 {
		t.Errorf("--dry-run must not delete anything: images=%+v aliases=%+v", driver.Images, driver.Aliases)
	}
	if !strings.Contains(stdout.String(), "Dry-run: would delete image d34b6f14d2b9") {
		t.Errorf("text preview missing:\n%s", stdout.String())
	}
	if !strings.Contains(stderr.String(), "would remove them with the image") {
		t.Errorf("dry-run must warn about the alias cascade: %s", stderr.String())
	}
}

// TestRun_ImageDelete_JSONShape checks the single-document envelope and the
// images[]/results[] shape for delete.
func TestRun_ImageDelete_JSONShape(t *testing.T) {
	driver := fake.New()
	seedLocalImage(driver, testPublishFingerprint, provider.InstanceTypeContainer, "golden/web")

	var stdout, stderr bytes.Buffer
	code := run([]string{"image", "delete", "golden/web", "--force", "--format", "json"}, &stdout, &stderr, driver)
	if code != 0 {
		t.Fatalf("delete --format json returned %d, want 0. Stderr: %s", code, stderr.String())
	}
	env := decodeImageEnvelope(t, stdout.String())
	if env.Command != "delete" || env.Target != "golden/web" || !env.OK || env.ExitCode != 0 {
		t.Errorf("unexpected envelope identity: %+v", env)
	}
	if len(env.Results) != 1 || env.Results[0].Action != "deleted" || !env.Results[0].Changed || !env.Results[0].OK {
		t.Errorf("unexpected delete result: %+v", env.Results)
	}
	if len(env.Images) != 1 || env.Images[0].Fingerprint != testPublishFingerprint {
		t.Fatalf("delete must report the deleted image: %+v", env.Images)
	}
	if len(env.Images[0].Aliases) != 1 || env.Images[0].Aliases[0] != "golden/web" {
		t.Errorf("images[].aliases must list the cascaded alias: %+v", env.Images[0].Aliases)
	}
	if len(env.Warnings) != 1 || !strings.Contains(env.Warnings[0], "removed with --force") {
		t.Errorf("unexpected warnings: %+v", env.Warnings)
	}
}

// TestRun_ImageDelete_AmbiguousPrefix covers the ambiguity guard.
func TestRun_ImageDelete_AmbiguousPrefix(t *testing.T) {
	driver := fake.New()
	seedLocalImage(driver, testPublishFingerprint, provider.InstanceTypeContainer)
	seedLocalImage(driver, "d34b6f14d2b9ffffffffffffffffffffffffffffffffffffffffffffffffffffffff", provider.InstanceTypeContainer)

	var stdout, stderr bytes.Buffer
	code := run([]string{"image", "delete", "d34b6f14d2b9"}, &stdout, &stderr, driver)
	if code != 2 {
		t.Fatalf("ambiguous prefix returned %d, want 2. Stderr: %s", code, stderr.String())
	}
	if len(driver.Images) != 2 {
		t.Errorf("ambiguous prefix must delete nothing")
	}
	if !strings.Contains(stderr.String(), "ambiguous fingerprint prefix") {
		t.Errorf("stderr must explain the ambiguity: %s", stderr.String())
	}
}

// TestRun_ImageDelete_ProviderError covers the exit-4 mapping for a failed
// provider delete.
func TestRun_ImageDelete_ProviderError(t *testing.T) {
	driver := fake.New()
	seedLocalImage(driver, testPublishFingerprint, provider.InstanceTypeContainer)
	driver.DeleteImageFunc = func(fingerprint string) error {
		return errors.New("daemon exploded")
	}
	var stdout, stderr bytes.Buffer
	code := run([]string{"image", "delete", testPublishFingerprint}, &stdout, &stderr, driver)
	if code != 4 {
		t.Fatalf("provider delete failure returned %d, want 4. Stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "daemon exploded") {
		t.Errorf("stderr must carry the provider error: %s", stderr.String())
	}
}
