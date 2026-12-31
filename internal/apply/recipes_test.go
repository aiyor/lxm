package apply_test

import (
	"context"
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

// Recipe state-machine tests for issue #48 R2: per-recipe skip, order/stale
// state, legacy digest migration and stopped-instance deferral.

func writeApplyScript(t *testing.T, dir, rel, content string) string {
	t.Helper()
	path := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("creating dir for %s: %v", rel, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatalf("writing %s: %v", rel, err)
	}
	return rel
}

// newRunningRecipeBox creates an in-sync running container in the fake driver.
func newRunningRecipeBox(t *testing.T, driver *fake.FakeDriver, name string) {
	t.Helper()
	if err := driver.CreateInstance(t.Context(), provider.InstanceCreateRequest{
		Name: name,
		Type: provider.InstanceTypeContainer,
		Config: map[string]string{
			"image.os":      "ubuntu",
			"image.release": "24.04",
		},
	}); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	driver.Instances[name].Status = "Running"
	driver.Instances[name].StatusCode = 103
}

// captureRecipeExecs records the script body of every recipe execution the
// executor performs. Recipe scripts are delivered as a mode-0700 temporary file
// since issue #68, so the body is read from the fake driver's in-memory file at
// the path the executor passes to bash.
func captureRecipeExecs(driver *fake.FakeDriver) *recipeExecRecorder {
	rec := &recipeExecRecorder{}
	driver.ExecInstanceFunc = func(name string, cmd []string, uid uint32, env map[string]string) (provider.ExecResult, error) {
		if body, ok := fakeRecipeScriptBody(driver, name, cmd); ok {
			rec.mu.Lock()
			rec.executed = append(rec.executed, body)
			rec.mu.Unlock()
		}
		return provider.ExecResult{ExitCode: 0, Stdout: "ok"}, nil
	}
	return rec
}

// fakeRecipeScriptBody returns the in-memory content of the temporary script the
// executor is running, or ok=false when the command is not a recipe script
// (readiness probes, sudoers helpers, ...). The fake driver invokes exec hooks
// while holding its lock, so reading the exported Files map directly is safe.
func fakeRecipeScriptBody(driver *fake.FakeDriver, instance string, cmd []string) (string, bool) {
	if len(cmd) != 3 || cmd[0] != "/bin/bash" || cmd[1] != "-l" || !strings.Contains(cmd[2], "/tmp/.lxm-script-") {
		return "", false
	}
	return string(driver.Files[instance][cmd[2]]), true
}

type recipeExecRecorder struct {
	mu       sync.Mutex
	executed []string
}

func (r *recipeExecRecorder) take() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.executed
	r.executed = nil
	return out
}

// computeApplyPlan builds the reconciler plan against the fake driver's current
// state. Readiness waits are stripped so these state-machine tests never probe
// the guest (F6 behaviour is covered by the readiness tests).
func computeApplyPlan(t *testing.T, driver *fake.FakeDriver, name, dir, image string, groups []config.RecipeGroup) *plan.Plan {
	t.Helper()
	inst, _, err := driver.GetInstance(t.Context(), name)
	if err != nil || inst == nil {
		t.Fatalf("GetInstance(%s): %v", name, err)
	}
	cfg := make(map[string]string, len(inst.Config))
	for k, v := range inst.Config {
		cfg[k] = v
	}
	live := map[string]*plan.InstanceSnapshot{
		name: {
			Name:       name,
			Type:       string(inst.Type),
			Status:     inst.Status,
			StatusCode: inst.StatusCode,
			Config:     cfg,
		},
	}
	conf := &config.Config{
		Name:          name,
		Image:         image,
		ConfigBaseDir: dir,
		Recipes:       groups,
	}
	p, err := plan.NewReconciler().Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), true)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	for i := range p.Steps {
		p.Steps[i].WaitPolicy = nil
		p.Steps[i].Wait = false
	}
	return p
}

func runApply(t *testing.T, driver *fake.FakeDriver, p *plan.Plan, opts apply.ApplyOpts) *apply.ApplyReport {
	t.Helper()
	rep, err := apply.NewExecutor(driver).Apply(t.Context(), p, opts)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if rep.ExitCode != 0 {
		t.Fatalf("apply exit code %d, errors: %+v, warnings: %v", rep.ExitCode, rep.Errors, rep.Warnings)
	}
	return rep
}

func instanceConfig(t *testing.T, driver *fake.FakeDriver, name string) map[string]string {
	t.Helper()
	inst, _, err := driver.GetInstance(t.Context(), name)
	if err != nil || inst == nil {
		t.Fatalf("GetInstance(%s): %v", name, err)
	}
	return inst.Config
}

func TestRecipeApply_SecondApplyRunsNothing(t *testing.T) {
	dir := t.TempDir()
	a := writeApplyScript(t, dir, "a.sh", "echo a\n")
	driver := fake.New()
	newRunningRecipeBox(t, driver, "box")
	rec := captureRecipeExecs(driver)
	groups := []config.RecipeGroup{{RunAs: "root", Scripts: []string{a}}}
	key := recipe.PathQualifiedHashKey(a, "")

	p1 := computeApplyPlan(t, driver, "box", dir, "ubuntu:24.04", groups)
	if len(p1.Steps[0].Recipes) != 1 || p1.Steps[0].Recipes[0].Action != plan.RecipeActionRun {
		t.Fatalf("first plan must predict the new recipe: %+v", p1.Steps[0].Recipes)
	}
	rep1 := runApply(t, driver, p1, apply.ApplyOpts{})
	if got := rec.take(); len(got) != 1 || !strings.Contains(got[0], "echo a") {
		t.Fatalf("first apply executed %v, want the script once", got)
	}
	if len(rep1.RecipesRun) != 1 || rep1.RecipesRun[0] != "a" {
		t.Errorf("first apply RecipesRun = %v, want [a]", rep1.RecipesRun)
	}
	if !rep1.Results[0].Changed {
		t.Errorf("a step that ran a recipe must report changed=true")
	}
	if len(rep1.RecipesRun) > 0 && !strings.HasPrefix(instanceConfig(t, driver, "box")[key], recipe.DigestV2Prefix) {
		t.Errorf("recipe digest not stored as a v2 digest: %q", instanceConfig(t, driver, "box")[key])
	}
	if instanceConfig(t, driver, "box")[recipe.OrderStateKey] != key {
		t.Errorf("order key = %q, want %q", instanceConfig(t, driver, "box")[recipe.OrderStateKey], key)
	}

	p2 := computeApplyPlan(t, driver, "box", dir, "ubuntu:24.04", groups)
	if got := p2.Steps[0].Recipes[0].Action; got != plan.RecipeActionNoop {
		t.Fatalf("second plan action = %q, want noop_recipe", got)
	}
	rep2 := runApply(t, driver, p2, apply.ApplyOpts{})
	if got := rec.take(); len(got) != 0 {
		t.Fatalf("second apply re-ran recipes: %v", got)
	}
	if rep2.Results[0].Changed {
		t.Errorf("unchanged recipe apply must report changed=false")
	}
	if rep2.RecipesSkipped != 1 {
		t.Errorf("RecipesSkipped = %d, want 1", rep2.RecipesSkipped)
	}
}

