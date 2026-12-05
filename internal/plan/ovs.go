package plan

// OVSStep is one raw-Open vSwitch reconciliation step (OVS-SPEC §5). Raw-OVS
// state is host-local, so a step names the bridge and the OVS host it belongs
// to. Steps execute after the network phase and before instance steps, since
// instances may later be attached to lxm-managed bridges.
type OVSStep struct {
	Kind     string      `json:"kind"` // create_bridge | update_bridge | delete_bridge | reconcile_flows | reconcile_l3 | reconcile_mirrors | reconcile_qos | reconcile_netflow | reconcile_sflow
	Bridge   string      `json:"bridge"`
	Host     string      `json:"host,omitempty"` // ovs.hosts key; empty = local host
	Changed  bool        `json:"changed"`
	Summary  string      `json:"summary,omitempty"`
	Diff     []FieldDiff `json:"diff,omitempty"`
	Warnings []string    `json:"warnings,omitempty"`
}

// OVSStepKindOrder returns the deterministic execution order for raw-OVS step
// kinds: bridges before their contents, contents before telemetry.
func OVSStepKindOrder(kind string) int {
	switch kind {
	case "create_bridge":
		return 0
	case "update_bridge":
		return 1
	case "reconcile_l3":
		return 2
	case "reconcile_flows":
		return 3
	case "reconcile_mirrors":
		return 4
	case "reconcile_qos":
		return 5
	case "reconcile_netflow", "reconcile_sflow":
		return 6
	case "delete_bridge":
		return 7
	}
	return 10
}
