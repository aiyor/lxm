package config

import (
	"cmp"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// SplitImageRef parses an image reference. It returns (remote, alias, true)
// for the remote:alias form and ("", image, false) otherwise (a fingerprint
// or a bare local alias). A reference with more than one ':' is never a valid
// #RemoteAlias, so it is treated as local (the CUE schema rejects it). An
// empty alias ("ubuntu:") is likewise not a valid #RemoteAlias — CUE rejects
// it for v2, and the guard treats it as local for no-schema (v1-compat)
// manifests so it can never produce a degenerate remote fetch.
func SplitImageRef(image string) (remote, alias string, isRemote bool) {
	remote, alias, ok := strings.Cut(image, ":")
	if !ok {
		return "", image, false
	}
	if alias == "" {
		return "", image, false
	}
	if strings.Contains(alias, ":") {
		return "", image, false
	}
	return remote, alias, true
}

// ImageLocalRef returns the local LXD image identity that must exist in the
// local store before create/recreate, for the given resolved instance type
// ("container" | "virtual-machine"). For remote:alias it is the canonical,
// TYPE-QUALIFIED local alias (IMAGE-SPEC §4.2): "<remote>/<alias>" for
// containers and "<remote>/<alias>/vm" for virtual machines, so a container
// image and a VM image for the same reference never collide. For a
// fingerprint or bare alias it is the reference itself (type does not
// participate).
func ImageLocalRef(image, instanceType string) string {
	// Provider-local references name an existing fingerprint/alias in the
	// provider's own store: the local identity is the inner reference itself
	// (never type-qualified — the operator seeded it deliberately).
	if inner, ok := SplitProviderLocalImage(image); ok {
		return inner
	}
	remote, alias, isRemote := SplitImageRef(image)
	if !isRemote {
		return image
	}
	ref := remote + "/" + alias
	if instanceType == "virtual-machine" {
		ref += "/vm"
	}
	return ref
}

// ProviderLocalImagePrefix is the reserved image-reference prefix that selects
// the managed provider's own image store (issue #21). A provider-local
// reference is never resolved through image_remotes and never fetched: it must
// already exist in the provider. The remainder is a fingerprint or local alias.
const ProviderLocalImagePrefix = "local:"

// ProviderLocalImagePrefixName is the reserved image_remotes remote name; it is
// rejected there because `local:` is always provider-local.
const ProviderLocalImagePrefixName = "local"

// IsProviderLocalImage reports whether image uses the explicit provider-local
// form "local:<fingerprint|alias>".
func IsProviderLocalImage(image string) bool {
	return strings.HasPrefix(image, ProviderLocalImagePrefix)
}

// SplitProviderLocalImage returns the inner reference of a "local:<ref>"
// image. ok is false when image does not use the provider-local form.
func SplitProviderLocalImage(image string) (ref string, ok bool) {
	if !IsProviderLocalImage(image) {
		return "", false
	}
	return strings.TrimPrefix(image, ProviderLocalImagePrefix), true
}

var localImageRefRe = regexp.MustCompile(`^[a-zA-Z0-9_./-]+$`)

// ValidateImageRef validates the syntax of an image reference, including the
// provider-local form, with a precise error. Larger semantic validation (remote
// registry membership, cache state) happens in the plan resolver.
func ValidateImageRef(image string) error {
	if image == "" {
		return nil
	}
	if ref, ok := SplitProviderLocalImage(image); ok {
		if ref == "" {
			return fmt.Errorf(`image %q: "local:" requires a fingerprint or local alias after the prefix`, image)
		}
		if strings.Contains(ref, ":") {
			return fmt.Errorf(`image %q: provider-local references take a fingerprint or local alias, not a remote:alias`, image)
		}
		if !localImageRefRe.MatchString(ref) {
			return fmt.Errorf(`image %q: invalid provider-local reference %q (allowed characters: [a-zA-Z0-9_.-/])`, image, ref)
		}
		return nil
	}
	remote, alias, isRemote := SplitImageRef(image)
	if !isRemote {
		return nil
	}
	if alias == "" {
		return fmt.Errorf(`image %q: remote reference has an empty alias`, image)
	}
	if !imageRemoteNameRe.MatchString(remote) {
		return fmt.Errorf(`image %q: invalid image remote name %q (allowed characters: [a-zA-Z0-9_.-])`, image, remote)
	}
	return nil
}

// LocalAliasOrFingerprint returns the provider-local reference body for a
// "local:" image (the fingerprint or alias itself), and ok=false otherwise.
func LocalAliasOrFingerprint(image string) (string, bool) {
	return SplitProviderLocalImage(image)
}

// isLoopbackHost reports whether a URL host is a loopback address. It accepts
// the literal "localhost" and any IP in 127.0.0.0/8 or ::1 (net.IP.IsLoopback).
func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// validateImageRemoteNames checks every image_remotes key against the locked
// remote-name charset (IMAGE-SPEC §2.2). CUE enforces the rule as the
// resolved-form contract (#LXM_RESOLVED pairs #ImageRemoteName with
// #ImageRemoteNameInvalid), but its _|_ error does not name the offending key,
// so this Go check is the precise-diagnostic layer. It is invoked from the
// load path (ValidatePostMerge) and the compile path (MigrateManifest) so both
// produce an actionable message; it is also the sole enforcement for no-schema
// (v1-compat) manifests, which skip CUE entirely.
func validateImageRemoteNames(remotes map[string]string) error {
	for name := range remotes {
		if !imageRemoteNameRe.MatchString(name) {
			return fmt.Errorf(`image_remotes: invalid remote name %q (allowed characters: [a-zA-Z0-9_.-])`, name)
		}
		if name == ProviderLocalImagePrefixName {
			return fmt.Errorf(`image_remotes: remote name %q is reserved for provider-local image references; use "image: local:<fingerprint|alias>" instead`, name)
		}
	}
	return nil
}

// CanonicalizeImageRemoteURL validates an image_remotes URL and returns its
// canonical form (IMAGE-SPEC §2.3): the scheme and host lowercased, the path
// trimmed of a trailing slash (dropped entirely when empty), the port
// preserved. The scheme must be https, or http only when the host is loopback.
// Violations return an error surfaced as CONFIG_ERROR (exit 3).
func CanonicalizeImageRemoteURL(name, raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", fmt.Errorf(`image_remotes[%q]: invalid image remote URL %q`, name, raw)
	}
	if u.Scheme == "" {
		return "", fmt.Errorf(`image_remotes[%q]: invalid image remote URL %q (missing scheme)`, name, raw)
	}
	if u.Host == "" {
		return "", fmt.Errorf(`image_remotes[%q]: invalid image remote URL %q (missing host)`, name, raw)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
	case "http":
		if !isLoopbackHost(u.Hostname()) {
			return "", fmt.Errorf(`image_remotes[%q]: invalid image remote URL %q (http is only allowed for loopback hosts)`, name, raw)
		}
	default:
		return "", fmt.Errorf(`image_remotes[%q]: invalid image remote URL %q (scheme must be https)`, name, raw)
	}

	path := strings.TrimRight(u.Path, "/")
	if u.RawQuery != "" {
		path += "?" + u.RawQuery
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host) + path, nil
}

