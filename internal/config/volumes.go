package config

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
)

var volumeNameRE = regexp.MustCompile(VolumeNameRegexp)

// mergeVolumes merges the fleet-scoped volume registry within an include chain
// (overlay wins per name), mirroring image_remotes.
func mergeVolumes(base, overlay map[string]VolumeConfig) map[string]VolumeConfig {
	if len(base) == 0 && len(overlay) == 0 {
		return nil
	}
	res := make(map[string]VolumeConfig, len(base)+len(overlay))
	for name, v := range base {
		res[name] = cloneVolume(v)
	}
	for name, v := range overlay {
		res[name] = cloneVolume(v)
	}
	return res
}

func cloneVolume(v VolumeConfig) VolumeConfig {
	if v.Shift != nil {
		s := *v.Shift
		v.Shift = &s
	}
	return v
}

// validateVolumeRegistry applies structural checks to the volume registry.
func validateVolumeRegistry(volumes map[string]VolumeConfig) error {
	for name, v := range volumes {
		if !volumeNameRE.MatchString(name) {
			return fmt.Errorf("volume %q: invalid name (must match %s)", name, VolumeNameRegexp)
		}
		if v.Source == "" {
			return fmt.Errorf("volume %q: source is required", name)
		}
		if !path.IsAbs(v.Source) {
			return fmt.Errorf("volume %q: source %q must be absolute", name, v.Source)
		}
		if v.Scope != "" && strings.TrimSpace(v.Scope) == "" {
			return fmt.Errorf("volume %q: scope must not be blank", name)
		}
	}
	return nil
}

// volumeDefinitionsEqual compares two volume entries semantically, ignoring
// the load-time tilde marker.
func volumeDefinitionsEqual(a, b VolumeConfig) bool {
	a.SourceTilde = false
	b.SourceTilde = false
	as, bs := true, true
	if a.Shift != nil {
		as = *a.Shift
	}
	if b.Shift != nil {
		bs = *b.Shift
	}
	return a.Source == b.Source && a.Readonly == b.Readonly && a.Recursive == b.Recursive &&
		as == bs && a.Scope == b.Scope
}

// ValidateFleetVolumes rejects the same volume name being declared with
// different definitions across manifest trees in one invocation. Identical
// duplicates (the normal base-include case) are allowed.
func ValidateFleetVolumes(configs []*Config) error {
	type origin struct {
		file string
		vol  VolumeConfig
	}
	seen := make(map[string]origin)
	for _, conf := range configs {
		if conf == nil {
			continue
		}
		for name, vol := range conf.Volumes {
			if prev, ok := seen[name]; ok {
				if !volumeDefinitionsEqual(prev.vol, vol) {
					return fmt.Errorf("volume %q is declared with different definitions in %q and %q", name, prev.file, conf.ConfigFile)
				}
				continue
			}
			seen[name] = origin{file: conf.ConfigFile, vol: vol}
		}
	}
	return nil
}

func containsGroup(groups []string, scope string) bool {
	return slices.Contains(groups, scope)
}

// pathWithin reports whether source is root itself or a descendant of root.
func pathWithin(source, root string) bool {
	cleanSource := path.Clean(source)
	cleanRoot := path.Clean(root)
	if cleanSource == cleanRoot {
		return true
	}
	return strings.HasPrefix(cleanSource, cleanRoot+"/")
}

// ResolveVolumeMounts resolves mount volume references and enforces tenant
// scope (issue #60). It is idempotent and called after include merging and
// again from Validate for programmatic configs. It also blocks a literal mount
// source that falls under a scoped volume's root unless the instance carries
// that volume's group, which closes the cross-tenant typo even before every
// manifest has adopted volume references.
func ResolveVolumeMounts(conf *Config) error {
	if conf == nil {
		return nil
	}
	if err := validateVolumeRegistry(conf.Volumes); err != nil {
		return err
	}
	groups := fmt.Sprintf("%v", conf.Groups)
	for i := range conf.Mounts {
		m := &conf.Mounts[i]
		if m.Volume != "" {
			if m.Source != "" || m.Readonly || m.Recursive || m.Shift != nil {
				return fmt.Errorf("mount %d (%s): a volume reference cannot set source/readonly/recursive/shift; policy comes from volumes.%s", i, m.Path, m.Volume)
			}
			vol, ok := conf.Volumes[m.Volume]
			if !ok {
				return fmt.Errorf("instance %q mount %d: volume %q is not declared in this manifest's volumes: registry", conf.Name, i, m.Volume)
			}
			if vol.Scope != "" && !containsGroup(conf.Groups, vol.Scope) {
				return fmt.Errorf("instance %q (groups: %s) mounts volume %q declared for scope %q", conf.Name, groups, m.Volume, vol.Scope)
			}
			m.Source = vol.Source
			m.SourceTilde = vol.SourceTilde
			m.Readonly = vol.Readonly
			m.Recursive = vol.Recursive
			m.Shift = vol.Shift
			// The resolved Config carries a concrete mount (volume identity is
			// authoring metadata); clearing it keeps the strict resolved CUE
			// schema unambiguous and plan/diff provider-shaped.
			m.Volume = ""
			continue
		}
		if m.Source == "" {
			continue // structural validation reports the missing field
		}
		cleanSource := path.Clean(m.Source)
		for name, vol := range conf.Volumes {
			if vol.Scope == "" || !pathWithin(cleanSource, vol.Source) {
				continue
			}
			if !containsGroup(conf.Groups, vol.Scope) {
				return fmt.Errorf("instance %q (groups: %s) mount %d: source %q is under volume %q declared for scope %q; reference the volume or use the matching group", conf.Name, groups, i, m.Source, name, vol.Scope)
			}
		}
	}
	return nil
}

// SharedWritableMountWarnings returns deterministic advisory warnings when two
// or more distinct selected instances mount the same source read-write
// (issue #60, secondary request). It is advisory only: shared writable mounts
// are valid and often intentional.
func SharedWritableMountWarnings(configs []*Config) []string {
	type entry struct {
		instances map[string]bool
	}
	bySource := make(map[string]*entry)
	for _, conf := range configs {
		if conf == nil || conf.Status == "absent" {
			continue
		}
		for _, m := range conf.Mounts {
			if m.Source == "" || m.Readonly {
				continue
			}
			e, ok := bySource[m.Source]
			if !ok {
				e = &entry{instances: make(map[string]bool)}
				bySource[m.Source] = e
			}
			e.instances[conf.Name] = true
		}
	}
	sources := make([]string, 0, len(bySource))
	for source, e := range bySource {
		if len(e.instances) > 1 {
			sources = append(sources, source)
		}
	}
	sort.Strings(sources)
	warnings := make([]string, 0, len(sources))
	for _, source := range sources {
		names := make([]string, 0, len(bySource[source].instances))
		for name := range bySource[source].instances {
			names = append(names, name)
		}
		sort.Strings(names)
		warnings = append(warnings, fmt.Sprintf("instances %s mount %q read-write; concurrent writes are not coordinated by the filesystem", strings.Join(names, ", "), source))
	}
	return warnings
}
