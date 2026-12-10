package config

import (
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// ----------------------------------------------------------------------------
// Fleet-scoped host transport registry (`hosts:`, ROUTES-SPEC §3, issue #46)
//
// `hosts:` maps a logical fleet member name to the transport lxm uses to run
// privileged host commands on it. It is the general transport registry shared
// by provider features that need host execution; `ovs.hosts` remains the
// OVS-local form and is consulted as a fallback so existing OVS fleets do not
// have to duplicate their transports.
//
// Grammar: `local` or `ssh://[user@]host[:port]` (no password userinfo, no
// out-of-range port). The key grammar follows the Incus API name rule so a
// real cluster member name can be declared without an alias.
// There is no sudo injection and no password handling: ssh runs with
// BatchMode=yes and fails fast when key auth or known_hosts are not set up.
// ----------------------------------------------------------------------------

// hostNameRe is the accepted logical member / transport key grammar. It is the
// Incus API-name rule (also used for cluster member names): at most 64
// characters from letters, digits, dots, underscores and hyphens, and the name
// may start with a digit. It is deliberately wider than the OVS-local
// `ovs.hosts` grammar, which stays unchanged.
var hostNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

// ValidateHostKey reports whether name is a valid logical member name.
func ValidateHostKey(name string) error {
	if !hostNameRe.MatchString(name) {
		return fmt.Errorf("invalid host name %q (allowed: 1-64 characters from letters, digits, '.', '_' and '-', starting with a letter or digit)", name)
	}
	return nil
}

// ValidateHostTarget validates one hosts: value: exactly `local` or
// `ssh://[user@]host[:port]`. Unlike the legacy ovs.hosts check this is strict:
// a typo in the scheme must fail here instead of becoming a confusing runner
// error at apply time. Password userinfo is rejected because the ssh runner
// never uses it (BatchMode), and a numeric port outside 1-65535 is rejected
// because url.Parse accepts it but ssh cannot use it.
func ValidateHostTarget(target string) error {
	if target == "local" {
		return nil
	}
	if !strings.HasPrefix(target, "ssh://") {
		return fmt.Errorf("target %q must be 'local' or 'ssh://[user@]host[:port]'", target)
	}
	u, err := url.Parse(target)
	if err != nil || u.Scheme != "ssh" || u.Hostname() == "" {
		return fmt.Errorf("ssh target %q is not a valid ssh://[user@]host[:port] URL", target)
	}
	if u.User != nil {
		if _, hasPassword := u.User.Password(); hasPassword {
			return fmt.Errorf("ssh target %q carries a password; lxm runs ssh with BatchMode=yes and never uses passwords — use key-based auth and ssh://[user@]host[:port]", target)
		}
		if u.User.Username() == "" {
			return fmt.Errorf("ssh target %q has an empty user; use ssh://host[:port] or ssh://user@host[:port]", target)
		}
	}
	if u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("ssh target %q must not carry a path, query or fragment", target)
	}
	if u.Port() != "" {
		port, convErr := strconv.Atoi(u.Port())
		if convErr != nil || port < 1 || port > 65535 {
			return fmt.Errorf("ssh target %q has an invalid port %q (allowed: 1-65535)", target, u.Port())
		}
	}
	return nil
}

// ValidateHosts validates the top-level hosts: map (grammar only; resolution
// against the provider happens at plan time, not config load).
func ValidateHosts(hosts map[string]string) error {
	names := make([]string, 0, len(hosts))
	for name := range hosts {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := ValidateHostKey(name); err != nil {
			return fmt.Errorf("hosts: %w", err)
		}
		if err := ValidateHostTarget(hosts[name]); err != nil {
			return fmt.Errorf("hosts[%q]: %w", name, err)
		}
	}
	return nil
}

// CollectHosts unions the fleet-scoped top-level hosts: maps across the loaded
// manifests. Identical inherited declarations dedupe silently; the same key
// declared with two different targets is a CONFIG_ERROR citing both files.
func CollectHosts(configs []*Config) (map[string]string, error) {
	hosts, _, err := collectHostsWithAttribution(configs)
	return hosts, err
}

