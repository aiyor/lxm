package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/output"
	"github.com/aiyor/lxm/internal/provider"
	"github.com/aiyor/lxm/internal/provider/fake"
)

// CLI-level recipe visibility tests for issue #48 R1/R2.

const recipeCLIManifest = `schema: lxm/config/v2
name: k8s-a
image: ubuntu:24.04
status: present
recipes:
  - scripts/install.sh
`

const recipeCLIManifestNoRecipes = `schema: lxm/config/v2
name: k8s-a
image: ubuntu:24.04
status: present
`

func writeRecipeCLIDir(t *testing.T, manifest string) (dir, scriptPath string) {
	t.Helper()
	dir = t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	scriptPath = filepath.Join(dir, "scripts", "install.sh")
	if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\necho installing\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir, scriptPath
}

func runCLI(t *testing.T, driver *fake.FakeDriver, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = run(args, &out, &errOut, driver)
	return code, out.String(), errOut.String()
}

func TestRun_RecipeDriftVisibleThroughPlanApplyDiff(t *testing.T) {
	driver := fake.New()
	dir, scriptPath := writeRecipeCLIDir(t, recipeCLIManifest)

	// 1. Plan on a not-yet-created fleet predicts the recipe run.
	code, out, stderrOut := runCLI(t, driver, "plan", dir)
	if code != 0 {
		t.Fatalf("plan returned %d: %s", code, stderrOut)
	}
	for _, want := range []string{"Recipes: 1 to run, 0 unchanged", "run_recipe install on k8s-a (create)"} {
		if !strings.Contains(out, want) {
			t.Errorf("plan output missing %q:\n%s", want, out)
		}
	}

	// 2. First apply really runs it and says so.
	code, out, stderrOut = runCLI(t, driver, "apply", dir)
	if code != 0 {
		t.Fatalf("apply returned %d: %s", code, stderrOut)
	}
	if !strings.Contains(out, "1 recipe(s) run") {
		t.Errorf("apply output does not report the recipe run:\n%s", out)
	}
	inst, _, _ := driver.GetInstance(t.Context(), "k8s-a")
	if inst == nil || inst.Config["user.lxm.recipe.scripts_install_sh.hash"] == "" {
		t.Fatalf("recipe digest was not stored on the instance")
	}

	// 3. A second apply is converged: no recipe execution, no recipe suffix.
	code, out, stderrOut = runCLI(t, driver, "apply", dir)
	if code != 0 {
		t.Fatalf("second apply returned %d: %s", code, stderrOut)
	}
	if strings.Contains(out, "recipe(s) run") {
		t.Errorf("converged apply claims a recipe ran:\n%s", out)
	}
	if !strings.Contains(out, "Applied 0 change(s)") {
		t.Errorf("converged apply line = %q", out)
	}

	// 4. Plan now reports the recipe as unchanged (still visible).
	code, out, _ = runCLI(t, driver, "plan", dir)
	if code != 0 {
		t.Fatalf("converged plan returned %d", code)
	}
	if !strings.Contains(out, "Recipes: 0 to run, 1 unchanged") {
		t.Errorf("converged plan recipe section:\n%s", out)
	}

	// 5. Editing the script is drift, visible in plan text and JSON.
	if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\necho changed\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	code, out, stderrOut = runCLI(t, driver, "plan", dir)
	if code != 0 {
		t.Fatalf("drift plan returned %d: %s", code, stderrOut)
	}
	for _, want := range []string{"Recipes: 1 to run, 0 unchanged", "run_recipe install on k8s-a (changed ", "→"} {
		if !strings.Contains(out, want) {
			t.Errorf("drift plan missing %q:\n%s", want, out)
		}
	}

	code, out, stderrOut = runCLI(t, driver, "plan", dir, "--format", "json")
	if code != 0 {
		t.Fatalf("drift plan json returned %d: %s", code, stderrOut)
	}
	var env struct {
		Plan struct {
			SummaryDetails *struct {
				RecipesToRun int `json:"recipes_to_run"`
			} `json:"summary_details"`
			Steps []struct {
				Container string `json:"container"`
				Action    string `json:"action"`
				Changed   bool   `json:"changed"`
				Recipes   []struct {
					Path       string `json:"path"`
					Action     string `json:"action"`
					Reason     string `json:"reason"`
					Hash       string `json:"hash"`
					StoredHash string `json:"stored_hash"`
					Changed    bool   `json:"changed"`
				} `json:"recipes"`
			} `json:"steps"`
		} `json:"plan"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("unmarshal plan json: %v\n%s", err, out)
	}
	if env.Plan.SummaryDetails == nil || env.Plan.SummaryDetails.RecipesToRun != 1 {
		t.Fatalf("plan.summary_details.recipes_to_run missing or wrong: %s", out)
	}
	if len(env.Plan.Steps) != 1 || len(env.Plan.Steps[0].Recipes) != 1 {
		t.Fatalf("plan JSON recipes = %+v", env.Plan.Steps)
	}
	step := env.Plan.Steps[0]
	if step.Action != "noop" || step.Changed {
		t.Errorf("recipe-only drift changed the instance action: %+v", step)
	}
	recipeStep := step.Recipes[0]
	if recipeStep.Action != "run_recipe" || recipeStep.Reason != "changed" || !recipeStep.Changed {
		t.Errorf("plan JSON recipe = %+v", recipeStep)
	}
	if recipeStep.Hash == "" || recipeStep.StoredHash == "" || recipeStep.Hash == recipeStep.StoredHash {
		t.Errorf("plan JSON recipe digests = %+v", recipeStep)
	}

	// 6. diff prints the same recipe section even though action is noop.
	code, out, stderrOut = runCLI(t, driver, "diff", filepath.Join(dir, "manifest.yaml"), "k8s-a")
	if code != 0 {
		t.Fatalf("diff returned %d: %s", code, stderrOut)
	}
	if !strings.Contains(out, "action: noop") || !strings.Contains(out, "Recipes: 1 to run, 0 unchanged") {
		t.Errorf("diff does not surface recipe drift:\n%s", out)
	}
	if !strings.Contains(out, "run_recipe install on k8s-a (changed ") {
		t.Errorf("diff recipe line missing:\n%s", out)
	}

	// 7. Applying the drift runs only the changed recipe.
	code, out, stderrOut = runCLI(t, driver, "apply", dir)
	if code != 0 {
		t.Fatalf("drift apply returned %d: %s", code, stderrOut)
	}
	if !strings.Contains(out, "1 recipe(s) run") {
		t.Errorf("drift apply did not report the recipe run:\n%s", out)
	}
}

func TestRun_PlanForcePreviewsRecipeRerun(t *testing.T) {
	driver := fake.New()
	dir, _ := writeRecipeCLIDir(t, recipeCLIManifest)

	if code, _, stderrOut := runCLI(t, driver, "apply", dir); code != 0 {
		t.Fatalf("apply returned %d: %s", code, stderrOut)
	}

	code, out, stderrOut := runCLI(t, driver, "plan", dir, "--force")
	if code != 0 {
		t.Fatalf("plan --force returned %d: %s", code, stderrOut)
	}
	if !strings.Contains(out, "Recipes: 1 to run, 0 unchanged") || !strings.Contains(out, "run_recipe install on k8s-a (force)") {
		t.Errorf("plan --force does not preview the re-run:\n%s", out)
	}

	code, out, stderrOut = runCLI(t, driver, "plan", dir, "--force", "--format", "json")
	if code != 0 {
		t.Fatalf("plan --force json returned %d: %s", code, stderrOut)
	}
	var env struct {
		Plan struct {
			Steps []struct {
				Recipes []struct {
					Action string `json:"action"`
					Reason string `json:"reason"`
				} `json:"recipes"`
			} `json:"steps"`
		} `json:"plan"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(env.Plan.Steps) != 1 || len(env.Plan.Steps[0].Recipes) != 1 ||
		env.Plan.Steps[0].Recipes[0].Action != "run_recipe" || env.Plan.Steps[0].Recipes[0].Reason != "force" {
		t.Errorf("plan --force JSON recipes = %+v", env.Plan.Steps)
	}

	// The converged plan without --force still reports the recipe unchanged.
	code, out, _ = runCLI(t, driver, "plan", dir)
	if code != 0 {
		t.Fatalf("plan returned %d", code)
	}
	if !strings.Contains(out, "Recipes: 0 to run, 1 unchanged") {
		t.Errorf("non-force plan recipe section:\n%s", out)
	}
}

func TestRun_ApplyJSONCarriesRecipeCounts(t *testing.T) {
	driver := fake.New()
	dir, _ := writeRecipeCLIDir(t, recipeCLIManifest)

	code, out, stderrOut := runCLI(t, driver, "apply", dir, "--format", "json")
	if code != 0 {
		t.Fatalf("apply json returned %d: %s", code, stderrOut)
	}
	var env output.Envelope
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("unmarshal apply envelope: %v", err)
	}
	if len(env.Results) != 1 {
		t.Fatalf("expected 1 result, got %+v", env.Results)
	}
	if len(env.Results[0].RecipesRun) != 1 || env.Results[0].RecipesRun[0] != "install" {
		t.Errorf("result recipes_run = %v, want [install]", env.Results[0].RecipesRun)
	}
	if !env.Results[0].Changed {
		t.Errorf("a result that ran a recipe must be changed=true")
	}

	// Second apply: no recipe runs, the skipped count is reported. Reset the
	// envelope: encoding/json reuses struct storage and absent fields would
	// otherwise retain the previous decode's values.
	env = output.Envelope{}
	code, out, stderrOut = runCLI(t, driver, "apply", dir, "--format", "json")
	if code != 0 {
		t.Fatalf("second apply json returned %d: %s", code, stderrOut)
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("unmarshal second apply envelope: %v", err)
	}
	if len(env.Results) != 1 {
		t.Fatalf("expected 1 result, got %+v", env.Results)
	}
	if len(env.Results[0].RecipesRun) != 0 || env.Results[0].RecipesSkipped != 1 {
		t.Errorf("second apply recipes = run %v skipped %d", env.Results[0].RecipesRun, env.Results[0].RecipesSkipped)
	}
	if env.Results[0].Changed {
		t.Errorf("converged apply result claims changed=true")
	}
}

