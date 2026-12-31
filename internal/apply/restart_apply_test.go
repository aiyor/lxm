package apply_test

import (
	"testing"

	"github.com/aiyor/lxm/internal/apply"
	"github.com/aiyor/lxm/internal/plan"
	"github.com/aiyor/lxm/internal/provider"
	"github.com/aiyor/lxm/internal/provider/fake"
)

// TestExecutor_RestartRequiredConfig_StopPutStart pins the #69 execution
// contract: a plan step carrying PowerTransition=restart stops the running
// container, applies the config while it is stopped, then starts it, and the
// result exposes the transition.
func TestExecutor_RestartRequiredConfig_StopPutStart(t *testing.T) {
	driver := fake.New()
	if err := driver.CreateInstance(t.Context(), provider.InstanceCreateRequest{
		Name: "box1",
		Type: provider.InstanceTypeContainer,
		Config: map[string]string{
			"user.lxm.managed": "true",
		},
	}); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	driver.Instances["box1"].Status = "Running"
	driver.Instances["box1"].StatusCode = 103

	var order []string
	driver.UpdateInstanceStateFunc = func(name, action string, force bool) error {
		order = append(order, action)
		if action == "stop" {
			driver.Instances[name].Status = "Stopped"
			driver.Instances[name].StatusCode = 102
		} else {
			driver.Instances[name].Status = "Running"
			driver.Instances[name].StatusCode = 103
		}
		return nil
	}
	driver.UpdateInstanceFunc = func(name string, req provider.InstanceUpdateRequest, etag string) error {
		order = append(order, "put")
		if req.Config["raw.lxc"] == "" {
			t.Errorf("config payload lost raw.lxc: %v", req.Config)
		}
		return nil
	}

	p := &plan.Plan{Steps: []plan.Step{{
		Container:       "box1",
		Action:          "update",
		Changed:         true,
		PowerTransition: "restart",
		Diff:            []plan.FieldDiff{{Field: "config[raw.lxc]", Old: "", New: "lxc.cap.drop = sys_admin"}},
		InstancePut: &provider.InstanceUpdateRequest{
			Config: map[string]string{"raw.lxc": "lxc.cap.drop = sys_admin"},
		},
	}}}

	report, err := apply.NewExecutor(driver).Apply(t.Context(), p, apply.ApplyOpts{})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if report.ExitCode != 0 {
		t.Fatalf("apply exit %d: %+v", report.ExitCode, report.Errors)
	}
	want := []string{"stop", "put", "start"}
	if len(order) != len(want) {
		t.Fatalf("driver call order = %v, want %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("driver call order = %v, want %v", order, want)
		}
	}
	if got := report.Results[0].PowerTransition; got != "restart" {
		t.Fatalf("result power_transition = %q, want restart", got)
	}
}
