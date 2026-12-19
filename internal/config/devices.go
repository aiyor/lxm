package config

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
)

var deviceNameRE = regexp.MustCompile(DeviceNameRegexp)

// DeviceDevicePrefix is the reserved provider device-key namespace for
// manifest devices (issue #59): manifest name "kvm" becomes provider key
// "device-kvm". The prefix is lxm-owned, like mount*/disk-*/proxy-*/socket-*.
const DeviceDevicePrefix = "device-"

// DeviceKey maps a manifest device name to its provider device key.
func DeviceKey(name string) string { return DeviceDevicePrefix + name }

// mergeDevicesByName merges two device layers by manifest name (whole-entry
// replacement), mirroring disks/ports/sockets. Duplicate names within one
// layer are authoring errors.
func mergeDevicesByName(base, overlay []DeviceConfig) ([]DeviceConfig, error) {
	if err := validateDeviceLayer(base); err != nil {
		return nil, err
	}
	if err := validateDeviceLayer(overlay); err != nil {
		return nil, err
	}
	res := make([]DeviceConfig, 0, len(base)+len(overlay))
	index := make(map[string]int, len(base)+len(overlay))
	for _, d := range base {
		index[d.Name] = len(res)
		res = append(res, cloneDevice(d))
	}
	for _, d := range overlay {
		if i, ok := index[d.Name]; ok {
			res[i] = cloneDevice(d)
			continue
		}
		index[d.Name] = len(res)
		res = append(res, cloneDevice(d))
	}
	return res, nil
}

// validateDeviceLayer rejects duplicate names inside one authored list.
func validateDeviceLayer(devices []DeviceConfig) error {
	seen := make(map[string]bool, len(devices))
	for _, d := range devices {
		if seen[d.Name] {
			return fmt.Errorf("duplicate device name %q", d.Name)
		}
		seen[d.Name] = true
	}
	seenPaths := make(map[string]string, len(devices))
	for _, d := range devices {
		clean := filepath.Clean(d.Path)
		if prev, ok := seenPaths[clean]; ok {
			return fmt.Errorf("devices %q and %q share path %q", prev, d.Name, clean)
		}
		seenPaths[clean] = d.Name
	}
	return nil
}

func cloneDevice(d DeviceConfig) DeviceConfig {
	if d.UID != nil {
		v := *d.UID
		d.UID = &v
	}
	if d.GID != nil {
		v := *d.GID
		d.GID = &v
	}
	if d.Required != nil {
		v := *d.Required
		d.Required = &v
	}
	return d
}

func removeDevicesByName(devices []DeviceConfig, remove []string) ([]DeviceConfig, error) {
	for _, name := range remove {
		idx := slices.IndexFunc(devices, func(d DeviceConfig) bool { return d.Name == name })
		if idx < 0 {
			return nil, fmt.Errorf("remove.devices: name %q matched no device", name)
		}
		devices = slices.Delete(devices, idx, idx+1)
	}
	return devices, nil
}

// validateDeviceConfig applies the structural (co-location-free) checks that
// hold for any provider. Existence and usability of the host node are member
// state and deliberately left to the provider (issue #59).
func validateDeviceConfig(i int, d DeviceConfig) error {
	if !deviceNameRE.MatchString(d.Name) {
		return fmt.Errorf("device %d: invalid name %q (must match %s)", i, d.Name, DeviceNameRegexp)
	}
	if d.Type != "unix-char" && d.Type != "unix-block" {
		return fmt.Errorf("device %q: unsupported type %q (supported: unix-char, unix-block)", d.Name, d.Type)
	}
	if d.Path == "" {
		return fmt.Errorf("device %q: path is required", d.Name)
	}
	cleanPath := filepath.Clean(d.Path)
	if !filepath.IsAbs(d.Path) || cleanPath == "/" {
		return fmt.Errorf("device %q: path %q must be an absolute, non-root container path", d.Name, d.Path)
	}
	if d.Source != "" {
		if !filepath.IsAbs(d.Source) {
			return fmt.Errorf("device %q: source %q must be an absolute host path", d.Name, d.Source)
		}
	}
	if d.UID != nil && *d.UID < 0 {
		return fmt.Errorf("device %q: uid must be >= 0", d.Name)
	}
	if d.GID != nil && *d.GID < 0 {
		return fmt.Errorf("device %q: gid must be >= 0", d.Name)
	}
	return nil
}

// validateDevices applies device structural checks and duplicate detection.
func validateDevices(devices []DeviceConfig) error {
	seen := make(map[string]bool, len(devices))
	for i, d := range devices {
		if err := validateDeviceConfig(i, d); err != nil {
			return err
		}
		if seen[d.Name] {
			return fmt.Errorf("duplicate device name %q", d.Name)
		}
		seen[d.Name] = true
	}
	seenPaths := make(map[string]string, len(devices))
	for _, d := range devices {
		clean := filepath.Clean(d.Path)
		if prev, ok := seenPaths[clean]; ok {
			return fmt.Errorf("devices %q and %q share path %q", prev, d.Name, clean)
		}
		seenPaths[clean] = d.Name
	}
	return nil
}
