package plan

import (
	"slices"
	"strings"

	"github.com/aiyor/lxm/internal/config"
)

// containerRestartRequiredConfigKeys lists provider config keys whose live
// effect is only applied when the container starts. Changing one of them on a
// running container is accepted by LXD/Incus but leaves the running container
// on the old runtime configuration until it restarts (issue #69).
//
// Evidence and scope:
//
//   - raw.lxc: re-validated on update but only applied to the container config
//     generated at start.
//   - raw.idmap, security.privileged, security.idmap.*: the idmap is regenerated
//     at start; the daemon records the pending map in volatile.idmap.next while
//     the running namespace keeps the old map (verified live on LXD 5.21.11).
//   - security.syscalls.*, security.seccomp, raw.seccomp: the seccomp policy is
//     generated in startCommon().
//   - security.nesting: adds start-time mount entries (dev/.lxc/{proc,sys});
//     the AppArmor profile portion is reloaded live, but the runtime effect is
//     not complete until restart.
//   - environment.*: written into the container's LXC config
//     (lxc.environment) in initLXC only; the exec API takes its environment
//     from the caller, so running processes keep the old set.
//   - limits.kernel.*: rlimits written at start (lxc.prlimit.*).
//   - linux.sysctl.*: sysctls applied to the container namespace at start.
//
// Excluded on purpose:
//   - raw.apparmor is hot-applied: both LXD and Incus reload the container
//     AppArmor profile inside their live-update loop (verified live on LXD
//     5.21.11: a new deny rule took effect immediately). Restarting for it
//     would be a false positive.
//   - limits.*, environment.*, boot.*, user.* and the remaining security.* keys
//     are live-applied or pure metadata in both providers.
//
// Unknown keys not listed here keep the pre-#69 behaviour (no restart) rather
// than guessing: a wrong restart is disruptive, and the classification is
// additive so new keys can be verified and added deliberately.
var containerRestartRequiredConfigKeys = []string{
	"raw.lxc",
	"raw.idmap",
	"raw.seccomp",
	"security.privileged",
	"security.nesting",
	"security.seccomp",
	"security.idmap.",
	"security.syscalls.",
	"environment.",
	"limits.kernel.",
	"linux.sysctl.",
}

// containerHotAppliedConfigKeys lists the runtime-affecting key families that
// both providers apply to a running container (or that are pure metadata), so a
// change must not be flagged as restart-required *or* as unclassified risk.
var containerHotAppliedConfigKeys = []string{
	"raw.apparmor",         // AppArmor profile reloaded in the live-update loop
	"security.devlxd",      // LXD: /dev/lxd mount toggled live
	"security.guestapi",    // Incus: /dev/incus mount toggled live
	"security.protection.", // enforced by the API guard, no runtime state
	"security.tags",        // metadata only
	"limits.",              // cgroup limits (but limits.kernel. is matched above)
	"boot.",                // metadata read live
	"user.",                // metadata only
}

// restartRequiredContainerConfigKey reports whether a provider config key's
// live effect requires a container restart.
func restartRequiredContainerConfigKey(key string) bool {
	for _, candidate := range containerRestartRequiredConfigKeys {
		if strings.HasSuffix(candidate, ".") {
			if strings.HasPrefix(key, candidate) {
				return true
			}
			continue
		}
		if key == candidate {
			return true
		}
	}
	return false
}

