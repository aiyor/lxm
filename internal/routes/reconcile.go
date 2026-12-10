package routes

import (
	"fmt"
	"net/netip"
	"sort"
	"strconv"
	"strings"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/plan"
)

// ----------------------------------------------------------------------------
// Pure reconciliation (ROUTES-SPEC §4)
//
// The reconciler never executes anything. It diffs the declared host routes
// against a LiveState snapshot and returns plan.RouteStep values. An internal
// action additionally carries the concrete commands an Executor runs when the
// step is changed, so "what changed" and "what to type" have one source of
// truth.
//
// Ownership rule: lxm only ever mutates routes returned by the configured
// `ip route show proto <p>` selector, plus (with `override: true`) the exact
// foreign route observed on a declared destination. A foreign route on a
// declared destination without override is never touched: if it already
// satisfies the declaration it is reported as an observation; if it differs it
// is a hard CONFIG_ERROR.
//
// Metric semantics: `metric` is an optional pin. When it is absent the kernel
// picks a family default (IPv4 static 0, IPv6 static 1024, connected 0/256), so
// the reconciler compares via/device only and never reports metric drift. An
// explicitly declared metric is compared exactly. An explicit `metric: 0` on an
// IPv6 destination is rejected at config normalization because the kernel
// coerces it to 1024.
// ----------------------------------------------------------------------------

// Reconciler computes the host-route reconciliation plan. It is pure: every
// command execution lives behind Client/Executor.
type Reconciler struct{}

// NewReconciler returns the default host-route reconciler.
func NewReconciler() *Reconciler { return &Reconciler{} }

// action is one reconciliation unit: a plan step plus the commands that realise
// it. commands is empty for observational (Changed=false) steps, which exist
// only to carry warnings such as a foreign route satisfying the declaration.
//
// Multi-command actions are destructive exactly when a delete precedes an add,
// so they carry rollback commands: argv lines that undo the mutations the
// action already performed when a later command fails (P1-2). The Executor runs
// them in reverse order, best effort, so a failed override/update restores the
// pre-apply FIB instead of leaving a hole where a connected route used to be.
type action struct {
	kind        string
	member      string
	destination string
	via         string
	device      string
	metric      *int
	override    bool
	derived     string
	changed     bool
	summary     string
	diff        []plan.FieldDiff
	warnings    []string
	commands    [][]string
	// rollback lists the undo commands in forward correspondence order; the
	// executor executes them in reverse order.
	rollback [][]string
}

// baseKey identifies one action class across a fresh recomputation (attribute
// values are excluded so a duplicate-route delete still matches after
// re-observation; ordering within a class is positional).
func baseKey(kind, member, destination string) string {
	return kind + "\x00" + member + "\x00" + destination
}

// destinationKey identifies an action's (member, destination) identity,
// independent of its kind: the executor uses it to find the freshly recomputed
// action for a planned step even when drift changed the action's class between
// plan and apply (P2-3).
func destinationKey(member, destination string) string {
	return member + "\x00" + destination
}

// Plan computes the reconciliation steps for desired against live. It returns
// an error only for declaration problems that must stop the plan (a foreign
// route lxm refuses to hijack).
func (r *Reconciler) Plan(desired *config.HostRoutesConfig, live *LiveState) ([]plan.RouteStep, error) {
	actions, err := computeActions(desired, live)
	if err != nil {
		return nil, err
	}
	// Annotate steps with the declaration's Derived marker so plan output can
	// distinguish derived routes (issue #45: member-homed vswitch segments)
	// from explicit host_routes entries. A delete_route keeps the marker only
	// when the destination is still declared for that member (duplicate-route
	// deletion); orphan deletes have no declaration and keep an empty marker.
	derived := make(map[string]string)
	if desired != nil {
		derived = make(map[string]string, len(desired.Entries))
		for _, entry := range desired.Entries {
			if entry.Derived != "" {
				derived[destinationKey(entry.Member, entry.Destination)] = entry.Derived
			}
		}
	}
	steps := make([]plan.RouteStep, 0, len(actions))
	for _, act := range actions {
		marker := act.derived
		if marker == "" {
			marker = derived[destinationKey(act.member, act.destination)]
		}
		steps = append(steps, plan.RouteStep{
			Kind:        act.kind,
			Member:      act.member,
			Destination: act.destination,
			Via:         act.via,
			Device:      act.device,
			Metric:      cloneInt(act.metric),
			Override:    act.override,
			Derived:     marker,
			Changed:     act.changed,
			Summary:     act.summary,
			Diff:        act.diff,
			Warnings:    act.warnings,
		})
	}
	return steps, nil
}

