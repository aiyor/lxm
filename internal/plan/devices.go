package plan

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/aiyor/lxm/internal/config"
)

// buildDeviceProps renders one manifest device (issue #59) as a provider
// device map. Only the fields lxm models are emitted; source defaults to path
// provider-side when omitted.
func buildDeviceProps(d config.DeviceConfig) map[string]string {
	props := map[string]string{
		"type": d.Type,
		"path": d.Path,
	}
	if d.Source != "" {
		props["source"] = d.Source
	}
	if d.Mode != "" {
		props["mode"] = d.Mode
	}
	if d.UID != nil {
		props["uid"] = strconv.Itoa(*d.UID)
	}
	if d.GID != nil {
		props["gid"] = strconv.Itoa(*d.GID)
	}
	if d.Required != nil {
		props["required"] = strconv.FormatBool(*d.Required)
	}
	return props
}

// canonicalDevice normalizes a desired/live Unix device for comparison:
// source defaults to path, required defaults to TRUE (Incus/LXD use
// IsTrueOrEmpty for this flag), and only managed keys participate (the
// provider may report computed keys such as major/minor).
func canonicalDevice(d config.DeviceConfig) config.DeviceConfig {
	out := config.DeviceConfig{
		Name: d.Name,
		Type: d.Type,
		Path: d.Path,
	}
	out.Source = d.Source
	if out.Source == "" {
		out.Source = out.Path
	}
	out.Mode = d.Mode
	if d.UID != nil {
		v := *d.UID
		out.UID = &v
	}
	if d.GID != nil {
		v := *d.GID
		out.GID = &v
	}
	required := true
	if d.Required != nil {
		required = *d.Required
	}
	out.Required = &required
	return out
}

func deviceConfigsEqual(a, b config.DeviceConfig) bool {
	a = canonicalDevice(a)
	b = canonicalDevice(b)
	if a.Type != b.Type || a.Path != b.Path || a.Source != b.Source || a.Mode != b.Mode {
		return false
	}
	if (a.UID == nil) != (b.UID == nil) || (a.UID != nil && *a.UID != *b.UID) {
		return false
	}
	if (a.GID == nil) != (b.GID == nil) || (a.GID != nil && *a.GID != *b.GID) {
		return false
	}
	if (a.Required == nil) != (b.Required == nil) || (a.Required != nil && *a.Required != *b.Required) {
		return false
	}
	return true
}

// getLiveDevices reconstructs manifest devices from live provider device maps
// whose key is in the reserved device- namespace.
func getLiveDevices(live *InstanceSnapshot) []config.DeviceConfig {
	if live == nil {
		return nil
	}
	out := make([]config.DeviceConfig, 0)
	for key, props := range live.Devices {
		if !strings.HasPrefix(key, config.DeviceDevicePrefix) {
			continue
		}
		name, _ := strings.CutPrefix(key, config.DeviceDevicePrefix)
		if name == "" {
			continue
		}
		d := config.DeviceConfig{
			Name:   name,
			Type:   props["type"],
			Path:   props["path"],
			Source: props["source"],
			Mode:   props["mode"],
		}
		if raw := props["uid"]; raw != "" {
			if v, err := strconv.Atoi(raw); err == nil {
				d.UID = &v
			}
		}
		if raw := props["gid"]; raw != "" {
			if v, err := strconv.Atoi(raw); err == nil {
				d.GID = &v
			}
		}
		if raw := props["required"]; raw != "" {
			if v, err := strconv.ParseBool(raw); err == nil {
				d.Required = &v
			}
		}
		out = append(out, d)
	}
	slices.SortFunc(out, func(a, b config.DeviceConfig) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// diffDevices compares desired manifest devices against live device-* devices
// and emits per-device FieldDiff entries, mirroring diffDisks/diffPorts. The
// reserved prefix is the ownership marker, so an unmanaged device cannot
// collide with a manifest device key.
func diffDevices(manifest *config.Config, live *InstanceSnapshot) []FieldDiff {
	desired := make(map[string]config.DeviceConfig, len(manifest.Devices))
	for _, d := range manifest.Devices {
		desired[d.Name] = d
	}
	liveByName := make(map[string]config.DeviceConfig)
	for _, d := range getLiveDevices(live) {
		liveByName[d.Name] = d
	}

	names := make([]string, 0, len(desired)+len(liveByName))
	for name := range desired {
		names = append(names, name)
	}
	for name := range liveByName {
		if _, ok := desired[name]; !ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)

	diffs := make([]FieldDiff, 0)
	for _, name := range names {
		want, desiredExists := desired[name]
		got, liveExists := liveByName[name]
		switch {
		case !liveExists:
			diffs = append(diffs, FieldDiff{Field: fmt.Sprintf("devices[%s]", name), Old: nil, New: want})
		case !desiredExists:
			diffs = append(diffs, FieldDiff{Field: fmt.Sprintf("devices[%s]", name), Old: got, New: nil})
		case !deviceConfigsEqual(got, want):
			diffs = append(diffs, FieldDiff{Field: fmt.Sprintf("devices[%s]", name), Old: got, New: want})
		}
	}
	return diffs
}
