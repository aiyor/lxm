package recipe

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/provider"
	"github.com/aiyor/lxm/internal/provider/fake"
)

func TestValidateEnvKeys(t *testing.T) {
	valid := map[string]string{
		"GOOD_KEY": "val",
		"_FOO123":  "bar",
		"a_b_c":    "123",
	}
	if err := ValidateEnvKeys(valid); err != nil {
		t.Fatalf("expected valid keys to pass, got: %v", err)
	}

	invalid := map[string]string{
		"BAD-KEY": "val",
	}
	if err := ValidateEnvKeys(invalid); err == nil {
		t.Fatalf("expected hyphenated env key to fail POSIX validation")
	}

	invalidSpace := map[string]string{
		"FOO BAR": "val",
	}
	if err := ValidateEnvKeys(invalidSpace); err == nil {
		t.Fatalf("expected env key with space to fail POSIX validation")
	}
}

func TestPathQualifiedHashKey(t *testing.T) {
	key1 := PathQualifiedHashKey("recipes/db/install.sh", "")
	if key1 != "user.lxm.recipe.recipes_db_install_sh.hash" {
		t.Errorf("unexpected hash key: %q", key1)
	}

	key2 := PathQualifiedHashKey("recipes/app/install.sh", "")
	if key2 != "user.lxm.recipe.recipes_app_install_sh.hash" {
		t.Errorf("unexpected hash key: %q", key2)
	}

	if key1 == key2 {
		t.Errorf("expected distinct hash keys for scripts in different subdirectories")
	}

	namedKey := PathQualifiedHashKey("recipes/db/install.sh", "install-db")
	if namedKey != "user.lxm.recipe.install-db.hash" {
		t.Errorf("unexpected named hash key: %q", namedKey)
	}
}

func TestLoadRecipe(t *testing.T) {
	tmpDir := t.TempDir()

	shPath := filepath.Join(tmpDir, "setup.sh")
	if err := os.WriteFile(shPath, []byte("#!/bin/bash\necho hello"), 0755); err != nil {
		t.Fatalf("writing shPath: %v", err)
	}

	rSh, err := LoadRecipe("setup.sh", tmpDir)
	if err != nil {
		t.Fatalf("loading sh recipe: %v", err)
	}
	if !rSh.IsSnapshotEnabled() {
		t.Errorf("expected default snapshot enabled for sh recipe")
	}
	if rSh.GetRunAs() != "root" {
		t.Errorf("expected default runAs root, got %q", rSh.GetRunAs())
	}

	yamlPath := filepath.Join(tmpDir, "install.yaml")
	yamlContent := `schema: lxm/recipe/v1
name: install-mise
run_as: superuser
env:
  MISE_DIR: /opt/mise
sudo: true
snapshot: true
retries: 2
scripts:
  - setup.sh
`
	if err := os.WriteFile(yamlPath, []byte(yamlContent), 0644); err != nil {
		t.Fatalf("writing yamlPath: %v", err)
	}

	rYaml, err := LoadRecipe("install.yaml", tmpDir)
	if err != nil {
		t.Fatalf("loading yaml recipe: %v", err)
	}
	if rYaml.Name != "install-mise" {
		t.Errorf("expected name install-mise, got %q", rYaml.Name)
	}
	if rYaml.GetRunAs() != "superuser" {
		t.Errorf("expected run_as superuser, got %q", rYaml.GetRunAs())
	}
	if rYaml.Retries != 2 {
		t.Errorf("expected 2 retries, got %d", rYaml.Retries)
	}
	if len(rYaml.Scripts) != 1 || rYaml.Scripts[0] != "setup.sh" {
		t.Errorf("unexpected scripts: %v", rYaml.Scripts)
	}
}

