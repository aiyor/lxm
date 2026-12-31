package plan_test

import (
	"testing"

	"github.com/aiyor/lxm/internal/plan"
	"github.com/aiyor/lxm/internal/provider"
)

// digestFixture returns a plan with every plane populated so the digest tests
// exercise the full canonical projection.
func digestFixture() *plan.Plan {
	return &plan.Plan{
		Schema:   "lxm/plan/v1",
		Manifest: "/tmp/some/where/box.yaml",
		Steps: []plan.Step{{
			Container:       "box1",
			Action:          "update",
			Changed:         true,
			ETag:            "etag-1",
			ConfigBaseDir:   "/tmp/some/where",
			PowerTransition: "restart",
			Wait:            true,
			Diff:            []plan.FieldDiff{{Field: "config[raw.lxc]", Old: "", New: "lxc.cap.drop = sys_admin"}},
			InstancePut: &provider.InstanceUpdateRequest{
				Config: map[string]string{"raw.lxc": "lxc.cap.drop = sys_admin", "limits.cpu": "2"},
			},
			VolumeOps: []plan.VolumeOp{{Op: "create", Pool: "default", Name: "box1-data", ContentType: "filesystem", Size: "10GiB"}},
			ImageOps:  []plan.ImageOp{{Op: "fetch", Remote: "images", RemoteURL: "https://images.lxd.canonical.com", Alias: "ubuntu/24.04", LocalAlias: "ubuntu/24.04", Type: "container"}},
		}},
		NetworkSteps: []plan.NetworkStep{{
			Kind:      "update_acl",
			Name:      "lxm-br0",
			Changed:   true,
			Tightened: true,
			ACLPut: &provider.NetworkACLUpdateRequest{
				Egress: []provider.NetworkACLRule{{Action: "allow", Source: "10.0.0.0/24", Destination: "0.0.0.0/0"}},
			},
		}},
		OVSSteps:   []plan.OVSStep{{Kind: "reconcile_flows", Bridge: "br0", Changed: false, Warnings: []string{"advisory"}}},
		RouteSteps: []plan.RouteStep{{Kind: "create_route", Member: "lab", Destination: "10.50.0.0/24", Via: "10.0.0.5", Changed: true, Warnings: []string{"advisory"}}},
		Checks:     []plan.CheckResult{{Name: "mtu", Status: "ok", Message: "advisory"}},
		Warnings:   []string{"advisory"},
	}
}

func mustDigest(t *testing.T, p *plan.Plan) string {
	t.Helper()
	d, err := plan.Digest(p)
	if err != nil {
		t.Fatalf("Digest: %v", err)
	}
	if len(d) != 64 {
		t.Fatalf("digest %q is not 64 hex characters", d)
	}
	return d
}

func TestDigest_Deterministic(t *testing.T) {
	a := mustDigest(t, digestFixture())
	b := mustDigest(t, digestFixture())
	if a != b {
		t.Fatalf("digest is not deterministic: %s != %s", a, b)
	}
}

func TestDigest_ExcludesVolatileFields(t *testing.T) {
	base := digestFixture()
	want := mustDigest(t, base)

	// ETag, ConfigBaseDir, manifest path, warnings and checks never select a
	// mutation: changing them must not change the digest (issue #71).
	mutated := digestFixture()
	mutated.Manifest = "/different/checkout/box.yaml"
	// Runtime waiting and plan-preview recipe annotations are excluded so
	// `apply --wait`/`--force` can match a plain `plan` digest.
	mutated.Steps[0].Wait = false
	mutated.Steps[0].WaitPolicy = nil
	if len(mutated.Steps[0].Recipes) > 0 {
		mutated.Steps[0].Recipes[0].Action = "run_recipe"
		mutated.Steps[0].Recipes[0].Reason = "force"
		mutated.Steps[0].Recipes[0].Changed = true
	}
	mutated.Steps[0].ETag = "etag-2"
	mutated.Steps[0].ConfigBaseDir = "/different/checkout"
	mutated.Warnings = []string{"a different advisory warning"}
	mutated.Checks = []plan.CheckResult{{Name: "mtu", Status: "drift", Message: "different"}}
	mutated.OVSSteps[0].Warnings = nil
	mutated.RouteSteps[0].Warnings = []string{"another advisory"}
	got := mustDigest(t, mutated)
	if got != want {
		t.Fatalf("advisory/volatile fields changed the digest: %s != %s", got, want)
	}

	// Offline and the digest field itself are excluded too.
	mutated = digestFixture()
	mutated.Offline = true
	mutated.SHA256 = "abcdef"
	if got := mustDigest(t, mutated); got != want {
		t.Fatalf("offline/SHA256 changed the digest: %s != %s", got, want)
	}
}

