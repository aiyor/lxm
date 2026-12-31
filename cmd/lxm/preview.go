package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/plan"
	"github.com/aiyor/lxm/internal/provider"
	"github.com/aiyor/lxm/internal/provider/remote"
	"gopkg.in/yaml.v3"
)

// previewLiveState is the resolved provider state a preview command (plan,
// diff) needs. offline means no provider connection was used, so the preview is
// computed from manifests only (issue #71).
type previewLiveState struct {
	svc           provider.Driver
	liveSnapshots map[string]*plan.InstanceSnapshot
	liveVolumes   map[string]map[string]*provider.StorageVolume
	hasRebuild    bool
	offline       bool
}

// preparePreviewLiveState resolves the provider for plan/diff and reads the live
// inventory (issue #71):
//
//   - --offline: no provider is contacted at all; the preview is explicit.
//   - no reachable local daemon and no declared targeting: the documented
//     daemon-less preview remains available, but it is returned as offline so
//     the command can mark the plan and warn loudly instead of silently
//     pretending the live fleet is empty.
//   - a declared targeting that cannot be resolved is a hard error (the
//     command's existing exit-code contract).
//   - a provider that *was* reached but fails to return live state is a hard
//     PROVIDER_ERROR (exit 4): a half-read inventory must never be planned as
//     "everything is create".
func preparePreviewLiveState(ctx context.Context, getSvc serviceGetter, configs []*config.Config, opts *cmdOptions, resolve resolveDriverFunc, targetingExitCode int) (*previewLiveState, error) {
	state := &previewLiveState{}
	if opts != nil && opts.offline {
		state.offline = true
		return state, nil
	}

	svc, err := resolveFleetService(getSvc, configs, opts, resolve)
	if err != nil {
		if isFleetConflict(err) {
			return nil, &exitError{code: 3, err: err}
		}
		if previewTargetingDeclared(opts, configs) {
			return nil, &exitError{code: targetingExitCode, err: err}
		}
		// Fail closed (issue #71): a daemon-less authoring preview is available
		// only through the explicit --offline opt-in. Silently planning an
		// unreachable provider as an empty fleet made CI mistrust impossible.
		return nil, &exitError{code: 4, err: fmt.Errorf(
			"no provider is reachable; pass --offline to compute a daemon-less preview from manifests only: %w",
			err)}
	}
	if svc == nil {
		return nil, &exitError{code: 4, err: fmt.Errorf(
			"no provider is reachable; pass --offline to compute a daemon-less preview from manifests only")}
	}
	state.svc = svc

	if err := checkDiskExtensions(svc, configs); err != nil {
		return nil, err
	}
	if err := checkSocketExtensions(svc, configs); err != nil {
		return nil, err
	}
	state.liveSnapshots, state.liveVolumes, err = fetchLiveSnapshots(ctx, svc, configs)
	if err != nil {
		return nil, &exitError{code: 4, err: fmt.Errorf("reading live provider state: %w", err)}
	}
	state.hasRebuild = svc.HasExtension("instances_rebuild")
	return state, nil
}

// fetchPreviewImageAliases reads the local image-alias inventory for plan/diff.
// Unlike the live instance inventory, a failed alias probe stays lenient for a
// preview (documented behaviour: every remote image reference then plans an
// uncached fetch), but it is no longer silent — the failure is surfaced as a
// deterministic warning so a broken probe cannot masquerade as an empty store
// (issue #71). Apply treats the same probe as fatal before it exists.
func fetchPreviewImageAliases(ctx context.Context, svc provider.Driver) (map[string]bool, []string) {
	if svc == nil {
		return nil, nil
	}
	aliases, err := fetchImageAliases(ctx, svc)
	if err != nil {
		return nil, []string{fmt.Sprintf(
			"could not read the local image alias inventory: %v; remote image references are planned as uncached (a fetch step may be planned that apply does not need", err)}
	}
	return aliases, nil
}

// offlinePreviewWarning is the deterministic, non-suppressible-by-omission
// warning attached to a daemon-less preview (issue #71), so automation can
// never mistake a failed probe for an empty fleet.
func offlinePreviewWarning() string {
	return "offline plan: live provider state was not read, so every existing instance is treated as absent; " +
		"run the command against a reachable provider (or check --remote/--provider) for a live plan"
}

// finalizePlanDigest computes and stores the deterministic plan digest
// (issue #71) that `lxm apply --expect-plan-sha256` compares against.
func finalizePlanDigest(p *plan.Plan) error {
	digest, err := plan.Digest(p)
	if err != nil {
		return &exitError{code: 1, err: fmt.Errorf("computing plan digest: %w", err)}
	}
	p.SHA256 = digest
	return nil
}

// normalizePlanDigest validates and canonicalizes an operator-supplied plan
// digest (hex, case-insensitive). It returns a USAGE_ERROR for malformed input.
func normalizePlanDigest(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", &exitError{code: 2, err: fmt.Errorf("--expect-plan-sha256 requires a 64-character hex digest")}
	}
	for _, c := range value {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return "", &exitError{code: 2, err: fmt.Errorf("--expect-plan-sha256 %q is not a hex digest", raw)}
		}
	}
	if len(value) != 64 {
		return "", &exitError{code: 2, err: fmt.Errorf("--expect-plan-sha256 %q has length %d, want 64 hex characters", raw, len(value))}
	}
	return strings.ToLower(value), nil
}

