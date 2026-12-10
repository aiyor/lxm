package plan

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRouteStep_JSONShape(t *testing.T) {
	t.Parallel()
	metric := 100
	p := &Plan{
		Schema: "lxm/plan/v1",
		RouteSteps: []RouteStep{
			{
				Kind:        "create_route",
				Member:      "lab",
				Destination: "10.99.13.0/24",
				Via:         "10.30.1.107",
				Device:      "eno1",
				Metric:      &metric,
				Changed:     true,
			},
			{
				Kind:        "check_route",
				Member:      "node2",
				Destination: "10.99.12.0/24",
				Via:         "10.30.1.148",
				Changed:     false,
				Summary:     "already routed by an unmanaged route",
				Warnings:    []string{"warning"},
			},
		},
		Steps: []Step{},
	}
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded struct {
		RouteSteps []struct {
			Kind        string   `json:"kind"`
			Member      string   `json:"member"`
			Destination string   `json:"destination"`
			Via         string   `json:"via"`
			Device      string   `json:"device"`
			Metric      *int     `json:"metric"`
			Override    bool     `json:"override"`
			Derived     string   `json:"derived"`
			Changed     bool     `json:"changed"`
			Summary     string   `json:"summary"`
			Warnings    []string `json:"warnings"`
		} `json:"route_steps"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(decoded.RouteSteps) != 2 {
		t.Fatalf("route_steps = %d, want 2: %s", len(decoded.RouteSteps), raw)
	}
	first := decoded.RouteSteps[0]
	if first.Kind != "create_route" || first.Member != "lab" || first.Destination != "10.99.13.0/24" ||
		first.Via != "10.30.1.107" || first.Device != "eno1" || first.Metric == nil || *first.Metric != 100 || !first.Changed {
		t.Errorf("first step = %+v", first)
	}
	if strings.Contains(string(raw), `"override":false`) || strings.Contains(string(raw), `"derived":""`) {
		t.Errorf("optional route fields must be omitted when empty: %s", raw)
	}

	// An empty plan emits no route_steps key at all (additive compatibility).
	empty, err := json.Marshal(&Plan{Schema: "lxm/plan/v1", Steps: []Step{}})
	if err != nil {
		t.Fatalf("marshal empty: %v", err)
	}
	if strings.Contains(string(empty), "route_steps") {
		t.Errorf("empty plan must omit route_steps: %s", empty)
	}
}

func TestRouteStep_OverrideAndDerivedAreSerialised(t *testing.T) {
	t.Parallel()
	step := RouteStep{
		Kind:        "update_route",
		Member:      "lab",
		Destination: "10.99.13.0/24",
		Via:         "10.30.1.107",
		Override:    true,
		Derived:     "vswitch:l3-a",
		Changed:     true,
	}
	raw, err := json.Marshal(step)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, want := range []string{`"override":true`, `"derived":"vswitch:l3-a"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("marshalled step missing %s: %s", want, raw)
		}
	}
}

func TestRouteStepKindOrder(t *testing.T) {
	t.Parallel()
	if RouteStepKindOrder("create_route") >= RouteStepKindOrder("update_route") {
		t.Error("create_route must order before update_route")
	}
	if RouteStepKindOrder("update_route") >= RouteStepKindOrder("delete_route") {
		t.Error("update_route must order before delete_route")
	}
	if RouteStepKindOrder("delete_route") >= RouteStepKindOrder("check_route") {
		t.Error("delete_route must order before check_route observations")
	}
	if RouteStepKindOrder("nonsense") != 10 {
		t.Errorf("unknown kind order = %d", RouteStepKindOrder("nonsense"))
	}
}

func TestSummarize_RoutesPlane(t *testing.T) {
	t.Parallel()
	metric := 0
	p := &Plan{
		RouteSteps: []RouteStep{
			{Kind: "create_route", Member: "lab", Destination: "10.99.13.0/24", Via: "10.30.1.107", Changed: true},
			{Kind: "update_route", Member: "lab", Destination: "10.99.11.0/24", Via: "10.30.1.149", Metric: &metric, Changed: true},
			{Kind: "delete_route", Member: "node2", Destination: "10.99.9.0/24", Via: "10.30.1.5", Changed: true},
			{Kind: "check_route", Member: "node2", Destination: "10.99.12.0/24", Changed: false},
		},
	}
	summary, details := Summarize(p)
	want := PlanSummary{Create: 1, Update: 1, Delete: 1, Noop: 1}
	if summary != want {
		t.Fatalf("summary = %+v, want %+v", summary, want)
	}
	if details.Routes == nil {
		t.Fatal("routes plane detail missing")
	}
	if *details.Routes != (PlaneCounts{Create: 1, Update: 1, Delete: 1, Noop: 1}) {
		t.Errorf("routes details = %+v", *details.Routes)
	}
	if details.Instances != (PlaneCounts{}) {
		t.Errorf("instance details = %+v", details.Instances)
	}
}

func TestSummarize_RouteObservationIsNotAChange(t *testing.T) {
	t.Parallel()
	// A foreign route that already satisfies a declaration is an observation:
	// the folded summary must still say there is nothing to do.
	p := &Plan{
		RouteSteps: []RouteStep{
			{Kind: "check_route", Member: "lab", Destination: "10.99.13.0/24", Changed: false},
		},
	}
	summary, details := Summarize(p)
	if summary.Create != 0 || summary.Update != 0 || summary.Delete != 0 {
		t.Errorf("observation counted as a change: %+v", summary)
	}
	if summary.Noop != 1 {
		t.Errorf("observation must count as noop: %+v", summary)
	}
	if details.Routes == nil || details.Routes.Changed() != 0 {
		t.Errorf("routes detail = %+v", details.Routes)
	}
}

func TestSummarize_RoutesFoldWithOtherPlanes(t *testing.T) {
	t.Parallel()
	p := &Plan{
		Steps:        []Step{{Container: "a", Action: "create"}},
		RouteSteps:   []RouteStep{{Kind: "create_route", Member: "lab", Destination: "10.99.13.0/24", Changed: true}},
		NetworkSteps: []NetworkStep{{Kind: "create_vswitch", Name: "vs"}},
	}
	summary, details := Summarize(p)
	if summary.Create != 3 {
		t.Errorf("folded create = %d, want 3 (%+v)", summary.Create, summary)
	}
	if details.Routes == nil || details.Routes.Create != 1 {
		t.Errorf("routes details = %+v", details.Routes)
	}
	if details.Network == nil || details.Network.Create != 1 {
		t.Errorf("network details = %+v", details.Network)
	}
}
