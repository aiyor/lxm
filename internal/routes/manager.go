package routes

import (
	"context"
	"fmt"
	"slices"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/hostexec"
	"github.com/aiyor/lxm/internal/plan"
)

// Manager is the package-level façade used by the CLI: it owns the desired
// fleet host-route configuration, the resolvable observation member set and a
// transport client, and exposes plan and apply. Every command it runs goes
// through the injectable Runner behind Client, so no test requires root or a
// real remote host (ROUTES-SPEC §5).
type Manager struct {
	cfg     *config.HostRoutesConfig
	client  *Client
	members []string
}

// NewManager returns a Manager for the unioned host_routes: configuration,
// using the resolved member -> transport map. The map is both the execution
// transport and the observation scope: the route plane only observes the
// bounded members the caller resolved (explicit host_routes.members: or the
// declared/derived route members), never every cluster member or every
// hosts: key (R2-P1-1).
func NewManager(cfg *config.HostRoutesConfig, transports map[string]string) *Manager {
	client := NewClient(transports)
	return &Manager{cfg: cfg, client: client, members: client.Members()}
}

// NewManagerWithClient returns a Manager using the supplied transport client.
// It is the seam used by tests and by callers that share a client.
func NewManagerWithClient(cfg *config.HostRoutesConfig, client *Client) *Manager {
	if client == nil {
		client = NewClient(nil)
	}
	return &Manager{cfg: cfg, client: client, members: client.Members()}
}

// NewManagerWithMembers returns a Manager whose observation scope is the
// explicit bounded member list (the CLI resolves exactly the route-plane scope
// before constructing it).
func NewManagerWithMembers(cfg *config.HostRoutesConfig, transports map[string]string, members []string) *Manager {
	client := NewClient(transports)
	return &Manager{cfg: cfg, client: client, members: sortedUnique(members, client.Members())}
}

// Client returns the transport client (read-only use).
func (m *Manager) Client() *Client {
	if m == nil {
		return nil
	}
	return m.client
}

// Config returns the desired configuration the manager reconciles.
func (m *Manager) Config() *config.HostRoutesConfig {
	if m == nil {
		return nil
	}
	return m.cfg
}

// Members returns the observation member set in deterministic order.
func (m *Manager) Members() []string {
	if m == nil {
		return nil
	}
	return sortedUnique(m.members, m.client.Members())
}

// Plan observes live host-route state and computes the reconciliation steps.
// The returned steps are ordered by plan.RouteStepKindOrder; observational steps
// (Changed=false) carry warnings and must not be executed. The returned
// warnings are the step warnings, observation-level findings (e.g. a managed
// route in a non-main table that was skipped) and the forwarding-precondition
// warnings for members whose routing work would be black-holed.
//
// A manager whose configuration is present but declares no entries still plans:
// the block means this fleet owns the route plane on its bounded observation
// members, so every orphaned managed route there is deleted.
func (m *Manager) Plan(ctx context.Context) ([]plan.RouteStep, []string, error) {
	if m == nil || m.cfg == nil {
		return nil, nil, nil
	}
	members := m.Members()
	live, err := m.client.FetchState(ctx, m.cfg, members)
	if err != nil {
		return nil, nil, err
	}
	steps, err := NewReconciler().Plan(m.cfg, live)
	if err != nil {
		return nil, nil, err
	}
	warnings := CollectWarnings(steps)
	for _, member := range live.SortedMembers() {
		warnings = append(warnings, live.Members[member].Warnings...)
	}
	warnings = append(warnings, m.forwardingWarnings(ctx, steps)...)
	return steps, dedupeStrings(warnings), nil
}

// forwardingWarnings probes the kernel forwarding prerequisites on every member
// that needs routing work (a changed route step) or declares a derived route
// (issue #45 member-homed segments). A member with forwarding disabled
// black-holes every routed segment while apply still exits 0, so the plan says
// it up front (ROUTES-SPEC §6). A probe failure is a warning, never an error:
// the observation is advisory and unreadable /proc files must not fail plan.
func (m *Manager) forwardingWarnings(ctx context.Context, steps []plan.RouteStep) []string {
	affected := make(map[string]bool)
	ipv6Members := make(map[string]bool)
	anyRoutingWork := false
	// Derived declarations need forwarding even when the plan is converged, so
	// they are part of the affected set independently of the planned steps.
	if m.cfg != nil {
		for _, entry := range m.cfg.Entries {
			if entry.Member == "" || entry.Derived == "" {
				continue
			}
			affected[entry.Member] = true
			anyRoutingWork = true
			if RouteDestinationIsIPv6(entry.Destination) {
				ipv6Members[entry.Member] = true
			}
		}
	}
	for _, step := range steps {
		if step.Member == "" {
			continue
		}
		if !step.Changed && step.Derived == "" {
			continue
		}
		affected[step.Member] = true
		// A changed step means work is being applied; a derived route means a
		// member-homed segment needs forwarding even when it is already
		// converged.
		anyRoutingWork = true
		if RouteDestinationIsIPv6(step.Destination) {
			ipv6Members[step.Member] = true
		}
	}
	if !anyRoutingWork {
		return nil
	}
	members := make([]string, 0, len(affected))
	for member := range affected {
		members = append(members, member)
	}
	slices.Sort(members)
	return forwardingWarningsFor(ctx, m.client.runner, members, ipv6Members)
}

