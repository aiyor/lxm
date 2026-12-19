package config

import (
	"fmt"

	"gopkg.in/yaml.v3"
)

// validateLegacyNewFeatureFields rejects the new security-relevant top-level
// blocks in non-v2 manifests. The v1 compat decoder ignores unknown keys, so a
// v1 manifest carrying a misspelled volumes:/devices:/config: block would pass
// with the feature silently absent (fail-open, especially for #60 scope).
func validateLegacyNewFeatureFields(doc *yaml.Node) error {
	root := doc
	if doc.Kind == yaml.DocumentNode && len(doc.Content) > 0 {
		root = doc.Content[0]
	}
	if root.Kind != yaml.MappingNode {
		return nil
	}
	blocked := map[string]bool{"volumes": true, "devices": true, "config": true}
	for i := 0; i+1 < len(root.Content); i += 2 {
		key := root.Content[i].Value
		if blocked[key] {
			return fmt.Errorf("CONFIG_ERROR: top-level %q requires schema: lxm/config/v2; run lxm compile to migrate this manifest", key)
		}
	}
	return nil
}