func TestRun_PlanRecipeRemovalShowsForget(t *testing.T) {
	driver := fake.New()
	dir, _ := writeRecipeCLIDir(t, recipeCLIManifest)
	if code, _, stderrOut := runCLI(t, driver, "apply", dir); code != 0 {
		t.Fatalf("apply returned %d: %s", code, stderrOut)
	}

	// Remove the recipe from the manifest: plan must report the stale state and
	// apply must delete it without executing anything.
	if err := os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte(recipeCLIManifestNoRecipes), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, stderrOut := runCLI(t, driver, "plan", dir)
	if code != 0 {
		t.Fatalf("plan after removal returned %d: %s", code, stderrOut)
	}
	if !strings.Contains(out, "Recipes: 0 to run, 0 unchanged, 1 to forget") {
		t.Errorf("plan does not report the forget action:\n%s", out)
	}
	if !strings.Contains(out, "forget_recipe scripts_install_sh on k8s-a (removed)") {
		t.Errorf("plan forget line missing:\n%s", out)
	}

	code, _, stderrOut = runCLI(t, driver, "apply", dir)
	if code != 0 {
		t.Fatalf("apply after removal returned %d: %s", code, stderrOut)
	}
	inst, _, _ := driver.GetInstance(t.Context(), "k8s-a")
	if _, ok := inst.Config["user.lxm.recipe.scripts_install_sh.hash"]; ok {
		t.Errorf("stale recipe hash key was not deleted: %v", inst.Config)
	}
}