func TestExecuteRecipeScript_RetryAndEnv(t *testing.T) {
	tmpDir := t.TempDir()
	shPath := filepath.Join(tmpDir, "test.sh")
	if err := os.WriteFile(shPath, []byte("echo testing"), 0755); err != nil {
		t.Fatalf("writing test.sh: %v", err)
	}

	fakeDriver := fake.New()
	fakeDriver.Instances["c1"] = &provider.Instance{Name: "c1", Status: "Running", StatusCode: 103}

	attempts := 0
	fakeDriver.ExecInstanceFunc = func(name string, cmd []string, uid uint32, env map[string]string) (provider.ExecResult, error) {
		attempts++
		if attempts == 1 {
			return provider.ExecResult{ExitCode: 1, Stdout: "", Stderr: "transient error"}, nil
		}
		return provider.ExecResult{ExitCode: 0, Stdout: "success", Stderr: ""}, nil
	}

	env := map[string]string{"FOO": "BAR"}
	res, hash, err := ExecuteRecipeScript(fakeDriver, "c1", "test.sh", tmpDir, "root", env, 2)
	if err != nil {
		t.Fatalf("expected successful execution after retry, got: %v", err)
	}
	if attempts != 2 {
		t.Errorf("expected 2 execution attempts, got %d", attempts)
	}
	if res.ExitCode != 0 {
		t.Errorf("expected exit code 0, got %d", res.ExitCode)
	}
	if hash == "" {
		t.Errorf("expected non-empty script hash")
	}
}

func TestValidateRecipeSchema_POSIXEnvKeys(t *testing.T) {
	validYAML := []byte(`schema: lxm/recipe/v1
name: test
env:
  GOOD_KEY: "value"
scripts:
  - setup.sh
`)
	if err := ValidateRecipeSchema(validYAML); err != nil {
		t.Errorf("expected valid CUE recipe schema to pass, got: %v", err)
	}

	invalidHyphenYAML := []byte(`schema: lxm/recipe/v1
name: test
env:
  BAD-KEY: "value"
scripts:
  - setup.sh
`)
	if err := ValidateRecipeSchema(invalidHyphenYAML); err == nil {
		t.Errorf("expected CUE schema validation to fail for hyphenated key BAD-KEY")
	}

	invalidSpaceYAML := []byte(`schema: lxm/recipe/v1
name: test
env:
  "BAD KEY": "value"
scripts:
  - setup.sh
`)
	if err := ValidateRecipeSchema(invalidSpaceYAML); err == nil {
		t.Errorf("expected CUE schema validation to fail for spaced key BAD KEY")
	}
}

func TestComputeRecipeHash_MultiScript(t *testing.T) {
	tmpDir := t.TempDir()
	s1 := filepath.Join(tmpDir, "step1.sh")
	s2 := filepath.Join(tmpDir, "step2.sh")
	if err := os.WriteFile(s1, []byte("echo step1"), 0755); err != nil {
		t.Fatalf("writing s1: %v", err)
	}
	if err := os.WriteFile(s2, []byte("echo step2"), 0755); err != nil {
		t.Fatalf("writing s2: %v", err)
	}

	meta := &RecipeMetadata{
		Name:    "multi",
		Scripts: []string{"step1.sh", "step2.sh"},
	}

	h1, err := ComputeRecipeHash(meta, tmpDir)
	if err != nil {
		t.Fatalf("ComputeRecipeHash error: %v", err)
	}

	// Modifying s2 should change hash
	if err := os.WriteFile(s2, []byte("echo step2 modified"), 0755); err != nil {
		t.Fatalf("updating s2: %v", err)
	}
	h2, err := ComputeRecipeHash(meta, tmpDir)
	if err != nil {
		t.Fatalf("ComputeRecipeHash error: %v", err)
	}
	if h1 == h2 {
		t.Errorf("expected different hash after modifying step2.sh, got identical %q", h1)
	}
}