// CollectWarnings gathers the warnings carried by plan steps in plan order,
// de-duplicated.
func CollectWarnings(steps []plan.RouteStep) []string {
	seen := make(map[string]bool)
	var out []string
	for _, step := range steps {
		for _, warning := range step.Warnings {
			if warning == "" || seen[warning] {
				continue
			}
			seen[warning] = true
			out = append(out, warning)
		}
	}
	return out
}

// computeActions is the shared plan/apply engine.
func computeActions(desired *config.HostRoutesConfig, live *LiveState) ([]*action, error) {
	if desired == nil {
		return nil, nil
	}
	if live == nil {
		live = NewLiveState()
	}
	proto := desired.EffectiveProto()
	declMemberList, grouped := desired.RoutesByMember()
	declaredMembers := make(map[string]bool, len(declMemberList))
	for _, member := range declMemberList {
		declaredMembers[member] = true
	}
	// Observe/compute for the union of declared members and members present in
	// the live snapshot: a member whose last declaration was removed still has
	// its orphaned managed routes in the snapshot and must plan their deletion.
	members := make([]string, 0, len(declaredMembers)+len(live.Members))
	for member := range live.Members {
		if !declaredMembers[member] {
			members = append(members, member)
		}
	}
	members = append(members, declMemberList...)
	sort.Strings(members)

	actions := make([]*action, 0, len(desired.Entries))
	for _, member := range members {
		liveMember := live.Members[member]
		declared := make(map[string]config.HostRoute, len(grouped[member]))
		for _, entry := range grouped[member] {
			declared[entry.Destination] = entry
			entryActions, err := reconcileEntry(entry, liveMember, proto)
			if err != nil {
				return nil, err
			}
			actions = append(actions, entryActions...)
		}
		if len(grouped[member]) == 0 && liveMember == nil {
			continue
		}
		actions = append(actions, orphanActions(member, liveMember, declared, proto)...)
	}
	sortActions(actions)
	return actions, nil
}