// collectHostsWithAttribution is CollectHosts plus the ConfigFile each key was
// first declared in, for cross-block conflict attribution.
func collectHostsWithAttribution(configs []*Config) (map[string]string, map[string]string, error) {
	var out map[string]string
	attrib := map[string]string{}
	for _, conf := range configs {
		if conf == nil || len(conf.Hosts) == 0 {
			continue
		}
		file := configAttribution(conf)
		names := make([]string, 0, len(conf.Hosts))
		for name := range conf.Hosts {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			target := conf.Hosts[name]
			if prev, ok := out[name]; ok {
				if prev != target {
					return nil, nil, fmt.Errorf("hosts[%q] declared with conflicting transports (%s in %s vs %s in %s)", name, prev, attrib[name], target, file)
				}
				continue
			}
			if out == nil {
				out = make(map[string]string, len(conf.Hosts))
			}
			out[name] = target
			attrib[name] = file
		}
	}
	return out, attrib, nil
}

// CollectOvsHosts unions only the ovs.hosts maps across the loaded manifests
// (the OVS-local transport registry). It is exposed for the route resolver,
// which consults it as a fallback transport source.
func CollectOvsHosts(configs []*Config) (map[string]string, error) {
	hosts, _, err := collectOvsHostsWithAttribution(configs)
	return hosts, err
}

func collectOvsHostsWithAttribution(configs []*Config) (map[string]string, map[string]string, error) {
	var out map[string]string
	attrib := map[string]string{}
	for _, conf := range configs {
		if conf == nil || conf.Ovs == nil || len(conf.Ovs.Hosts) == 0 {
			continue
		}
		file := configAttribution(conf)
		names := make([]string, 0, len(conf.Ovs.Hosts))
		for name := range conf.Ovs.Hosts {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			target := conf.Ovs.Hosts[name]
			if prev, ok := out[name]; ok {
				if prev != target {
					return nil, nil, fmt.Errorf("ovs.hosts[%q] declared with conflicting targets (%s in %s vs %s in %s)", name, prev, attrib[name], target, file)
				}
				continue
			}
			if out == nil {
				out = make(map[string]string, len(conf.Ovs.Hosts))
			}
			out[name] = target
			attrib[name] = file
		}
	}
	return out, attrib, nil
}

// EffectiveHostTransports merges the fleet transport registries the host
// execution providers share: top-level hosts: first, ovs.hosts as the fallback
// for fleets that already declare OVS transports. A key declared with two
// different targets is a hard CONFIG_ERROR (two features would race to
// different machines under one name); identical duplicates are fine.
func EffectiveHostTransports(configs []*Config) (map[string]string, error) {
	fleet, fleetAttrib, err := collectHostsWithAttribution(configs)
	if err != nil {
		return nil, err
	}
	ovs, ovsAttrib, err := collectOvsHostsWithAttribution(configs)
	if err != nil {
		return nil, err
	}
	if len(fleet) == 0 && len(ovs) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(fleet)+len(ovs))
	attrib := map[string]string{}
	for name, target := range fleet {
		out[name] = target
		attrib[name] = "hosts: in " + fleetAttrib[name]
	}
	names := make([]string, 0, len(ovs))
	for name := range ovs {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		target := ovs[name]
		if prev, ok := out[name]; ok {
			if prev != target {
				return nil, fmt.Errorf("host %q is declared with conflicting transports (%s under %s vs %s under ovs.hosts in %s)", name, prev, attrib[name], target, ovsAttrib[name])
			}
			continue
		}
		out[name] = target
	}
	return out, nil
}

// configAttribution renders the manifest path a fleet-union value came from.
func configAttribution(conf *Config) string {
	if conf == nil {
		return "an unknown manifest"
	}
	if conf.ConfigFile != "" {
		return conf.ConfigFile
	}
	if conf.ConfigBaseDir != "" {
		return conf.ConfigBaseDir
	}
	return "an in-memory manifest"
}

// ValidateHostTransportConflicts rejects the same logical key being declared
// with different targets by hosts: and ovs.hosts within one manifest. Include
// trees merge each map independently, so the merged manifest is the only place
// this can be checked; the fleet-level check (EffectiveHostTransports) covers
// siblings.
func ValidateHostTransportConflicts(hosts, ovsHosts map[string]string) error {
	names := make([]string, 0, len(hosts))
	for name := range hosts {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		ovsTarget, ok := ovsHosts[name]
		if !ok {
			continue
		}
		if ovsTarget != hosts[name] {
			return fmt.Errorf("host %q is declared as %q under hosts: but as %q under ovs.hosts:; a transport key must have exactly one target", name, hosts[name], ovsTarget)
		}
	}
	return nil
}
