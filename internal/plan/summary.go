package plan

// Plan summary across every reconciliation plane (issue #47, D2).
//
// The v1 summary counters were originally instance-only; network steps (and
// later raw-OVS steps) were reported in separate sections but never folded into
// the counters. That made `lxm plan` print "0 to update" while three
// `update_vswitch` steps were pending — anything reading the headline in CI
// concluded there was nothing to do. Summarize folds every executable plane
// into the same seven counters and returns an explicit per-plane breakdown for
// consumers that need the old view.

// PlaneCounts tallies one reconciliation plane's planned actions. The seven
// keys mirror PlanSummary so a plane can be folded without loss.
type PlaneCounts struct {
	Create   int `json:"create"`
	Update   int `json:"update"`
	Recreate int `json:"recreate"`
	Delete   int `json:"delete"`
	Start    int `json:"start"`
	Stop     int `json:"stop"`
	Noop     int `json:"noop"`
}

// Changed reports whether the plane has any executable action. Observations
// (noop) do not count as change.
func (c PlaneCounts) Changed() int {
	return c.Create + c.Update + c.Recreate + c.Delete + c.Start + c.Stop
}

// Empty reports whether every counter is zero, so callers can omit the plane
// from additive JSON output.
func (c PlaneCounts) Empty() bool {
	return c == PlaneCounts{}
}

// SummaryDetails is the additive per-plane breakdown of the folded PlanSummary
// (result envelope `plan.summary_details`). Only planes with at least one step
// are emitted.
type SummaryDetails struct {
	Instances PlaneCounts  `json:"instances"`
	Network   *PlaneCounts `json:"network,omitempty"`
	OVS       *PlaneCounts `json:"ovs,omitempty"`
	Routes    *PlaneCounts `json:"routes,omitempty"`
	// RecipesToRun counts predicted recipe executions (run_recipe plus
	// reorder_recipes actions, which re-run every declared recipe). It is the
	// machine-readable form of the text `Recipes:` section (issue #48 R1):
	// recipe drift never changes Step.Action, so CI needs this field to see it.
	RecipesToRun int `json:"recipes_to_run,omitempty"`
}

// Summarize folds every reconciliation plane of p into one PlanSummary and
// returns the per-plane breakdown. Instance steps keep their own action
// vocabulary; network and raw-OVS step kinds are mapped onto it:
//
//	network create_acl | create_vswitch   -> create
//	network update_acl | update_vswitch   -> update
//	network delete_vswitch                -> delete
//	ovs     create_bridge                 -> create
//	ovs     update_bridge | reconcile_*   -> update
//	ovs     delete_bridge                 -> delete
//	ovs     any step with Changed=false   -> noop (observation)
//	routes  create_route                  -> create
//	routes  update_route                  -> update
//	routes  delete_route                  -> delete
//	routes  check_route                   -> noop (observation; never a change)
//
// `checks` are advisory observations and are never counted.
func Summarize(p *Plan) (PlanSummary, SummaryDetails) {
	var total PlanSummary
	var details SummaryDetails
	if p == nil {
		return total, details
	}

	details.Instances = countsFromSteps(p.Steps)
	total = details.Instances.PlanSummary()
	details.RecipesToRun = countRecipeRuns(p.Steps)

	if len(p.NetworkSteps) > 0 {
		network := PlaneCounts{}
		for _, step := range p.NetworkSteps {
			switch step.Kind {
			case "create_acl", "create_vswitch":
				network.Create++
			case "update_acl", "update_vswitch":
				network.Update++
			case "delete_vswitch":
				network.Delete++
			default:
				network.Noop++
			}
		}
		details.Network = &network
		fold(&total, network)
	}

	if len(p.OVSSteps) > 0 {
		ovs := PlaneCounts{}
		for _, step := range p.OVSSteps {
			if !step.Changed {
				ovs.Noop++
				continue
			}
			switch step.Kind {
			case "create_bridge":
				ovs.Create++
			case "delete_bridge":
				ovs.Delete++
			default:
				ovs.Update++
			}
		}
		details.OVS = &ovs
		fold(&total, ovs)
	}

	if len(p.RouteSteps) > 0 {
		routes := PlaneCounts{}
		for _, step := range p.RouteSteps {
			if !step.Changed || step.Kind == "check_route" {
				routes.Noop++
				continue
			}
			switch step.Kind {
			case "create_route":
				routes.Create++
			case "delete_route":
				routes.Delete++
			default:
				routes.Update++
			}
		}
		details.Routes = &routes
		fold(&total, routes)
	}

	return total, details
}

// countRecipeRuns counts recipe executions predicted by the plan.
func countRecipeRuns(steps []Step) int {
	runs := 0
	for _, step := range steps {
		for _, r := range step.Recipes {
			if r.Runs() {
				runs++
			}
		}
	}
	return runs
}

// countsFromSteps tallies instance reconciliation steps (the pre-existing
// summary behaviour).
func countsFromSteps(steps []Step) PlaneCounts {
	var c PlaneCounts
	for _, step := range steps {
		switch step.Action {
		case "create":
			c.Create++
		case "update":
			c.Update++
		case "recreate":
			c.Recreate++
		case "delete":
			c.Delete++
		case "start":
			c.Start++
		case "stop":
			c.Stop++
		case "noop":
			c.Noop++
		}
	}
	return c
}

// PlanSummary projects the plane's counters onto the stable seven-key summary
// shape.
func (c PlaneCounts) PlanSummary() PlanSummary {
	return PlanSummary(c)
}

// fold adds a plane's counters into the combined summary.
func fold(total *PlanSummary, c PlaneCounts) {
	total.Create += c.Create
	total.Update += c.Update
	total.Recreate += c.Recreate
	total.Delete += c.Delete
	total.Start += c.Start
	total.Stop += c.Stop
	total.Noop += c.Noop
}
