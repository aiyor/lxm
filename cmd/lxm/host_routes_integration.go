package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/aiyor/lxm/internal/apply"
	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/hostexec"
	"github.com/aiyor/lxm/internal/network"
	"github.com/aiyor/lxm/internal/plan"
	"github.com/aiyor/lxm/internal/provider"
	"github.com/aiyor/lxm/internal/routes"
)

// hostRoutesManager is the fleet host-route façade used by the command layer
// (ROUTES-SPEC §5). It is an interface with a package-level factory so command
// tests can inject a fake without root or a real remote host.
type hostRoutesManager interface {
	Plan(ctx context.Context) ([]plan.RouteStep, []string, error)
	Apply(ctx context.Context, steps []plan.RouteStep) ([]routes.Result, error)
}

var newHostRoutesManager = func(cfg *config.HostRoutesConfig, transports map[string]string) hostRoutesManager {
	return routes.NewManager(cfg, transports)
}

// newForwardingProbeRunner builds the hostexec runner used for the advisory
// forwarding-precondition probes (route-scope members and the home members of
// member-homed vswitches). It is a variable so command tests can stub the probe
// instead of running commands on real hosts.
var newForwardingProbeRunner = hostexec.NewRunner

// hostRoutesApplier adapts the routes manager to the apply executor's
// RouteApplier seam. The apply executor runs this phase after pre-instance
// networks and before instance steps (ROUTES-SPEC §5).
type hostRoutesApplier struct {
	mgr hostRoutesManager
}

// Apply implements apply.RouteApplier.
func (a hostRoutesApplier) Apply(ctx context.Context, steps []plan.RouteStep) ([]apply.RouteResult, error) {
	return applyHostRoutes(ctx, a.mgr, steps)
}

// applyHostRoutes executes route steps through the manager and converts the
// provider results into the apply report's route_results shape. The executor
// has already re-observed live state, so a vanished drift is reported skipped
// rather than executed.
func applyHostRoutes(ctx context.Context, mgr hostRoutesManager, steps []plan.RouteStep) ([]apply.RouteResult, error) {
	if mgr == nil {
		return nil, &routes.ConfigError{Err: errors.New("host routes are planned but no host-route manager is wired")}
	}
	results, err := mgr.Apply(ctx, steps)
	out := make([]apply.RouteResult, 0, len(results))
	for _, r := range results {
		out = append(out, apply.RouteResult{
			Kind:        r.Kind,
			Member:      r.Member,
			Destination: r.Destination,
			Changed:     r.Changed,
			OK:          r.Error == "",
			DurationMS:  r.DurationMS,
			Error:       r.Error,
			Commands:    r.Commands,
		})
	}
	return out, err
}

