package config

import (
	"fmt"
	"sort"
	"strings"
)

// providerConfigManagedKeys are the instance-config keys lxm owns. A manifest
// may not set them through config: because the plan/apply paths compute them
// from typed fields (prevents a silent fight with lxm's own reconciliation).
var providerConfigManagedKeys = map[string]bool{
	"limits.cpu":              true,
	"limits.memory":           true,
	"limits.disk":             true,
	"limits.memory.hugepages": true,
	"boot.mode":               true,
	"raw.qemu":                true,
	"security.secureboot":     true,
	"security.csm":            true,
	"user.user-data":          true,
	"user.network-config":     true,
	"user.lxm.managed":        true,
	"user.lxm.user":           true,
	"user.lxm.image":          true,
	"user.lxm.groups":         true,
	"user.lxm.config.keys":    true,
}

// validateProviderConfig rejects lxm-managed and provider-read-only keys, and
// malformed empty keys. Values are provider vocabulary and stay opaque.
func validateProviderConfig(cfg map[string]string) error {
	keys := make([]string, 0, len(cfg))
	for key := range cfg {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		value := cfg[key]
		if strings.TrimSpace(key) == "" {
			return fmt.Errorf("config: empty key is not allowed")
		}
		// The ownership marker stores keys comma-separated; keep the encoding
		// unambiguous rather than relying on provider key naming luck.
		if strings.ContainsAny(key, ",\n\r") {
			return fmt.Errorf("config: key %q must not contain commas or newlines", key)
		}
		if value == "" {
			return fmt.Errorf("config: key %q has an empty value; remove the key instead of setting it empty", key)
		}
		if providerConfigManagedKeys[key] {
			return fmt.Errorf("config: key %q is managed by lxm and cannot be set through the config block", key)
		}
		if strings.HasPrefix(key, "user.lxm.") {
			return fmt.Errorf("config: key %q is in the reserved user.lxm.* namespace", key)
		}
		if strings.HasPrefix(key, "volatile.") {
			return fmt.Errorf("config: key %q is provider-managed volatile state and cannot be set through the config block", key)
		}
		if strings.HasPrefix(key, "image.") {
			return fmt.Errorf("config: key %q is provider image metadata and cannot be set through the config block", key)
		}
	}
	return nil
}

// ProviderConfigMarker records which config: keys lxm wrote, so removing a key
// from the manifest removes it from the instance without touching adopted or
// provider-managed keys.
const ProviderConfigMarker = "user.lxm.config.keys"

// DesiredProviderConfigKeys returns the sorted manifest config keys.
func DesiredProviderConfigKeys(cfg map[string]string) []string {
	keys := make([]string, 0, len(cfg))
	for key := range cfg {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// OldProviderConfigKeys parses the ownership marker from a live config.
func OldProviderConfigKeys(live map[string]string) []string {
	raw := live[ProviderConfigMarker]
	if raw == "" {
		return nil
	}
	seen := make(map[string]bool)
	var keys []string
	for _, key := range strings.Split(raw, ",") {
		key = strings.TrimSpace(key)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