func TestRecipeApply_OnlyChangedRecipeRuns(t *testing.T) {
	dir := t.TempDir()
	a := writeApplyScript(t, dir, "a.sh", "echo a\n")
	b := writeApplyScript(t, dir, "b.sh", "echo b\n")
	driver := fake.New()
	newRunningRecipeBox(t, driver, "box")
	rec := captureRecipeExecs(driver)
	groups := []config.RecipeGroup{{RunAs: "root", Scripts: []string{a, b}}}

	runApply(t, driver, computeApplyPlan(t, driver, "box", dir, "ubuntu:24.04", groups), apply.ApplyOpts{})
	if got := rec.take(); len(got) != 2 {
		t.Fatalf("first apply executed %d recipes, want 2", len(got))
	}
	keyA := recipe.PathQualifiedHashKey(a, "")
	hashA := instanceConfig(t, driver, "box")[keyA]

	// Change only b.
	if err := os.WriteFile(filepath.Join(dir, b), []byte("echo b changed\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := computeApplyPlan(t, driver, "box", dir, "ubuntu:24.04", groups)
	actions := map[string]string{}
	for _, r := range p.Steps[0].Recipes {
		actions[r.Path] = r.Action
	}
	if actions[a] != plan.RecipeActionNoop || actions[b] != plan.RecipeActionRun {
		t.Fatalf("plan actions = %v, want a noop / b run", actions)
	}

	rep := runApply(t, driver, p, apply.ApplyOpts{})
	got := rec.take()
	if len(got) != 1 || !strings.Contains(got[0], "echo b changed") {
		t.Fatalf("changed-only apply executed %v, want just b", got)
	}
	if rep.RecipesSkipped != 1 || len(rep.RecipesRun) != 1 || rep.RecipesRun[0] != "b" {
		t.Errorf("report counts = run %v skipped %d", rep.RecipesRun, rep.RecipesSkipped)
	}
	if gotA := instanceConfig(t, driver, "box")[keyA]; gotA != hashA {
		t.Errorf("unchanged recipe hash was rewritten: %q -> %q", hashA, gotA)
	}
}

func TestRecipeApply_ForceRunsAll(t *testing.T) {
	dir := t.TempDir()
	a := writeApplyScript(t, dir, "a.sh", "echo a\n")
	b := writeApplyScript(t, dir, "b.sh", "echo b\n")
	driver := fake.New()
	newRunningRecipeBox(t, driver, "box")
	rec := captureRecipeExecs(driver)
	groups := []config.RecipeGroup{{RunAs: "root", Scripts: []string{a, b}}}
	runApply(t, driver, computeApplyPlan(t, driver, "box", dir, "ubuntu:24.04", groups), apply.ApplyOpts{})
	rec.take()

	p := computeApplyPlan(t, driver, "box", dir, "ubuntu:24.04", groups)
	rep := runApply(t, driver, p, apply.ApplyOpts{Force: true})
	if got := rec.take(); len(got) != 2 {
		t.Fatalf("--force executed %d recipes, want 2", len(got))
	}
	if len(rep.RecipesRun) != 2 {
		t.Errorf("--force RecipesRun = %v, want both", rep.RecipesRun)
	}
}

func TestRecipeApply_DryRunPredictsWithoutExecuting(t *testing.T) {
	dir := t.TempDir()
	a := writeApplyScript(t, dir, "a.sh", "echo a\n")
	b := writeApplyScript(t, dir, "b.sh", "echo b\n")
	driver := fake.New()
	newRunningRecipeBox(t, driver, "box")
	rec := captureRecipeExecs(driver)
	groups := []config.RecipeGroup{{RunAs: "root", Scripts: []string{a, b}}}
	runApply(t, driver, computeApplyPlan(t, driver, "box", dir, "ubuntu:24.04", groups), apply.ApplyOpts{})
	rec.take()
	if err := os.WriteFile(filepath.Join(dir, b), []byte("echo b changed\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	p := computeApplyPlan(t, driver, "box", dir, "ubuntu:24.04", groups)
	dry := runApply(t, driver, p, apply.ApplyOpts{DryRun: true})
	if got := rec.take(); len(got) != 0 {
		t.Fatalf("dry run executed recipes: %v", got)
	}
	if len(dry.RecipesRun) != 1 || dry.RecipesRun[0] != "b" || dry.RecipesSkipped != 1 {
		t.Errorf("dry-run prediction = run %v skipped %d, want [b] / 1", dry.RecipesRun, dry.RecipesSkipped)
	}

	real := runApply(t, driver, p, apply.ApplyOpts{})
	if got := rec.take(); len(got) != 1 || !strings.Contains(got[0], "echo b changed") {
		t.Fatalf("real apply executed %v, want just the changed recipe", got)
	}
	if len(real.RecipesRun) != 1 || real.RecipesRun[0] != "b" {
		t.Errorf("dry-run and real counts disagree: %v vs %v", dry.RecipesRun, real.RecipesRun)
	}
}

func TestRecipeApply_RecreateRerunsDespiteStoredHashes(t *testing.T) {
	dir := t.TempDir()
	writeApplyScript(t, dir, "setup.sh", "echo setup\n")
	meta := "schema: lxm/recipe/v1\nname: setup\nsnapshot: false\nscripts:\n  - setup.sh\n"
	if err := os.WriteFile(filepath.Join(dir, "setup.yaml"), []byte(meta), 0o644); err != nil {
		t.Fatal(err)
	}
	driver := fake.New()
	newRunningRecipeBox(t, driver, "box")
	rec := captureRecipeExecs(driver)
	groups := []config.RecipeGroup{{RunAs: "root", Scripts: []string{"setup.yaml"}}}
	runApply(t, driver, computeApplyPlan(t, driver, "box", dir, "ubuntu:24.04", groups), apply.ApplyOpts{})
	if got := rec.take(); len(got) != 1 {
		t.Fatalf("first apply executed %d recipes, want 1", len(got))
	}
	configBefore := instanceConfig(t, driver, "box")["user.lxm.recipe.setup.hash"]
	if configBefore == "" {
		t.Fatalf("expected the recipe digest to be stored")
	}

	// Image change forces a recreate; the fake rebuild preserves user.* config,
	// so the stored digests still match. Recipes must run anyway (B2).
	p := computeApplyPlan(t, driver, "box", dir, "ubuntu:22.04", groups)
	if p.Steps[0].Action != "recreate" {
		t.Fatalf("step action = %q, want recreate", p.Steps[0].Action)
	}
	rep := runApply(t, driver, p, apply.ApplyOpts{})
	if got := rec.take(); len(got) != 1 || !strings.Contains(got[0], "echo setup") {
		t.Fatalf("recreate executed %v, want the recipe re-run", got)
	}
	if len(rep.RecipesRun) != 1 {
		t.Errorf("recreate RecipesRun = %v, want 1", rep.RecipesRun)
	}
}

func TestRecipeApply_StaleKeysDeleted(t *testing.T) {
	dir := t.TempDir()
	a := writeApplyScript(t, dir, "a.sh", "echo a\n")
	driver := fake.New()
	newRunningRecipeBox(t, driver, "box")
	rec := captureRecipeExecs(driver)
	groups := []config.RecipeGroup{{RunAs: "root", Scripts: []string{a}}}
	runApply(t, driver, computeApplyPlan(t, driver, "box", dir, "ubuntu:24.04", groups), apply.ApplyOpts{})
	rec.take()
	key := recipe.PathQualifiedHashKey(a, "")
	if instanceConfig(t, driver, "box")[key] == "" {
		t.Fatalf("setup: expected stored recipe digest")
	}

	p := computeApplyPlan(t, driver, "box", dir, "ubuntu:24.04", nil)
	if p.Steps[0].Action != "noop" {
		t.Fatalf("instance action = %q, want noop", p.Steps[0].Action)
	}
	var forget bool
	for _, r := range p.Steps[0].Recipes {
		if r.Action == plan.RecipeActionForget && r.Key == key {
			forget = true
		}
	}
	if !forget {
		t.Fatalf("plan does not report the stale recipe key: %+v", p.Steps[0].Recipes)
	}

	rep := runApply(t, driver, p, apply.ApplyOpts{})
	if got := rec.take(); len(got) != 0 {
		t.Fatalf("stale-key cleanup executed recipes: %v", got)
	}
	cfg := instanceConfig(t, driver, "box")
	if _, ok := cfg[key]; ok {
		t.Errorf("stale recipe hash key %q was not deleted: %v", key, cfg)
	}
	if _, ok := cfg[recipe.OrderStateKey]; ok {
		t.Errorf("order key was not deleted when no recipes remain: %v", cfg)
	}
	if rep.Results[0].Changed {
		t.Errorf("forget-only cleanup must not claim a recipe change")
	}
}

func TestRecipeApply_OrderChangeRunsInNewOrder(t *testing.T) {
	dir := t.TempDir()
	a := writeApplyScript(t, dir, "a.sh", "echo a\n")
	b := writeApplyScript(t, dir, "b.sh", "echo b\n")
	driver := fake.New()
	newRunningRecipeBox(t, driver, "box")
	rec := captureRecipeExecs(driver)

	first := []config.RecipeGroup{{RunAs: "root", Scripts: []string{a, b}}}
	runApply(t, driver, computeApplyPlan(t, driver, "box", dir, "ubuntu:24.04", first), apply.ApplyOpts{})
	rec.take()

	reordered := []config.RecipeGroup{{RunAs: "root", Scripts: []string{b, a}}}
	p := computeApplyPlan(t, driver, "box", dir, "ubuntu:24.04", reordered)
	for i, r := range p.Steps[0].Recipes {
		if r.Action != plan.RecipeActionReorder {
			t.Errorf("recipe %d action = %q, want reorder_recipes", i, r.Action)
		}
	}
	runApply(t, driver, p, apply.ApplyOpts{})
	got := rec.take()
	if len(got) != 2 || !strings.Contains(got[0], "echo b") || !strings.Contains(got[1], "echo a") {
		t.Fatalf("reorder executed %v, want b then a", got)
	}
	keyA := recipe.PathQualifiedHashKey(a, "")
	keyB := recipe.PathQualifiedHashKey(b, "")
	if gotOrder := instanceConfig(t, driver, "box")[recipe.OrderStateKey]; gotOrder != keyB+","+keyA {
		t.Errorf("stored order = %q, want %q", gotOrder, keyB+","+keyA)
	}
}

func TestRecipeApply_StoppedInstanceSkipsWithWarning(t *testing.T) {
	dir := t.TempDir()
	a := writeApplyScript(t, dir, "a.sh", "echo a\n")
	driver := fake.New()
	if err := driver.CreateInstance(t.Context(), provider.InstanceCreateRequest{
		Name: "stopped", Type: provider.InstanceTypeContainer,
		Config: map[string]string{"image.os": "ubuntu", "image.release": "24.04"},
	}); err != nil {
		t.Fatal(err)
	}
	rec := captureRecipeExecs(driver)
	p := &plan.Plan{Steps: []plan.Step{{
		Container:     "stopped",
		Action:        "noop",
		ConfigBaseDir: dir,
		Recipes:       []plan.RecipeStep{{Path: a, RunAs: "root"}},
	}}}

	rep := runApply(t, driver, p, apply.ApplyOpts{})
	if got := rec.take(); len(got) != 0 {
		t.Fatalf("executed recipes on a stopped instance: %v", got)
	}
	found := false
	for _, warning := range rep.Warnings {
		if strings.Contains(warning, "not running") && strings.Contains(warning, "skipping 1 recipe") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a stopped-instance recipe warning, got %v", rep.Warnings)
	}
	if rep.RecipesSkipped != 1 {
		t.Errorf("RecipesSkipped = %d, want 1", rep.RecipesSkipped)
	}
}

func TestRecipeApply_LegacyDigestUpgradedWithoutExec(t *testing.T) {
	dir := t.TempDir()
	a := writeApplyScript(t, dir, "a.sh", "echo a\n")
	meta, err := recipe.LoadRecipe(a, dir)
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := recipe.ComputeRecipeHash(meta, dir)
	if err != nil {
		t.Fatal(err)
	}
	key := recipe.PathQualifiedHashKey(a, "")

	driver := fake.New()
	if err := driver.CreateInstance(t.Context(), provider.InstanceCreateRequest{
		Name: "legacy", Type: provider.InstanceTypeContainer,
		Config: map[string]string{
			"image.os":      "ubuntu",
			"image.release": "24.04",
			key:             legacy, // pre-v2 state, no order key
		},
	}); err != nil {
		t.Fatal(err)
	}
	driver.Instances["legacy"].Status = "Running"
	driver.Instances["legacy"].StatusCode = 103
	rec := captureRecipeExecs(driver)

	groups := []config.RecipeGroup{{RunAs: "root", Scripts: []string{a}}}
	p := computeApplyPlan(t, driver, "legacy", dir, "ubuntu:24.04", groups)
	if got := p.Steps[0].Recipes[0].Action; got != plan.RecipeActionNoop {
		t.Fatalf("plan action = %q, want noop for a matching legacy digest", got)
	}

	rep := runApply(t, driver, p, apply.ApplyOpts{})
	if got := rec.take(); len(got) != 0 {
		t.Fatalf("legacy digest upgrade executed the recipe: %v", got)
	}
	cfg := instanceConfig(t, driver, "legacy")
	if !strings.HasPrefix(cfg[key], recipe.DigestV2Prefix) {
		t.Errorf("stored digest = %q, want an upgraded v2 digest", cfg[key])
	}
	if cfg[recipe.OrderStateKey] != key {
		t.Errorf("order key = %q, want %q", cfg[recipe.OrderStateKey], key)
	}
	if rep.Results[0].Changed {
		t.Errorf("opportunistic digest upgrade must not claim a change")
	}
}

func TestRecipeApply_SnapshotOncePerStep(t *testing.T) {
	dir := t.TempDir()
	a := writeApplyScript(t, dir, "a.sh", "echo a\n")
	b := writeApplyScript(t, dir, "b.sh", "echo b\n")
	driver := fake.New()
	newRunningRecipeBox(t, driver, "box")
	captureRecipeExecs(driver)
	groups := []config.RecipeGroup{{RunAs: "root", Scripts: []string{a, b}}}

	runApply(t, driver, computeApplyPlan(t, driver, "box", dir, "ubuntu:24.04", groups), apply.ApplyOpts{})
	snaps, err := driver.GetInstanceSnapshots(t.Context(), "box")
	if err != nil {
		t.Fatalf("GetInstanceSnapshots: %v", err)
	}
	if len(snaps) != 1 {
		t.Errorf("expected exactly one pre-recipe snapshot for the step, got %d", len(snaps))
	}
}

func TestRecipeApply_ReportAggregatesRecipeCounts(t *testing.T) {
	dir := t.TempDir()
	a := writeApplyScript(t, dir, "a.sh", "echo a\n")
	driver := fake.New()
	newRunningRecipeBox(t, driver, "box1")
	newRunningRecipeBox(t, driver, "box2")
	captureRecipeExecs(driver)
	groups := []config.RecipeGroup{{RunAs: "root", Scripts: []string{a}}}

	p := &plan.Plan{}
	for _, name := range []string{"box1", "box2"} {
		pp := computeApplyPlan(t, driver, name, dir, "ubuntu:24.04", groups)
		p.Steps = append(p.Steps, pp.Steps...)
	}
	rep := runApply(t, driver, p, apply.ApplyOpts{})
	if len(rep.RecipesRun) != 2 {
		t.Errorf("report RecipesRun = %v, want 2 entries", rep.RecipesRun)
	}
	for _, r := range rep.Results {
		if len(r.RecipesRun) != 1 || r.RecipesSkipped != 0 {
			t.Errorf("result for %s: run %v skipped %d", r.Container, r.RecipesRun, r.RecipesSkipped)
		}
	}
}

// TestRecipeApply_CreateNoStartSkipsRecipes covers the --no-start/state:stopped
// path: a create that does not start the guest must not exec recipes on it
// (issue #48 B10).
func TestRecipeApply_CreateNoStartSkipsRecipes(t *testing.T) {
	dir := t.TempDir()
	a := writeApplyScript(t, dir, "a.sh", "echo a\n")
	driver := fake.New()
	rec := captureRecipeExecs(driver)
	p := &plan.Plan{Steps: []plan.Step{{
		Container:     "fresh",
		Action:        "create",
		Changed:       true,
		ConfigBaseDir: dir,
		InstancesPost: &provider.InstanceCreateRequest{
			Name: "fresh", Type: provider.InstanceTypeContainer,
		},
		PowerTransition: "start",
		Recipes:         []plan.RecipeStep{{Path: a, RunAs: "root"}},
	}}}

	rep := runApply(t, driver, p, apply.ApplyOpts{NoStart: true})
	if got := rec.take(); len(got) != 0 {
		t.Fatalf("recipes executed on a non-started instance: %v", got)
	}
	if !hasWarning(rep, "not running") {
		t.Errorf("expected a skipped-recipe warning, got %v", rep.Warnings)
	}
	if inst, _, _ := driver.GetInstance(t.Context(), "fresh"); inst == nil || inst.Status != "Stopped" {
		t.Errorf("expected the instance to remain stopped")
	}
	// A skipped recipe must not leave state keys that would make the next plan
	// claim convergence (review P2-4).
	cfg := instanceConfig(t, driver, "fresh")
	if _, ok := cfg[recipe.PathQualifiedHashKey(a, "")]; ok {
		t.Errorf("--no-start create wrote a recipe digest: %v", cfg)
	}
	if _, ok := cfg[recipe.OrderStateKey]; ok {
		t.Errorf("--no-start create wrote the recipe order key: %v", cfg)
	}
}

// failingRecipeExecRecorder captures recipe script bodies and can fail a
// matching one, mirroring a recipe that exits non-zero.
type failingRecipeExecRecorder struct {
	mu       sync.Mutex
	executed []string
	failOn   string
}

func (r *failingRecipeExecRecorder) install(driver *fake.FakeDriver) {
	driver.ExecInstanceFunc = func(name string, cmd []string, uid uint32, env map[string]string) (provider.ExecResult, error) {
		if body, ok := fakeRecipeScriptBody(driver, name, cmd); ok {
			r.mu.Lock()
			r.executed = append(r.executed, body)
			fail := r.failOn != "" && strings.Contains(body, r.failOn)
			r.mu.Unlock()
			if fail {
				return provider.ExecResult{ExitCode: 1, Stderr: "boom"}, nil
			}
		}
		return provider.ExecResult{ExitCode: 0, Stdout: "ok"}, nil
	}
}

func (r *failingRecipeExecRecorder) take() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.executed
	r.executed = nil
	return out
}

func (r *failingRecipeExecRecorder) setFail(marker string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failOn = marker
}

// computePlanForConf builds a plan from an explicit manifest against the fake
// driver's current state (needed for state: stopped / reorder fixtures).
func computePlanForConf(t *testing.T, driver *fake.FakeDriver, name string, conf *config.Config) *plan.Plan {
	t.Helper()
	inst, _, err := driver.GetInstance(t.Context(), name)
	if err != nil || inst == nil {
		t.Fatalf("GetInstance(%s): %v", name, err)
	}
	cfg := make(map[string]string, len(inst.Config))
	for k, v := range inst.Config {
		cfg[k] = v
	}
	live := map[string]*plan.InstanceSnapshot{name: {
		Name: name, Type: string(inst.Type), Status: inst.Status, StatusCode: inst.StatusCode, Config: cfg,
	}}
	conf.Name = name
	p, err := plan.NewReconciler().Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), true)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	for i := range p.Steps {
		p.Steps[i].WaitPolicy = nil
		p.Steps[i].Wait = false
	}
	return p
}

// TestRecipeApply_AddRecipeRunsOnlyNew is the P1-1 regression: adding a recipe
// to a converged instance runs only the new one and records the full new order.
func TestRecipeApply_AddRecipeRunsOnlyNew(t *testing.T) {
	dir := t.TempDir()
	a := writeApplyScript(t, dir, "a.sh", "echo a\n")
	b := writeApplyScript(t, dir, "b.sh", "echo b\n")
	driver := fake.New()
	newRunningRecipeBox(t, driver, "box")
	rec := captureRecipeExecs(driver)
	keyA := recipe.PathQualifiedHashKey(a, "")
	keyB := recipe.PathQualifiedHashKey(b, "")

	runApply(t, driver, computeApplyPlan(t, driver, "box", dir, "ubuntu:24.04", []config.RecipeGroup{{RunAs: "root", Scripts: []string{a}}}), apply.ApplyOpts{})
	if got := rec.take(); len(got) != 1 {
		t.Fatalf("setup executed %v, want one recipe", got)
	}
	hashA := instanceConfig(t, driver, "box")[keyA]

	p := computeApplyPlan(t, driver, "box", dir, "ubuntu:24.04", []config.RecipeGroup{{RunAs: "root", Scripts: []string{a, b}}})
	if p.Steps[0].Recipes[0].Action != plan.RecipeActionNoop || p.Steps[0].Recipes[1].Action != plan.RecipeActionRun {
		t.Fatalf("plan actions = %+v, want survivor noop and new run", p.Steps[0].Recipes)
	}
	rep := runApply(t, driver, p, apply.ApplyOpts{})
	got := rec.take()
	if len(got) != 1 || !strings.Contains(got[0], "echo b") {
		t.Fatalf("adding a recipe executed %v, want only the new one", got)
	}
	if len(rep.RecipesRun) != 1 || rep.RecipesRun[0] != "b" || rep.RecipesSkipped != 1 {
		t.Errorf("report = run %v skipped %d, want [b]/1", rep.RecipesRun, rep.RecipesSkipped)
	}
	cfg := instanceConfig(t, driver, "box")
	if cfg[keyA] != hashA {
		t.Errorf("survivor digest changed on addition: %q -> %q", hashA, cfg[keyA])
	}
	if len(cfg[keyB]) == 0 || !strings.HasPrefix(cfg[keyB], recipe.DigestV2Prefix) {
		t.Errorf("new recipe digest not stored: %q", cfg[keyB])
	}
	if gotOrder := cfg[recipe.OrderStateKey]; gotOrder != keyA+","+keyB {
		t.Errorf("order key = %q, want %q", gotOrder, keyA+","+keyB)
	}

	// The addition must converge: the next plan is all noop and executes
	// nothing (the new order key is the full declared list).
	p3 := computeApplyPlan(t, driver, "box", dir, "ubuntu:24.04", []config.RecipeGroup{{RunAs: "root", Scripts: []string{a, b}}})
	for i, r := range p3.Steps[0].Recipes {
		if r.Action != plan.RecipeActionNoop {
			t.Errorf("post-add converged recipe %d action = %q, want noop_recipe", i, r.Action)
		}
	}
	runApply(t, driver, p3, apply.ApplyOpts{})
	if got := rec.take(); len(got) != 0 {
		t.Fatalf("converged post-add apply re-ran recipes: %v", got)
	}
}

// TestRecipeApply_RemoveRecipeRunsNothing is the removal half of P1-1: deleting
// a recipe removes only its state key and never re-runs the survivors.
func TestRecipeApply_RemoveRecipeRunsNothing(t *testing.T) {
	dir := t.TempDir()
	a := writeApplyScript(t, dir, "a.sh", "echo a\n")
	b := writeApplyScript(t, dir, "b.sh", "echo b\n")
	driver := fake.New()
	newRunningRecipeBox(t, driver, "box")
	rec := captureRecipeExecs(driver)
	keyA := recipe.PathQualifiedHashKey(a, "")
	keyB := recipe.PathQualifiedHashKey(b, "")

	runApply(t, driver, computeApplyPlan(t, driver, "box", dir, "ubuntu:24.04", []config.RecipeGroup{{RunAs: "root", Scripts: []string{a, b}}}), apply.ApplyOpts{})
	rec.take()

	p := computeApplyPlan(t, driver, "box", dir, "ubuntu:24.04", []config.RecipeGroup{{RunAs: "root", Scripts: []string{a}}})
	for _, r := range p.Steps[0].Recipes {
		if r.Action == plan.RecipeActionReorder || r.Action == plan.RecipeActionRun {
			t.Fatalf("removal planned recipe execution: %+v", p.Steps[0].Recipes)
		}
	}
	rep := runApply(t, driver, p, apply.ApplyOpts{})
	if got := rec.take(); len(got) != 0 {
		t.Fatalf("removing a recipe re-ran recipes: %v", got)
	}
	cfg := instanceConfig(t, driver, "box")
	if _, ok := cfg[keyB]; ok {
		t.Errorf("stale recipe key %q was not deleted", keyB)
	}
	if cfg[keyA] == "" {
		t.Errorf("surviving recipe digest was lost")
	}
	if gotOrder := cfg[recipe.OrderStateKey]; gotOrder != keyA {
		t.Errorf("order key = %q, want %q", gotOrder, keyA)
	}
	if rep.Results[0].Changed {
		t.Errorf("removal-only apply must not claim a recipe change")
	}
}

// TestRecipeApply_FailedRecreateRecipeRetried is the P1-2 regression: a recipe
// that was selected to run but failed must lose its (old, still matching)
// digest so the next apply retries it without --force; completed recipes stay
// noop.
func TestRecipeApply_FailedRecreateRecipeRetried(t *testing.T) {
	dir := t.TempDir()
	a := writeApplyScript(t, dir, "a.sh", "echo a\n")
	b := writeApplyScript(t, dir, "b.sh", "echo b\n")
	driver := fake.New()
	newRunningRecipeBox(t, driver, "box")
	rec := &failingRecipeExecRecorder{}
	rec.install(driver)
	groups := []config.RecipeGroup{{RunAs: "root", Scripts: []string{a, b}}}
	keyA := recipe.PathQualifiedHashKey(a, "")
	keyB := recipe.PathQualifiedHashKey(b, "")

	runApply(t, driver, computeApplyPlan(t, driver, "box", dir, "ubuntu:24.04", groups), apply.ApplyOpts{})
	rec.take()
	hashA := instanceConfig(t, driver, "box")[keyA]

	p := computeApplyPlan(t, driver, "box", dir, "ubuntu:22.04", groups)
	if p.Steps[0].Action != "recreate" {
		t.Fatalf("step action = %q, want recreate", p.Steps[0].Action)
	}
	rec.setFail("echo b")
	rep, err := apply.NewExecutor(driver).Apply(t.Context(), p, apply.ApplyOpts{})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if rep.ExitCode != 6 {
		t.Fatalf("failed recreate exit = %d, want 6; errors=%+v", rep.ExitCode, rep.Errors)
	}
	if got := rec.take(); len(got) != 2 {
		t.Fatalf("recreate executed %v, want both recipes attempted", got)
	}
	cfg := instanceConfig(t, driver, "box")
	if cfg[keyA] != hashA {
		t.Errorf("completed recipe digest changed on partial failure: %q -> %q", hashA, cfg[keyA])
	}
	if _, ok := cfg[keyB]; ok {
		t.Fatalf("failed recipe kept a matching digest (P1-2): %v", cfg)
	}

	// Retry without --force: only the failed recipe must run.
	rec.setFail("")
	p2 := computeApplyPlan(t, driver, "box", dir, "ubuntu:22.04", groups)
	if p2.Steps[0].Action != "noop" {
		t.Fatalf("retry step action = %q, want noop", p2.Steps[0].Action)
	}
	actions := map[string]string{}
	for _, r := range p2.Steps[0].Recipes {
		actions[r.Path] = r.Action
	}
	if actions[a] != plan.RecipeActionNoop || actions[b] != plan.RecipeActionRun {
		t.Fatalf("retry plan actions = %v, want a noop / b run", actions)
	}
	rep2 := runApply(t, driver, p2, apply.ApplyOpts{})
	got := rec.take()
	if len(got) != 1 || !strings.Contains(got[0], "echo b") {
		t.Fatalf("retry executed %v, want only the failed recipe", got)
	}
	if len(rep2.RecipesRun) != 1 || rep2.RecipesRun[0] != "b" || rep2.RecipesSkipped != 1 {
		t.Errorf("retry report = run %v skipped %d", rep2.RecipesRun, rep2.RecipesSkipped)
	}
	if gotOrder := instanceConfig(t, driver, "box")[recipe.OrderStateKey]; gotOrder != keyA+","+keyB {
		t.Errorf("order key = %q, want %q", gotOrder, keyA+","+keyB)
	}
}

// TestRecipeApply_ReorderDeferredOnStoppedInstance is review P1-3 probe A: a
// reorder predicted for a stopped instance is skipped with the existing
// warning AND the old order key is kept, so the reorder is applied after start.
func TestRecipeApply_ReorderDeferredOnStoppedInstance(t *testing.T) {
	dir := t.TempDir()
	a := writeApplyScript(t, dir, "a.sh", "echo a\n")
	b := writeApplyScript(t, dir, "b.sh", "echo b\n")
	driver := fake.New()
	newRunningRecipeBox(t, driver, "box")
	rec := captureRecipeExecs(driver)
	keyA := recipe.PathQualifiedHashKey(a, "")
	keyB := recipe.PathQualifiedHashKey(b, "")

	runApply(t, driver, computeApplyPlan(t, driver, "box", dir, "ubuntu:24.04", []config.RecipeGroup{{RunAs: "root", Scripts: []string{a, b}}}), apply.ApplyOpts{})
	rec.take()

	driver.Instances["box"].Status = "Stopped"
	driver.Instances["box"].StatusCode = 102
	conf := &config.Config{Image: "ubuntu:24.04", State: "stopped", ConfigBaseDir: dir,
		Recipes: []config.RecipeGroup{{RunAs: "root", Scripts: []string{b, a}}}}
	p := computePlanForConf(t, driver, "box", conf)
	if p.Steps[0].Action != "noop" {
		t.Fatalf("stopped deferred plan action = %q, want noop", p.Steps[0].Action)
	}
	rep := runApply(t, driver, p, apply.ApplyOpts{})
	if got := rec.take(); len(got) != 0 {
		t.Fatalf("recipes executed on a stopped instance: %v", got)
	}
	if !hasWarning(rep, `is not running; skipping 2 recipe(s)`) {
		t.Errorf("missing skipped-recipe warning: %v", rep.Warnings)
	}
	if gotOrder := instanceConfig(t, driver, "box")[recipe.OrderStateKey]; gotOrder != keyA+","+keyB {
		t.Fatalf("deferred reorder wrote the new order key (P1-3): %q, want %q", gotOrder, keyA+","+keyB)
	}

	// Start the instance: the deferred reorder must now be applied.
	driver.Instances["box"].Status = "Running"
	driver.Instances["box"].StatusCode = 103
	conf.State = "running"
	p2 := computePlanForConf(t, driver, "box", conf)
	for i, r := range p2.Steps[0].Recipes {
		if r.Action != plan.RecipeActionReorder {
			t.Errorf("after-start recipe %d action = %q, want reorder_recipes", i, r.Action)
		}
	}
	runApply(t, driver, p2, apply.ApplyOpts{})
	got := rec.take()
	if len(got) != 2 || !strings.Contains(got[0], "echo b") || !strings.Contains(got[1], "echo a") {
		t.Fatalf("deferred reorder executed %v, want b then a", got)
	}
	if gotOrder := instanceConfig(t, driver, "box")[recipe.OrderStateKey]; gotOrder != keyB+","+keyA {
		t.Errorf("order key = %q, want %q", gotOrder, keyB+","+keyA)
	}
}

// TestRecipeApply_ReorderPartialFailureRetried is review P1-3 probe B: a failed
// reorder keeps the old order key so the next apply retries it (and the failed
// recipe's digest is cleared).
func TestRecipeApply_ReorderPartialFailureRetried(t *testing.T) {
	dir := t.TempDir()
	a := writeApplyScript(t, dir, "a.sh", "echo a\n")
	b := writeApplyScript(t, dir, "b.sh", "echo b\n")
	driver := fake.New()
	newRunningRecipeBox(t, driver, "box")
	rec := &failingRecipeExecRecorder{}
	rec.install(driver)
	keyA := recipe.PathQualifiedHashKey(a, "")
	keyB := recipe.PathQualifiedHashKey(b, "")

	runApply(t, driver, computeApplyPlan(t, driver, "box", dir, "ubuntu:24.04", []config.RecipeGroup{{RunAs: "root", Scripts: []string{a, b}}}), apply.ApplyOpts{})
	rec.take()

	reordered := []config.RecipeGroup{{RunAs: "root", Scripts: []string{b, a}}}
	p := computeApplyPlan(t, driver, "box", dir, "ubuntu:24.04", reordered)
	for i, r := range p.Steps[0].Recipes {
		if r.Action != plan.RecipeActionReorder {
			t.Fatalf("reorder plan recipe %d = %q", i, r.Action)
		}
	}
	rec.setFail("echo b")
	rep, err := apply.NewExecutor(driver).Apply(t.Context(), p, apply.ApplyOpts{})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if rep.ExitCode != 6 {
		t.Fatalf("failed reorder exit = %d, want 6; errors=%+v", rep.ExitCode, rep.Errors)
	}
	rec.take()
	cfg := instanceConfig(t, driver, "box")
	if gotOrder := cfg[recipe.OrderStateKey]; gotOrder != keyA+","+keyB {
		t.Fatalf("failed reorder wrote the new order key (P1-3): %q, want %q", gotOrder, keyA+","+keyB)
	}
	// Every recipe selected to run but not completed loses its digest (the
	// failed one and the ones never reached); a reorder retry re-runs all of
	// them in the new order anyway.
	if _, ok := cfg[keyB]; ok {
		t.Errorf("failed reorder recipe kept its digest (P1-2): %v", cfg)
	}
	if _, ok := cfg[keyA]; ok {
		t.Errorf("unreached reorder recipe kept its digest (P1-2): %v", cfg)
	}

	// Fix the failure: the retried reorder runs both recipes in the new order.
	rec.setFail("")
	p2 := computeApplyPlan(t, driver, "box", dir, "ubuntu:24.04", reordered)
	for i, r := range p2.Steps[0].Recipes {
		if r.Action != plan.RecipeActionReorder {
			t.Errorf("retry recipe %d action = %q, want reorder_recipes", i, r.Action)
		}
	}
	runApply(t, driver, p2, apply.ApplyOpts{})
	got := rec.take()
	if len(got) != 2 || !strings.Contains(got[0], "echo b") || !strings.Contains(got[1], "echo a") {
		t.Fatalf("retried reorder executed %v, want b then a", got)
	}
	if gotOrder := instanceConfig(t, driver, "box")[recipe.OrderStateKey]; gotOrder != keyB+","+keyA {
		t.Errorf("order key after retry = %q, want %q", gotOrder, keyB+","+keyA)
	}
}

// TestRecipeApply_StopStepWarnsSkippedRecipes is review P2-4: a stop step whose
// plan predicted recipe runs must warn instead of silently dropping them, and
// must not write recipe state.
func TestRecipeApply_StopStepWarnsSkippedRecipes(t *testing.T) {
	dir := t.TempDir()
	a := writeApplyScript(t, dir, "a.sh", "echo a\n")
	driver := fake.New()
	newRunningRecipeBox(t, driver, "box")
	rec := captureRecipeExecs(driver)
	key := recipe.PathQualifiedHashKey(a, "")

	p := &plan.Plan{Steps: []plan.Step{{
		Container: "box", Action: "stop", Changed: true, ConfigBaseDir: dir,
		Recipes: []plan.RecipeStep{{
			Path: a, RunAs: "root", Key: key, Action: plan.RecipeActionRun, Reason: plan.RecipeReasonChanged, Changed: true,
		}},
	}}}
	dry := runApply(t, driver, p, apply.ApplyOpts{DryRun: true})
	if len(dry.RecipesRun) != 0 || dry.RecipesSkipped != 1 {
		t.Fatalf("dry-run prediction = run %v skipped %d, want none/1", dry.RecipesRun, dry.RecipesSkipped)
	}
	rep := runApply(t, driver, p, apply.ApplyOpts{})
	if got := rec.take(); len(got) != 0 {
		t.Fatalf("stop step executed recipes: %v", got)
	}
	// Round-2 N2: the real stop branch must report the same skipped count as
	// the dry run (previously it silently reported 0).
	if rep.RecipesSkipped != 1 {
		t.Errorf("stop step RecipesSkipped = %d, want 1", rep.RecipesSkipped)
	}
	if !hasWarning(rep, `container "box" is not running after the planned stop; skipping 1 recipe(s)`) {
		t.Errorf("stop step did not warn about skipped recipes: %v", rep.Warnings)
	}
	if strings.Join(dry.RecipesRun, ",") != strings.Join(rep.RecipesRun, ",") || dry.RecipesSkipped != rep.RecipesSkipped {
		t.Errorf("dry/real mismatch: dry run %v skipped %d, real run %v skipped %d",
			dry.RecipesRun, dry.RecipesSkipped, rep.RecipesRun, rep.RecipesSkipped)
	}
	if inst := driver.Instances["box"]; inst == nil || inst.Status != "Stopped" {
		t.Errorf("instance not stopped by the stop step")
	}
	if _, ok := instanceConfig(t, driver, "box")[key]; ok {
		t.Errorf("stop step wrote a recipe digest state key")
	}

	// A converged stop step (no recipe needs to run) still reports every
	// declared recipe as skipped, matching the dry run.
	converged := &plan.Plan{Steps: []plan.Step{{
		Container: "box", Action: "stop", ConfigBaseDir: dir,
		Recipes: []plan.RecipeStep{{
			Path: a, RunAs: "root", Key: key, Action: plan.RecipeActionNoop,
		}},
	}}}
	dryConverged := runApply(t, driver, converged, apply.ApplyOpts{DryRun: true})
	realConverged := runApply(t, driver, converged, apply.ApplyOpts{})
	if dryConverged.RecipesSkipped != realConverged.RecipesSkipped || realConverged.RecipesSkipped != 1 {
		t.Errorf("converged stop step skipped counts: dry=%d real=%d, want 1/1",
			dryConverged.RecipesSkipped, realConverged.RecipesSkipped)
	}
}

// TestRecipeApply_CreateStoppedSkipsRecipesWithWarning is the state:stopped
// half of P2-4: a create that leaves the guest stopped warns and writes no
// recipe state.
func TestRecipeApply_CreateStoppedSkipsRecipesWithWarning(t *testing.T) {
	dir := t.TempDir()
	a := writeApplyScript(t, dir, "a.sh", "echo a\n")
	driver := fake.New()
	rec := captureRecipeExecs(driver)
	key := recipe.PathQualifiedHashKey(a, "")

	p := &plan.Plan{Steps: []plan.Step{{
		Container: "fresh", Action: "create", Changed: true, ConfigBaseDir: dir,
		PowerTransition: "stop",
		InstancesPost:   &provider.InstanceCreateRequest{Name: "fresh", Type: provider.InstanceTypeContainer},
		Recipes: []plan.RecipeStep{{
			Path: a, RunAs: "root", Key: key, Action: plan.RecipeActionRun, Reason: plan.RecipeReasonCreate, Changed: true,
		}},
	}}}
	rep := runApply(t, driver, p, apply.ApplyOpts{})
	if got := rec.take(); len(got) != 0 {
		t.Fatalf("state: stopped create executed recipes: %v", got)
	}
	if !hasWarning(rep, `is not running after the planned stop; skipping 1 recipe(s)`) {
		t.Errorf("state: stopped create did not warn: %v", rep.Warnings)
	}
	if _, ok := instanceConfig(t, driver, "fresh")[key]; ok {
		t.Errorf("state: stopped create wrote a recipe digest state key")
	}
}

// TestRecipeApply_DryRunPredictsStoppedInstanceSkips is review P2-5: dry-run
// prediction must consult the live power state and agree with the real apply.
func TestRecipeApply_DryRunPredictsStoppedInstanceSkips(t *testing.T) {
	dir := t.TempDir()
	a := writeApplyScript(t, dir, "a.sh", "echo a\n")
	driver := fake.New()
	if err := driver.CreateInstance(t.Context(), provider.InstanceCreateRequest{
		Name: "box", Type: provider.InstanceTypeContainer,
		Config: map[string]string{"image.os": "ubuntu", "image.release": "24.04"},
	}); err != nil {
		t.Fatal(err)
	}
	rec := captureRecipeExecs(driver)
	p := &plan.Plan{Steps: []plan.Step{{
		Container: "box", Action: "noop", ConfigBaseDir: dir,
		Recipes: []plan.RecipeStep{{
			Path: a, RunAs: "root", Action: plan.RecipeActionRun, Reason: plan.RecipeReasonNew, Changed: true,
		}},
	}}}

	dry := runApply(t, driver, p, apply.ApplyOpts{DryRun: true})
	if got := rec.take(); len(got) != 0 {
		t.Fatalf("dry run executed recipes: %v", got)
	}
	if len(dry.RecipesRun) != 0 || dry.RecipesSkipped != 1 {
		t.Errorf("dry-run prediction = run %v skipped %d, want none/1 on a stopped instance", dry.RecipesRun, dry.RecipesSkipped)
	}
	if !hasWarning(dry, `is not running; skipping 1 recipe(s)`) {
		t.Errorf("dry-run did not warn about skipped recipes: %v", dry.Warnings)
	}
	if dry.Results[0].Changed {
		t.Errorf("dry-run claimed a change for a skipped recipe")
	}

	real := runApply(t, driver, p, apply.ApplyOpts{})
	if len(real.RecipesRun) != 0 || real.RecipesSkipped != 1 {
		t.Errorf("real apply = run %v skipped %d, want none/1", real.RecipesRun, real.RecipesSkipped)
	}
	if !hasWarning(real, `is not running; skipping 1 recipe(s)`) {
		t.Errorf("real apply did not warn: %v", real.Warnings)
	}
}

// TestRecipeApply_StoppedRecreateClearsSkippedDigests covers the P1-2 rationale
// applied to a recreate whose recipe phase is skipped because the plan stops the
// guest: the rebuilt root filesystem must not keep the old matching digests, or
// the next plan would claim convergence and never run the recipes.
func TestRecipeApply_StoppedRecreateClearsSkippedDigests(t *testing.T) {
	dir := t.TempDir()
	a := writeApplyScript(t, dir, "a.sh", "echo a\n")
	driver := fake.New()
	newRunningRecipeBox(t, driver, "box")
	rec := captureRecipeExecs(driver)
	key := recipe.PathQualifiedHashKey(a, "")
	groups := []config.RecipeGroup{{RunAs: "root", Scripts: []string{a}}}

	runApply(t, driver, computeApplyPlan(t, driver, "box", dir, "ubuntu:24.04", groups), apply.ApplyOpts{})
	rec.take()
	if instanceConfig(t, driver, "box")[key] == "" {
		t.Fatalf("setup: recipe digest not stored")
	}

	// Image change plus state: stopped plans a recreate that must not start.
	conf := &config.Config{Image: "ubuntu:22.04", State: "stopped", ConfigBaseDir: dir, Recipes: groups}
	p := computePlanForConf(t, driver, "box", conf)
	if p.Steps[0].Action != "recreate" || p.Steps[0].PowerTransition != "stop" {
		t.Fatalf("step = action %q transition %q, want recreate/stop", p.Steps[0].Action, p.Steps[0].PowerTransition)
	}
	rep := runApply(t, driver, p, apply.ApplyOpts{})
	if got := rec.take(); len(got) != 0 {
		t.Fatalf("stopped recreate executed recipes: %v", got)
	}
	if !hasWarning(rep, "after the planned stop; skipping 1 recipe(s)") {
		t.Errorf("stopped recreate did not warn: %v", rep.Warnings)
	}
	if got := instanceConfig(t, driver, "box")[key]; got != "" {
		t.Errorf("stopped recreate kept the old recipe digest %q; the next plan would report convergence", got)
	}

	// Retry once running: the recipe must run on the rebuilt rootfs.
	driver.Instances["box"].Status = "Running"
	driver.Instances["box"].StatusCode = 103
	conf.State = "running"
	p2 := computePlanForConf(t, driver, "box", conf)
	if len(p2.Steps[0].Recipes) != 1 || p2.Steps[0].Recipes[0].Action != plan.RecipeActionRun {
		t.Fatalf("retry plan recipes = %+v, want run_recipe", p2.Steps[0].Recipes)
	}
	runApply(t, driver, p2, apply.ApplyOpts{})
	if got := rec.take(); len(got) != 1 {
		t.Fatalf("retry executed %v, want the recipe on the rebuilt rootfs", got)
	}
	if instanceConfig(t, driver, "box")[key] == "" {
		t.Errorf("retried recipe digest not stored")
	}
}

// TestRecipeApply_DryRunStopStepReportsSkipped covers the dry-run half of P2-4:
// a stop step that predicts recipe runs is reported as skipped with the
// planned-stop reason, matching the real apply.
func TestRecipeApply_DryRunStopStepReportsSkipped(t *testing.T) {
	dir := t.TempDir()
	a := writeApplyScript(t, dir, "a.sh", "echo a\n")
	driver := fake.New()
	newRunningRecipeBox(t, driver, "box")
	rec := captureRecipeExecs(driver)

	p := &plan.Plan{Steps: []plan.Step{{
		Container: "box", Action: "stop", Changed: true, ConfigBaseDir: dir,
		Recipes: []plan.RecipeStep{{
			Path: a, RunAs: "root", Action: plan.RecipeActionRun, Reason: plan.RecipeReasonChanged, Changed: true,
		}},
	}}}
	dry := runApply(t, driver, p, apply.ApplyOpts{DryRun: true})
	if got := rec.take(); len(got) != 0 {
		t.Fatalf("dry run executed recipes: %v", got)
	}
	if len(dry.RecipesRun) != 0 || dry.RecipesSkipped != 1 {
		t.Errorf("dry-run prediction = run %v skipped %d, want none/1", dry.RecipesRun, dry.RecipesSkipped)
	}
	if !hasWarning(dry, "after the planned stop; skipping 1 recipe(s)") {
		t.Errorf("dry-run did not report the planned-stop skip: %v", dry.Warnings)
	}

	real := runApply(t, driver, p, apply.ApplyOpts{})
	if strings.Join(dry.RecipesRun, ",") != strings.Join(real.RecipesRun, ",") || dry.RecipesSkipped != real.RecipesSkipped {
		t.Errorf("dry/real mismatch: dry run %v skipped %d, real run %v skipped %d",
			dry.RecipesRun, dry.RecipesSkipped, real.RecipesRun, real.RecipesSkipped)
	}
	if real.RecipesSkipped != 1 {
		t.Errorf("real apply stop step RecipesSkipped = %d, want 1", real.RecipesSkipped)
	}
}

// TestRecipeApply_OrdinaryRunFailureRetries covers the "ordinary runs" half of
// P1-2: a changed recipe that fails loses its stored digest, so the next apply
// retries it without --force (and the converged survivor stays noop).
func TestRecipeApply_OrdinaryRunFailureRetries(t *testing.T) {
	dir := t.TempDir()
	a := writeApplyScript(t, dir, "a.sh", "echo a\n")
	b := writeApplyScript(t, dir, "b.sh", "echo b\n")
	driver := fake.New()
	newRunningRecipeBox(t, driver, "box")
	rec := &failingRecipeExecRecorder{}
	rec.install(driver)
	groups := []config.RecipeGroup{{RunAs: "root", Scripts: []string{a, b}}}
	keyA := recipe.PathQualifiedHashKey(a, "")
	keyB := recipe.PathQualifiedHashKey(b, "")

	runApply(t, driver, computeApplyPlan(t, driver, "box", dir, "ubuntu:24.04", groups), apply.ApplyOpts{})
	rec.take()
	hashA := instanceConfig(t, driver, "box")[keyA]

	// Change b and make it fail.
	if err := os.WriteFile(filepath.Join(dir, b), []byte("echo b changed\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	rec.setFail("echo b changed")
	p := computeApplyPlan(t, driver, "box", dir, "ubuntu:24.04", groups)
	rep, err := apply.NewExecutor(driver).Apply(t.Context(), p, apply.ApplyOpts{})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if rep.ExitCode != 6 {
		t.Fatalf("failed ordinary run exit = %d, want 6", rep.ExitCode)
	}
	if got := rec.take(); len(got) != 1 {
		t.Fatalf("only the changed recipe should have been attempted, got %v", got)
	}
	if _, ok := instanceConfig(t, driver, "box")[keyB]; ok {
		t.Fatalf("failed recipe kept a stored digest")
	}

	rec.setFail("")
	p2 := computeApplyPlan(t, driver, "box", dir, "ubuntu:24.04", groups)
	for _, r := range p2.Steps[0].Recipes {
		switch r.Path {
		case a:
			if r.Action != plan.RecipeActionNoop {
				t.Errorf("survivor action = %q, want noop", r.Action)
			}
		case b:
			if r.Action != plan.RecipeActionRun {
				t.Errorf("retried recipe action = %q, want run_recipe", r.Action)
			}
		}
	}
	runApply(t, driver, p2, apply.ApplyOpts{})
	if got := rec.take(); len(got) != 1 || !strings.Contains(got[0], "echo b changed") {
		t.Fatalf("retry executed %v, want only the failed recipe", got)
	}
	if instanceConfig(t, driver, "box")[keyA] != hashA {
		t.Errorf("survivor digest changed on retry")
	}
	if instanceConfig(t, driver, "box")[keyB] == "" {
		t.Errorf("retried recipe digest was not recorded")
	}
}

// ctxCheckingDriver fails state operations once the caller's context is done,
// like a real provider would. It proves error-path state reconciliation is not
// lost to a cancelled apply context.
type ctxCheckingDriver struct {
	*fake.FakeDriver
}

func (d *ctxCheckingDriver) GetInstance(ctx context.Context, name string) (*provider.Instance, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	return d.FakeDriver.GetInstance(ctx, name)
}

func (d *ctxCheckingDriver) UpdateInstance(ctx context.Context, name string, req provider.InstanceUpdateRequest, etag string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return d.FakeDriver.UpdateInstance(ctx, name, req, etag)
}

// TestRecipeApply_InterruptedRecipeClearsDigest covers P1-2 on the interrupt
// path: a recipe that started but was interrupted must lose its stored digest
// (the state write runs on a detached context so the cancelled apply context
// does not swallow it) and the next plan must retry it.
func TestRecipeApply_InterruptedRecipeClearsDigest(t *testing.T) {
	dir := t.TempDir()
	a := writeApplyScript(t, dir, "a.sh", "echo a\n")
	driver := fake.New()
	newRunningRecipeBox(t, driver, "box")
	key := recipe.PathQualifiedHashKey(a, "")
	groups := []config.RecipeGroup{{RunAs: "root", Scripts: []string{a}}}

	runApply(t, driver, computeApplyPlan(t, driver, "box", dir, "ubuntu:24.04", groups), apply.ApplyOpts{})
	if instanceConfig(t, driver, "box")[key] == "" {
		t.Fatalf("setup: recipe digest not stored")
	}
	if err := os.WriteFile(filepath.Join(dir, a), []byte("echo a v2\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	driver.ExecInstanceFunc = func(name string, cmd []string, uid uint32, env map[string]string) (provider.ExecResult, error) {
		if _, ok := fakeRecipeScriptBody(driver, name, cmd); ok {
			cancel() // simulate the user interrupt while the recipe runs
			return provider.ExecResult{ExitCode: 1}, context.Canceled
		}
		return provider.ExecResult{ExitCode: 0}, nil
	}

	p := computeApplyPlan(t, driver, "box", dir, "ubuntu:24.04", groups)
	rep, err := apply.NewExecutor(&ctxCheckingDriver{FakeDriver: driver}).Apply(ctx, p, apply.ApplyOpts{})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if rep.ExitCode != 1 {
		t.Fatalf("interrupted apply exit = %d, want 1", rep.ExitCode)
	}
	if got := instanceConfig(t, driver, "box")[key]; got != "" {
		t.Fatalf("interrupted recipe kept its digest %q; next apply would report convergence", got)
	}

	// The next plan (with a fresh context) must retry the recipe.
	p2 := computeApplyPlan(t, driver, "box", dir, "ubuntu:24.04", groups)
	if len(p2.Steps[0].Recipes) != 1 || p2.Steps[0].Recipes[0].Action != plan.RecipeActionRun {
		t.Fatalf("retry plan recipes = %+v, want run_recipe", p2.Steps[0].Recipes)
	}
}

// TestRecipeApply_DryRunRecreateNoStartRunningPredictsRun covers round-2 N1:
// an in-place recreate keeps a running guest running (apply never starts it),
// so even with --no-start the real recipe phase executes and dry-run must
// predict the same run.
func TestRecipeApply_DryRunRecreateNoStartRunningPredictsRun(t *testing.T) {
	dir := t.TempDir()
	a := writeApplyScript(t, dir, "a.sh", "echo a\n")
	driver := fake.New()
	newRunningRecipeBox(t, driver, "box")
	rec := captureRecipeExecs(driver)
	groups := []config.RecipeGroup{{RunAs: "root", Scripts: []string{a}}}

	runApply(t, driver, computeApplyPlan(t, driver, "box", dir, "ubuntu:24.04", groups), apply.ApplyOpts{})
	rec.take()

	p := computeApplyPlan(t, driver, "box", dir, "ubuntu:22.04", groups)
	if p.Steps[0].Action != "recreate" {
		t.Fatalf("step action = %q, want recreate", p.Steps[0].Action)
	}
	if p.Steps[0].RebuildFallback {
		t.Fatalf("fixture must use the in-place rebuild path, got RebuildFallback")
	}

	dry := runApply(t, driver, p, apply.ApplyOpts{DryRun: true, NoStart: true})
	if got := rec.take(); len(got) != 0 {
		t.Fatalf("dry run executed recipes: %v", got)
	}
	if len(dry.RecipesRun) != 0 || dry.RecipesSkipped != 1 {
		t.Fatalf("dry-run recreate --no-start prediction = run %v skipped %d, want none/1", dry.RecipesRun, dry.RecipesSkipped)
	}

	// An in-place rebuild requires a stopped guest and --no-start suppresses the
	// restart, so the recipe phase must skip (and say so) on both dry and real
	// runs.
	real := runApply(t, driver, p, apply.ApplyOpts{NoStart: true})
	if got := rec.take(); len(got) != 0 {
		t.Fatalf("real recreate --no-start executed %v, want no recipe (guest is stopped)", got)
	}
	if strings.Join(dry.RecipesRun, ",") != strings.Join(real.RecipesRun, ",") || dry.RecipesSkipped != real.RecipesSkipped {
		t.Errorf("dry/real mismatch: dry run %v skipped %d, real run %v skipped %d",
			dry.RecipesRun, dry.RecipesSkipped, real.RecipesRun, real.RecipesSkipped)
	}
	if !hasWarning(real, "is not running; skipping 1 recipe(s)") {
		t.Errorf("real recreate --no-start did not warn about the skipped recipe: %v", real.Warnings)
	}
}

// TestRecipeApply_DryRunRecreateStoppedTargetPredictsStart covers the other
// half of round-2 N1: an in-place recreate of a stopped guest whose manifest
// wants it running executes the start transition, so the real recipe phase runs
// and dry-run must predict the same run.
func TestRecipeApply_DryRunRecreateStoppedTargetPredictsSkip(t *testing.T) {
	dir := t.TempDir()
	a := writeApplyScript(t, dir, "a.sh", "echo a\n")
	driver := fake.New()
	newRunningRecipeBox(t, driver, "box")
	rec := captureRecipeExecs(driver)
	groups := []config.RecipeGroup{{RunAs: "root", Scripts: []string{a}}}
	key := recipe.PathQualifiedHashKey(a, "")

	runApply(t, driver, computeApplyPlan(t, driver, "box", dir, "ubuntu:24.04", groups), apply.ApplyOpts{})
	rec.take()
	driver.Instances["box"].Status = "Stopped"
	driver.Instances["box"].StatusCode = 102

	p := computeApplyPlan(t, driver, "box", dir, "ubuntu:22.04", groups)
	if p.Steps[0].Action != "recreate" {
		t.Fatalf("step action = %q, want recreate", p.Steps[0].Action)
	}

	dry := runApply(t, driver, p, apply.ApplyOpts{DryRun: true})
	if got := rec.take(); len(got) != 0 {
		t.Fatalf("dry run executed recipes: %v", got)
	}
	if len(dry.RecipesRun) != 1 || dry.RecipesSkipped != 0 {
		t.Fatalf("dry-run recreate on a stopped target = run %v skipped %d, want [a]/0", dry.RecipesRun, dry.RecipesSkipped)
	}

	// The manifest wants the instance running, so the recreate's start
	// transition boots the guest and the recipe phase runs the recipe.
	real := runApply(t, driver, p, apply.ApplyOpts{})
	if got := rec.take(); len(got) != 1 {
		t.Fatalf("real recreate on a stopped target executed %v, want the recipe (start transition)", got)
	}
	if hasWarning(real, `is not running; skipping 1 recipe(s)`) {
		t.Errorf("real apply warned about a skipped recipe although the guest starts: %v", real.Warnings)
	}
	if strings.Join(dry.RecipesRun, ",") != strings.Join(real.RecipesRun, ",") || dry.RecipesSkipped != real.RecipesSkipped {
		t.Errorf("dry/real mismatch: dry run %v skipped %d, real run %v skipped %d",
			dry.RecipesRun, dry.RecipesSkipped, real.RecipesRun, real.RecipesSkipped)
	}
	// The recreate replaced the root filesystem; the recipe ran and stored its
	// digest again.
	if instanceConfig(t, driver, "box")[key] == "" {
		t.Errorf("recreate did not record the re-run recipe digest")
	}
}

// TestMountSourceHint_OnCreateFailure covers issue #53's error-context contract:
// when a mutation carrying host mounts fails, the provider error is annotated
// with the member-relative contract and the source paths.
func TestMountSourceHint_OnCreateFailure(t *testing.T) {
	ctx := t.Context()
	driver := fake.New()
	driver.CreateInstanceFunc = func(req provider.InstanceCreateRequest) error {
		return errors.New("Failed to start device mount0: source path unavailable")
	}
	exec := apply.NewExecutor(driver)
	p := &plan.Plan{Steps: []plan.Step{{
		Container: "box",
		Action:    "create",
		Changed:   true,
		InstancesPost: &provider.InstanceCreateRequest{
			Name: "box",
			Devices: map[string]map[string]string{
				"mount0": {"type": "disk", "source": "/srv/workspace", "path": "/work"},
			},
		},
	}}}
	rep, err := exec.Apply(ctx, p, apply.ApplyOpts{})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if rep.ExitCode == 0 || len(rep.Errors) == 0 {
		t.Fatalf("expected a failure, got %+v", rep)
	}
	msg := rep.Errors[0].Message
	if !strings.Contains(msg, "/srv/workspace") || !strings.Contains(msg, "member that runs the instance") {
		t.Errorf("create failure lacks the mount context hint: %s", msg)
	}
}