// planHostRoutes unions the fleet-scoped host_routes: blocks, resolves the
// bounded route-plane member scope to host transports, observes live FIB state
// and returns the reconciliation steps. The manager is returned so apply can
// execute the same configuration without a second union; scope is the observed
// member set (nil when the plane is disabled) for plan-text rendering.
//
// Configuration problems (invalid entry, union conflict, unresolvable member,
// foreign route conflict) are CONFIG_ERROR (exit 3); transport/ip failures are
// PROVIDER_ERROR (exit 4) — ROUTES-SPEC §8.
//
// Ownership is declared by the presence of the host_routes: block (or by a
// member-homed vswitch deriving routes), and observation is bounded to that
// declared scope. The scope is the explicit `members:` list when one is
// declared, otherwise the union of the members named by explicit/derived
// entries; in both cases the home member of every declared (present)
// member-homed vswitch is included because lxm must observe it to detect a
// stale override route left there by a previous home (re-home) and to clean up
// a removed vswitch's derived route when that member is another segment's home.
//
// Deleting the entire host_routes: block still disables the plane: lxm keeps no
// hidden state and cannot know that routes were installed before, and probing
// unrelated hosts without a declaration would itself be observation-scope
// creep. Cleanup therefore requires a plane-enabled declaration: keep
// `host_routes:` (with an explicit members: list, entries may be empty) when
// the last route for a member is removed (R2-P1-3). The same applies to the
// auto-scope: when `members:` is omitted, removing the last explicit/derived
// entry for a member shrinks the auto-scope and that member's orphaned managed
// routes are no longer observed (there is deliberately no probing without a
// declaration); list the member under `members:` to retain cleanup. A member
// dropped from members: is likewise no longer observed and its orphaned routes
// are left in place; that is the price of a bounded, explicit scope.
func planHostRoutes(ctx context.Context, svc provider.Driver, loaded []*config.Config) (*config.HostRoutesConfig, []plan.RouteStep, []string, hostRoutesManager, []string, error) {
	cfg, err := config.CollectHostRoutes(loaded)
	if err != nil {
		return nil, nil, nil, nil, nil, &exitError{code: 3, err: err}
	}
	resolveOpts, err := routeResolveOptions(ctx, svc, loaded)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	// Issue #45: member-homed vswitches contribute derived override routes on
	// every other cluster member, so the topology works even when no explicit
	// host_routes: block is declared.
	derived, derivedWarnings, err := deriveMemberSegmentRoutes(loaded, resolveOpts)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	cfg, mergeWarnings := mergeDerivedHostRoutes(cfg, derived)
	allWarnings := append(append([]string{}, derivedWarnings...), mergeWarnings...)
	if cfg == nil {
		return nil, nil, allWarnings, nil, nil, nil
	}
	// Derived routes are ordinary entries: an explicit members: scope must
	// contain their target members too (issue #45 targets every non-home
	// cluster member).
	if err := config.ValidateHostRoutesMembers(cfg); err != nil {
		return nil, nil, nil, nil, nil, &exitError{code: 3, err: err}
	}
	// The observation scope is bounded and explicit: the declared members: list
	// when present, otherwise the union of the members named by explicit and
	// derived entries only, plus (always) the home member of every declared
	// member-homed vswitch. Home members are topology members: lxm must observe
	// them to detect a stale override route left by a previous home (re-home)
	// and to clean up a removed vswitch's derived route when that member is
	// another segment's home. Unrelated hosts:/ovs.hosts: keys and unrelated
	// cluster members are never contacted, cannot abort the plan and can never
	// lose routes (R2-P1-1).
	homes := memberSegmentHomeMembers(loaded)
	if err := validateHostRouteHomeMembers(cfg, homes); err != nil {
		return nil, nil, nil, nil, nil, err
	}
	scope := unionHostRouteMembers(cfg.ScopeMembers(), homes)
	if len(scope) == 0 {
		allWarnings = append(allWarnings, "host_routes: is enabled but its observation scope is empty (no members: list and no entries); no host is observed, so no orphaned route can be cleaned up — declare host_routes.members: [<member>, ...] to own the route plane on those hosts")
	}
	transports, err := routes.ResolveTransports(scope, resolveOpts)
	if err != nil {
		return nil, nil, nil, nil, nil, hostRoutesError("resolving host-route members", err)
	}
	// An offline plan cannot verify that a `local` transport really is the
	// declared cluster member (issue #51). It cannot mutate anything, so keep
	// planning, but say that the identity is unverified; apply always has a
	// provider and rejects a mismatch.
	if svc == nil {
		localMembers := make([]string, 0, len(transports))
		for member, target := range transports {
			if target == hostexec.LocalHost {
				localMembers = append(localMembers, member)
			}
		}
		slices.Sort(localMembers)
		for _, member := range localMembers {
			allWarnings = append(allWarnings, fmt.Sprintf(
				"transport for host-route member %q is \"local\", but the local machine's cluster identity cannot be verified without a provider; apply will verify it against the cluster (declare hosts[%q]: ssh://<address> to target a remote member)",
				member, member))
		}
	}
	mgr := newHostRoutesManager(cfg, transports)
	steps, warnings, err := mgr.Plan(ctx)
	if err != nil {
		return nil, nil, nil, nil, nil, hostRoutesError("planning host routes", err)
	}
	steps, err = postProcessRouteSteps(loaded, steps)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	warnings = append(warnings, allWarnings...)
	// Forwarding precondition for member-homed segment homes: the home member
	// forwards the segment's traffic even though it carries no override route,
	// so it is probed too. Home members are route scope (above), but a converged
	// home has no changed step or derived entry for the manager's own probe, so
	// the dedicated probe reuses the scope transports to always check it
	// (R2-P2-3, R3-P1).
	warnings = append(warnings, homeMemberForwardingWarnings(ctx, loaded, transports, resolveOpts)...)
	return cfg, steps, dedupeWarnings(warnings), mgr, scope, nil
}