// checkExpectedPlanDigest enforces `apply --expect-plan-sha256` (issue #71)
// before any mutation. A mismatch is a PROVIDER_ERROR (exit 4): the live state
// or manifests drifted since the reviewed plan was produced.
func checkExpectedPlanDigest(expected string, p *plan.Plan) error {
	want, err := normalizePlanDigest(expected)
	if err != nil {
		return err
	}
	got := strings.ToLower(p.SHA256)
	if want == got {
		return nil
	}
	return &exitError{code: 4, err: fmt.Errorf(
		"plan digest mismatch: the reviewed plan is %s but the current state plans %s; "+
			"the fleet or manifests drifted since review — re-run 'lxm plan' and re-approve before applying",
		want, got)}
}

// effectivePlanTargeting computes the provider plane a plan is computed
// against (issue #71), from the precedence chain the resolver itself uses:
// CLI flags, then manifest targeting, then environment, then the configured
// default remote. The result is embedded in the plan and its digest, so a
// digest reviewed against one remote/project/target cannot authorize an apply
// against another.
func effectivePlanTargeting(opts *cmdOptions, configs []*config.Config) *plan.Targeting {
	t := &plan.Targeting{}
	if opts != nil {
		t.Provider = opts.provider
		t.Remote = opts.remote
		t.Project = opts.project
		t.Target = opts.target
	}
	for _, c := range configs {
		if t.Provider == "" && c.Provider != "" {
			t.Provider = c.Provider
		}
		if t.Remote == "" && c.Remote != "" {
			t.Remote = c.Remote
		}
		if t.Project == "" && c.Project != "" {
			t.Project = c.Project
		}
		if t.Target == "" && c.Target != "" {
			t.Target = c.Target
		}
	}
	if t.Provider == "" {
		t.Provider = os.Getenv("LXM_PROVIDER")
	}
	if t.Remote == "" {
		t.Remote = os.Getenv("LXM_REMOTE")
	}
	if t.Project == "" {
		t.Project = os.Getenv("LXM_PROJECT")
	}
	if t.Target == "" {
		t.Target = os.Getenv("LXM_TARGET")
	}
	if cfg, err := remote.LoadConfig(); err == nil {
		if t.Remote == "" && cfg.DefaultRemote != "" && cfg.DefaultRemote != "local" {
			t.Remote = cfg.DefaultRemote
		}
		if entry, ok := cfg.Remotes[t.Remote]; ok && t.Project == "" {
			t.Project = entry.Project
		}
	}
	if *t == (plan.Targeting{}) {
		return nil
	}
	return t
}

// previewTargetingDeclared reports whether the invocation names a provider
// plane explicitly (flags, manifests, environment, or a non-local default
// remote). When it does, a resolution failure is a hard error — it must never
// degrade into a daemon-less preview that plans an empty fleet (issue #71).
func previewTargetingDeclared(opts *cmdOptions, configs []*config.Config) bool {
	if opts != nil && (opts.provider != "" || opts.remote != "" || opts.target != "" || opts.project != "") {
		return true
	}
	for _, c := range configs {
		if c.Provider != "" || c.Remote != "" || c.Project != "" || c.Target != "" {
			return true
		}
	}
	for _, env := range []string{"LXM_PROVIDER", "LXM_REMOTE", "LXM_PROJECT", "LXM_TARGET"} {
		if os.Getenv(env) != "" {
			return true
		}
	}
	if cfg, err := remote.LoadConfig(); err == nil {
		if cfg.DefaultRemote != "" && cfg.DefaultRemote != "local" {
			return true
		}
	}
	return false
}

// validateCompiledManifest runs the loader + semantic validation on migrated
// manifest bytes before `compile` writes its output (issue #66/#72 review: a
// manifest that plan would reject must not be emitted as "compiled"). The
// temporary file lives in the manifest's own directory so relative `include:`/
// `base:` references resolve exactly as they will for plan/apply.
func validateCompiledManifest(sourcePath string, migrated []byte) error {
	// Base manifests (`base: true`) are intentionally not standalone-loadable:
	// plan/apply never validate them alone, and the docs CI gate compiles them
	// individually. MigrateManifest already validated their structure.
	var probe struct {
		Base bool `yaml:"base"`
	}
	if err := yaml.Unmarshal(migrated, &probe); err == nil && probe.Base {
		return nil
	}
	dir := filepath.Dir(sourcePath)
	tmp, err := os.CreateTemp(dir, ".lxm-compile-*.yaml")
	if err != nil {
		// A read-only source tree (vendor checkout, mounted fixtures) cannot
		// host the probe; the migrated output is still emitted.
		return nil
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(migrated); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	conf, err := config.LoadConfig(tmpPath)
	if err != nil {
		return err
	}
	return conf.Validate(dir)
}
