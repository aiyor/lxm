package plan

// RouteStep is one host-route reconciliation step (ROUTES-SPEC §4, issue #46).
// Host routes are kernel FIB state on a declared fleet member, so a step names
// the member, the destination prefix and the desired next hop.
//
// Observational steps (check_route, Changed=false) carry warnings only and must
// never be executed: they exist so plan output can say "a foreign route already
// satisfies this declaration, lxm does not adopt it".
//
// Derived names the non-route declaration a step was generated from instead of
// an explicit host_routes entry (issue #45: "vswitch:<name>" for member-homed
// segment routes). An explicit entry always wins over a derived route for the
// same (Member, Destination); a deletion keeps the marker when the destination
// can still be attributed to a declared vswitch.
type RouteStep struct {
	Kind        string      `json:"kind"` // create_route | update_route | delete_route | check_route
	Member      string      `json:"member"`
	Destination string      `json:"destination"` // canonical masked CIDR
	Via         string      `json:"via,omitempty"`
	Device      string      `json:"device,omitempty"`
	Metric      *int        `json:"metric,omitempty"`
	Override    bool        `json:"override,omitempty"` // explicit permission to replace a foreign route
	Derived     string      `json:"derived,omitempty"`  // e.g. "vswitch:<name>" (issue #45); empty for explicit entries
	Changed     bool        `json:"changed"`
	Summary     string      `json:"summary,omitempty"`
	Diff        []FieldDiff `json:"diff,omitempty"`
	Warnings    []string    `json:"warnings,omitempty"`
}

// RouteStepKindOrder returns the deterministic execution order for host-route
// step kinds: installs first, updates next (delete+add), removals after, and
// observations last (never executed).
func RouteStepKindOrder(kind string) int {
	switch kind {
	case "create_route":
		return 0
	case "update_route":
		return 1
	case "delete_route":
		return 2
	case "check_route":
		return 3
	}
	return 10
}