// reconcileEntry classifies one declared (member, destination) against live
// state according to the ROUTES-SPEC §4 drift table.
func reconcileEntry(entry config.HostRoute, live *LiveMember, proto int) ([]*action, error) {
	managed := live.ManagedFor(entry.Destination)
	foreign := live.ForeignFor(entry.Destination)
	modelled, unmodelled := splitModelled(managed)

	matchIndex := -1
	for i, route := range modelled {
		if routeSatisfies(entry, route) {
			matchIndex = i
			break
		}
	}

	if len(modelled) == 0 {
		if len(unmodelled) > 0 {
			return []*action{unmodelledManagedAction(entry.Member, entry.Destination, unmodelled)}, nil
		}
		if len(foreign) == 0 {
			return []*action{createRouteAction(entry, proto)}, nil
		}
		if foreignSatisfies(entry, foreign) {
			observed := foreign[0]
			return []*action{{
				kind:        "check_route",
				member:      entry.Member,
				destination: entry.Destination,
				via:         observed.Via,
				device:      observed.Device,
				metric:      intPtr(observed.Metric),
				changed:     false,
				summary:     fmt.Sprintf("already routed by an unmanaged route (%s) — left alone", describeRoute(observed)),
				warnings: []string{fmt.Sprintf(
					"route %s on member %q is already satisfied by an unmanaged route (%s); lxm does not adopt it and will report drift but never touch it (remove it, or set override: true to let lxm own the route)",
					entry.Destination, entry.Member, describeRoute(observed))},
			}}, nil
		}
		if !entry.Override {
			return nil, &ConfigError{Err: fmt.Errorf(
				"route %s on member %q is already routed by an unmanaged route (%s); refusing to hijack a foreign route — remove it, or set override: true on the host_routes entry",
				entry.Destination, entry.Member, describeForeign(foreign))}
		}
		if err := overrideableForeign(entry, foreign); err != nil {
			return nil, err
		}
		// `ip route replace` only replaces a route with the same FIB key
		// (destination + metric), and the kernel's family defaults differ. A
		// deterministic exact delete followed by an add is the only safe form
		// when the declared metric collides with a foreign route's FIB key.
		// Otherwise the managed route is installed first at a non-colliding
		// metric and the foreign routes are removed afterwards, so a failed add
		// (unreachable gateway, permissions, ...) leaves the working route in
		// place instead of destroying it before the replacement exists.
		observed := foreign[0]
		preAdd, collides := choosePreAddMetric(entry, foreign)
		var commands [][]string
		var rollback [][]string
		addPair := func(forward, undo []string) {
			commands = append(commands, forward)
			rollback = append(rollback, undo)
		}
		if collides {
			// The declared metric shares its FIB key with an observed foreign
			// route, so an add-first would fail with EEXIST. Delete exactly,
			// then add; a failed add restores the captured foreign routes.
			for _, route := range foreign {
				addPair(foreignDeleteArgv(route), foreignAddArgv(route))
			}
			addPair(addArgv(entry, proto), nil)
		} else {
			addPair(addArgvWithMetric(entry, proto, &preAdd),
				deleteManagedFormArgv(entry.Destination, entry.Via, entry.Device, &preAdd, proto))
			for _, route := range foreign {
				addPair(foreignDeleteArgv(route), foreignAddArgv(route))
			}
			for _, argv := range normaliseMetricCommands(entry, proto, preAdd) {
				addPair(argv, nil)
			}
		}
		act := &action{
			kind:        "update_route",
			member:      entry.Member,
			destination: entry.Destination,
			via:         entry.Via,
			device:      entry.Device,
			metric:      cloneInt(entry.Metric),
			override:    true,
			changed:     true,
			summary:     overrideSummary(foreign),
			warnings:    []string{overrideWarning(entry, observed, proto)},
			commands:    commands,
			rollback:    rollback,
		}
		act.diff = diffAgainstRoute(entry, observed)
		return []*action{act}, nil
	}

	// At least one modelled managed route exists: converge on exactly one
	// route with the declared attributes.
	if matchIndex >= 0 {
		var actions []*action
		for i, route := range modelled {
			if i == matchIndex {
				continue
			}
			actions = append(actions, deleteRouteAction(entry.Member, route, proto, "duplicate managed route removed"))
		}
		if len(unmodelled) > 0 {
			actions = append(actions, unmodelledManagedAction(entry.Member, entry.Destination, unmodelled))
		}
		switch {
		case len(foreign) > 0 && entry.Override:
			if err := overrideableForeign(entry, foreign); err != nil {
				return nil, err
			}
			commands := make([][]string, 0, len(foreign))
			rollback := make([][]string, 0, len(foreign))
			for _, route := range foreign {
				commands = append(commands, foreignDeleteArgv(route))
				rollback = append(rollback, foreignAddArgv(route))
			}
			actions = append(actions, &action{
				kind:        "update_route",
				member:      entry.Member,
				destination: entry.Destination,
				via:         entry.Via,
				device:      entry.Device,
				metric:      cloneInt(entry.Metric),
				override:    true,
				changed:     true,
				summary:     fmt.Sprintf("clears %s so the managed route owns the destination", describeForeign(foreign)),
				warnings:    []string{overrideWarning(entry, foreign[0], proto)},
				commands:    commands,
				rollback:    rollback,
			})
		case len(foreign) > 0:
			actions = append(actions, foreignCoexistenceAction(entry, foreign))
		}
		return actions, nil
	}

	// Managed attributes differ: converge on one managed route with the declared
	// attributes. When the new route's FIB key (destination + metric) differs
	// from every observed managed route's key, the add runs first so a failed
	// add leaves the previous route in place (non-destructive failure); the
	// delete of the old forms is rolled back by re-adding them if it fails.
	// When the FIB key is shared, or a foreign route occupies the new key, an
	// add-first would collide with EEXIST, so delete exactly and then add with
	// rollback commands that restore the previous forms.
	primary := modelled[0]
	diff := diffAgainstRoute(entry, primary)
	newMetric := effectiveRouteMetric(entry)
	sameKey := false
	for _, route := range modelled {
		if route.Metric == newMetric {
			sameKey = true
			break
		}
	}
	foreignKeyCollision := false
	var deletedForeign []LiveHostRoute
	if entry.Override {
		deletedForeign = foreign
		for _, route := range foreign {
			if route.Metric == newMetric {
				foreignKeyCollision = true
				break
			}
		}
	}
	var commands [][]string
	var rollback [][]string
	addPair := func(forward, undo []string) {
		commands = append(commands, forward)
		rollback = append(rollback, undo)
	}
	if !sameKey && !foreignKeyCollision {
		addPair(addArgv(entry, proto), deleteManagedFormArgv(entry.Destination, entry.Via, entry.Device, &newMetric, proto))
		for _, route := range modelled {
			addPair(deleteArgv(route, proto), managedReaddArgv(route, proto))
		}
		for _, route := range deletedForeign {
			addPair(foreignDeleteArgv(route), foreignAddArgv(route))
		}
		for _, argv := range normaliseMetricCommands(entry, proto, newMetric) {
			addPair(argv, nil)
		}
	} else {
		for _, route := range modelled {
			addPair(deleteArgv(route, proto), managedReaddArgv(route, proto))
		}
		for _, route := range deletedForeign {
			addPair(foreignDeleteArgv(route), foreignAddArgv(route))
		}
		addPair(addArgv(entry, proto), nil)
	}
	act := &action{
		kind:        "update_route",
		member:      entry.Member,
		destination: entry.Destination,
		via:         entry.Via,
		device:      entry.Device,
		metric:      cloneInt(entry.Metric),
		changed:     true,
		summary:     describeDiff(diff),
		diff:        diff,
		commands:    commands,
		rollback:    rollback,
	}
	switch {
	case len(foreign) > 0 && entry.Override:
		if err := overrideableForeign(entry, foreign); err != nil {
			return nil, err
		}
		act.override = true
		act.warnings = append(act.warnings, overrideWarning(entry, foreign[0], proto))
	case len(foreign) > 0:
		act.warnings = append(act.warnings, fmt.Sprintf(
			"route %s on member %q also has %s; the kernel may prefer that unmanaged route after the update — lxm never touches it (remove it, or set override: true)",
			entry.Destination, entry.Member, describeForeign(foreign)))
	}
	actions := []*action{act}
	if len(unmodelled) > 0 {
		actions = append(actions, unmodelledManagedAction(entry.Member, entry.Destination, unmodelled))
	}
	return actions, nil
}

