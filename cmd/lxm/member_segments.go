package main

import (
	"fmt"
	"sort"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/network"
	"github.com/aiyor/lxm/internal/plan"
)

// memberSegmentPlacementWarnings reports manifest declarations or live
// instances that place a workload on a different cluster member than the home of
// the vswitch it attaches to (issue #45). The segment's subnet is routed to its
// home member, so an instance placed elsewhere would send that segment's
// traffic to the wrong host direction; the declaration cannot work as written.
//
// It covers both the live surface (an existing instance on the wrong member,
// including profile-expanded devices and `parent:` NICs) and the desired
// surface (a manifest declaring `target:` on a non-home member before the
// instance exists — the most common mistake, which no InstanceSnapshot can
// reveal yet).
//
// It is advisory (a warning, never an error): placement is a scheduling
// property of the provider and lxm does not move instances.
func memberSegmentPlacementWarnings(loaded []*config.Config, live map[string]*plan.InstanceSnapshot) []string {
	fleet, err := network.Union(loaded)
	if err != nil || fleet == nil {
		return nil
	}
	homed := make(map[string]string)
	for _, vs := range fleet.VSwitches {
		if vs.Status == "absent" || vs.Member == "" || vs.Subnet == nil {
			continue
		}
		homed[vs.Name] = vs.Member
	}
	if len(homed) == 0 {
		return nil
	}

	var warnings []string
	warnedInstances := make(map[string]bool)
	warn := func(instance, location, device, parent, home string) {
		if warnedInstances[instance] {
			return
		}
		warnedInstances[instance] = true
		warnings = append(warnings, fmt.Sprintf(
			"instance %q is on cluster member %q but its NIC %q attaches to vswitch %q, which is homed on member %q; the segment is routed to its home member, so place the instance on %q (or remove member:)",
			instance, location, device, parent, home, home))
	}

	// 1. Desired placement: a manifest target that is not the home member.
	// Base manifests have no name; a target only matters for the instance a
	// manifest defines.
	for _, conf := range loaded {
		if conf == nil || conf.Name == "" || conf.Target == "" {
			continue
		}
		for i, net := range conf.Networks {
			home, ok := homed[net.Parent]
			if !ok || conf.Target == home {
				continue
			}
			warn(conf.Name, conf.Target, fmt.Sprintf("networks[%d]", i), net.Parent, home)
		}
	}

	// 2. Live placement: an existing instance whose NIC (device or
	// profile-expanded device) attaches to a member-homed segment.
	names := make([]string, 0, len(live))
	for name := range live {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		inst := live[name]
		if inst == nil || inst.Location == "" {
			continue
		}
		// ExpandedDevices is the profile-resolved view and is authoritative
		// when present; Devices is the local-only fallback.
		devices := inst.ExpandedDevices
		if len(devices) == 0 {
			devices = inst.Devices
		}
		deviceNames := make([]string, 0, len(devices))
		for deviceName := range devices {
			deviceNames = append(deviceNames, deviceName)
		}
		sort.Strings(deviceNames)
		for _, deviceName := range deviceNames {
			props := devices[deviceName]
			if props["type"] != "nic" {
				continue
			}
			parent := props["network"]
			if parent == "" {
				parent = props["parent"]
			}
			home, ok := homed[parent]
			if !ok || inst.Location == home {
				continue
			}
			warn(inst.Name, inst.Location, deviceName, parent, home)
		}
	}
	return warnings
}

// memberSegmentHomeMembers returns the deterministic set of cluster members that
// home at least one live (status: present) member-homed vswitch. The home member
// is route-plane topology, not an arbitrary host: it carries no derived override
// route, but it must be observed so a stale override route left there by a
// previous home (re-home) is detected, and it must be probed for forwarding
// because it forwards the segment's traffic (issue #45 / R2-P2-3 / R3 P1).
func memberSegmentHomeMembers(loaded []*config.Config) []string {
	fleet, err := network.Union(loaded)
	if err != nil || fleet == nil {
		return nil
	}
	seen := make(map[string]bool, len(fleet.VSwitches))
	for _, vs := range fleet.VSwitches {
		if vs.Status == "absent" || vs.Member == "" {
			continue
		}
		seen[vs.Member] = true
	}
	homes := make([]string, 0, len(seen))
	for member := range seen {
		homes = append(homes, member)
	}
	sort.Strings(homes)
	return homes
}
