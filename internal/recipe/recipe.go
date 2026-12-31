package recipe

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"cuelang.org/go/cue"
	"cuelang.org/go/cue/cuecontext"
	"cuelang.org/go/encoding/yaml"
	goyaml "gopkg.in/yaml.v3"

	"github.com/aiyor/lxm/internal/provider"
)

//go:embed schemas/recipe_v1.cue
var recipeSchemaBytes []byte

var posixEnvRegex = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// DigestV2Prefix distinguishes the current recipe digest schema from the
// legacy (unprefixed 64-hex) digest. The v2 digest covers the *effective*
// run-as (metadata run_as -> group run_as -> manifest user fallback), so a
// run-as change invalidates a recipe the same way a content change does.
const DigestV2Prefix = "v2:"

// OrderStateKey is the per-instance config key that records the ordered list
// of declared recipe hash keys (comma-joined). A missing key means "unknown
// baseline" for instances provisioned before order tracking existed: it never
// causes drift or a re-run, it is only back-filled on the next state write.
const OrderStateKey = "user.lxm.recipe.order"

// RecipeMetadata describes an optional recipe specification file (lxm/recipe/v1).
type RecipeMetadata struct {
	Schema   string            `yaml:"schema,omitempty" json:"schema,omitempty"`
	Name     string            `yaml:"name,omitempty" json:"name,omitempty"`
	RunAs    string            `yaml:"run_as,omitempty" json:"run_as,omitempty"`
	RunAsAlt string            `yaml:"run-as,omitempty" json:"run-as,omitempty"`
	Env      map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
	Sudo     bool              `yaml:"sudo" json:"sudo"`
	Snapshot *bool             `yaml:"snapshot,omitempty" json:"snapshot,omitempty"`
	Retries  int               `yaml:"retries" json:"retries"`
	Scripts  []string          `yaml:"scripts" json:"scripts"`
	Path     string            `yaml:"-" json:"path,omitempty"`
}

// IsSnapshotEnabled returns true unless snapshot is explicitly set to false.
func (r *RecipeMetadata) IsSnapshotEnabled() bool {
	if r.Snapshot == nil {
		return true
	}
	return *r.Snapshot
}

// GetRunAs returns the effective run_as user.
func (r *RecipeMetadata) GetRunAs() string {
	if r.RunAs != "" {
		return r.RunAs
	}
	if r.RunAsAlt != "" {
		return r.RunAsAlt
	}
	return "root"
}

// ValidateEnvKeys asserts that all environment keys match the POSIX regex ^[a-zA-Z_][a-zA-Z0-9_]*$.
func ValidateEnvKeys(env map[string]string) error {
	for k := range env {
		if !posixEnvRegex.MatchString(k) {
			return fmt.Errorf("invalid POSIX environment variable key %q", k)
		}
	}
	return nil
}

// ValidateRecipeSchema validates recipe raw YAML bytes against the lxm/recipe/v1 CUE schema.
func ValidateRecipeSchema(data []byte) error {
	ctx := cuecontext.New()
	val := ctx.CompileBytes(recipeSchemaBytes)
	if val.Err() != nil {
		return fmt.Errorf("compile recipe cue schema: %w", val.Err())
	}
	schema := val.LookupPath(cue.ParsePath("#LXM_RECIPE_V1"))
	file, err := yaml.Extract("recipe.yaml", data)
	if err != nil {
		return fmt.Errorf("yaml parse recipe: %w", err)
	}
	parsed := ctx.BuildFile(file)
	res := schema.Unify(parsed)
	if err := res.Validate(cue.Final(), cue.Concrete(true)); err != nil {
		return fmt.Errorf("recipe schema validation failed: %w", err)
	}
	return nil
}