// validateHostRouteHomeMembers rejects an explicit host_routes.members: scope
// that omits a declared member-homed vswitch's home member. The home member is
// part of the route-plane topology: it carries no derived override route, but a
// previous home may have left one there (re-home), and skipping it would
// silently bypass the re-home safety check. The message names the why so the
// operator can add the member deliberately.
func validateHostRouteHomeMembers(cfg *config.HostRoutesConfig, homes []string) error {
	if cfg == nil || cfg.Members == nil || len(homes) == 0 {
		return nil
	}
	listed := make(map[string]bool, len(cfg.Members))
	for _, member := range cfg.Members {
		listed[member] = true
	}
	for _, home := range homes {
		if listed[home] {
			continue
		}
		return &exitError{code: 3, err: fmt.Errorf(
			"host_routes.members: member %q is the home of a declared member-homed vswitch but is not listed; lxm must observe the home member to detect a stale override route left there by a previous home (a re-home) and to clean up derived routes for a removed vswitch, so add %q to host_routes.members: or remove the vswitch's member: declaration",
			home, home)}
	}
	return nil
}

// unionHostRouteMembers merges member lists into one deterministic,
// de-duplicated slice.
func unionHostRouteMembers(lists ...[]string) []string {
	seen := make(map[string]bool)
	// Non-nil even when empty: the caller only unions while the route plane is
	// enabled, and a non-nil empty slice is how plan text distinguishes
	// "plane enabled, no observed members" from "plane disabled".
	out := make([]string, 0)
	for _, list := range lists {
		for _, member := range list {
			if member == "" || seen[member] {
				continue
			}
			seen[member] = true
			out = append(out, member)
		}
	}
	sort.Strings(out)
	return out
}

// homeMemberForwardingWarnings probes IPv4 forwarding on the home members of
// member-homed vswitches. Home members are route-plane observation scope (see
// planHostRoutes), but the plan's own forwarding probe only covers members with
// a changed step or a derived route — a converged home member would be skipped.
// This probe reuses the resolved scope transports (falling back to a dedicated
// resolution only for a home that somehow is not in scope) so the home member is
// always checked. It is advisory: an unresolvable transport or an unreadable
// /proc file is a warning, never an error, because it does not mutate anything
// and the route plan itself is complete.
func homeMemberForwardingWarnings(ctx context.Context, loaded []*config.Config, scopeTransports map[string]string, opts routes.ResolveOptions) []string {
	homes := memberSegmentHomeMembers(loaded)
	if len(homes) == 0 {
		return nil
	}
	probeTransports := make(map[string]string, len(homes))
	var unresolved []string
	for _, home := range homes {
		if target, ok := scopeTransports[home]; ok {
			probeTransports[home] = target
			continue
		}
		unresolved = append(unresolved, home)
	}
	var warnings []string
	if len(unresolved) > 0 {
		resolved, err := routes.ResolveTransports(unresolved, opts)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf(
				"could not resolve a transport for the home member(s) %s of member-homed vswitch segments, so their forwarding precondition could not be verified; declare those members under hosts: or ovs.hosts: and verify that IPv4 forwarding is enabled — routed segments may be black-holed",
				strings.Join(unresolved, ", ")))
		} else {
			for member, target := range resolved {
				probeTransports[member] = target
			}
		}
	}
	members := make([]string, 0, len(homes))
	for _, home := range homes {
		if _, ok := probeTransports[home]; ok {
			members = append(members, home)
		}
	}
	if len(members) == 0 {
		return warnings
	}
	runner := newForwardingProbeRunner(probeTransports)
	// Member-homed segment subnets are IPv4 (deriveMemberSegmentRoutes rejects a
	// nil IPv4 subnet), so the home member only needs IPv4 forwarding.
	warnings = append(warnings, routes.ForwardingWarnings(ctx, runner, members, false)...)
	return warnings
}

// dedupeWarnings removes duplicate warning strings while preserving order.
func dedupeWarnings(warnings []string) []string {
	seen := make(map[string]bool, len(warnings))
	out := make([]string, 0, len(warnings))
	for _, warning := range warnings {
		if warning == "" || seen[warning] {
			continue
		}
		seen[warning] = true
		out = append(out, warning)
	}
	return out
}