func TestComputeRecipeHash_MetadataChanges(t *testing.T) {
	tmpDir := t.TempDir()
	s1 := filepath.Join(tmpDir, "step1.sh")
	if err := os.WriteFile(s1, []byte("echo hello"), 0755); err != nil {
		t.Fatalf("writing s1: %v", err)
	}

	base := &RecipeMetadata{
		Name:    "test",
		Scripts: []string{"step1.sh"},
		RunAs:   "user1",
		Sudo:    false,
		Env:     map[string]string{"K1": "V1"},
		Retries: 0,
	}

	baseHash, err := ComputeRecipeHash(base, tmpDir)
	if err != nil {
		t.Fatalf("ComputeRecipeHash base error: %v", err)
	}

	// 1. sudo change produces different hash
	withSudo := *base
	withSudo.Sudo = true
	sudoHash, err := ComputeRecipeHash(&withSudo, tmpDir)
	if err != nil || sudoHash == baseHash {
		t.Errorf("expected different hash for sudo change, got %q (base: %q)", sudoHash, baseHash)
	}

	// 2. env change produces different hash
	withEnv := *base
	withEnv.Env = map[string]string{"K1": "V2"}
	envHash, err := ComputeRecipeHash(&withEnv, tmpDir)
	if err != nil || envHash == baseHash {
		t.Errorf("expected different hash for env change, got %q (base: %q)", envHash, baseHash)
	}

	// 3. run_as change produces different hash
	withRunAs := *base
	withRunAs.RunAs = "user2"
	runAsHash, err := ComputeRecipeHash(&withRunAs, tmpDir)
	if err != nil || runAsHash == baseHash {
		t.Errorf("expected different hash for run_as change, got %q (base: %q)", runAsHash, baseHash)
	}

	// 4. retries change produces different hash
	withRetries := *base
	withRetries.Retries = 3
	retriesHash, err := ComputeRecipeHash(&withRetries, tmpDir)
	if err != nil || retriesHash == baseHash {
		t.Errorf("expected different hash for retries change, got %q (base: %q)", retriesHash, baseHash)
	}

	// 5. snapshot change produces different hash
	noSnap := false
	withSnap := *base
	withSnap.Snapshot = &noSnap
	snapHash, err := ComputeRecipeHash(&withSnap, tmpDir)
	if err != nil || snapHash == baseHash {
		t.Errorf("expected different hash for snapshot change, got %q (base: %q)", snapHash, baseHash)
	}

	// 6. env order insensitivity
	envOrder1 := *base
	envOrder1.Env = map[string]string{"A": "1", "B": "2", "C": "3"}
	envOrder2 := *base
	envOrder2.Env = map[string]string{"C": "3", "A": "1", "B": "2"}
	hEnv1, _ := ComputeRecipeHash(&envOrder1, tmpDir)
	hEnv2, _ := ComputeRecipeHash(&envOrder2, tmpDir)
	if hEnv1 != hEnv2 {
		t.Errorf("expected identical hash regardless of env map iteration order, got %q != %q", hEnv1, hEnv2)
	}
}

// writeDigestFixture writes files into a fresh temp dir and returns it.
func writeDigestFixture(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o755); err != nil {
			t.Fatalf("writing %s: %v", name, err)
		}
	}
	return dir
}

