package provider

import "strings"

// Clustered network staging (issue #20, issue #23, NETWORK-SPEC §8.6).
//
// Incus and LXD clusters create a network in two phases:
//
//  1. a pending definition is staged on every cluster member with a
//     member-targeted create request, which the daemon accepts only for
//     member-specific config keys;
//  2. the cluster-wide configuration is committed once, targetless, which
//     finalizes the network on every member.
//
// Sending a cluster-wide key (or any user.* key) in a member-targeted request
// is rejected by the daemon with
// `Config key "..." may not be used as member-specific key`. lxm therefore
// splits the create request: the provider drivers stage exactly the
// member-specific subset and commit the full config targetless.
//
// OVN networks are cluster-wide objects created by the daemon on all members
// at once; they are exempt from per-member staging, so the split only applies
// to type bridge.

// clusterWideNetworkKeyPrefixes lists the config key namespaces that Incus and
// LXD treat as cluster-wide for a bridge network. Such keys may only appear in
// the targetless commit, never in a per-member staging request.
//
// The classification is deliberately name-based — it encodes the daemon's
// cluster-wide/member-specific contract instead of relying on error-text
// matching. Everything else is member-specific by elimination.
var clusterWideNetworkKeyPrefixes = [...]string{
	"bridge.",   // bridge.driver, bridge.mtu, …
	"ipv4.",     // ipv4.address, ipv4.nat, ipv4.dhcp, …
	"ipv6.",     // ipv6.address, …
	"dns.",      // dns.domain, dns.nameservers, …
	"security.", // security.acls, security.acls.default.*.action
	"user.",     // user.lxm.managed and every other user.* key
}

// isClusterWideNetworkKey reports whether key must be committed cluster-wide
// rather than staged per member.
func isClusterWideNetworkKey(key string) bool {
	for _, prefix := range clusterWideNetworkKeyPrefixes {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

// SplitStagedNetworkConfig splits a network create request's config into the
// member-specific subset that may be sent in a per-member staging request and
// the cluster-wide subset that must be committed once, targetless.
//
// With the vswitch fields lxm currently sets, every key is cluster-wide, so the
// member-specific subset is empty and the staging request carries only
// name/type plus an empty config map (the description is cluster-wide too and
// must not be sent per member — Incus 6.16+ rejects it). Per-member network overrides
// are not expressible in the manifest today; when they are added, their keys
// fall out of this classification as member-specific without changing the
// provider drivers.
//
// The returned maps are always non-nil so callers can assign them directly to
// an API request; an empty (rather than nil) member config map is what the
// phased cluster create expects.
func SplitStagedNetworkConfig(net NetworkCreateRequest) (member map[string]string, clusterWide map[string]string) {
	member = make(map[string]string)
	clusterWide = make(map[string]string)
	for key, value := range net.Config {
		if isClusterWideNetworkKey(key) {
			clusterWide[key] = value
			continue
		}
		member[key] = value
	}
	return member, clusterWide
}
