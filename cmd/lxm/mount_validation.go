package main

import (
	"context"
	"fmt"
	"os"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/provider"
)

// Mount-source validation placement (issue #53).
//
// A mount source is a path on the machine that will run the instance, not on
// the machine running lxm. The old check always ran os.Stat on the lxm host,
// which is correct only for a local, untargeted daemon; for a remote endpoint,
// a cluster target, or a scheduler-placed instance it rejected valid manifests
// (and could validate against the wrong machine). The placement decision below
// is deliberately conservative: validate only when the placement host is
// provably this machine; otherwise skip the stat and emit a plan warning, so
// the provider remains the final authority and the operator knows what was not
// checked.

// mountPlacement describes whether mount sources can be validated on this host
// for one invocation.
type mountPlacement struct {
	validateLocally bool
	// reason explains why the validation was skipped; it is embedded in the
	// per-mount warning. Empty when validateLocally is true.
	reason string
}

// resolveMountPlacement decides whether mount sources can be checked locally
// for the invocation's selected manifests.
//
// Placement is invocation-wide (target:/--target), not per instance, so one
// decision applies to every mount in the fleet:
//
//   - no provider (offline plan): unknown, skip;
//   - remote provider endpoint: the placement host is not this machine, skip;
//   - local endpoint, targeted at this machine's member: validate;
//   - local endpoint, targeted at another member: skip;
//   - local endpoint, untargeted on a standalone daemon: validate;
//   - local endpoint, untargeted on a cluster: the provider scheduler chooses
//     the member, skip.
func resolveMountPlacement(ctx context.Context, svc provider.Driver, opts *cmdOptions, configs []*config.Config) mountPlacement {
	if svc == nil {
		return mountPlacement{reason: "the placement host is unknown because no provider is available (offline plan)"}
	}
	if !svc.IsLocalEndpoint() {
		return mountPlacement{reason: "lxm is connected to a remote provider endpoint, so the placement host is not this machine"}
	}

	target := ""
	if opts != nil {
		target = opts.target
	}
	if target == "" {
		for _, conf := range configs {
			if conf != nil && conf.Target != "" {
				target = conf.Target
				break
			}
		}
	}
	if driverTarget := svc.TargetNode(); driverTarget != "" {
		target = driverTarget // authoritative: --target / UseTarget
	}

	if target != "" {
		// A targeted driver's LocalMemberName is the daemon's target, not "the
		// machine lxm runs on" (the same provenance trap the host-route
		// resolver guards against in #46/#51). Do not trust it for local
		// validation, even when it happens to equal the target name.
		return mountPlacement{reason: fmt.Sprintf(
			"this invocation is targeted at cluster member %q, so the provider cannot identify the machine running lxm; validate on the member itself or omit target: on a local deployment", target)}
	}

	clustered, clusterErr := svc.IsClustered(ctx)
	if clusterErr != nil {
		return mountPlacement{reason: "the provider's cluster state could not be read, so the placement host is unknown"}
	}
	if clustered {
		return mountPlacement{reason: "the provider scheduler chooses the instance's cluster member; add target: (or run lxm on that member) to validate mount sources locally"}
	}
	// Standalone local daemon: the instance runs on this machine.
	return mountPlacement{validateLocally: true}
}

// validateFleetMountSources validates mount sources for the selected instance
// manifests. On a provably local placement a missing source is a CONFIG_ERROR
// (exit 3); otherwise the declaration is left to the provider and a warning is
// returned so plan output says the path was not checked here.
func validateFleetMountSources(configs []*config.Config, placement mountPlacement) ([]string, error) {
	var warnings []string
	seen := make(map[string]bool)
	for _, conf := range configs {
		if conf == nil || len(conf.Mounts) == 0 {
			continue
		}
		// A deleted instance does not use its mounts; structural validation is
		// enough and deletion must remain possible from a non-member machine.
		if conf.Status == "absent" {
			continue
		}
		if placement.validateLocally {
			if err := conf.ValidateMountSources(func(source string) error {
				_, statErr := os.Stat(source)
				return statErr
			}); err != nil {
				attribution := conf.ConfigFile
				if attribution == "" {
					attribution = conf.Name
				}
				return nil, &exitError{code: 3, err: fmt.Errorf("config validation %q: %w", attribution, err)}
			}
			continue
		}
		for i := range conf.Mounts {
			mount := &conf.Mounts[i]
			if mount.Source == "" {
				continue
			}
			var warning string
			if mount.SourceTilde {
				warning = fmt.Sprintf(
					"mount source %q of instance %q was authored with ~ and expanded on the machine running lxm; %s — use a member-absolute source path for a remote/cluster placement",
					mount.Source, conf.Name, placement.reason)
			} else {
				warning = fmt.Sprintf(
					"mount source %q of instance %q was not validated: %s; ensure the path exists on the host that runs the instance",
					mount.Source, conf.Name, placement.reason)
			}
			key := conf.Name + "\x00" + mount.Source
			if seen[key] {
				continue
			}
			seen[key] = true
			warnings = append(warnings, warning)
		}
	}
	return warnings, nil
}
