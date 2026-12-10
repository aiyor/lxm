package routes

import (
	"fmt"
	"slices"
	"sort"

	"github.com/aiyor/lxm/internal/hostexec"
)

// ResolveOptions is everything the member -> transport resolver may use. It is
// deliberately data-only so it can be unit-tested without a provider.
type ResolveOptions struct {
	// Hosts is the fleet-scoped top-level hosts: registry (explicit, highest
	// priority).
	Hosts map[string]string
	// OvsHosts is the ovs.hosts registry, consulted as a fallback so an
	// existing raw-OVS fleet does not have to duplicate its transports.
	OvsHosts map[string]string
	// LocalMember is the provider's LocalMemberName ("" when unknown or when
	// the provider is not clustered).
	LocalMember string
	// LocalMemberKnown reports whether LocalMemberName succeeded. A freshly
	// bootstrapped standalone daemon may legitimately report an empty
	// ServerName, so a successful-but-empty result stays distinguishable from a
	// failed probe.
	LocalMemberKnown bool
	// Clustered/ClusteredKnown describe a successful IsClustered probe.
	Clustered      bool
	ClusteredKnown bool
	// ClusterMembers is the provider's cluster member list, populated only when
	// Clustered && ClusterMembersKnown.
	ClusterMembers      []string
	ClusterMembersKnown bool
	// ClusterMemberURLs maps a member name to the Incus/LXD API URL
	// ("https://10.30.1.107:8443"). Consumers that need a member's underlay
	// address (issue #45: the next hop for a member-homed segment's derived
	// routes) read the URL host; it is never used as an ssh target by the
	// resolver itself.
	ClusterMemberURLs map[string]string
	// HasProvider reports whether a provider driver was available at all.
	HasProvider bool
	// ProviderIsLocal reports whether the provider endpoint is a host-local
	// Unix socket (as opposed to a remote HTTPS URL). LocalMember is only
	// authoritative for "this machine" when this is true and no --target is
	// set: on a remote endpoint ServerName names the remote daemon's cluster
	// member, not the machine lxm runs on.
	ProviderIsLocal bool
	// ProviderTarget is the driver's UseTarget value (--target/cluster member
	// targeting). A targeted driver speaks to a specific cluster member, so its
	// local member name is not "the machine lxm runs on" either.
	ProviderTarget string
	// Hostname is this machine's hostname, used only as an offline fallback for
	// the local member.
	Hostname string
}

// ResolveTransports resolves every member of the bounded route-plane scope to a
// concrete execution target. There is no silent skip: a member lxm cannot place
// is a CONFIG_ERROR (exit 3) naming the member and the ways to fix it (declare
// hosts:, or run against the right cluster).
//
// Resolution order (ROUTES-SPEC §3):
//  1. explicit hosts[member] — a `local` target is identity-checked against the
//     provider's local member (issue #51), see validateLocalDeclaration;
//  2. the provider's local member name — only when the provider endpoint is a
//     local Unix socket and no --target is set, because otherwise the daemon's
//     ServerName is not "the machine lxm runs on";
//  3. ovs.hosts[member] (legacy OVS fleet fallback);
//  4. os.Hostname() == member as a fallback for an offline plan (no provider)
//     or for a standalone local Unix-socket daemon (untargeted, not clustered,
//     empty ServerName: the machine is unambiguously local);
//  5. implicit ssh://<member> when the provider is clustered and the member is
//     a known cluster member (the member name must be a working ssh alias;
//     BatchMode fails fast, never prompts);
//  6. otherwise: error.
//
// Two members resolving to the same transport are rejected: their route sets
// would be installed on one machine under two identities.
func ResolveTransports(members []string, opts ResolveOptions) (map[string]string, error) {
	transports := make(map[string]string, len(members))
	owner := make(map[string]string, len(members))
	sorted := slices.Clone(members)
	sort.Strings(sorted)
	for _, member := range sorted {
		target, err := resolveMember(member, opts)
		if err != nil {
			return nil, err
		}
		if prev, ok := owner[target]; ok && prev != member {
			return nil, &ConfigError{Err: fmt.Errorf(
				"members %q and %q both resolve to transport %q; each route member must address a distinct host (declare distinct hosts: entries)", prev, member, target)}
		}
		owner[target] = member
		transports[member] = target
	}
	if len(transports) == 0 {
		return nil, nil
	}
	return transports, nil
}