// postProcessRouteSteps applies the removal/re-home safety rules to the planned
// route steps (issue #45):
//
//   - a delete_route for a member-homed vswitch's subnet on the vswitch's *new*
//     home member is a stale override from the previous home. The transition
//     cannot be applied safely (the destroyed connected route is not restored
//     automatically), so it is a CONFIG_ERROR with remediation instructions.
//   - other deletions of a still-declared member-homed subnet keep the
//     `derived` provenance marker so plan output can say which vswitch the
//     orphaned route belongs to.
func postProcessRouteSteps(loaded []*config.Config, steps []plan.RouteStep) ([]plan.RouteStep, error) {
	if len(steps) == 0 {
		return steps, nil
	}
	fleet, err := network.Union(loaded)
	if err != nil {
		// The derivation path reports union errors first; keep the failure loud
		// here too instead of silently skipping the safety checks.
		return nil, &exitError{code: 3, err: err}
	}
	if fleet == nil {
		return steps, nil
	}
	homedBySubnet := make(map[string]*network.VSwitch)
	for _, vs := range fleet.VSwitches {
		if vs.Status == "absent" || vs.Member == "" || vs.Subnet == nil {
			continue
		}
		homedBySubnet[vs.Subnet.String()] = vs
	}
	if len(homedBySubnet) == 0 {
		return steps, nil
	}
	for i := range steps {
		if steps[i].Kind != "delete_route" {
			continue
		}
		vs, ok := homedBySubnet[steps[i].Destination]
		if !ok {
			continue
		}
		if steps[i].Derived == "" {
			steps[i].Derived = "vswitch:" + vs.Name
		}
		if vs.Member != steps[i].Member {
			continue
		}
		return nil, &exitError{code: 3, err: fmt.Errorf(
			"vswitch %q is homed on cluster member %q but the plan would delete the managed route for its subnet %s on that same member (a stale override from the previous home). This transition cannot be applied safely: the connected route destroyed by the previous override is not restored automatically. Re-create the Incus network on the new home (incus network delete <net> && incus network create <net> ...), or remove the stale override route on %q manually, then apply",
			vs.Name, vs.Member, steps[i].Destination, vs.Member)}
	}
	return steps, nil
}