// overrideSummary renders the plan summary for a foreign-route override without
// the awkward "replaces 2 routes; first is ..." phrasing describeForeign uses for
// hard errors.
func overrideSummary(foreign []LiveHostRoute) string {
	if len(foreign) == 1 {
		return fmt.Sprintf("replaces %s with the declared route", describeRoute(foreign[0]))
	}
	return fmt.Sprintf("replaces %d unmanaged routes with the declared route", len(foreign))
}

// overrideWarning renders the plan warning for a foreign route lxm is about to
// replace. It never prints an empty "via" (a connected route has no gateway).
func overrideWarning(entry config.HostRoute, observed LiveHostRoute, proto int) string {
	return fmt.Sprintf(
		"route %s on member %q overrides an unmanaged route (%s); override: true is declared, so lxm installs its own route with proto %d and removes that unmanaged route — the managed route is added before the delete whenever its FIB key does not collide, so a failed add leaves the existing route in place",
		entry.Destination, entry.Member, describeRoute(observed), proto)
}

// foreignCoexistenceAction reports a managed route that matches the declaration
// while an unmanaged route for the same destination also exists. Without
// override lxm must never touch the foreign route, but the operator has to know
// the kernel may prefer it.
func foreignCoexistenceAction(entry config.HostRoute, foreign []LiveHostRoute) *action {
	return &action{
		kind:        "check_route",
		member:      entry.Member,
		destination: entry.Destination,
		changed:     false,
		summary:     "managed route matches, but an unmanaged route for the destination also exists",
		warnings: []string{fmt.Sprintf(
			"route %s on member %q has a matching managed route but also %s; the kernel may prefer the unmanaged route — lxm never touches it without override: true (remove it, or set override: true to let lxm clear it)",
			entry.Destination, entry.Member, describeForeign(foreign))},
	}
}

// overrideableForeign rejects an override of a foreign route lxm cannot delete
// exactly (multipath or gateway-less shapes). Such routes are never deleted;
// the operator has to remove them manually.
func overrideableForeign(entry config.HostRoute, foreign []LiveHostRoute) error {
	for _, route := range foreign {
		if route.Multipath || (!route.Connected && route.Via == "") || (route.Connected && route.Device == "") {
			return &ConfigError{Err: fmt.Errorf(
				"route %s on member %q is routed by %s, which lxm cannot reproduce as an exact delete; remove that route manually, then apply",
				entry.Destination, entry.Member, describeRoute(route))}
		}
	}
	return nil
}