// PathQualifiedHashKey generates a deterministic, path-qualified metadata key for recipe idempotency (F10).
func PathQualifiedHashKey(scriptPath string, recipeName string) string {
	if recipeName != "" {
		return "user.lxm.recipe." + recipeName + ".hash"
	}
	clean := filepath.Clean(scriptPath)
	clean = strings.TrimPrefix(clean, "./")
	clean = strings.ReplaceAll(clean, "/", "_")
	clean = strings.ReplaceAll(clean, ".", "_")
	clean = strings.ReplaceAll(clean, "-", "_")
	return "user.lxm.recipe." + clean + ".hash"
}

// HashKeyID extracts the identity part of a recipe hash key. It reports false
// for keys outside the lxm-owned recipe hash namespace.
func HashKeyID(key string) (string, bool) {
	const prefix = "user.lxm.recipe."
	const suffix = ".hash"
	if !strings.HasPrefix(key, prefix) || !strings.HasSuffix(key, suffix) {
		return "", false
	}
	id := strings.TrimSuffix(strings.TrimPrefix(key, prefix), suffix)
	if id == "" {
		return "", false
	}
	return id, true
}

// EffectiveRunAs resolves the user a recipe actually executes as: the
// metadata run_as wins, then the caller-provided fallback (the recipe group's
// run_as, then the manifest user). The resolved value is part of the v2
// digest, so changing it invalidates the recipe.
func EffectiveRunAs(rMeta *RecipeMetadata, fallback string) string {
	runAs := ""
	if rMeta != nil {
		runAs = rMeta.GetRunAs()
	}
	if runAs == "root" || runAs == "" {
		if fallback != "" {
			return fallback
		}
		return "root"
	}
	return runAs
}

// IsLegacyDigest reports whether digest is a pre-v2 recipe digest (bare
// lowercase 64-hex SHA-256).
func IsLegacyDigest(digest string) bool {
	if len(digest) != sha256.Size*2 {
		return false
	}
	for _, r := range digest {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// LoadRecipe loads a recipe from a script file or a metadata YAML manifest.
func LoadRecipe(path string, baseDir string) (*RecipeMetadata, error) {
	target := path
	if baseDir != "" && !filepath.IsAbs(target) {
		target = filepath.Join(baseDir, path)
	}

	target = filepath.Clean(target)
	ext := strings.ToLower(filepath.Ext(target))
	if ext == ".yaml" || ext == ".yml" {
		data, err := os.ReadFile(target)
		if err != nil {
			return nil, fmt.Errorf("reading recipe metadata %q: %w", target, err)
		}

		if err := ValidateRecipeSchema(data); err != nil {
			return nil, fmt.Errorf("validating recipe metadata %q: %w", target, err)
		}

		var meta RecipeMetadata
		if err := goyaml.Unmarshal(data, &meta); err != nil {
			return nil, fmt.Errorf("parsing recipe metadata %q: %w", target, err)
		}

		if err := ValidateEnvKeys(meta.Env); err != nil {
			return nil, fmt.Errorf("recipe metadata %q: %w", target, err)
		}

		meta.Path = path
		// Resolve script paths relative to the metadata YAML file's directory (H3)
		yamlDir := filepath.Dir(path)
		for i, s := range meta.Scripts {
			if !filepath.IsAbs(s) && yamlDir != "." && yamlDir != "" {
				meta.Scripts[i] = filepath.Join(yamlDir, s)
			}
		}
		return &meta, nil
	}

	// Plain script file path (.sh or executable)
	snap := true
	return &RecipeMetadata{
		Name:     "",
		RunAs:    "root",
		Snapshot: &snap,
		Retries:  0,
		Scripts:  []string{path},
		Path:     path,
	}, nil
}

// ComputeScriptHash computes the SHA256 content hash of a recipe script file.
func ComputeScriptHash(scriptPath string, baseDir string) (string, error) {
	target := scriptPath
	if baseDir != "" && !filepath.IsAbs(target) {
		target = filepath.Join(baseDir, scriptPath)
	}
	target = filepath.Clean(target)

	data, err := os.ReadFile(target)
	if err != nil {
		return "", fmt.Errorf("reading script file %q: %w", target, err)
	}

	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:]), nil
}