// TestComputeRecipeHashV2_Sensitivity is the digest contract matrix: every
// input that changes what actually executes must change the digest, and the
// identity-only metadata name must not.
func TestComputeRecipeHashV2_Sensitivity(t *testing.T) {
	type scenario struct {
		name  string
		files map[string]string
		meta  *RecipeMetadata
		runAs string
	}
	base := func() *RecipeMetadata { return &RecipeMetadata{Name: "recipe", Scripts: []string{"a.sh"}} }
	sudo := base()
	sudo.Sudo = true
	noSnapshot := base()
	noSnapshot.Snapshot = boolPtr(false)
	retries := base()
	retries.Retries = 2
	env := base()
	env.Env = map[string]string{"K": "V"}
	envChanged := base()
	envChanged.Env = map[string]string{"K": "V2"}
	envOrderA := base()
	envOrderA.Env = map[string]string{"A": "1", "B": "2"}
	envOrderB := base()
	envOrderB.Env = map[string]string{"B": "2", "A": "1"}
	renamed := base()
	renamed.Name = "other-name"
	multi := &RecipeMetadata{Scripts: []string{"a.sh", "b.sh"}}
	multiSwapped := &RecipeMetadata{Scripts: []string{"b.sh", "a.sh"}}

	scenarios := []scenario{
		{"baseline", map[string]string{"a.sh": "echo a", "b.sh": "echo b"}, base(), "root"},
		{"content changed", map[string]string{"a.sh": "echo changed", "b.sh": "echo b"}, base(), "root"},
		{"effective run-as", map[string]string{"a.sh": "echo a", "b.sh": "echo b"}, base(), "ubuntu"},
		{"sudo", map[string]string{"a.sh": "echo a", "b.sh": "echo b"}, sudo, "root"},
		{"snapshot disabled", map[string]string{"a.sh": "echo a", "b.sh": "echo b"}, noSnapshot, "root"},
		{"retries", map[string]string{"a.sh": "echo a", "b.sh": "echo b"}, retries, "root"},
		{"env value", map[string]string{"a.sh": "echo a", "b.sh": "echo b"}, env, "root"},
		{"env value changed", map[string]string{"a.sh": "echo a", "b.sh": "echo b"}, envChanged, "root"},
		{"script order", map[string]string{"a.sh": "echo a", "b.sh": "echo b"}, multi, "root"},
		{"script order swapped", map[string]string{"a.sh": "echo a", "b.sh": "echo b"}, multiSwapped, "root"},
	}
	hashes := make(map[string]string, len(scenarios))
	for _, sc := range scenarios {
		sc := sc
		t.Run(sc.name, func(t *testing.T) {
			dir := writeDigestFixture(t, sc.files)
			h, err := ComputeRecipeHashV2(sc.meta, dir, sc.runAs)
			if err != nil {
				t.Fatalf("ComputeRecipeHashV2: %v", err)
			}
			if !strings.HasPrefix(h, DigestV2Prefix) {
				t.Errorf("digest %q is missing the %q version prefix", h, DigestV2Prefix)
			}
			hashes[sc.name] = h
		})
	}

	baseline := hashes["baseline"]
	for _, name := range []string{"content changed", "effective run-as", "sudo", "snapshot disabled", "retries", "env value", "script order", "script order swapped"} {
		if hashes[name] == baseline {
			t.Errorf("%s: digest did not change (%q)", name, baseline)
		}
	}

	// Env is sorted, so map iteration order cannot change the digest.
	t.Run("env key order is stable", func(t *testing.T) {
		dir := writeDigestFixture(t, map[string]string{"a.sh": "echo a", "b.sh": "echo b"})
		a, err := ComputeRecipeHashV2(envOrderA, dir, "root")
		if err != nil {
			t.Fatalf("hash A: %v", err)
		}
		b, err := ComputeRecipeHashV2(envOrderB, dir, "root")
		if err != nil {
			t.Fatalf("hash B: %v", err)
		}
		if a != b {
			t.Errorf("env key insertion order changed the digest: %q vs %q", a, b)
		}
	})

	// The metadata name is identity (hash key), not content: renaming must not
	// re-run an otherwise unchanged recipe.
	t.Run("metadata name is not part of the digest", func(t *testing.T) {
		dir := writeDigestFixture(t, map[string]string{"a.sh": "echo a", "b.sh": "echo b"})
		baseHash, err := ComputeRecipeHashV2(base(), dir, "root")
		if err != nil {
			t.Fatalf("base hash: %v", err)
		}
		renamedHash, err := ComputeRecipeHashV2(renamed, dir, "root")
		if err != nil {
			t.Fatalf("renamed hash: %v", err)
		}
		if baseHash != renamedHash {
			t.Errorf("metadata name changed the digest: %q vs %q", baseHash, renamedHash)
		}
	})

	t.Run("missing script is an error", func(t *testing.T) {
		dir := t.TempDir()
		if _, err := ComputeRecipeHashV2(&RecipeMetadata{Scripts: []string{"absent.sh"}}, dir, "root"); err == nil {
			t.Errorf("expected an error for a missing script file")
		}
	})
}