// BuiltinImageRemotesForProvider returns the built-in remote registry for the
// given provider ("incus" vs "lxd"). Canonical LXD uses images.lxd.canonical.com,
// while Incus uses images.linuxcontainers.org.
func BuiltinImageRemotesForProvider(providerType string) map[string]string {
	if strings.EqualFold(providerType, "lxd") {
		return map[string]string{
			"ubuntu":       "https://cloud-images.ubuntu.com/releases",
			"ubuntu-daily": "https://cloud-images.ubuntu.com/daily",
			"images":       "https://images.lxd.canonical.com",
		}
	}
	return map[string]string{
		"ubuntu":       "https://cloud-images.ubuntu.com/releases",
		"ubuntu-daily": "https://cloud-images.ubuntu.com/daily",
		"images":       "https://images.linuxcontainers.org",
	}
}

// BuiltinImageRemotes returns the built-in remote registry (defaulting to Incus).
func BuiltinImageRemotes() map[string]string {
	return BuiltinImageRemotesForProvider("")
}

// EffectiveImageRemotes compiles the effective remote registry for a fleet:
// the built-in remotes as the base layer, overlaid key-wise by every loaded
// manifest's image_remotes declaration (IMAGE-SPEC §4.1).
func EffectiveImageRemotes(configs []*Config) (map[string]string, error) {
	return EffectiveImageRemotesForProvider("", configs)
}

// EffectiveImageRemotesForProvider compiles the effective remote registry for a fleet
// with provider-specific defaults (e.g. images.lxd.canonical.com for LXD vs
// images.linuxcontainers.org for Incus).
func EffectiveImageRemotesForProvider(providerType string, configs []*Config) (map[string]string, error) {
	if providerType == "" {
		for _, conf := range configs {
			if conf != nil && strings.EqualFold(conf.Provider, "lxd") {
				providerType = "lxd"
				break
			}
		}
	}

	baseRemotes := BuiltinImageRemotesForProvider(providerType)

	// Deterministic conflict attribution: process manifests in file order.
	sorted := slices.Clone(configs)
	slices.SortStableFunc(sorted, func(a, b *Config) int {
		return cmp.Compare(a.ConfigFile, b.ConfigFile)
	})

	declared := make(map[string]string) // remote name -> canonical URL
	attrib := make(map[string]string)   // remote name -> first declaring file
	for _, conf := range sorted {
		if conf == nil || len(conf.ImageRemotes) == 0 {
			continue
		}
		file := conf.ConfigFile
		if file == "" {
			file = conf.ConfigBaseDir
		}
		for name, raw := range conf.ImageRemotes {
			canon, err := CanonicalizeImageRemoteURL(name, raw)
			if err != nil {
				return nil, err
			}
			if prev, ok := declared[name]; ok {
				if prev != canon {
					return nil, fmt.Errorf("image remote %q declared with conflicting URLs (%s vs %s) in %q and %q",
						name, prev, canon, attrib[name], file)
				}
				continue // identical duplicate: silent dedup
			}
			declared[name] = canon
			attrib[name] = file
		}
	}

	out := make(map[string]string, len(baseRemotes)+len(declared))
	for name, raw := range baseRemotes {
		out[name] = raw
	}
	for name, canon := range declared {
		out[name] = canon
	}
	return out, nil
}