func TestRun_PlanMissingRecipeFileIsConfigError(t *testing.T) {
	driver := fake.New()
	dir, scriptPath := writeRecipeCLIDir(t, recipeCLIManifest)
	if err := os.Remove(scriptPath); err != nil {
		t.Fatal(err)
	}
	code, _, stderrOut := runCLI(t, driver, "plan", dir)
	if code != 3 {
		t.Fatalf("plan with a missing recipe returned %d, want 3 (CONFIG_ERROR): %s", code, stderrOut)
	}
	if !strings.Contains(stderrOut, "install.sh") {
		t.Errorf("CONFIG_ERROR does not name the missing recipe: %s", stderrOut)
	}
}

func TestRun_PlanRecipeCollisionIsConfigError(t *testing.T) {
	driver := fake.New()
	dir := t.TempDir()
	for _, name := range []string{"a-b.sh", "a_b.sh"} {
		if err := os.MkdirAll(filepath.Join(dir, "scripts"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "scripts", name), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	manifest := `schema: lxm/config/v2
name: collide
image: ubuntu:24.04
status: present
recipes:
  - scripts/a-b.sh
  - scripts/a_b.sh
`
	if err := os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	code, _, stderrOut := runCLI(t, driver, "plan", dir)
	if code != 3 {
		t.Fatalf("plan with colliding recipe keys returned %d, want 3: %s", code, stderrOut)
	}
	if !strings.Contains(stderrOut, "collision") {
		t.Errorf("CONFIG_ERROR does not describe the collision: %s", stderrOut)
	}
}

func TestRun_ApplyDryRunPredictsRecipeRun(t *testing.T) {
	driver := fake.New()
	dir, scriptPath := writeRecipeCLIDir(t, recipeCLIManifest)
	if code, _, stderrOut := runCLI(t, driver, "apply", dir); code != 0 {
		t.Fatalf("apply returned %d: %s", code, stderrOut)
	}
	if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\necho changed\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	code, out, stderrOut := runCLI(t, driver, "apply", dir, "--dry-run")
	if code != 0 {
		t.Fatalf("dry-run returned %d: %s", code, stderrOut)
	}
	if !strings.Contains(out, "Dry-run:") || !strings.Contains(out, "1 recipe(s) would run") {
		t.Errorf("dry-run output does not predict the recipe run:\n%s", out)
	}
	if strings.Contains(out, "Applied") {
		t.Errorf("dry-run output claims to have applied changes:\n%s", out)
	}
}

func TestRun_RerunAlwaysExecutesEveryApply(t *testing.T) {
	driver := fake.New()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "scripts", "bootstrap.sh"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `schema: lxm/config/v2
name: imperative
image: ubuntu:24.04
status: present
recipes:
  - rerun: always
    scripts:
      - scripts/bootstrap.sh
`
	if err := os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}

	for i := 1; i <= 2; i++ {
		code, out, stderrOut := runCLI(t, driver, "apply", dir)
		if code != 0 {
			t.Fatalf("apply %d returned %d: %s", i, code, stderrOut)
		}
		if !strings.Contains(out, "1 recipe(s) run") {
			t.Errorf("apply %d did not run the imperative recipe:\n%s", i, out)
		}
	}
	code, out, _ := runCLI(t, driver, "plan", dir)
	if code != 0 {
		t.Fatalf("plan returned %d", code)
	}
	if !strings.Contains(out, "Recipes: 1 to run, 0 unchanged") || !strings.Contains(out, "(rerun: always)") {
		t.Errorf("plan does not show the permanent rerun:\n%s", out)
	}
}

func TestRun_WaitExecFailClosed(t *testing.T) {
	driver := fake.New()
	driver.ExecInstanceFunc = func(name string, cmd []string, uid uint32, env map[string]string) (provider.ExecResult, error) {
		if cmd[0] == "cloud-init" {
			return provider.ExecResult{ExitCode: 0}, nil
		}
		// The exec readiness probe never becomes ready.
		return provider.ExecResult{ExitCode: 1}, nil
	}
	dir := t.TempDir()
	manifest := `schema: lxm/config/v2
name: wait-exec
image: ubuntu:24.04
status: present
wait:
  cloud_init: 1s
  exec: 30ms
  poll: 5ms
  required: true
`
	if err := os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	code, _, stderrOut := runCLI(t, driver, "apply", dir)
	if code != 7 {
		t.Fatalf("apply with a failing required wait.exec returned %d, want 7: %s", code, stderrOut)
	}
	if !strings.Contains(stderrOut, "exec readiness probe timed out") {
		t.Errorf("wait.exec failure is not reported: %s", stderrOut)
	}
}

// recipeCLIManifestScripts builds a manifest declaring the given scripts.
func recipeCLIManifestScripts(scripts ...string) string {
	var b strings.Builder
	b.WriteString("schema: lxm/config/v2\nname: k8s-a\nimage: ubuntu:24.04\nstatus: present\nrecipes:\n")
	for _, s := range scripts {
		b.WriteString("  - " + s + "\n")
	}
	return b.String()
}

// TestRun_PlanAddRecipeShowsNewLine covers review P2-6/P1-1 at the text level:
// adding a recipe to a converged instance yields a run_recipe (new) line for
// the addition and no reorder_recipes lines for the survivors.
func TestRun_PlanAddRecipeShowsNewLine(t *testing.T) {
	driver := fake.New()
	dir, scriptsDir := func() (string, string) {
		d := t.TempDir()
		sd := filepath.Join(d, "scripts")
		if err := os.MkdirAll(sd, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sd, "a.sh"), []byte("#!/bin/sh\necho a\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "manifest.yaml"), []byte(recipeCLIManifestScripts("scripts/a.sh")), 0o644); err != nil {
			t.Fatal(err)
		}
		return d, sd
	}()
	if err := os.WriteFile(filepath.Join(scriptsDir, "b.sh"), []byte("#!/bin/sh\necho b\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if code, _, stderrOut := runCLI(t, driver, "apply", dir); code != 0 {
		t.Fatalf("apply returned %d: %s", code, stderrOut)
	}

	if err := os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte(recipeCLIManifestScripts("scripts/a.sh", "scripts/b.sh")), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, stderrOut := runCLI(t, driver, "plan", dir)
	if code != 0 {
		t.Fatalf("plan returned %d: %s", code, stderrOut)
	}
	if !strings.Contains(out, "Recipes: 1 to run, 1 unchanged") {
		t.Errorf("plan implies survivors re-run after an addition:\n%s", out)
	}
	if !strings.Contains(out, "run_recipe b on k8s-a (new)") {
		t.Errorf("missing the added recipe's new line:\n%s", out)
	}
	if strings.Contains(out, "reorder_recipes") {
		t.Errorf("adding a recipe still plans a reorder:\n%s", out)
	}
}

// TestRun_PlanReorderLinesCarryRecipeIdentity covers review P2-6: reorder lines
// must identify which recipe they refer to.
func TestRun_PlanReorderLinesCarryRecipeIdentity(t *testing.T) {
	driver := fake.New()
	dir := t.TempDir()
	sd := filepath.Join(dir, "scripts")
	if err := os.MkdirAll(sd, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a.sh", "b.sh"} {
		if err := os.WriteFile(filepath.Join(sd, name), []byte("#!/bin/sh\necho "+name+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte(recipeCLIManifestScripts("scripts/a.sh", "scripts/b.sh")), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, stderrOut := runCLI(t, driver, "apply", dir); code != 0 {
		t.Fatalf("apply returned %d: %s", code, stderrOut)
	}

	if err := os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte(recipeCLIManifestScripts("scripts/b.sh", "scripts/a.sh")), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, stderrOut := runCLI(t, driver, "plan", dir)
	if code != 0 {
		t.Fatalf("plan returned %d: %s", code, stderrOut)
	}
	if !strings.Contains(out, "Recipes: 2 to run, 0 unchanged") {
		t.Errorf("reorder plan header:\n%s", out)
	}
	for _, want := range []string{"reorder_recipes a on k8s-a (order)", "reorder_recipes b on k8s-a (order)"} {
		if !strings.Contains(out, want) {
			t.Errorf("reorder line missing %q:\n%s", want, out)
		}
	}
}

// TestRun_CloudInitlessDefaultWaitSucceeds covers the issue-#34 contract kept
// by review P2-1 at CLI level: with the default wait policy an image without
// cloud-init must not fail a create, and the fall-back network gate must not
// run implicitly.
func TestRun_CloudInitlessDefaultWaitSucceeds(t *testing.T) {
	driver := fake.New()
	driver.ExecInstanceFunc = func(name string, cmd []string, uid uint32, env map[string]string) (provider.ExecResult, error) {
		switch cmd[0] {
		case "cloud-init":
			return provider.ExecResult{ExitCode: 127, Stderr: "cloud-init: command not found"}, nil
		case "hostname":
			return provider.ExecResult{}, errors.New("implicit network gate must not run after a missing cloud-init")
		default:
			return provider.ExecResult{ExitCode: 0}, nil
		}
	}
	dir := t.TempDir()
	manifest := "schema: lxm/config/v2\nname: fresh\nimage: ubuntu:24.04\nstatus: present\n"
	if err := os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	code, _, stderrOut := runCLI(t, driver, "apply", dir)
	if code != 0 {
		t.Fatalf("apply with the default wait policy on a cloud-init-less image returned %d: %s", code, stderrOut)
	}
	if !strings.Contains(stderrOut, `cloud-init not installed on container "fresh"`) {
		t.Errorf("missing cloud-init warning: %s", stderrOut)
	}
	if !strings.Contains(stderrOut, `no readiness gate available on container "fresh" (no cloud-init; declare wait.exec to fail closed)`) {
		t.Errorf("missing no-readiness-gate warning: %s", stderrOut)
	}
	if strings.Contains(stderrOut, "network wait timed out") {
		t.Errorf("implicit network gate ran and failed: %s", stderrOut)
	}
}

// TestRun_ApplyDryRunStoppedInstancePredictsSkip covers review P2-5 at CLI
// level: a dry run on a stopped instance must predict the same skipped recipes
// the real apply reports.
func TestRun_ApplyDryRunStoppedInstancePredictsSkip(t *testing.T) {
	driver := fake.New()
	dir := t.TempDir()
	sd := filepath.Join(dir, "scripts")
	if err := os.MkdirAll(sd, 0o755); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(sd, "a.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho a\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	running := "schema: lxm/config/v2\nname: box\nimage: ubuntu:24.04\nstatus: present\nrecipes:\n  - scripts/a.sh\n"
	if err := os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte(running), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, stderrOut := runCLI(t, driver, "apply", dir); code != 0 {
		t.Fatalf("setup apply returned %d: %s", code, stderrOut)
	}

	driver.Instances["box"].Status = "Stopped"
	driver.Instances["box"].StatusCode = 102
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho a v2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	stopped := "schema: lxm/config/v2\nname: box\nimage: ubuntu:24.04\nstatus: present\nstate: stopped\nrecipes:\n  - scripts/a.sh\n"
	if err := os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte(stopped), 0o644); err != nil {
		t.Fatal(err)
	}

	code, out, stderrOut := runCLI(t, driver, "apply", dir, "--dry-run")
	if code != 0 {
		t.Fatalf("dry-run returned %d: %s", code, stderrOut)
	}
	if strings.Contains(out, "recipe(s) would run") {
		t.Errorf("dry-run claims a recipe would run on a stopped instance:\n%s", out)
	}
	if !strings.Contains(stderrOut, `is not running; skipping 1 recipe(s)`) {
		t.Errorf("dry-run does not warn about the skipped recipe: %s", stderrOut)
	}

	realCode, _, realErr := runCLI(t, driver, "apply", dir)
	if realCode != 0 {
		t.Fatalf("real apply returned %d: %s", realCode, realErr)
	}
	if !strings.Contains(realErr, `is not running; skipping 1 recipe(s)`) {
		t.Errorf("real apply does not warn about the skipped recipe: %s", realErr)
	}
}

// TestRun_CloudInitlessExplicitNetworkFailsClosed proves the P2-1 presence
// plumbing end to end: an explicitly declared wait.network must survive
// plan -> apply and still gate a cloud-init-less image (while the implicit
// default does not, see TestRun_CloudInitlessDefaultWaitSucceeds).
func TestRun_CloudInitlessExplicitNetworkFailsClosed(t *testing.T) {
	driver := fake.New()
	driver.ExecInstanceFunc = func(name string, cmd []string, uid uint32, env map[string]string) (provider.ExecResult, error) {
		switch cmd[0] {
		case "cloud-init":
			return provider.ExecResult{ExitCode: 127, Stderr: "cloud-init: command not found"}, nil
		case "hostname":
			return provider.ExecResult{ExitCode: 0, Stdout: ""}, nil // no address assigned
		default:
			return provider.ExecResult{ExitCode: 0}, nil
		}
	}
	dir := t.TempDir()
	manifest := `schema: lxm/config/v2
name: fresh
image: ubuntu:24.04
status: present
wait:
  cloud_init: 1s
  network: 200ms
  poll: 5ms
  required: true
`
	if err := os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	code, _, stderrOut := runCLI(t, driver, "apply", dir)
	if code != 7 {
		t.Fatalf("explicit network gate on a cloud-init-less image returned %d, want 7 (WAIT_TIMEOUT): %s", code, stderrOut)
	}
	if !strings.Contains(stderrOut, "network wait timed out") {
		t.Errorf("network gate did not run despite the explicit declaration: %s", stderrOut)
	}
	if strings.Contains(stderrOut, "no readiness gate available") {
		t.Errorf("no-gate warning must not appear when network is explicitly declared: %s", stderrOut)
	}
}
