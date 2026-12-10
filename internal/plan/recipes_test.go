package plan_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/plan"
	"github.com/aiyor/lxm/internal/recipe"
)

// Recipe drift must be visible to plan/diff (issue #48 R1). These tests drive
// the reconciler with a synthetic live instance whose config carries the state
// keys a previous apply would have written.

func writeRecipeScript(t *testing.T, dir, rel, content string) string {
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

// recipeDigest computes the digest plan produces for a declared plain script.
func recipeDigest(t *testing.T, dir, rel, effectiveRunAs string) string {
	t.Helper()
	meta, err := recipe.LoadRecipe(rel, dir)
	if err != nil {
		t.Fatalf("LoadRecipe(%s): %v", rel, err)
	}
	hash, err := recipe.ComputeRecipeHashV2(meta, dir, recipe.EffectiveRunAs(meta, effectiveRunAs))
	if err != nil {
		t.Fatalf("ComputeRecipeHashV2(%s): %v", rel, err)
	}
	return hash
}

func recipeKey(rel string) string { return recipe.PathQualifiedHashKey(rel, "") }

// liveForRecipe builds a live snapshot that is otherwise in sync with a
// `name: box1, image: ubuntu:24.04` manifest.
func liveForRecipe(name string, cfg map[string]string) map[string]*plan.InstanceSnapshot {
	live := map[string]string{
		"image.os":      "ubuntu",
		"image.release": "24.04",
	}
	for k, v := range cfg {
		live[k] = v
	}
	return map[string]*plan.InstanceSnapshot{
		name: {Name: name, Type: "container", Status: "Running", StatusCode: 103, Config: live},
	}
}

func recipeManifest(dir string, groups ...config.RecipeGroup) *config.Config {
	return &config.Config{
		Name:          "box1",
		Image:         "ubuntu:24.04",
		ConfigBaseDir: dir,
		Recipes:       groups,
	}
}

func computeRecipePlan(t *testing.T, conf *config.Config, live map[string]*plan.InstanceSnapshot) *plan.Plan {
	t.Helper()
	p, err := plan.NewReconciler().Compute(conf, live, nil, nil, config.BuiltinImageRemotes(), false)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if len(p.Steps) != 1 {
		t.Fatalf("expected 1 step, got %d", len(p.Steps))
	}
	return p
}

func TestRecipePlan_CreateRunsAll(t *testing.T) {
	dir := t.TempDir()
	a := writeRecipeScript(t, dir, "recipes/a.sh", "echo a\n")
	b := writeRecipeScript(t, dir, "recipes/b.sh", "echo b\n")
	p := computeRecipePlan(t, recipeManifest(dir, config.RecipeGroup{RunAs: "root", Scripts: []string{a, b}}), nil)

	step := p.Steps[0]
	if step.Action != "create" {
		t.Fatalf("step action = %q, want create", step.Action)
	}
	if len(step.Recipes) != 2 {
		t.Fatalf("expected 2 recipe steps, got %d", len(step.Recipes))
	}
	for i, r := range step.Recipes {
		if r.Action != plan.RecipeActionRun || r.Reason != plan.RecipeReasonCreate || !r.Changed {
			t.Errorf("recipe %d = action %q reason %q changed %v, want run_recipe/create", i, r.Action, r.Reason, r.Changed)
		}
		if !strings.HasPrefix(r.Hash, recipe.DigestV2Prefix) {
			t.Errorf("recipe %d hash = %q, want a %s digest", i, r.Hash, recipe.DigestV2Prefix)
		}
		if r.StoredHash != "" {
			t.Errorf("create step must not report a stored hash, got %q", r.StoredHash)
		}
	}
	_, details := plan.Summarize(p)
	if details.RecipesToRun != 2 {
		t.Errorf("summary recipes_to_run = %d, want 2", details.RecipesToRun)
	}
}

func TestRecipePlan_UnchangedIsNoop(t *testing.T) {
	dir := t.TempDir()
	a := writeRecipeScript(t, dir, "recipes/a.sh", "echo a\n")
	hash := recipeDigest(t, dir, a, "root")
	key := recipeKey(a)
	live := liveForRecipe("box1", map[string]string{
		key:                  hash,
		recipe.OrderStateKey: key,
	})
	p := computeRecipePlan(t, recipeManifest(dir, config.RecipeGroup{RunAs: "root", Scripts: []string{a}}), live)

	step := p.Steps[0]
	if step.Action != "noop" || step.Changed {
		t.Errorf("recipe-only noop step = action %q changed %v, want noop/false", step.Action, step.Changed)
	}
	if len(step.Diff) != 0 {
		t.Errorf("recipe drift must not be reported in Step.Diff, got %+v", step.Diff)
	}
	r := step.Recipes[0]
	if r.Action != plan.RecipeActionNoop || r.Changed {
		t.Errorf("recipe = action %q changed %v, want noop_recipe/false", r.Action, r.Changed)
	}
	if r.Hash != hash || r.StoredHash != hash {
		t.Errorf("recipe hashes = %q/%q, want %q", r.Hash, r.StoredHash, hash)
	}
	_, details := plan.Summarize(p)
	if details.RecipesToRun != 0 {
		t.Errorf("summary recipes_to_run = %d, want 0", details.RecipesToRun)
	}
}

func TestRecipePlan_NewRecipe(t *testing.T) {
	dir := t.TempDir()
	a := writeRecipeScript(t, dir, "recipes/a.sh", "echo a\n")
	p := computeRecipePlan(t, recipeManifest(dir, config.RecipeGroup{RunAs: "root", Scripts: []string{a}}), liveForRecipe("box1", nil))

	step := p.Steps[0]
	if step.Action != "noop" {
		t.Errorf("instance action = %q, want noop (recipe drift must not change it)", step.Action)
	}
	r := step.Recipes[0]
	if r.Action != plan.RecipeActionRun || r.Reason != plan.RecipeReasonNew || !r.Changed {
		t.Errorf("recipe = action %q reason %q changed %v, want run_recipe/new", r.Action, r.Reason, r.Changed)
	}
	if r.StoredHash != "" || r.Hash == "" {
		t.Errorf("new recipe hashes = stored %q desired %q", r.StoredHash, r.Hash)
	}
}

func TestRecipePlan_ChangedContent(t *testing.T) {
	dir := t.TempDir()
	a := writeRecipeScript(t, dir, "recipes/a.sh", "echo old\n")
	oldHash := recipeDigest(t, dir, a, "root")
	key := recipeKey(a)
	live := liveForRecipe("box1", map[string]string{
		key:                  oldHash,
		recipe.OrderStateKey: key,
	})
	if err := os.WriteFile(filepath.Join(dir, a), []byte("echo new\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	p := computeRecipePlan(t, recipeManifest(dir, config.RecipeGroup{RunAs: "root", Scripts: []string{a}}), live)
	r := p.Steps[0].Recipes[0]
	if r.Action != plan.RecipeActionRun || r.Reason != plan.RecipeReasonChanged || !r.Changed {
		t.Errorf("recipe = action %q reason %q changed %v, want run_recipe/changed", r.Action, r.Reason, r.Changed)
	}
	if r.StoredHash != oldHash {
		t.Errorf("stored hash = %q, want %q", r.StoredHash, oldHash)
	}
	if r.Hash == oldHash {
		t.Errorf("desired hash did not change after the script edit")
	}
	if p.Steps[0].Action != "noop" {
		t.Errorf("instance action = %q, want noop", p.Steps[0].Action)
	}
}

func TestRecipePlan_GroupRunAsChangeInvalidates(t *testing.T) {
	dir := t.TempDir()
	a := writeRecipeScript(t, dir, "recipes/a.sh", "echo a\n")
	key := recipeKey(a)
	// A previous apply ran the script as root.
	rootHash := recipeDigest(t, dir, a, "root")
	live := liveForRecipe("box1", map[string]string{
		key:                  rootHash,
		recipe.OrderStateKey: key,
	})

	conf := recipeManifest(dir, config.RecipeGroup{RunAs: "ubuntu", Scripts: []string{a}})
	p := computeRecipePlan(t, conf, live)
	r := p.Steps[0].Recipes[0]
	if r.RunAs != "ubuntu" {
		t.Errorf("effective run_as = %q, want ubuntu", r.RunAs)
	}
	if r.Action != plan.RecipeActionRun || r.Reason != plan.RecipeReasonChanged {
		t.Errorf("group run_as change not detected: action %q reason %q", r.Action, r.Reason)
	}
	if r.Hash == rootHash {
		t.Errorf("digest must include the effective run-as")
	}
}

func TestRecipePlan_RecreateRunsAllDespiteStoredHashes(t *testing.T) {
	dir := t.TempDir()
	a := writeRecipeScript(t, dir, "recipes/a.sh", "echo a\n")
	b := writeRecipeScript(t, dir, "recipes/b.sh", "echo b\n")
	keyA, keyB := recipeKey(a), recipeKey(b)
	live := liveForRecipe("box1", map[string]string{
		keyA:                 recipeDigest(t, dir, a, "root"),
		keyB:                 recipeDigest(t, dir, b, "root"),
		recipe.OrderStateKey: keyA + "," + keyB,
		"image.release":      "22.04", // forces a recreate
	})
	p := computeRecipePlan(t, recipeManifest(dir, config.RecipeGroup{RunAs: "root", Scripts: []string{a, b}}), live)

	step := p.Steps[0]
	if step.Action != "recreate" {
		t.Fatalf("step action = %q, want recreate", step.Action)
	}
	for i, r := range step.Recipes {
		if r.Action != plan.RecipeActionRun || r.Reason != plan.RecipeReasonRecreate || !r.Changed {
			t.Errorf("recreate recipe %d = action %q reason %q, want run_recipe/recreate", i, r.Action, r.Reason)
		}
	}
}

func TestRecipePlan_Reorder(t *testing.T) {
	dir := t.TempDir()
	a := writeRecipeScript(t, dir, "recipes/a.sh", "echo a\n")
	b := writeRecipeScript(t, dir, "recipes/b.sh", "echo b\n")
	keyA, keyB := recipeKey(a), recipeKey(b)
	live := liveForRecipe("box1", map[string]string{
		keyA:                 recipeDigest(t, dir, a, "root"),
		keyB:                 recipeDigest(t, dir, b, "root"),
		recipe.OrderStateKey: keyB + "," + keyA, // previously declared B then A
	})
	p := computeRecipePlan(t, recipeManifest(dir, config.RecipeGroup{RunAs: "root", Scripts: []string{a, b}}), live)

	for i, r := range p.Steps[0].Recipes {
		if r.Action != plan.RecipeActionReorder || r.Reason != plan.RecipeReasonOrder || !r.Changed {
			t.Errorf("recipe %d = action %q reason %q, want reorder_recipes/order", i, r.Action, r.Reason)
		}
	}
	_, details := plan.Summarize(p)
	if details.RecipesToRun != 2 {
		t.Errorf("recipes_to_run = %d, want 2 (a reorder re-runs all)", details.RecipesToRun)
	}
}

func TestRecipePlan_OrderKeyMissingIsNoDrift(t *testing.T) {
	dir := t.TempDir()
	a := writeRecipeScript(t, dir, "recipes/a.sh", "echo a\n")
	key := recipeKey(a)
	live := liveForRecipe("box1", map[string]string{key: recipeDigest(t, dir, a, "root")})
	p := computeRecipePlan(t, recipeManifest(dir, config.RecipeGroup{RunAs: "root", Scripts: []string{a}}), live)
	if got := p.Steps[0].Recipes[0].Action; got != plan.RecipeActionNoop {
		t.Errorf("missing order key must not cause drift (legacy tolerance), got action %q", got)
	}
}

func TestRecipePlan_RemovedRecipe(t *testing.T) {
	dir := t.TempDir()
	a := writeRecipeScript(t, dir, "recipes/a.sh", "echo a\n")
	key := recipeKey(a)
	staleKey := "user.lxm.recipe.old_recipe_sh.hash"
	live := liveForRecipe("box1", map[string]string{
		key:                  recipeDigest(t, dir, a, "root"),
		staleKey:             "v2:deadbeef",
		recipe.OrderStateKey: key,
	})
	p := computeRecipePlan(t, recipeManifest(dir, config.RecipeGroup{RunAs: "root", Scripts: []string{a}}), live)

	var forget *plan.RecipeStep
	for i := range p.Steps[0].Recipes {
		if p.Steps[0].Recipes[i].Action == plan.RecipeActionForget {
			forget = &p.Steps[0].Recipes[i]
		}
	}
	if forget == nil {
		t.Fatalf("expected a forget_recipe entry, got %+v", p.Steps[0].Recipes)
	}
	if forget.Key != staleKey || forget.Reason != plan.RecipeReasonRemoved || !forget.Changed {
		t.Errorf("forget entry = %+v", *forget)
	}
	if forget.DisplayName() != "old_recipe_sh" {
		t.Errorf("forget display name = %q", forget.DisplayName())
	}
}

func TestRecipePlan_RerunAlways(t *testing.T) {
	dir := t.TempDir()
	a := writeRecipeScript(t, dir, "recipes/a.sh", "echo a\n")
	key := recipeKey(a)
	live := liveForRecipe("box1", map[string]string{
		key:                  recipeDigest(t, dir, a, "root"),
		recipe.OrderStateKey: key,
	})
	conf := recipeManifest(dir, config.RecipeGroup{RunAs: "root", Scripts: []string{a}, Rerun: config.RecipeRerunAlways})
	p := computeRecipePlan(t, conf, live)

	r := p.Steps[0].Recipes[0]
	if r.Action != plan.RecipeActionRun || r.Reason != plan.RecipeReasonRerunAlways || !r.Changed {
		t.Errorf("rerun: always recipe = action %q reason %q changed %v, want run_recipe/rerun_always", r.Action, r.Reason, r.Changed)
	}
	if !r.RerunAlways {
		t.Errorf("RerunAlways flag not propagated to the plan")
	}
}

func TestRecipePlan_MissingFileIsError(t *testing.T) {
	dir := t.TempDir()
	conf := recipeManifest(dir, config.RecipeGroup{RunAs: "root", Scripts: []string{"recipes/missing.sh"}})
	if _, err := plan.NewReconciler().Compute(conf, nil, nil, nil, config.BuiltinImageRemotes(), false); err == nil {
		t.Fatalf("expected plan to fail when a declared recipe file is missing (plan/apply divergence, B13)")
	} else if !strings.Contains(err.Error(), "missing.sh") {
		t.Errorf("error does not name the missing recipe: %v", err)
	}
}

func TestRecipePlan_MetadataMissingScriptIsError(t *testing.T) {
	dir := t.TempDir()
	meta := "schema: lxm/recipe/v1\nname: broken\nscripts:\n  - absent.sh\n"
	if err := os.WriteFile(filepath.Join(dir, "broken.yaml"), []byte(meta), 0o644); err != nil {
		t.Fatal(err)
	}
	conf := recipeManifest(dir, config.RecipeGroup{RunAs: "root", Scripts: []string{"broken.yaml"}})
	if _, err := plan.NewReconciler().Compute(conf, nil, nil, nil, config.BuiltinImageRemotes(), false); err == nil {
		t.Fatalf("expected plan to fail when recipe metadata references a missing script")
	}
}

func TestRecipePlan_HashKeyCollisionIsError(t *testing.T) {
	dir := t.TempDir()
	a := writeRecipeScript(t, dir, "recipes/a-b.sh", "echo a\n")
	b := writeRecipeScript(t, dir, "recipes/a_b.sh", "echo b\n")
	if recipeKey(a) != recipeKey(b) {
		t.Fatalf("fixture does not collide: %q vs %q", recipeKey(a), recipeKey(b))
	}
	conf := recipeManifest(dir, config.RecipeGroup{RunAs: "root", Scripts: []string{a, b}})
	_, err := plan.NewReconciler().Compute(conf, nil, nil, nil, config.BuiltinImageRemotes(), false)
	if err == nil {
		t.Fatalf("expected a plan-time CONFIG_ERROR for colliding recipe hash keys (B6)")
	}
	if !strings.Contains(err.Error(), "collision") {
		t.Errorf("collision error does not say collision: %v", err)
	}
}

func TestRecipePlan_LegacyDigestTolerated(t *testing.T) {
	dir := t.TempDir()
	a := writeRecipeScript(t, dir, "recipes/a.sh", "echo a\n")
	key := recipeKey(a)
	meta, err := recipe.LoadRecipe(a, dir)
	if err != nil {
		t.Fatalf("LoadRecipe: %v", err)
	}
	legacy, err := recipe.ComputeRecipeHash(meta, dir)
	if err != nil {
		t.Fatalf("ComputeRecipeHash: %v", err)
	}
	live := liveForRecipe("box1", map[string]string{key: legacy})
	p := computeRecipePlan(t, recipeManifest(dir, config.RecipeGroup{RunAs: "root", Scripts: []string{a}}), live)

	r := p.Steps[0].Recipes[0]
	if r.Action != plan.RecipeActionNoop {
		t.Errorf("matching legacy digest must be unchanged (no mass re-run on upgrade), got action %q", r.Action)
	}
	if r.StoredHash != legacy {
		t.Errorf("stored hash = %q, want the legacy digest %q", r.StoredHash, legacy)
	}
}

func TestRecipePlan_SummaryDetailsRecipesToRun(t *testing.T) {
	dir := t.TempDir()
	a := writeRecipeScript(t, dir, "recipes/a.sh", "echo a\n")
	b := writeRecipeScript(t, dir, "recipes/b.sh", "echo b\n")
	keyA := recipeKey(a)
	live := liveForRecipe("box1", map[string]string{
		keyA:                 recipeDigest(t, dir, a, "root"),
		recipe.OrderStateKey: keyA + "," + recipeKey(b),
	})
	p := computeRecipePlan(t, recipeManifest(dir, config.RecipeGroup{RunAs: "root", Scripts: []string{a, b}}), live)

	summary, details := plan.Summarize(p)
	if summary.Noop != 1 || summary.Create+summary.Update+summary.Recreate != 0 {
		t.Errorf("episode summary = %+v", summary)
	}
	if details.RecipesToRun != 1 {
		t.Errorf("recipes_to_run = %d, want 1", details.RecipesToRun)
	}
}

// TestRecipeOrderChanged pins the relative-order rule shared by plan and apply
// (issue #48 review P1-1): membership changes are not reorder drift.
func TestRecipeOrderChanged(t *testing.T) {
	cases := []struct {
		name     string
		stored   string
		declared string
		want     bool
	}{
		{name: "same", stored: "a,b", declared: "a,b", want: false},
		{name: "empty stored is unknown baseline", stored: "", declared: "a,b", want: false},
		{name: "empty declared", stored: "a,b", declared: "", want: false},
		{name: "add one", stored: "a", declared: "a,b", want: false},
		{name: "add one at front", stored: "a", declared: "b,a", want: false},
		{name: "add in the middle", stored: "a,c", declared: "a,b,c", want: false},
		{name: "remove one", stored: "a,b", declared: "a", want: false},
		{name: "remove one from the front", stored: "a,b", declared: "b", want: false},
		{name: "add and remove", stored: "a,b", declared: "a,c", want: false},
		{name: "true reorder", stored: "b,a", declared: "a,b", want: true},
		{name: "reorder plus membership", stored: "a,b", declared: "b,a,c", want: true},
		{name: "reorder of subset", stored: "a,b,c", declared: "c,a", want: true},
		{name: "subset keeps relative order", stored: "a,b,c", declared: "a,c,d", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := plan.RecipeOrderChanged(tc.stored, tc.declared); got != tc.want {
				t.Errorf("RecipeOrderChanged(%q, %q) = %v, want %v", tc.stored, tc.declared, got, tc.want)
			}
		})
	}
}

// TestRecipePlan_AddRecipeRunsOnlyNew is the P1-1 regression: adding one
// recipe to a converged instance must not re-run the survivors.
func TestRecipePlan_AddRecipeRunsOnlyNew(t *testing.T) {
	dir := t.TempDir()
	a := writeRecipeScript(t, dir, "recipes/a.sh", "echo a\n")
	b := writeRecipeScript(t, dir, "recipes/b.sh", "echo b\n")
	keyA, keyB := recipeKey(a), recipeKey(b)
	live := liveForRecipe("box1", map[string]string{
		keyA:                 recipeDigest(t, dir, a, "root"),
		recipe.OrderStateKey: keyA,
	})

	p := computeRecipePlan(t, recipeManifest(dir, config.RecipeGroup{RunAs: "root", Scripts: []string{a, b}}), live)
	step := p.Steps[0]
	if step.Action != "noop" {
		t.Errorf("instance action = %q, want noop", step.Action)
	}
	if len(step.Recipes) != 2 {
		t.Fatalf("step recipes = %+v", step.Recipes)
	}
	if r := step.Recipes[0]; r.Action != plan.RecipeActionNoop {
		t.Errorf("surviving recipe = %q/%q, want noop_recipe", r.Action, r.Reason)
	}
	if r := step.Recipes[1]; r.Action != plan.RecipeActionRun || r.Reason != plan.RecipeReasonNew {
		t.Errorf("added recipe = %q/%q, want run_recipe/new", r.Action, r.Reason)
	}
	_, details := plan.Summarize(p)
	if details.RecipesToRun != 1 {
		t.Errorf("recipes_to_run = %d, want 1 (only the new recipe)", details.RecipesToRun)
	}

	// The added recipe also changes the persisted order value; the desired
	// order key is the full declared list.
	if got := plan.RecipeOrderValue([]string{keyA, keyB}); got != keyA+","+keyB {
		t.Errorf("RecipeOrderValue = %q", got)
	}
}

// TestRecipePlan_RemoveRecipeDoesNotReorder is the removal half of P1-1: the
// survivor stays noop and only a forget_recipe entry appears.
func TestRecipePlan_RemoveRecipeDoesNotReorder(t *testing.T) {
	dir := t.TempDir()
	a := writeRecipeScript(t, dir, "recipes/a.sh", "echo a\n")
	b := writeRecipeScript(t, dir, "recipes/b.sh", "echo b\n")
	keyA, keyB := recipeKey(a), recipeKey(b)
	live := liveForRecipe("box1", map[string]string{
		keyA:                 recipeDigest(t, dir, a, "root"),
		keyB:                 recipeDigest(t, dir, b, "root"),
		recipe.OrderStateKey: keyA + "," + keyB,
	})

	p := computeRecipePlan(t, recipeManifest(dir, config.RecipeGroup{RunAs: "root", Scripts: []string{a}}), live)
	var forget, reorder, run int
	for _, r := range p.Steps[0].Recipes {
		switch r.Action {
		case plan.RecipeActionForget:
			forget++
		case plan.RecipeActionReorder:
			reorder++
		case plan.RecipeActionRun:
			run++
		}
	}
	if forget != 1 || reorder != 0 || run != 0 {
		t.Fatalf("removal plan = forget %d reorder %d run %d: %+v", forget, reorder, run, p.Steps[0].Recipes)
	}
	for _, r := range p.Steps[0].Recipes {
		if r.Action == plan.RecipeActionForget {
			if r.Key != keyB || r.Reason != plan.RecipeReasonRemoved {
				t.Errorf("forget entry = %+v, want the removed recipe %q", r, keyB)
			}
		}
	}
	_, details := plan.Summarize(p)
	if details.RecipesToRun != 0 {
		t.Errorf("recipes_to_run = %d, want 0 after a removal", details.RecipesToRun)
	}
}

// TestRecipePlan_AddRecipeWithLegacyDigestNoMassRerun extends P1-1 to the
// upgrade path: a legacy (pre-order-key) instance that gains a recipe must
// upgrade the old digest in place and run only the new recipe.
func TestRecipePlan_AddRecipeWithLegacyDigestNoMassRerun(t *testing.T) {
	dir := t.TempDir()
	a := writeRecipeScript(t, dir, "recipes/a.sh", "echo a\n")
	b := writeRecipeScript(t, dir, "recipes/b.sh", "echo b\n")
	keyA := recipeKey(a)
	meta, err := recipe.LoadRecipe(a, dir)
	if err != nil {
		t.Fatalf("LoadRecipe: %v", err)
	}
	legacy, err := recipe.ComputeRecipeHash(meta, dir)
	if err != nil {
		t.Fatalf("ComputeRecipeHash: %v", err)
	}
	// No order key: an instance provisioned before order tracking existed.
	live := liveForRecipe("box1", map[string]string{keyA: legacy})

	p := computeRecipePlan(t, recipeManifest(dir, config.RecipeGroup{RunAs: "root", Scripts: []string{a, b}}), live)
	step := p.Steps[0]
	if r := step.Recipes[0]; r.Action != plan.RecipeActionNoop {
		t.Errorf("legacy-digest survivor = %q/%q, want noop_recipe", r.Action, r.Reason)
	}
	if r := step.Recipes[1]; r.Action != plan.RecipeActionRun || r.Reason != plan.RecipeReasonNew {
		t.Errorf("added recipe = %q/%q, want run_recipe/new", r.Action, r.Reason)
	}
	for _, r := range step.Recipes {
		if r.Action == plan.RecipeActionReorder {
			t.Errorf("adding a recipe to a legacy instance planned a reorder")
		}
	}
	_, details := plan.Summarize(p)
	if details.RecipesToRun != 1 {
		t.Errorf("recipes_to_run = %d, want 1", details.RecipesToRun)
	}
}
