package main

import (
	"context"
	"fmt"
	"slices"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/network"
	"github.com/aiyor/lxm/internal/plan"
	"github.com/aiyor/lxm/internal/provider"
)

// hasOVNSupport reports whether the provider daemon supports OVN virtual switches.
func hasOVNSupport(svc provider.Driver) bool {
	return svc.HasExtension("network_ovn") || svc.HasExtension("network_ovn_nat") || svc.HasExtension("network_ovn_acl")
}

// computeNetworkPlan performs the fleet-scoped network reconciliation for an
// invocation: union of vswitches/network_policy across ALL loaded manifests
// (selector-scope invariant §7.2), extension gating (§7.5), live-state diff,
// and instance-NIC integrity checks (§4).
//
// Config/policy/union violations return exit code 3; a missing network_acl
// extension (with grouped vswitches declared) returns exit code 4.
func computeNetworkPlan(ctx context.Context, svc provider.Driver, loaded []*config.Config, netReconciler plan.NetworkReconciler) (*plan.NetworkPlan, []string, error) {
	fleet, err := network.Union(loaded)
	if err != nil {
		return nil, nil, &exitError{code: 3, err: err}
	}

	warnings := append([]string{}, fleet.Warnings...)

	hasGrouped := false
	hasOVN := false
	for _, vs := range fleet.VSwitches {
		if vs.Group != "" {
			hasGrouped = true
		}
		if vs.EffectiveType() == "ovn" {
			hasOVN = true
		}
	}

	live := &plan.NetworkLiveState{
		Networks: map[string]*provider.Network{},
		ACLs:     map[string]*provider.NetworkACL{},
	}

	// Fetch live networks/ACLs whenever the service exposes the network
	// surface: even a vswitch-less fleet needs the live network set so the
	// NIC unknown-parent check (§4) doesn't misfire on the stock lxdbr0 / incusbr0.
	if svc != nil {
		if hasOVN && !hasOVNSupport(svc) {
			return nil, nil, &exitError{code: 4, err: fmt.Errorf("server lacks the network_ovn extension; OVN virtual switches cannot be created")}
		}
		if hasGrouped && !svc.HasExtension("network_acl") {
			return nil, nil, &exitError{code: 4, err: fmt.Errorf("server lacks the network_acl extension; grouped vswitches cannot be policy-managed (needs provider with network ACL support)")}
		}
		// Live-state listing failures are fatal (exit 4): planning against
		// an empty live set would propose create steps for existing objects
		// and silently skip the adoption-refusal/foreign-ACL checks (§9).
		nets, err := svc.GetNetworks(ctx)
		if err != nil {
			return nil, nil, &exitError{code: 4, err: fmt.Errorf("listing provider networks: %w", err)}
		}
		for i := range nets {
			live.Networks[nets[i].Name] = &nets[i]
		}
		// The ACL listing is only meaningful (and only safe to call) when
		// the server actually has the network_acl extension; otherwise the
		// endpoint 404s and would turn every vswitch-less plan into exit 4.
		if svc.HasExtension("network_acl") {
			acls, err := svc.GetNetworkACLs(ctx)
			if err != nil {
				return nil, nil, &exitError{code: 4, err: fmt.Errorf("listing provider network ACLs: %w", err)}
			}
			for i := range acls {
				live.ACLs[acls[i].Name] = &acls[i]
			}
		}
		// Cluster shape drives the plan's two-phase staging surface
		// (issue #23, NETWORK-SPEC §8.6). Only bridge creates need it, so it
		// is probed lazily; discovery failures degrade to a single-node view
		// and never fail the plan.
		if needsClusterState(fleet, live.Networks) {
			populateClusterState(ctx, svc, live)
		}
	}

	np, err := netReconciler.ComputeNetworks(fleet, live)
	if err != nil {
		return nil, nil, &exitError{code: 3, err: err}
	}
	warnings = append(warnings, np.Warnings...)

	// Instance-NIC integrity (§4) against the FULL loaded fleet.
	liveNetNames := make(map[string]bool)
	liveNetTypes := make(map[string]string, len(live.Networks))
	for n, netInfo := range live.Networks {
		liveNetNames[n] = true
		if netInfo != nil {
			liveNetTypes[n] = netInfo.Type
		}
	}
	provType := resolveProviderType(nil, svc, loaded)
	nicWarnings, err := network.CheckInstancesWithProviderAndNetworkTypes(loaded, fleet, liveNetNames, liveNetTypes, provType)
	if err != nil {
		return nil, nil, &exitError{code: 3, err: err}
	}
	warnings = append(warnings, nicWarnings...)

	return np, warnings, nil
}

// needsClusterState reports whether the plan will create at least one bridge
// vswitch. Only bridge creation performs the two-phase member staging described
// in NETWORK-SPEC §8.6, so cluster discovery is skipped for OVN-only or already
// provisioned fleets (issue #23).
func needsClusterState(fleet *network.Fleet, liveNets map[string]*provider.Network) bool {
	if fleet == nil {
		return false
	}
	for _, vs := range fleet.VSwitches {
		if vs.Status == "absent" || vs.EffectiveType() == "ovn" {
			continue
		}
		if _, ok := liveNets[vs.Name]; !ok {
			return true
		}
	}
	return false
}

// populateClusterState fills the plan-time cluster shape used by the two-phase
// network staging surface (issue #23, NETWORK-SPEC §8.6). Cluster discovery is
// advisory: a provider that cannot answer the probe, or a transient API error,
// is treated as a single node and the plan still computes — the renderer simply
// omits the staging lines.
func populateClusterState(ctx context.Context, svc provider.Driver, live *plan.NetworkLiveState) {
	if svc == nil {
		return
	}
	clustered, err := svc.IsClustered(ctx)
	if err != nil || !clustered {
		return
	}
	members, err := svc.GetClusterMembers(ctx)
	if err != nil {
		return
	}
	names := make([]string, 0, len(members))
	for _, m := range members {
		names = append(names, m.ServerName)
	}
	slices.Sort(names)
	live.Clustered = true
	live.ClusterMembers = slices.Compact(names)
}