// RestartRequiredContainerConfigKeys returns the sorted unique provider config
// keys among the diffs whose live effect requires a container restart.
// Ownership-only diffs ("config[key].owned") are ignored: the value already
// matches the live state, so nothing is pending. Removals and value changes
// both count.
func RestartRequiredContainerConfigKeys(diffs []FieldDiff) []string {
	var keys []string
	for _, d := range diffs {
		key, ok := strings.CutPrefix(d.Field, "config[")
		if !ok || !strings.HasSuffix(key, "]") {
			continue
		}
		key = strings.TrimSuffix(key, "]")
		if key == "" || !restartRequiredContainerConfigKey(key) {
			continue
		}
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}

// hasContainerConfigRestartDiff reports whether any diff changes a provider
// config key that requires a container restart.
func hasContainerConfigRestartDiff(diffs []FieldDiff) bool {
	return len(RestartRequiredContainerConfigKeys(diffs)) > 0
}

// isContainerManifest reports whether the manifest declares a container. The
// zero value ("") and "container" both mean container: type is normalised by
// config.Validate, and the reconciler's default is a container.
func isContainerManifest(manifest *config.Config) bool {
	return manifest.Type == "" || manifest.Type == "container"
}

// restartRequiredConfigWarning renders the deterministic advisory that names
// the changed restart-required keys (issue #69). It is emitted as a plan
// warning so text output (unless --quiet-warnings) and the JSON warnings[]
// array both carry the reason for the scheduled restart.
func restartRequiredConfigWarning(instance string, keys []string) string {
	return "instance \"" + instance + "\": config " + strings.Join(keys, ", ") +
		" requires a container restart to take effect; plan schedules a restart"
}

// IdmapRestartPending reports whether the provider has recorded a pending
// idmap change for the (running) instance: the daemon keeps the live namespace
// on volatile.idmap.current and applies volatile.idmap.next at the next start.
// This lets `plan` warn about a restart that older lxm versions (or an
// out-of-band `lxc config set`) left un-applied even though the desired and
// live *config* now match — the "0 noop but stale runtime" trap of issue #69.
func IdmapRestartPending(live *InstanceSnapshot) bool {
	if live == nil || live.Config == nil {
		return false
	}
	current := strings.TrimSpace(live.Config["volatile.idmap.current"])
	next := strings.TrimSpace(live.Config["volatile.idmap.next"])
	if current == "" && next == "" {
		return false
	}
	return current != next
}

// pendingIdmapWarning renders the advisory for an already-recorded idmap
// change that has not been applied to the running container.
func pendingIdmapWarning(instance string) string {
	return "instance \"" + instance + "\": the provider reports a pending idmap change " +
		"(volatile.idmap.next differs from volatile.idmap.current); restart the container " +
		"for it to take effect — lxm cannot restart a config-converged instance in place"
}

// unclassifiedRestartRiskConfigKeys returns sorted unique changed config keys
// that affect runtime configuration but are neither classified as hot-applied
// nor as restart-required (issue #69 review). For these lxm does not guess a
// restart; it warns that a provider might apply them only at start.
func unclassifiedRestartRiskConfigKeys(diffs []FieldDiff) []string {
	var keys []string
	for _, d := range diffs {
		key, ok := strings.CutPrefix(d.Field, "config[")
		if !ok || !strings.HasSuffix(key, "]") {
			continue
		}
		key = strings.TrimSuffix(key, "]")
		if key == "" || restartRequiredContainerConfigKey(key) || hotAppliedContainerConfigKey(key) {
			continue
		}
		// Only families whose stale value can mean stale runtime behaviour.
		if !strings.HasPrefix(key, "raw.") && !strings.HasPrefix(key, "security.") &&
			!strings.HasPrefix(key, "linux.") && !strings.HasPrefix(key, "limits.kernel.") &&
			!strings.HasPrefix(key, "environment.") {
			continue
		}
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}

// hotAppliedContainerConfigKey reports whether a provider config key's live
// effect is applied without a restart (or is pure metadata).
func hotAppliedContainerConfigKey(key string) bool {
	for _, candidate := range containerHotAppliedConfigKeys {
		if strings.HasSuffix(candidate, ".") {
			// limits.kernel.* is restart-required and is matched before this
			// function by restartRequiredContainerConfigKey.
			if strings.HasPrefix(key, candidate) {
				return true
			}
			continue
		}
		if key == candidate {
			return true
		}
	}
	return false
}
