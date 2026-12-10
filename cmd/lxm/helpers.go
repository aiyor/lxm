package main

import (
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

func discoverYAMLFiles(target string, includeHidden bool, logger *slog.Logger) ([]string, error) {
	info, err := os.Stat(target)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return []string{target}, nil
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".yaml") && !strings.HasSuffix(name, ".yml") {
			continue
		}
		if strings.HasPrefix(name, "_") && !includeHidden {
			if logger != nil {
				logSkippedBaseFile(logger, filepath.Join(target, name), name)
			}
			continue
		}
		files = append(files, filepath.Join(target, name))
	}
	return files, nil
}

// logSkippedBaseFile reports one `_`-prefixed file that directory discovery
// left out (issue #24). A valid base is expected to be skipped — leaves pull it
// in through include:, so it only needs a DEBUG note. A `_` file that is not a
// base gets the actionable WARN; an unreadable/unparseable one keeps the
// generic WARN because it cannot be classified.
func logSkippedBaseFile(logger *slog.Logger, path, name string) {
	probe, err := probeManifestFile(path)
	if err != nil {
		logger.Warn("Skipping base config file; remove _ prefix or add 'base: true' if intended as an instance manifest", "file", name)
		return
	}
	if probe.Base {
		logger.Debug("Skipping valid base config file (not included by any manifest)", "file", name)
		return
	}
	logger.Warn("Skipping '_-prefixed config file that is not a base; add 'base: true' to the file and include: it from an instance manifest, or rename it without the '_' prefix", "file", name)
}

func hasAnyGroup(groups []string, targets []string) bool {
	for _, g := range groups {
		if slices.Contains(targets, g) {
			return true
		}
	}
	return false
}

// manifestProbe captures the minimal top-level keys needed to classify a YAML
// file during doctor's un-migrated scan.
type manifestProbe struct {
	Schema string `yaml:"schema"`
	Base   bool   `yaml:"base"`
	Name   string `yaml:"name"`
	Image  string `yaml:"image"`
}

// probeManifestFile lightly parses a YAML file's top-level manifest keys. It
// deliberately does not use config.LoadConfig, which requires a fully resolved
// manifest and therefore fails on base files (no name) by design — exactly the
// files doctor must not misreport as un-migrated.
func probeManifestFile(path string) (*manifestProbe, error) {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	var probe manifestProbe
	if err := yaml.Unmarshal(data, &probe); err != nil {
		return nil, err
	}
	return &probe, nil
}

func shouldSkipByGroup(groups []string, groupFilters, excludeFilters []string) bool {
	if len(groupFilters) > 0 && !hasAnyGroup(groups, groupFilters) {
		return true
	}
	if len(excludeFilters) > 0 && hasAnyGroup(groups, excludeFilters) {
		return true
	}
	return false
}