func TestDigest_ChangesWithExecutableContent(t *testing.T) {
	base := digestFixture()
	want := mustDigest(t, base)

	mutations := map[string]func(*plan.Plan){
		"action":           func(p *plan.Plan) { p.Steps[0].Action = "recreate" },
		"diff value":       func(p *plan.Plan) { p.Steps[0].Diff[0].New = "deny /tmp/x w," },
		"config payload":   func(p *plan.Plan) { p.Steps[0].InstancePut.Config["limits.cpu"] = "4" },
		"power transition": func(p *plan.Plan) { p.Steps[0].PowerTransition = "stop" },
		"volume op":        func(p *plan.Plan) { p.Steps[0].VolumeOps[0].Size = "20GiB" },
		"image op":         func(p *plan.Plan) { p.Steps[0].ImageOps[0].LocalAlias = "custom/ubuntu" },
		"network rule":     func(p *plan.Plan) { p.NetworkSteps[0].ACLPut.Egress[0].Destination = "10.9.0.0/24" },
		"network tightened": func(p *plan.Plan) {
			p.NetworkSteps[0].Tightened = false
		},
		"ovs step":      func(p *plan.Plan) { p.OVSSteps[0].Changed = true },
		"route step":    func(p *plan.Plan) { p.RouteSteps[0].Via = "10.0.0.6" },
		"force context": func(p *plan.Plan) { p.Force = true },
		"targeting":     func(p *plan.Plan) { p.Targeting = &plan.Targeting{Remote: "prod"} },
		"extra step": func(p *plan.Plan) {
			p.Steps = append(p.Steps, plan.Step{Container: "box2", Action: "create", Changed: true})
		},
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			p := digestFixture()
			mutate(p)
			if got := mustDigest(t, p); got == want {
				t.Fatalf("%s did not change the digest", name)
			}
		})
	}
}

// TestDigest_StableAcrossMapInsertionOrder guards the map-ordering trap: Go's
// encoding/json sorts map keys, so a config map built in a different insertion
// order must digest identically.
func TestDigest_StableAcrossMapInsertionOrder(t *testing.T) {
	first := digestFixture()
	first.Steps[0].InstancePut.Config = map[string]string{"a": "1", "b": "2", "c": "3"}
	second := digestFixture()
	second.Steps[0].InstancePut.Config = map[string]string{"c": "3", "a": "1", "b": "2"}
	if a, b := mustDigest(t, first), mustDigest(t, second); a != b {
		t.Fatalf("map insertion order changed the digest")
	}
}

// TestDigest_NilAndEmptyPlan covers the empty-plan sentinel.
func TestDigest_NilAndEmptyPlan(t *testing.T) {
	if d, err := plan.Digest(nil); err != nil || d != "" {
		t.Fatalf("Digest(nil) = %q, %v", d, err)
	}
	empty := mustDigest(t, &plan.Plan{Schema: "lxm/plan/v1"})
	withNoop := mustDigest(t, &plan.Plan{Schema: "lxm/plan/v1", Steps: []plan.Step{{Container: "x", Action: "noop"}}})
	if empty == withNoop {
		t.Fatalf("an empty plan and a noop plan must digest differently")
	}
}
