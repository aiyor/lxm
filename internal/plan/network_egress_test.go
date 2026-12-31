package plan_test

import (
	"strings"
	"testing"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/plan"
	"github.com/aiyor/lxm/internal/provider"
)

func egressConfig(withRule bool) *config.Config {
	internet := false
	vs := config.VSwitchConfig{
		Name: "workersbr0", IPv4: "10.250.0.1/24", Group: "workers", Internet: &internet,
	}
	policy := &config.NetworkPolicy{}
	if withRule {
		policy.EgressAllow = []config.EgressAllowRule{
			{From: "workers", Destination: "192.0.2.10/32", Protocol: "tcp", Ports: []string{"443", "3128"}},
		}
	}
	return &config.Config{Schema: "lxm/config/v2", VSwitches: []config.VSwitchConfig{vs}, NetworkPolicy: policy}
}

// TestComputeNetworks_EgressAllowCreate pins the compiled create payload
// (issue #75): an egress allow on the group's vswitch, no ingress counterpart
// needed (the ACL is stateful on the provider side).
func TestComputeNetworks_EgressAllowCreate(t *testing.T) {
	np := computeNetworks(t, egressConfig(true), &plan.NetworkLiveState{})
	step := findACLStep(np, "lxm-workersbr0", "create_acl")
	if step == nil || step.ACLPost == nil {
		t.Fatalf("expected create_acl with payload, got %+v", np.Steps)
	}
	want := provider.NetworkACLRule{
		Action: "allow", Source: "10.250.0.0/24", Destination: "192.0.2.10/32",
		Protocol: "tcp", DestinationPort: "443,3128",
	}
	if !hasAPIRule(step.ACLPost.Egress, want) {
		t.Fatalf("missing egress_allow rule in create payload: %+v", step.ACLPost.Egress)
	}
	for _, r := range step.ACLPost.Ingress {
		if r.Destination == "10.250.0.0/24" && r.Source == "192.0.2.10/32" {
			t.Fatalf("egress_allow must not add an ingress counterpart (stateful ACL): %+v", step.ACLPost.Ingress)
		}
	}
}

// TestComputeNetworks_EgressAllowUpdateAndNoop pins idempotence and the
// removal tightening signal.
func TestComputeNetworks_EgressAllowUpdateAndNoop(t *testing.T) {
	live := seedNetworkState(t, egressConfig(false))
	np := computeNetworks(t, egressConfig(true), live)
	step := findACLStep(np, "lxm-workersbr0", "update_acl")
	if step == nil {
		t.Fatalf("expected update_acl when the grant is added, got %+v", np.Steps)
	}
	if step.Tightened {
		t.Fatalf("adding an allow must be a widening, not tightening: %+v", step)
	}

	// Seed the live state with the new rule, then re-plan: zero changes.
	live = seedNetworkState(t, egressConfig(true))
	np = computeNetworks(t, egressConfig(true), live)
	if step := findACLStep(np, "lxm-workersbr0", "update_acl"); step != nil {
		t.Fatalf("expected no ACL update on a converged plan, got %+v", step)
	}

	// Removing the grant must tighten the ACL.
	live = seedNetworkState(t, egressConfig(true))
	np = computeNetworks(t, egressConfig(false), live)
	step = findACLStep(np, "lxm-workersbr0", "update_acl")
	if step == nil || !step.Tightened {
		t.Fatalf("removing an egress allow must tighten the ACL, got %+v", step)
	}
	foundRemoved := false
	for _, d := range step.Diff {
		if d.Field == "egress.removed" && strings.Contains(d.Old.(string), "192.0.2.10/32") {
			foundRemoved = true
		}
	}
	if !foundRemoved {
		t.Fatalf("expected an egress.removed diff naming the destination, got %+v", step.Diff)
	}
}