// resolveMember resolves one logical member name to a hostexec transport.
func resolveMember(member string, opts ResolveOptions) (string, error) {
	explicit, inHosts := opts.Hosts[member]
	ovsTarget, inOvs := opts.OvsHosts[member]
	if inHosts && inOvs && explicit != ovsTarget {
		return "", &ConfigError{Err: fmt.Errorf(
			"host %q is declared with conflicting transports (%s under hosts: vs %s under ovs.hosts:); a transport key must have exactly one target",
			member, explicit, ovsTarget)}
	}
	if inHosts {
		if err := validateLocalDeclaration(member, explicit, "hosts", opts); err != nil {
			return "", err
		}
		return explicit, nil
	}
	if opts.LocalMember != "" && member == opts.LocalMember {
		if opts.ProviderTarget != "" {
			if inOvs {
				// A declared transport is authoritative even when the daemon's
				// local member name cannot be trusted for "this machine".
				if err := validateLocalDeclaration(member, ovsTarget, "ovs.hosts", opts); err != nil {
					return "", err
				}
				return ovsTarget, nil
			}
			return "", &ConfigError{Err: fmt.Errorf(
				"cannot decide whether host-route member %q is this host: the provider is targeted at %q (--target), so the provider's local member name is the daemon's, not the machine lxm runs on; declare the transport under hosts: (for example %s: local if lxm does run there, or %s: ssh://root@<address>)",
				member, opts.ProviderTarget, member, member)}
		}
		if opts.HasProvider && !opts.ProviderIsLocal {
			if inOvs {
				if err := validateLocalDeclaration(member, ovsTarget, "ovs.hosts", opts); err != nil {
					return "", err
				}
				return ovsTarget, nil
			}
			return "", &ConfigError{Err: fmt.Errorf(
				"cannot decide whether host-route member %q is this host: the provider endpoint is remote, so its local member name is the remote daemon's, not the machine lxm runs on; declare the transport under hosts: (for example %s: local if lxm does run there, or %s: ssh://root@<address>)",
				member, member, member)}
		}
		return hostexec.LocalHost, nil
	}
	if inOvs {
		if err := validateLocalDeclaration(member, ovsTarget, "ovs.hosts", opts); err != nil {
			return "", err
		}
		return ovsTarget, nil
	}
	if !opts.HasProvider && opts.Hostname != "" && member == opts.Hostname {
		return hostexec.LocalHost, nil
	}
	// A standalone daemon reached over its host-local Unix socket has an empty
	// ServerName (cluster members only carry one), so LocalMemberName cannot
	// name the machine lxm runs on even though the identity is unambiguous: the
	// daemon is local, untargeted and not clustered. Fall back to the hostname
	// in that case (R2-P2 standalone-provider regression).
	if opts.HasProvider && opts.ProviderIsLocal && opts.ProviderTarget == "" &&
		(!opts.ClusteredKnown || !opts.Clustered) &&
		opts.Hostname != "" && member == opts.Hostname {
		return hostexec.LocalHost, nil
	}
	if !opts.HasProvider {
		return "", &ConfigError{Err: fmt.Errorf(
			"cannot decide whether host-route member %q is this host: connect to a provider so lxm can read the cluster/local member name, or declare the transport under hosts: (e.g. %s: local or %s: ssh://root@<address>)", member, member, member)}
	}
	if !opts.ClusteredKnown {
		return "", &ConfigError{Err: fmt.Errorf(
			"cannot resolve host-route member %q: the provider cluster state could not be read; declare the transport under hosts: (e.g. %s: ssh://root@<address>)", member, member)}
	}
	if !opts.Clustered {
		return "", &ConfigError{Err: fmt.Errorf(
			"the provider is not clustered, so host-route member %q is not this host; declare its transport under hosts: (e.g. %s: ssh://root@<address>) or drop the entry", member, member)}
	}
	if !opts.ClusterMembersKnown {
		return "", &ConfigError{Err: fmt.Errorf(
			"cannot resolve host-route member %q: the provider is clustered but its member list could not be read; declare the transport under hosts: (e.g. %s: ssh://root@<address>)", member, member)}
	}
	if !slices.Contains(opts.ClusterMembers, member) {
		return "", &ConfigError{Err: fmt.Errorf(
			"member %q is not a member of the cluster (members: %v); fix the member name, or declare its transport under hosts: (e.g. %s: ssh://root@<address>)", member, opts.ClusterMembers, member)}
	}
	// Zero-config default: the member name must resolve as an ssh alias or DNS
	// name with key auth. BatchMode fails fast otherwise, and a failure is exit
	// 4 — never a silent skip.
	return "ssh://" + member, nil
}

// validateLocalDeclaration verifies that an explicit `local` transport really
// names the machine lxm runs on (issue #51). `local` is a transport primitive,
// not a cluster identity: `hosts: {lab: local}` is only correct when lxm runs on
// member "lab". Without this check the route plane silently observes and mutates
// the operator's workstation FIB while reporting member "lab" — `apply` exits 0
// and the real member is untouched.
//
// An offline plan (no provider) cannot verify identity and is allowed; the CLI
// emits a warning for it because it cannot mutate anything, and apply always has
// a provider.
func validateLocalDeclaration(member, target, source string, opts ResolveOptions) error {
	if target != hostexec.LocalHost {
		return nil
	}
	if !opts.HasProvider {
		return nil
	}
	if !opts.ProviderIsLocal {
		return &ConfigError{Err: fmt.Errorf(
			"%s: %q is declared local, but lxm is connected to a remote provider endpoint: the local machine is not verified to be cluster member %q; declare %s: ssh://<address> to run host commands remotely (or run lxm on the member)",
			source, member, member, member)}
	}
	if opts.ProviderTarget != "" {
		return &ConfigError{Err: fmt.Errorf(
			"%s: %q is declared local, but this invocation is targeted at cluster member %q (--target), so the provider cannot identify the machine lxm runs on; declare %s: ssh://<address>, or run lxm on the member without --target",
			source, member, opts.ProviderTarget, member)}
	}
	if !opts.ClusteredKnown {
		return &ConfigError{Err: fmt.Errorf(
			"%s: %q is declared local, but the provider cluster state could not be read, so this machine's cluster identity cannot be verified; declare %s: ssh://<address> (or retry against the cluster)",
			source, member, member)}
	}
	if !opts.Clustered {
		// A standalone daemon reached over its host-local Unix socket is by
		// definition this machine; there is no cluster identity to verify
		// against (and the remote-endpoint case already failed above).
		return nil
	}
	if !opts.LocalMemberKnown || opts.LocalMember == "" {
		return &ConfigError{Err: fmt.Errorf(
			"%s: %q is declared local, but the provider did not report this machine's cluster member name, so the declaration cannot be verified; declare %s: ssh://<address>",
			source, member, member)}
	}
	if opts.LocalMember != member {
		return &ConfigError{Err: fmt.Errorf(
			"%s: %q is declared local, but this machine is cluster member %q; declare %s: ssh://<address> to run host commands remotely (or fix the host key to name this machine)",
			source, member, opts.LocalMember, member)}
	}
	return nil
}