// deriveMemberSegmentRoutes materialises the routing half of issue #45: a
// vswitch declaring `member:` homes its subnet on one cluster member, and every
// other member needs a managed override route for that subnet via the home
// member's underlay address. The Incus network object itself stays
// cluster-wide because Incus/LXD cannot create a member-local managed network
// (NETWORK-SPEC §8.7); the derived routes are what remove the connected-route
// black hole.
//
// Non-fatal conditions produce warnings; a declaration that cannot be realised
// (member-homed OVN segment, unknown member, unresolvable home address) is a
// CONFIG_ERROR so plan/apply never reports success while routing is missing.
func deriveMemberSegmentRoutes(loaded []*config.Config, opts routes.ResolveOptions) ([]config.HostRoute, []string, error) {
	fleet, err := network.Union(loaded)
	if err != nil {
		return nil, nil, &exitError{code: 3, err: err}
	}
	var homed []*network.VSwitch
	for _, vs := range fleet.VSwitches {
		if vs.Status == "absent" || vs.Member == "" {
			continue
		}
		homed = append(homed, vs)
	}
	if len(homed) == 0 {
		return nil, nil, nil
	}

	if !opts.HasProvider {
		// An offline plan (no provider at all) cannot know the members or their
		// addresses. Do not fail the preview, but say exactly what is missing:
		// an online plan/apply always has a provider and never takes this
		// branch.
		return nil, []string{fmt.Sprintf(
			"%d member-homed vswitch segment(s) are declared but cluster membership could not be read (offline plan); derived override routes are not previewed — run against the cluster to plan them",
			len(homed))}, nil
	}
	if !opts.ClusteredKnown {
		// A provider exists, so this is an online plan/apply: silently skipping
		// the derived routes would report success while routing is absent (the
		// exact #45/#46 failure class). Fail loudly instead.
		return nil, nil, &exitError{code: 4, err: fmt.Errorf(
			"%d member-homed vswitch segment(s) are declared but the provider cluster state could not be read, so the derived override routes cannot be planned; retry the operation, or declare the member transports under hosts: (and connect to the cluster) so they can be resolved",
			len(homed))}
	}
	if !opts.Clustered {
		return nil, nil, &exitError{code: 3, err: fmt.Errorf(
			"vswitch %q: member: %q requires a clustered provider (a member-homed segment has no meaning on a standalone host); remove member: or connect to the cluster",
			homed[0].Name, homed[0].Member)}
	}
	if !opts.ClusterMembersKnown {
		return nil, nil, &exitError{code: 3, err: fmt.Errorf(
			"vswitch %q: member: %q cannot be resolved because the cluster member list could not be read; retry, or remove the member: key",
			homed[0].Name, homed[0].Member)}
	}

	var derived []config.HostRoute
	var warnings []string
	for _, vs := range homed {
		if vs.EffectiveType() == "ovn" {
			return nil, nil, &exitError{code: 3, err: fmt.Errorf(
				"vswitch %q: member: is not supported on type: ovn (an OVN segment is routed by the OVN fabric, not by host routes); use a bridge segment",
				vs.Name)}
		}
		if !slices.Contains(opts.ClusterMembers, vs.Member) {
			return nil, nil, &exitError{code: 3, err: fmt.Errorf(
				"vswitch %q: member %q is not a cluster member (members: %s); fix the name or remove the member: key",
				vs.Name, vs.Member, strings.Join(opts.ClusterMembers, ", "))}
		}
		if vs.Subnet == nil {
			return nil, nil, &exitError{code: 3, err: fmt.Errorf("vswitch %q: member: %q requires a valid ipv4 subnet", vs.Name, vs.Member)}
		}
		if len(opts.ClusterMembers) <= 1 {
			// Single-member cluster: the home member already holds the connected
			// route, so no derived route is needed and no underlay address has
			// to resolve (ROUTES-SPEC §6, P2-5).
			continue
		}
		homeAddr, err := homeMemberAddress(vs, opts)
		if err != nil {
			return nil, nil, &exitError{code: 3, err: fmt.Errorf("vswitch %q: %w", vs.Name, err)}
		}
		destination := vs.Subnet.String()
		for _, member := range opts.ClusterMembers {
			if member == vs.Member {
				continue
			}
			derived = append(derived, config.HostRoute{
				Member:      member,
				Destination: destination,
				Via:         homeAddr,
				Override:    true,
				Derived:     "vswitch:" + vs.Name,
			})
		}
		warnings = append(warnings, fmt.Sprintf(
			"vswitch %q is homed on cluster member %q: managed override routes for %s will be installed on the other member(s) via %s (the Incus network remains cluster-wide by daemon contract)",
			vs.Name, vs.Member, destination, homeAddr))
	}
	return derived, warnings, nil
}

// homeMemberAddress resolves the underlay address other members should use as
// the next hop for a member-homed segment. An explicit hosts: ssh target wins;
// otherwise the provider's cluster-member API URL host is used (the same
// address an operator uses to reach the daemon). The result must be an IPv4
// address because it becomes a route gateway.
func homeMemberAddress(vs *network.VSwitch, opts routes.ResolveOptions) (string, error) {
	member := vs.Member
	if vs.Via != "" {
		return vs.Via, nil
	}
	var candidate string
	if target, ok := opts.Hosts[member]; ok {
		if addr := sshTargetAddress(target); addr != "" {
			candidate = addr
		}
	}
	if candidate == "" {
		if rawURL := opts.ClusterMemberURLs[member]; rawURL != "" {
			candidate = memberHostFromURL(rawURL)
		}
	}
	if candidate == "" {
		return "", fmt.Errorf(
			"cannot resolve the underlay address of home member %q: set via: <ipv4-address> on the vswitch (preferred when the member is local or its API URL is not the routing underlay), or declare hosts[%q]: ssh://root@<address> so lxm can derive the next hop for the segment's override routes, or declare explicit host_routes entries",
			member, member)
	}
	addr, parseErr := netip.ParseAddr(candidate)
	if parseErr != nil || !addr.Unmap().Is4() {
		return "", fmt.Errorf(
			"home member %q resolves to %q, which is not a usable IPv4 underlay address: set via: <ipv4-address> on vswitch %q, or declare hosts[%q]: ssh://root@<ipv4-address> (derived route gateways must be IP addresses)",
			member, candidate, vs.Name, member)
	}
	return addr.Unmap().String(), nil
}

