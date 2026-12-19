package plan

import (
	"slices"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/provider"
)

// diffProviderConfig compares the explicit config: passthrough with the live
// instance. Only keys lxm claimed (marker) are removed when they disappear from
// the manifest; unmarked live keys are adopted values and are never touched
// unless the manifest now declares them.
func diffProviderConfig(manifest *config.Config, live *InstanceSnapshot) []FieldDiff {
	if live == nil {
		return nil
	}
	desired := manifest.Config
	oldKeys := config.OldProviderConfigKeys(live.Config)
	oldManaged := make(map[string]bool, len(oldKeys))
	names := make([]string, 0, len(desired)+len(oldKeys))
	for _, key := range oldKeys {
		oldManaged[key] = true
		names = append(names, key)
	}
	for key := range desired {
		if !oldManaged[key] {
			names = append(names, key)
		}
	}
	slices.Sort(names)

	var diffs []FieldDiff
	for _, key := range names {
		want, wanted := desired[key]
		got, exists := live.Config[key]
		switch {
		case wanted && (!exists || got != want):
			diffs = append(diffs, FieldDiff{Field: "config[" + key + "]", Old: live.Config[key], New: want})
		case wanted && !oldManaged[key] && exists && got == want:
			// Adoption: claim an already-matching live value so a later
			// removal from the manifest can retire it. This is an
			// ownership-only update (the value is unchanged).
			diffs = append(diffs, FieldDiff{Field: "config[" + key + "].owned", Old: false, New: true})
		case !wanted && oldManaged[key] && exists:
			diffs = append(diffs, FieldDiff{Field: "config[" + key + "]", Old: got, New: nil})
		}
	}
	return diffs
}

// applyProviderConfigToCreate writes the manifest config and ownership marker
// into a create payload. lxm-managed keys are validated elsewhere.
func applyProviderConfigToCreate(post *provider.InstanceCreateRequest, manifest *config.Config) {
	if post.Config == nil {
		post.Config = make(map[string]string)
	}
	for key, value := range manifest.Config {
		post.Config[key] = value
	}
	if len(manifest.Config) > 0 {
		post.Config[config.ProviderConfigMarker] = joinConfigKeys(config.DesiredProviderConfigKeys(manifest.Config))
	}
}

// applyProviderConfigToPut removes previously-managed keys that disappeared
// from the manifest, writes the desired values, and maintains the marker.
func applyProviderConfigToPut(put *provider.InstanceUpdateRequest, live *InstanceSnapshot, manifest *config.Config) {
	if put.Config == nil {
		put.Config = make(map[string]string)
	}
	oldKeys := config.OldProviderConfigKeys(live.Config)
	for _, key := range oldKeys {
		if _, keep := manifest.Config[key]; !keep {
			delete(put.Config, key)
		}
	}
	for key, value := range manifest.Config {
		put.Config[key] = value
	}
	delete(put.Config, config.ProviderConfigMarker)
	if len(manifest.Config) > 0 {
		put.Config[config.ProviderConfigMarker] = joinConfigKeys(config.DesiredProviderConfigKeys(manifest.Config))
	}
}

func joinConfigKeys(keys []string) string {
	out := ""
	for i, key := range keys {
		if i > 0 {
			out += ","
		}
		out += key
	}
	return out
}
