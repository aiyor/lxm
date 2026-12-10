package plan

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/config"
)

func TestSummarize_FoldsEveryPlane(t *testing.T) {
	p := &Plan{
		Steps: []Step{
			{Container: "a", Action: "create"},
			{Container: "b", Action: "noop"},
			{Container: "c", Action: "start"},
		},
		NetworkSteps: []NetworkStep{
			{Kind: "create_acl", Name: "lxm-a"},
			{Kind: "create_vswitch", Name: "a"},
			{Kind: "update_vswitch", Name: "b"},
			{Kind: "update_acl", Name: "lxm-b"},
			{Kind: "delete_vswitch", Name: "c"},
		},
		OVSSteps: []OVSStep{
			{Kind: "create_bridge", Bridge: "lab0", Changed: true},
			{Kind: "reconcile_flows", Bridge: "lab0", Changed: true},
			{Kind: "delete_bridge", Bridge: "gone", Changed: false},
		},
		Checks: []CheckResult{{Name: "advisory"}},
	}

	summary, details := Summarize(p)

	want := PlanSummary{Create: 4, Update: 3, Delete: 1, Start: 1, Noop: 2}
	if summary != want {
		t.Fatalf("folded summary = %+v, want %+v", summary, want)
	}
	if details.Instances != (PlaneCounts{Create: 1, Start: 1, Noop: 1}) {
		t.Errorf("instance details = %+v", details.Instances)
	}
	if details.Network == nil || *details.Network != (PlaneCounts{Create: 2, Update: 2, Delete: 1}) {
		t.Errorf("network details = %+v", details.Network)
	}
	if details.OVS == nil || *details.OVS != (PlaneCounts{Create: 1, Update: 1, Noop: 1}) {
		t.Errorf("OVS details = %+v", details.OVS)
	}
}

func TestSummarize_EmptyAndNil(t *testing.T) {
	summary, details := Summarize(nil)
	if summary != (PlanSummary{}) {
		t.Errorf("nil plan summary = %+v", summary)
	}
	if details.Network != nil || details.OVS != nil {
		t.Errorf("nil plan must not emit network/OVS details")
	}

	summary, details = Summarize(&Plan{})
	if summary != (PlanSummary{}) {
		t.Errorf("empty plan summary = %+v", summary)
	}
	if details.Network != nil || details.OVS != nil {
		t.Errorf("empty plan must not emit network/OVS details")
	}
}

func TestPlaneCounts_ChangedAndEmpty(t *testing.T) {
	if !(PlaneCounts{}).Empty() {
		t.Error("zero PlaneCounts should be Empty")
	}
	if (PlaneCounts{Noop: 2}).Empty() {
		t.Error("non-zero PlaneCounts must not be Empty")
	}
	if got := (PlaneCounts{Create: 1, Update: 2, Noop: 9}).Changed(); got != 3 {
		t.Errorf("Changed() = %d, want 3 (noop excluded)", got)
	}
}

// TestWaitPolicyPresenceNotSerialized guards the internal presence bookkeeping
// map from leaking into plan JSON (it is implementation state, not a plan
// field).
func TestWaitPolicyPresenceNotSerialized(t *testing.T) {
	step := Step{
		Container: "box",
		Action:    "create",
		WaitPolicy: &config.WaitConfig{
			CloudInit: "10m",
			Presence:  map[string]bool{"network": true},
		},
	}
	raw, err := json.Marshal(step)
	if err != nil {
		t.Fatalf("marshal step: %v", err)
	}
	if strings.Contains(string(raw), "Presence") {
		t.Fatalf("WaitConfig.Presence leaked into plan JSON: %s", raw)
	}
}