// sshTargetAddress extracts the host of an ssh:// transport target; "" when
// the target is local or not an ssh URL.
func sshTargetAddress(target string) string {
	if target == "" || target == "local" || !strings.HasPrefix(target, "ssh://") {
		return ""
	}
	parsed, err := url.Parse(target)
	if err != nil || parsed.Hostname() == "" {
		return ""
	}
	return parsed.Hostname()
}

// memberHostFromURL extracts the host of a cluster-member API URL
// ("https://10.30.1.107:8443" -> "10.30.1.107").
func memberHostFromURL(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return parsed.Hostname()
}

// mergeDerivedHostRoutes merges explicit host_routes entries with the routes
// derived from member-homed vswitches. An explicit entry always wins for the
// same (member, destination) and the shadowed derivation is reported as a
// warning so the operator knows the vswitch's home no longer drives routing
// for that member.
func mergeDerivedHostRoutes(cfg *config.HostRoutesConfig, derived []config.HostRoute) (*config.HostRoutesConfig, []string) {
	if len(derived) == 0 {
		return cfg, nil
	}
	merged := &config.HostRoutesConfig{Proto: cfg.EffectiveProto()}
	if cfg != nil && cfg.Members != nil {
		merged.Members = append([]string{}, cfg.Members...)
	}
	explicit := make(map[string]bool)
	if cfg != nil {
		explicit = make(map[string]bool, len(cfg.Entries))
		merged.Entries = append(merged.Entries, cfg.Entries...)
		for _, entry := range cfg.Entries {
			explicit[entry.Member+"\x00"+entry.Destination] = true
		}
	}
	var warnings []string
	for _, entry := range derived {
		if explicit[entry.Member+"\x00"+entry.Destination] {
			warnings = append(warnings, fmt.Sprintf(
				"explicit host_routes entry for %s on member %q takes precedence over the route derived from %s",
				entry.Destination, entry.Member, entry.Derived))
			continue
		}
		merged.Entries = append(merged.Entries, entry)
	}
	return merged, warnings
}

// routeResolveOptions gathers the data the member resolver may use. Provider
// discovery failures are deliberately tolerated here (they degrade to "unknown"
// so the resolver emits an actionable CONFIG_ERROR naming the member), but they
// never cause a member to be skipped.
func routeResolveOptions(ctx context.Context, svc provider.Driver, loaded []*config.Config) (routes.ResolveOptions, error) {
	hosts, err := config.CollectHosts(loaded)
	if err != nil {
		return routes.ResolveOptions{}, &exitError{code: 3, err: err}
	}
	ovsHosts, err := config.CollectOvsHosts(loaded)
	if err != nil {
		return routes.ResolveOptions{}, &exitError{code: 3, err: err}
	}
	opts := routes.ResolveOptions{Hosts: hosts, OvsHosts: ovsHosts}
	if hostname, err := os.Hostname(); err == nil {
		opts.Hostname = hostname
	}
	if svc == nil {
		return opts, nil
	}
	opts.HasProvider = true
	// The provider's "local member name" is only "this machine" when the
	// endpoint is a host-local Unix socket and no --target is set (P1-1).
	opts.ProviderIsLocal = svc.IsLocalEndpoint()
	opts.ProviderTarget = svc.TargetNode()
	if local, err := svc.LocalMemberName(ctx); err == nil {
		opts.LocalMember = local
		opts.LocalMemberKnown = true
	}
	if clustered, err := svc.IsClustered(ctx); err == nil {
		opts.Clustered = clustered
		opts.ClusteredKnown = true
		if clustered {
			if members, err := svc.GetClusterMembers(ctx); err == nil {
				names := make([]string, 0, len(members))
				urls := make(map[string]string, len(members))
				for _, member := range members {
					names = append(names, member.ServerName)
					if member.URL != "" {
						urls[member.ServerName] = member.URL
					}
				}
				sort.Strings(names)
				opts.ClusterMembers = names
				opts.ClusterMembersKnown = true
				opts.ClusterMemberURLs = urls
			}
		}
	}
	return opts, nil
}

