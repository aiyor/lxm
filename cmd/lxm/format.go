package main

import (
	"maps"
	"slices"
	"strings"
)

// formatKeyValues renders a config map deterministically for plan output, e.g.
// "bridge.driver=openvswitch ipv4.address=10.30.30.1/24".
func formatKeyValues(values map[string]string) string {
	keys := slices.Sorted(maps.Keys(values))
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+values[k])
	}
	return strings.Join(parts, " ")
}
