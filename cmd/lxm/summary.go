package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/aiyor/lxm/internal/apply"
	"github.com/aiyor/lxm/internal/plan"
)

// Plan/apply text summaries and warning rendering (issue #47, D2/D4).
//
// The plan headline counts every executable reconciliation plane (instances,
// network, raw OVS) instead of instance steps only. `to start`/`to stop`
// clauses are emitted only when the corresponding count is non-zero so every
// pre-existing transcript without those actions stays byte-identical.

// finalizePlanSummary folds all planes of p into p.Summary and returns the
// additive per-plane breakdown for the JSON envelope. It is the single place
// that decides summary counts, so plan and apply cannot disagree.
func finalizePlanSummary(p *plan.Plan) *plan.SummaryDetails {
	if p == nil {
		return nil
	}
	summary, details := plan.Summarize(p)
	p.Summary = summary
	return &details
}

// formatPlanSummaryLine renders the deterministic plan headline.
func formatPlanSummaryLine(s plan.PlanSummary, manifests int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Plan: %d to create, %d to update, %d to recreate, %d to delete",
		s.Create, s.Update, s.Recreate, s.Delete)
	if s.Start > 0 {
		fmt.Fprintf(&b, ", %d to start", s.Start)
	}
	if s.Stop > 0 {
		fmt.Fprintf(&b, ", %d to stop", s.Stop)
	}
	fmt.Fprintf(&b, ", %d noop across %d manifest(s)", s.Noop, manifests)
	return b.String()
}

// formatApplySummaryLine renders the deterministic apply headline. It counts
// object changes (not steps), distinguishes unchanged steps, and never claims
// to have applied anything on a dry run (issue #47 nearby defects N1/N2/N9).
//
// routeSteps carries the planned host-route work: routeSteps[0] is the total
// step count for the `; N host-route step(s)` suffix, and routeSteps[1] — when
// supplied — is the number of pending changed route steps. A dry run has no
// route_results (nothing executes), so without folding the planned changes the
// headline would claim `Dry-run: 0 change(s)` while route steps are pending
// (R2-P2-5).
func formatApplySummaryLine(report *apply.ApplyReport, networkSteps int, dryRun bool, routeSteps ...int) string {
	changed := 0
	unchanged := 0
	instances := make(map[string]struct{})
	if report != nil {
		for _, r := range report.Results {
			if r.Changed {
				changed++
			} else {
				unchanged++
			}
			if r.Container != "" {
				instances[r.Container] = struct{}{}
			}
		}
		// Host-route results are a fleet-scoped reconciliation plane, so a
		// route-only apply must not report "0 change(s)" (issue #46 P2-10).
		// They are folded into the change count and still keep their own
		// `; N host-route step(s)` suffix below.
		for _, r := range report.RouteResults {
			if r.Changed {
				changed++
			}
		}
	}
	if dryRun && len(routeSteps) > 1 && routeSteps[1] > 0 {
		changed += routeSteps[1]
	}

	var b strings.Builder
	if dryRun {
		fmt.Fprintf(&b, "Dry-run: %d change(s) would apply across %d instance(s); %d unchanged",
			changed, len(instances), unchanged)
	} else {
		fmt.Fprintf(&b, "Applied %d change(s) across %d instance(s); %d unchanged",
			changed, len(instances), unchanged)
	}
	if networkSteps > 0 {
		fmt.Fprintf(&b, "; %d network step(s)", networkSteps)
	}
	if len(routeSteps) > 0 && routeSteps[0] > 0 {
		// Host routes are a fleet-scoped reconciliation plane (ROUTES-SPEC §5);
		// count them on the same headline as network steps (issue #46).
		fmt.Fprintf(&b, "; %d host-route step(s)", routeSteps[0])
	}
	if report != nil && len(report.RecipesRun) > 0 {
		// Recipe work is real work: report it on the same line (issue #48 R2).
		if dryRun {
			fmt.Fprintf(&b, "; %d recipe(s) would run", len(report.RecipesRun))
		} else {
			fmt.Fprintf(&b, "; %d recipe(s) run", len(report.RecipesRun))
		}
	}
	return b.String()
}

// countChangedRouteSteps counts the pending host-route reconciliations (create/
// update/delete) that a dry run would execute. Observations (check_route) are
// not changes.
func countChangedRouteSteps(steps []plan.RouteStep) int {
	changed := 0
	for _, step := range steps {
		if step.Changed && step.Kind != "check_route" {
			changed++
		}
	}
	return changed
}

// printWarnings renders text-mode warnings through one place so
// --quiet-warnings suppresses exactly the same set everywhere. JSON envelopes
// keep their warnings array untouched.
func printWarnings(w io.Writer, warnings []string, quiet bool) {
	if quiet {
		return
	}
	for _, warning := range warnings {
		fmt.Fprintf(w, "Warning: %s\n", warning)
	}
}

// filterWarnings returns warnings with one occurrence of every already-rendered
// warning removed. Used to keep a warning printed inline (e.g. under its OVS
// step) from being repeated in the aggregate Warning: block.
func filterWarnings(all, alreadyPrinted []string) []string {
	if len(alreadyPrinted) == 0 {
		return all
	}
	remaining := make(map[string]int, len(alreadyPrinted))
	for _, warning := range alreadyPrinted {
		remaining[warning]++
	}
	out := make([]string, 0, len(all))
	for _, warning := range all {
		if remaining[warning] > 0 {
			remaining[warning]--
			continue
		}
		out = append(out, warning)
	}
	return out
}