// orphanActions returns deletion steps for managed routes no longer declared on
// an observed member (the protocol tag is the attribution), and observations for
// managed routes with an unmodellable shape.
func orphanActions(member string, live *LiveMember, declared map[string]config.HostRoute, proto int) []*action {
	if live == nil {
		return nil
	}
	covered := make(map[string]bool)
	var actions []*action
	for _, route := range live.Managed {
		if declared != nil {
			if _, ok := declared[route.Destination]; ok {
				continue
			}
		}
		key := route.Destination + "\x00" + route.Via + "\x00" + route.Device + "\x00" + strconv.Itoa(route.Metric)
		if covered[key] {
			continue
		}
		covered[key] = true
		if route.Unmodelled {
			actions = append(actions, unmodelledManagedAction(member, route.Destination, []LiveHostRoute{route}))
			continue
		}
		actions = append(actions, deleteRouteAction(member, route, proto, "managed route no longer declared",
			fmt.Sprintf("deleting 1 lxm-managed route(s) not declared in this fleet (proto %d) on member %q; another lxm fleet using the same proto/host would be affected — and a removed connected route is not restored automatically",
				proto, member)))
	}
	return actions
}

// splitModelled separates routes lxm can reason about from the unexpected
// shapes it must never delete.
func splitModelled(routes []LiveHostRoute) (modelled, unmodelled []LiveHostRoute) {
	for _, route := range routes {
		if route.Unmodelled || route.Multipath || route.Via == "" {
			unmodelled = append(unmodelled, route)
			continue
		}
		modelled = append(modelled, route)
	}
	return modelled, unmodelled
}

func unmodelledManagedAction(member, destination string, routes []LiveHostRoute) *action {
	warning := fmt.Sprintf(
		"managed route %s on member %q has an unexpected shape (no gateway or multipath nexthops); left in place and never deleted",
		destination, member)
	return &action{
		kind:        "check_route",
		member:      member,
		destination: destination,
		changed:     false,
		summary:     "unexpected managed-route shape; left in place",
		warnings:    []string{warning},
	}
}

// createRouteAction returns a changed create_route action.
func createRouteAction(entry config.HostRoute, proto int) *action {
	return &action{
		kind:        "create_route",
		member:      entry.Member,
		destination: entry.Destination,
		via:         entry.Via,
		device:      entry.Device,
		metric:      cloneInt(entry.Metric),
		changed:     true,
		commands:    [][]string{addArgv(entry, proto)},
		rollback:    [][]string{deleteManagedFormArgv(entry.Destination, entry.Via, entry.Device, entry.Metric, proto)},
	}
}

// deleteRouteAction returns a changed delete_route action using the observed
// route attributes, so a concurrent change makes the exact delete fail instead
// of removing a different route.
func deleteRouteAction(member string, route LiveHostRoute, proto int, summary string, warnings ...string) *action {
	return &action{
		kind:        "delete_route",
		member:      member,
		destination: route.Destination,
		via:         route.Via,
		device:      route.Device,
		metric:      intPtr(route.Metric),
		changed:     true,
		summary:     summary,
		warnings:    warnings,
		commands:    [][]string{deleteArgv(route, proto)},
		rollback:    [][]string{managedReaddArgv(route, proto)},
	}
}

// routeSatisfies reports whether an observed managed route implements the
// declared intent. A nil Metric in the declaration is an unpinned metric: the
// kernel's family default is not part of the intent, so it is not compared
// (IPv6 static routes default to 1024, connected IPv6 routes to 256). A
// declared metric is compared exactly.
func routeSatisfies(entry config.HostRoute, route LiveHostRoute) bool {
	if route.Unmodelled || route.Multipath || route.Via == "" {
		return false
	}
	if route.Via != entry.Via {
		return false
	}
	if !deviceMatches(entry.Device, route.Device) {
		return false
	}
	if entry.Metric != nil && route.Metric != *entry.Metric {
		return false
	}
	return true
}

// foreignSatisfies reports whether a single foreign route already implements
// exactly the declared intent (same gateway and — when declared — the same
// device; the metric is compared only when pinned), so lxm can leave it alone
// and only report.
func foreignSatisfies(entry config.HostRoute, foreign []LiveHostRoute) bool {
	if len(foreign) != 1 {
		return false
	}
	route := foreign[0]
	if route.Unmodelled || route.Multipath || route.Via == "" {
		return false
	}
	if route.Via != entry.Via {
		return false
	}
	if !deviceMatches(entry.Device, route.Device) {
		return false
	}
	if entry.Metric != nil && route.Metric != *entry.Metric {
		return false
	}
	return true
}