// ForwardingWarnings probes the IPv4 (and optionally IPv6) kernel forwarding
// prerequisites on the supplied hosts through runner and returns advisory
// warnings. It exists for members that need forwarding without being route
// scope: the home member of a member-homed vswitch forwards the segment's
// traffic even though it carries no override route (issue #45). The caller
// resolves a separate transport map for those hosts, so they never become
// route/orphan scope.
//
// A "0" value or an unreadable /proc file is a warning, never an error: the
// precondition is advisory and a probe failure must not fail a plan.
func ForwardingWarnings(ctx context.Context, runner hostexec.Runner, members []string, hasV6 bool) []string {
	if runner == nil || len(members) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(members))
	unique := make([]string, 0, len(members))
	ipv6Members := make(map[string]bool, len(members))
	for _, member := range members {
		if member == "" || seen[member] {
			continue
		}
		seen[member] = true
		unique = append(unique, member)
		if hasV6 {
			ipv6Members[member] = true
		}
	}
	slices.Sort(unique)
	return forwardingWarningsFor(ctx, runner, unique, ipv6Members)
}

// forwardingWarningsFor is the shared forwarding-precondition probe.
func forwardingWarningsFor(ctx context.Context, runner hostexec.Runner, members []string, ipv6Members map[string]bool) []string {
	if runner == nil || len(members) == 0 {
		return nil
	}
	var warnings []string
	for _, member := range members {
		value, ok := readSysctl(ctx, runner, member, "/proc/sys/net/ipv4/ip_forward")
		switch {
		case !ok:
			warnings = append(warnings, fmt.Sprintf(
				"could not read member %q's IPv4 forwarding state (net.ipv4.ip_forward); verify forwarding is enabled — routed segments may be black-holed",
				member))
		case value == "0":
			warnings = append(warnings, fmt.Sprintf(
				"member %q does not forward IPv4 packets (net.ipv4.ip_forward=0); routed segments will be black-holed until forwarding is enabled",
				member))
		}
		if !ipv6Members[member] {
			continue
		}
		value, ok = readSysctl(ctx, runner, member, "/proc/sys/net/ipv6/conf/all/forwarding")
		switch {
		case !ok:
			warnings = append(warnings, fmt.Sprintf(
				"could not read member %q's IPv6 forwarding state (net.ipv6.conf.all.forwarding); verify forwarding is enabled — routed segments may be black-holed",
				member))
		case value == "0":
			warnings = append(warnings, fmt.Sprintf(
				"member %q does not forward IPv6 packets (net.ipv6.conf.all.forwarding=0); routed segments will be black-holed until forwarding is enabled",
				member))
		}
	}
	return warnings
}

// Apply executes the changed steps. It is idempotent: the executor re-observes
// live state and skips anything already reconciled, then re-observes the
// affected members to prove the declared state was reached (a foreign route left
// on an override destination is an error, not a silent success).
func (m *Manager) Apply(ctx context.Context, steps []plan.RouteStep) ([]Result, error) {
	if m == nil || m.cfg == nil {
		if len(steps) == 0 {
			return []Result{}, nil
		}
		return nil, &ConfigError{Err: fmt.Errorf("host routes manager has no configuration")}
	}
	return NewExecutorWithMembers(m.client, m.Members()).Apply(ctx, steps, m.cfg)
}

// sortedUnique merges member lists into one deterministic, de-duplicated slice.
func sortedUnique(lists ...[]string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, list := range lists {
		for _, member := range list {
			if member == "" || seen[member] {
				continue
			}
			seen[member] = true
			out = append(out, member)
		}
	}
	slices.Sort(out)
	return out
}