// ComputeRecipeHash computes the combined SHA256 content hash of all scripts and metadata in a recipe.
func ComputeRecipeHash(rMeta *RecipeMetadata, baseDir string) (string, error) {
	if rMeta == nil {
		return "", fmt.Errorf("recipe metadata cannot be nil")
	}
	scripts := rMeta.Scripts
	if len(scripts) == 0 {
		scripts = []string{rMeta.Path}
	}

	h := sha256.New()
	for _, s := range scripts {
		target := s
		if baseDir != "" && !filepath.IsAbs(target) {
			target = filepath.Join(baseDir, s)
		}
		target = filepath.Clean(target)
		data, err := os.ReadFile(target)
		if err != nil {
			return "", fmt.Errorf("reading script file %q: %w", target, err)
		}
		fmt.Fprintf(h, "script:%s\n", s)
		h.Write(data)
		h.Write([]byte{0})
	}

	// Incorporate recipe execution metadata (N10)
	fmt.Fprintf(h, "run_as:%s\n", rMeta.GetRunAs())
	fmt.Fprintf(h, "sudo:%t\n", rMeta.Sudo)
	fmt.Fprintf(h, "snapshot:%t\n", rMeta.IsSnapshotEnabled())
	fmt.Fprintf(h, "retries:%d\n", rMeta.Retries)

	if len(rMeta.Env) > 0 {
		keys := make([]string, 0, len(rMeta.Env))
		for k := range rMeta.Env {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			fmt.Fprintf(h, "env:%s=%s\n", k, rMeta.Env[k])
		}
	}

	return hex.EncodeToString(h.Sum(nil)), nil
}

// ComputeRecipeHashV2 computes the current recipe digest. It covers the same
// resolved content as ComputeRecipeHash (script bytes and their order within a
// metadata recipe, sudo, snapshot, retries, env) plus the effective run-as
// passed by the caller. The result is prefixed with DigestV2Prefix so legacy
// digests remain distinguishable during migration.
//
// Order across the `recipes:` list is deliberately NOT part of this digest;
// it is tracked separately in OrderStateKey so a reorder does not require a
// per-recipe content-digest migration.
func ComputeRecipeHashV2(rMeta *RecipeMetadata, baseDir string, effectiveRunAs string) (string, error) {
	if rMeta == nil {
		return "", fmt.Errorf("recipe metadata cannot be nil")
	}
	scripts := rMeta.Scripts
	if len(scripts) == 0 {
		scripts = []string{rMeta.Path}
	}

	h := sha256.New()
	h.Write([]byte("lxm-recipe-v2\n"))
	for _, s := range scripts {
		target := s
		if baseDir != "" && !filepath.IsAbs(target) {
			target = filepath.Join(baseDir, s)
		}
		target = filepath.Clean(target)
		data, err := os.ReadFile(target)
		if err != nil {
			return "", fmt.Errorf("reading script file %q: %w", target, err)
		}
		fmt.Fprintf(h, "script:%s\n", s)
		h.Write(data)
		h.Write([]byte{0})
	}

	if effectiveRunAs == "" {
		effectiveRunAs = "root"
	}
	fmt.Fprintf(h, "run_as:%s\n", effectiveRunAs)
	fmt.Fprintf(h, "sudo:%t\n", rMeta.Sudo)
	fmt.Fprintf(h, "snapshot:%t\n", rMeta.IsSnapshotEnabled())
	fmt.Fprintf(h, "retries:%d\n", rMeta.Retries)

	if len(rMeta.Env) > 0 {
		keys := make([]string, 0, len(rMeta.Env))
		for k := range rMeta.Env {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			fmt.Fprintf(h, "env:%s=%s\n", k, rMeta.Env[k])
		}
	}

	return DigestV2Prefix + hex.EncodeToString(h.Sum(nil)), nil
}