// deviceMatches reports whether the observed device satisfies the declared
// device pin (an absent declaration pins nothing).
func deviceMatches(declared, observed string) bool {
	if declared == "" {
		return true
	}
	return declared == observed
}

// diffAgainstRoute renders the attribute deltas of an update. The metric is
// only diffed when the declaration pins it.
func diffAgainstRoute(entry config.HostRoute, route LiveHostRoute) []plan.FieldDiff {
	var diff []plan.FieldDiff
	if route.Via != entry.Via {
		diff = append(diff, plan.FieldDiff{Field: "via", Old: route.Via, New: entry.Via})
	}
	if entry.Device != "" && route.Device != entry.Device {
		diff = append(diff, plan.FieldDiff{Field: "device", Old: route.Device, New: entry.Device})
	}
	if entry.Metric != nil && route.Metric != *entry.Metric {
		diff = append(diff, plan.FieldDiff{Field: "metric", Old: route.Metric, New: *entry.Metric})
	}
	return diff
}

// describeDiff renders update diffs as one summary line.
func describeDiff(diff []plan.FieldDiff) string {
	if len(diff) == 0 {
		return "attributes differ"
	}
	parts := make([]string, 0, len(diff))
	for _, d := range diff {
		parts = append(parts, fmt.Sprintf("%s %v -> %v", d.Field, d.Old, d.New))
	}
	return strings.Join(parts, ", ")
}

// describeRoute renders one observed route for diagnostics. Connected/direct
// routes have no gateway: "via" is omitted instead of printed empty.
func describeRoute(route LiveHostRoute) string {
	if route.Multipath {
		return fmt.Sprintf("proto %s, multipath", routeProtocolLabel(route))
	}
	if route.Via == "" {
		return fmt.Sprintf("proto %s, dev %s (no gateway)", routeProtocolLabel(route), route.Device)
	}
	out := fmt.Sprintf("proto %s via %s", routeProtocolLabel(route), route.Via)
	if route.Device != "" {
		out += ", dev " + route.Device
	}
	if route.Metric != 0 {
		out += fmt.Sprintf(", metric %d", route.Metric)
	}
	return out
}

// describeForeign renders the conflicting foreign route set for the hard error.
func describeForeign(foreign []LiveHostRoute) string {
	if len(foreign) == 1 {
		return describeRoute(foreign[0])
	}
	return fmt.Sprintf("%d routes; first is %s", len(foreign), describeRoute(foreign[0]))
}

// routeProtocolLabel prefers the observed protocol label and falls back to
// "unknown".
func routeProtocolLabel(route LiveHostRoute) string {
	if route.Protocol == "" {
		return "unknown"
	}
	return route.Protocol
}

// ----------------------------------------------------------------------------
// Command construction
// ----------------------------------------------------------------------------

// familyFlag returns the address-family flag for a destination.
func familyFlag(destination string) []string {
	prefix, err := netip.ParsePrefix(destination)
	if err == nil && prefix.Addr().Is6() {
		return []string{"-6"}
	}
	return nil
}

// addArgv builds the create command:
//
//	ip [-6] route add <dst> via <via> [dev <dev>] [metric <m>] proto <p>
//
// The metric is only included when the declaration pins it: an unpinned route
// takes the kernel's family default (0 static/connected on IPv4, 1024 static
// and 256 connected on IPv6), so adding an explicit 0 would be wrong on IPv6.
func addArgv(entry config.HostRoute, proto int) []string {
	return addArgvWithMetric(entry, proto, entry.Metric)
}

// addArgvWithMetric builds the create command with an explicit metric override
// used by the add-first override path (a non-colliding pre-add metric while the
// observed foreign route still owns its FIB key). A zero metric is omitted
// because 0 is the IPv4 default, and an explicit 0 is rejected for IPv6 at
// config normalization.
func addArgvWithMetric(entry config.HostRoute, proto int, metric *int) []string {
	argv := append([]string{"ip"}, familyFlag(entry.Destination)...)
	argv = append(argv, "route", "add", entry.Destination, "via", entry.Via)
	if entry.Device != "" {
		argv = append(argv, "dev", entry.Device)
	}
	if metric != nil && *metric != 0 {
		argv = append(argv, "metric", strconv.Itoa(*metric))
	}
	argv = append(argv, "proto", strconv.Itoa(proto))
	return argv
}