// previewForceOnRecipes is the CLI half of `lxm plan --force`: it marks every
// declared recipe as a forced re-run so the plan previews exactly what apply
// --force would execute. It runs before finalizePlanSummary so the recipe
// counter reflects the preview.
func previewForceOnRecipes(p *plan.Plan) {
	if p == nil {
		return
	}
	for si := range p.Steps {
		for ri := range p.Steps[si].Recipes {
			r := &p.Steps[si].Recipes[ri]
			if r.Action == plan.RecipeActionForget || r.Action == plan.RecipeActionReorder {
				continue
			}
			r.Action = plan.RecipeActionRun
			r.Reason = plan.RecipeReasonForce
			r.Changed = true
		}
	}
}

// recipeSectionLines renders the deterministic `Recipes:` plan section for
// instance steps (issue #48 R1). Recipe drift never changes Step.Action, so
// this section (and summary_details.recipes_to_run in JSON) is the only
// human-visible signal on the text headline.
//
// The returned header is empty when no step declares (or forgets) a recipe.
func recipeSectionLines(steps []plan.Step) (string, []string) {
	toRun := 0
	unchanged := 0
	toForget := 0
	var lines []string
	for _, step := range steps {
		for _, r := range step.Recipes {
			switch r.Action {
			case plan.RecipeActionRun, plan.RecipeActionReorder:
				toRun++
				lines = append(lines, formatRecipeLine(step.Container, r))
			case plan.RecipeActionForget:
				toForget++
				lines = append(lines, formatRecipeLine(step.Container, r))
			default:
				unchanged++
			}
		}
	}
	if toRun+unchanged+toForget == 0 {
		return "", nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Recipes: %d to run, %d unchanged", toRun, unchanged)
	if toForget > 0 {
		fmt.Fprintf(&b, ", %d to forget", toForget)
	}
	return b.String(), lines
}

// printRecipeSection writes the `Recipes:` section to w and returns true when
// anything was printed.
func printRecipeSection(w io.Writer, steps []plan.Step) bool {
	header, lines := recipeSectionLines(steps)
	if header == "" {
		return false
	}
	fmt.Fprintln(w, header)
	for _, line := range lines {
		fmt.Fprintln(w, line)
	}
	return true
}

// formatRecipeLine renders one recipe plan line.
func formatRecipeLine(instance string, r plan.RecipeStep) string {
	switch r.Action {
	case plan.RecipeActionForget:
		return fmt.Sprintf("  forget_recipe %s on %s (removed)", r.DisplayName(), instance)
	case plan.RecipeActionReorder:
		// Reorder lines carry the recipe identity too: a bare
		// `reorder_recipes on <instance> (order)` is indistinguishable across
		// the N recipes a reorder re-runs (review P2-6).
		return fmt.Sprintf("  reorder_recipes %s on %s (order)", r.DisplayName(), instance)
	}
	line := fmt.Sprintf("  %s %s on %s", r.Action, r.DisplayName(), instance)
	if detail := recipeReasonDetail(r); detail != "" {
		line += " (" + detail + ")"
	}
	return line
}

// recipeReasonDetail renders the parenthesised reason suffix, including the
// shortened old→new digest for a content/parameter change.
func recipeReasonDetail(r plan.RecipeStep) string {
	switch r.Reason {
	case plan.RecipeReasonChanged:
		if r.StoredHash != "" && r.Hash != "" {
			return fmt.Sprintf("changed %s→%s", shortDigest(r.StoredHash), shortDigest(r.Hash))
		}
		return "changed"
	case plan.RecipeReasonRerunAlways:
		return "rerun: always"
	case plan.RecipeReasonNew:
		return "new"
	case plan.RecipeReasonOrder:
		return "order"
	case plan.RecipeReasonForce:
		return "force"
	case plan.RecipeReasonCreate:
		return "create"
	case plan.RecipeReasonRecreate:
		return "recreate"
	case plan.RecipeReasonRemoved:
		return "removed"
	case "":
		return ""
	default:
		return r.Reason
	}
}

// shortDigest abbreviates a recipe digest for text output: the version prefix
// is dropped so an old→new pair reads as 8 hex characters each.
func shortDigest(digest string) string {
	digest = strings.TrimPrefix(digest, "v2:")
	if len(digest) > 8 {
		return digest[:8]
	}
	return digest
}

// printTransitionsSection writes the deterministic `Transitions:` block for a
// plan whose steps carry a power transition. It returns true when it printed
// anything (issue #69): a restart scheduled for a restart-required config
// change used to be invisible in text output even though the JSON plan carried
// power_transition. Ordering is the plan's step order, so the block is stable.
func printTransitionsSection(w io.Writer, steps []plan.Step) bool {
	var lines []string
	for _, step := range steps {
		switch step.PowerTransition {
		case "restart":
			lines = append(lines, fmt.Sprintf("  restart %s", step.Container))
		case "start", "stop":
			lines = append(lines, fmt.Sprintf("  %s %s", step.PowerTransition, step.Container))
		}
	}
	if len(lines) == 0 {
		return false
	}
	fmt.Fprintf(w, "Transitions: %d step(s)\n", len(lines))
	for _, line := range lines {
		fmt.Fprintln(w, line)
	}
	return true
}