// hostRoutesError maps a routes package error to the CLI exit-code contract:
// configuration/foreign-route conflicts are exit 3, transport failures exit 4.
func hostRoutesError(context string, err error) error {
	if err == nil {
		return nil
	}
	var cfgErr *routes.ConfigError
	if errors.As(err, &cfgErr) {
		return &exitError{code: 3, err: fmt.Errorf("%s: %w", context, err)}
	}
	return &exitError{code: 4, err: fmt.Errorf("%s: %w", context, err)}
}

// printHostRouteSteps renders the planned host-route steps for text plan output.
// Changed steps are marked `*`, observations `-`; step warnings are printed
// inline and returned so the caller does not repeat them in the aggregate
// Warning: block. The observation scope (the members whose FIB the fleet owns)
// is always rendered so operators can see which hosts will be observed and
// which members can lose orphaned routes (R2-P2-6). A nil scope means the route
// plane is disabled and nothing is printed; a non-nil empty scope is an enabled
// plane with no observed members.
func printHostRouteSteps(w io.Writer, steps []plan.RouteStep, scope []string, quiet bool) []string {
	if scope == nil && len(steps) == 0 {
		return nil
	}
	sorted := sortRouteStepsForOutput(steps)
	if scope == nil {
		fmt.Fprintf(w, "Host routes: %d step(s)\n", len(sorted))
	} else {
		fmt.Fprintf(w, "Host routes: %d step(s) on members %s\n", len(sorted), formatRouteScope(scope))
	}
	var printedWarnings []string
	for _, step := range sorted {
		marker := "*"
		if !step.Changed {
			marker = "-"
		}
		fmt.Fprintf(w, "  %s %s\n", marker, formatRouteStepLine(step))
		for _, d := range step.Diff {
			fmt.Fprintf(w, "      %s: %v -> %v\n", d.Field, d.Old, d.New)
		}
		if quiet {
			continue
		}
		for _, warning := range step.Warnings {
			fmt.Fprintf(w, "      warning: %s\n", warning)
			printedWarnings = append(printedWarnings, warning)
		}
	}
	return printedWarnings
}

// formatRouteScope renders the route observation scope for plan text.
func formatRouteScope(scope []string) string {
	if len(scope) == 0 {
		return "(none)"
	}
	return strings.Join(scope, ", ")
}

// formatRouteStepLine renders one deterministic step line, e.g.
//
//	create_route 10.99.13.0/24 on lab via 10.30.1.107
//	check_route 10.99.12.0/24 on node2 — already routed by an unmanaged route
func formatRouteStepLine(step plan.RouteStep) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s", step.Kind, step.Destination)
	if step.Member != "" {
		fmt.Fprintf(&b, " on %s", step.Member)
	}
	if step.Via != "" {
		fmt.Fprintf(&b, " via %s", step.Via)
	}
	if step.Device != "" {
		fmt.Fprintf(&b, " dev %s", step.Device)
	}
	if step.Metric != nil && *step.Metric != 0 {
		fmt.Fprintf(&b, " metric %d", *step.Metric)
	}
	if step.Summary != "" {
		b.WriteString(" — " + step.Summary)
	}
	if step.Derived != "" {
		b.WriteString(" (derived from " + step.Derived + ")")
	}
	return b.String()
}

// sortRouteStepsForOutput returns a copy of steps in deterministic display
// order: kind, member, destination, next hop.
func sortRouteStepsForOutput(steps []plan.RouteStep) []plan.RouteStep {
	out := make([]plan.RouteStep, len(steps))
	copy(out, steps)
	sort.SliceStable(out, func(i, j int) bool {
		orderI := plan.RouteStepKindOrder(out[i].Kind)
		orderJ := plan.RouteStepKindOrder(out[j].Kind)
		if orderI != orderJ {
			return orderI < orderJ
		}
		if out[i].Member != out[j].Member {
			return out[i].Member < out[j].Member
		}
		if out[i].Destination != out[j].Destination {
			return out[i].Destination < out[j].Destination
		}
		if out[i].Via != out[j].Via {
			return out[i].Via < out[j].Via
		}
		return out[i].Device < out[j].Device
	})
	return out
}