// effectiveRouteMetric returns the FIB metric (destination + metric is the
// kernel FIB key for the main table) an add of entry installs: the pinned
// metric when declared, otherwise the kernel's static-route family default
// (0 IPv4, 1024 IPv6). It is used to decide whether an add-first update would
// collide with an existing route.
func effectiveRouteMetric(entry config.HostRoute) int {
	if entry.Metric != nil {
		return *entry.Metric
	}
	if RouteDestinationIsIPv6(entry.Destination) {
		return 1024
	}
	return 0
}

// choosePreAddMetric selects the metric for an add-before-delete foreign
// override so the new managed route never shares a FIB key with an observed
// foreign route (the add must succeed while those routes still exist):
//
//   - a pinned metric that does not collide is used as declared;
//   - an unpinned declaration (or a colliding one) uses max(observed)+1, at
//     least the family default (1 on IPv4, 1024 on IPv6).
//
// The second return reports a pinned-metric collision: the caller must fall
// back to exact delete-then-add because no non-colliding form of the declared
// route exists before the foreign routes are gone.
func choosePreAddMetric(entry config.HostRoute, foreign []LiveHostRoute) (metric int, collides bool) {
	if entry.Metric != nil {
		for _, route := range foreign {
			if route.Metric == *entry.Metric {
				return 0, true
			}
		}
		return *entry.Metric, false
	}
	maxObserved := 0
	for _, route := range foreign {
		if route.Metric > maxObserved {
			maxObserved = route.Metric
		}
	}
	minimum := 1
	if RouteDestinationIsIPv6(entry.Destination) {
		minimum = 1024
	}
	candidate := maxObserved + 1
	if candidate < minimum {
		candidate = minimum
	}
	for {
		collision := false
		for _, route := range foreign {
			if route.Metric == candidate {
				collision = true
				break
			}
		}
		if !collision {
			return candidate, false
		}
		candidate++
	}
}

// normaliseMetricCommands returns the post-delete normalisation command when
// the route was installed with a temporary pre-add metric that differs from a
// pinned declared metric: `ip route replace <dst> via <gw> [dev] metric <m>
// proto <p>`. It is empty for an unpinned declaration (the metric is not part
// of the intent) and when the pre-add metric already equals the declared one.
func normaliseMetricCommands(entry config.HostRoute, proto int, preAdd int) [][]string {
	if entry.Metric == nil || *entry.Metric == preAdd {
		return nil
	}
	argv := append([]string{"ip"}, familyFlag(entry.Destination)...)
	argv = append(argv, "route", "replace", entry.Destination, "via", entry.Via)
	if entry.Device != "" {
		argv = append(argv, "dev", entry.Device)
	}
	argv = append(argv, "metric", strconv.Itoa(*entry.Metric), "proto", strconv.Itoa(proto))
	return [][]string{argv}
}

// deleteArgv builds the exact delete command for an observed managed route:
//
//	ip [-6] route del <dst> via <via> [dev <dev>] [metric <m>] proto <p>
//
// The observed metric is always included when it is non-zero: on IPv6 the
// kernel assigns 1024 to a route added without a metric, and only the exact
// observed form identifies that route.
func deleteArgv(route LiveHostRoute, proto int) []string {
	argv := append([]string{"ip"}, familyFlag(route.Destination)...)
	argv = append(argv, "route", "del", route.Destination, "via", route.Via)
	if route.Device != "" {
		argv = append(argv, "dev", route.Device)
	}
	if route.Metric != 0 {
		argv = append(argv, "metric", strconv.Itoa(route.Metric))
	}
	if proto != 0 {
		argv = append(argv, "proto", strconv.Itoa(proto))
	}
	return argv
}

// foreignDeleteArgv builds the exact delete command for an observed foreign
// route (only reachable with override: true):
//
//	ip [-6] route del <dst> [via <gw>] [dev <dev>] [metric <m>] [proto <label>]
//
// A connected/kernel route has no gateway, so "via" is omitted. The protocol
// label is included for connected/kernel (and numeric-tagged) routes because
// those are the ones whose FIB identity is otherwise ambiguous.
func foreignDeleteArgv(route LiveHostRoute) []string {
	argv := append([]string{"ip"}, familyFlag(route.Destination)...)
	argv = append(argv, "route", "del", route.Destination)
	if route.Via != "" {
		argv = append(argv, "via", route.Via)
	}
	if route.Device != "" {
		argv = append(argv, "dev", route.Device)
	}
	if route.Metric != 0 {
		argv = append(argv, "metric", strconv.Itoa(route.Metric))
	}
	if label := strings.TrimSpace(route.Protocol); label != "" && protocolLabelIsAddressable(label) {
		argv = append(argv, "proto", label)
	}
	return argv
}