func boolPtr(v bool) *bool { return &v }

// TestDigestV2_LegacyCompatibility covers the migration contract: the legacy
// digest stays computable and distinguishable, and a stored legacy digest that
// matches is treated as unchanged by callers.
func TestDigestV2_LegacyCompatibility(t *testing.T) {
	dir := writeDigestFixture(t, map[string]string{"a.sh": "echo a"})
	meta := &RecipeMetadata{Scripts: []string{"a.sh"}}

	legacy, err := ComputeRecipeHash(meta, dir)
	if err != nil {
		t.Fatalf("ComputeRecipeHash: %v", err)
	}
	if len(legacy) != 64 {
		t.Errorf("legacy digest length = %d, want 64", len(legacy))
	}
	if !IsLegacyDigest(legacy) {
		t.Errorf("IsLegacyDigest(%q) = false, want true", legacy)
	}

	v2, err := ComputeRecipeHashV2(meta, dir, "root")
	if err != nil {
		t.Fatalf("ComputeRecipeHashV2: %v", err)
	}
	if IsLegacyDigest(v2) {
		t.Errorf("v2 digest %q must not be classified as legacy", v2)
	}
	if v2 == legacy {
		t.Errorf("v2 and legacy digests must differ")
	}

	for _, notLegacy := range []string{"", "v2:" + legacy, legacy + "x", strings.ToUpper(legacy), strings.Repeat("g", 64)} {
		if IsLegacyDigest(notLegacy) {
			t.Errorf("IsLegacyDigest(%q) = true, want false", notLegacy)
		}
	}
}

// TestEffectiveRunAs covers the effective run-as resolution shared by plan and
// apply (metadata run_as -> group run_as -> manifest user fallback).
func TestEffectiveRunAs(t *testing.T) {
	cases := []struct {
		name     string
		meta     *RecipeMetadata
		fallback string
		want     string
	}{
		{"metadata run_as wins", &RecipeMetadata{RunAs: "app"}, "dev", "app"},
		{"metadata run_as alt wins", &RecipeMetadata{RunAsAlt: "app"}, "dev", "app"},
		{"fallback for root metadata", &RecipeMetadata{RunAs: "root"}, "dev", "dev"},
		{"fallback for empty metadata", &RecipeMetadata{}, "dev", "dev"},
		{"no fallback means root", &RecipeMetadata{}, "", "root"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := EffectiveRunAs(tc.meta, tc.fallback); got != tc.want {
				t.Errorf("EffectiveRunAs() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestHashKeyID round-trips the lxm-owned recipe hash-key namespace.
func TestHashKeyID(t *testing.T) {
	cases := []struct {
		key    string
		wantID string
		wantOK bool
	}{
		{"user.lxm.recipe.setup.hash", "setup", true},
		{"user.lxm.recipe.recipes_install_mk8s_sh.hash", "recipes_install_mk8s_sh", true},
		{"user.lxm.recipe.order", "", false},
		{"user.lxm.managed", "", false},
		{"user.lxm.recipe..hash", "", false},
		{"", "", false},
	}
	for _, tc := range cases {
		id, ok := HashKeyID(tc.key)
		if id != tc.wantID || ok != tc.wantOK {
			t.Errorf("HashKeyID(%q) = (%q, %v), want (%q, %v)", tc.key, id, ok, tc.wantID, tc.wantOK)
		}
	}
}

// TestPathQualifiedHashKey_Collision documents why the plan must detect key
// collisions: the legacy lossy sanitisation maps distinct paths to one key.
func TestPathQualifiedHashKey_Collision(t *testing.T) {
	a := PathQualifiedHashKey("recipes/a-b.sh", "")
	b := PathQualifiedHashKey("recipes/a_b.sh", "")
	if a != b {
		t.Fatalf("expected the lossy legacy key scheme to collide, got %q vs %q", a, b)
	}
	if named := PathQualifiedHashKey("recipes/a-b.sh", "a-b"); named == b {
		t.Errorf("metadata-name key must differ from the path key: %q", named)
	}
}