// ExecuteRecipeScript runs a script inside an instance (container or VM) with POSIX env map and retry policy.
func ExecuteRecipeScript(svc provider.InstanceService, containerName string, scriptPath string, baseDir string, runAs string, env map[string]string, retries int) (provider.ExecResult, string, error) {
	return ExecuteRecipeScriptContext(context.Background(), svc, containerName, scriptPath, baseDir, runAs, env, retries)
}

// ExecuteRecipeScriptContext runs a script inside an instance (container or VM) with POSIX env map, retry policy, and context cancellation.
func ExecuteRecipeScriptContext(ctx context.Context, svc provider.InstanceService, containerName string, scriptPath string, baseDir string, runAs string, env map[string]string, retries int) (provider.ExecResult, string, error) {
	if err := ValidateEnvKeys(env); err != nil {
		return provider.ExecResult{ExitCode: 3}, "", err
	}

	hash, err := ComputeScriptHash(scriptPath, baseDir)
	if err != nil {
		return provider.ExecResult{ExitCode: 3}, "", err
	}

	target := scriptPath
	if baseDir != "" && !filepath.IsAbs(target) {
		target = filepath.Join(baseDir, scriptPath)
	}
	target = filepath.Clean(target)

	scriptBytes, err := os.ReadFile(target)
	if err != nil {
		return provider.ExecResult{ExitCode: 3}, "", err
	}

	uid, err := svc.ResolveUID(ctx, containerName, runAs)
	if err != nil {
		if runAs != "root" && runAs != "" {
			return provider.ExecResult{ExitCode: 6}, "", fmt.Errorf("failed to resolve UID for user %q in instance %q: %w", runAs, containerName, err)
		}
		uid = 0
	}

	// Deliver the script out of argv (issue #68): passing the body to
	// `/bin/bash -l -c <body>` hit Linux's MAX_ARG_STRLEN (~128 KiB) ceiling
	// and exposed the whole script in the guest's /proc/<pid>/cmdline. The body
	// is pushed as a mode-0700 temporary file owned by the target uid and run
	// as `/bin/bash -l <file>`; the file is removed afterwards on every path.
	// Stdin stays empty, so a script that reads stdin still sees EOF exactly as
	// it did under -c (streaming the body over stdin would let `read` consume
	// script text instead).
	guestScript := "/tmp/.lxm-script-" + recipeScriptNonce() + ".sh"
	if err := svc.CreateInstanceFile(ctx, containerName, guestScript, bytes.NewReader(scriptBytes), 0o700, int64(uid), 0); err != nil {
		return provider.ExecResult{ExitCode: 6}, hash, fmt.Errorf("pushing recipe script %q into instance %q: %w", scriptPath, containerName, err)
	}
	defer func() {
		_ = svc.DeleteInstanceFile(context.WithoutCancel(ctx), containerName, guestScript)
	}()
	cmd := []string{"/bin/bash", "-l", guestScript}

	attempts := retries + 1
	var lastRes provider.ExecResult
	var lastErr error

	for range attempts {
		select {
		case <-ctx.Done():
			return provider.ExecResult{ExitCode: 1, Stderr: "recipe execution cancelled by user interrupt"}, hash, ctx.Err()
		default:
		}

		res, execErr := svc.ExecInstance(ctx, containerName, cmd, uid, env)
		lastRes = res
		lastErr = execErr
		if execErr == nil && res.ExitCode == 0 {
			return res, hash, nil
		}
	}

	if lastErr != nil {
		return lastRes, hash, lastErr
	}
	return lastRes, hash, fmt.Errorf("recipe script %q failed with exit code %d after %d attempt(s)", scriptPath, lastRes.ExitCode, attempts)
}

// recipeScriptNonce returns a short random token for the in-guest temporary
// script path. Uniqueness (not secrecy) is the goal: concurrent applies on the
// same instance must not clobber each other's file.
func recipeScriptNonce() string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return hex.EncodeToString(buf[:])
}