// foreignAddArgv rebuilds the add command for one observed foreign route.
func foreignAddArgv(route LiveHostRoute) []string {
	argv := append([]string{"ip"}, familyFlag(route.Destination)...)
	argv = append(argv, "route", "add", route.Destination)
	if route.Via != "" {
		argv = append(argv, "via", route.Via)
	}
	if route.Device != "" {
		argv = append(argv, "dev", route.Device)
	}
	if route.Metric != 0 {
		argv = append(argv, "metric", strconv.Itoa(route.Metric))
	}
	if label := strings.TrimSpace(route.Protocol); label != "" {
		argv = append(argv, "proto", label)
	}
	if route.Connected {
		scope := route.Scope
		if scope == "" {
			scope = "link"
		}
		argv = append(argv, "scope", scope)
	}
	if route.Prefsrc != "" {
		argv = append(argv, "src", route.Prefsrc)
	}
	return argv
}

// deleteManagedFormArgv builds the exact delete for a managed route from the
// attributes an action installs. It is the rollback of a create and the
// add-first half of an update/override rollback:
//
//	ip [-6] route del <dst> via <via> [dev <dev>] [metric <m>] proto <p>
func deleteManagedFormArgv(destination, via, device string, metric *int, proto int) []string {
	argv := append([]string{"ip"}, familyFlag(destination)...)
	argv = append(argv, "route", "del", destination, "via", via)
	if device != "" {
		argv = append(argv, "dev", device)
	}
	if metric != nil && *metric != 0 {
		argv = append(argv, "metric", strconv.Itoa(*metric))
	}
	if proto != 0 {
		argv = append(argv, "proto", strconv.Itoa(proto))
	}
	return argv
}

// managedReaddArgv rebuilds the add command for an observed managed route. It
// is the rollback of a delete/update: the previous exact managed route is
// re-installed with its observed attributes and the fleet protocol tag.
func managedReaddArgv(route LiveHostRoute, proto int) []string {
	argv := append([]string{"ip"}, familyFlag(route.Destination)...)
	argv = append(argv, "route", "add", route.Destination, "via", route.Via)
	if route.Device != "" {
		argv = append(argv, "dev", route.Device)
	}
	if route.Metric != 0 {
		argv = append(argv, "metric", strconv.Itoa(route.Metric))
	}
	argv = append(argv, "proto", strconv.Itoa(proto))
	return argv
}

// protocolLabelIsAddressable reports whether an observed protocol label can be
// passed back to `ip route del proto`: kernel/boot routes and custom numeric
// tags are addressable, while the display name of a third-party daemon route
// (dhcp, bird, ...) is not needed once the FIB key attributes are exact.
func protocolLabelIsAddressable(label string) bool {
	switch label {
	case "kernel", "boot":
		return true
	}
	for _, r := range label {
		if r < '0' || r > '9' {
			return false
		}
	}
	return label != ""
}

// ----------------------------------------------------------------------------
// Ordering and small helpers
// ----------------------------------------------------------------------------

// sortActions orders actions deterministically: create, update, delete,
// observation; member; destination; then observed attributes for duplicate
// deletes.
func sortActions(actions []*action) {
	sort.SliceStable(actions, func(i, j int) bool {
		orderI := plan.RouteStepKindOrder(actions[i].kind)
		orderJ := plan.RouteStepKindOrder(actions[j].kind)
		if orderI != orderJ {
			return orderI < orderJ
		}
		if actions[i].member != actions[j].member {
			return actions[i].member < actions[j].member
		}
		if actions[i].destination != actions[j].destination {
			return actions[i].destination < actions[j].destination
		}
		if actions[i].via != actions[j].via {
			return actions[i].via < actions[j].via
		}
		if actions[i].device != actions[j].device {
			return actions[i].device < actions[j].device
		}
		return metricValue(actions[i].metric) < metricValue(actions[j].metric)
	})
}

func metricValue(metric *int) int {
	if metric == nil {
		return 0
	}
	return *metric
}

func intPtr(value int) *int { return &value }

func cloneInt(value *int) *int {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}
