package ovs

import (
	"fmt"
	"net/netip"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/plan"
)

// ----------------------------------------------------------------------------
// Pure reconciliation (OVS-SPEC §6)
//
// The reconciler never executes anything. It diffs the declared configuration
// against a LiveState snapshot and returns plan.OVSStep values. An internal
// action additionally carries the concrete commands an Executor runs when the
// step is changed; that keeps one source of truth for "what changed" and "what
// to type".
//
// Ownership rule (§2): lxm only ever mutates objects it owns. Bridges are
// marked other-config:lxm-managed=true on creation; flows are owned through the
// lxm cookie range; a bridge or flow without those markers is reported and
// left alone. lxm never deletes an OVS bridge, port, route, mirror or flow it
// cannot attribute to itself, and — for this MVP — never deletes an undeclared
// bridge at all (unmanaged by omission, §6.3).
// ----------------------------------------------------------------------------

// Reconciler computes the raw-OVS reconciliation plan. It is pure: every
// command execution lives behind Client/Executor.
type Reconciler struct{}

// NewReconciler returns the default raw-OVS reconciler.
func NewReconciler() *Reconciler { return &Reconciler{} }

// action is one reconciliation unit: a plan step plus the commands that
// realise it. commands is empty for observational (Changed=false) steps, which
// exist only to carry warnings such as foreign-flow or ownership findings.
type action struct {
	kind     string
	host     string
	bridge   string
	changed  bool
	summary  string
	diff     []plan.FieldDiff
	warnings []string
	commands [][]string
}

// actionKey identifies one action across a fresh recomputation.
func actionKey(kind, host, bridge string) string {
	return kind + "\x00" + host + "\x00" + bridge
}

// Plan computes the reconciliation steps for desired against live. It returns
// an error only for declaration problems that must stop the plan (immutable
// drift, cookie collisions, dangling port references).
func (r *Reconciler) Plan(desired *config.OvsConfig, live *LiveState) ([]plan.OVSStep, error) {
	actions, err := computeActions(desired, live)
	if err != nil {
		return nil, err
	}
	steps := make([]plan.OVSStep, 0, len(actions))
	for _, act := range actions {
		steps = append(steps, plan.OVSStep{
			Kind:     act.kind,
			Bridge:   act.bridge,
			Host:     act.host,
			Changed:  act.changed,
			Summary:  act.summary,
			Diff:     act.diff,
			Warnings: act.warnings,
		})
	}
	return steps, nil
}

// CollectWarnings gathers the warnings carried by plan steps in plan order,
// de-duplicated. Steps carry warnings because plan.OVSStep is the only plan
// schema type the raw-OVS provider may extend (OVS-SPEC §9).
func CollectWarnings(steps []plan.OVSStep) []string {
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
func computeActions(desired *config.OvsConfig, live *LiveState) ([]*action, error) {
	if desired == nil {
		return nil, nil
	}
	if live == nil {
		live = &LiveState{Bridges: map[string]*LiveBridge{}}
	}
	if live.Bridges == nil {
		live.Bridges = map[string]*LiveBridge{}
	}
	prefix, err := ParseCookiePrefix(desired.CookiePrefix)
	if err != nil {
		return nil, &ConfigError{Err: err}
	}

	bridges := slices.Clone(desired.Bridges)
	sort.SliceStable(bridges, func(i, j int) bool {
		if bridges[i].Member != bridges[j].Member {
			return bridges[i].Member < bridges[j].Member
		}
		return bridges[i].Name < bridges[j].Name
	})

	declared := make(map[string]bool, len(bridges))
	actions := make([]*action, 0, len(bridges)*4)
	for _, bridge := range bridges {
		declared[LiveKey(bridge.Member, bridge.Name)] = true
		bridgeActions, err := reconcileBridge(bridge, prefix, live)
		if err != nil {
			return nil, err
		}
		actions = append(actions, bridgeActions...)
	}

	// Unmanaged-by-omission (§6.3): a bridge lxm created but no longer
	// declared is reported, never deleted. The step is observational
	// (Changed=false) and is skipped by the Executor.
	keys := make([]string, 0, len(live.Bridges))
	for key := range live.Bridges {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		bridge := live.Bridges[key]
		if bridge == nil || !bridge.Exists || !bridge.Managed || declared[key] {
			continue
		}
		actions = append(actions, &action{
			kind:    "delete_bridge",
			host:    bridge.Host,
			bridge:  bridge.Name,
			changed: false,
			summary: "lxm-managed bridge is no longer declared; left in place",
			warnings: []string{fmt.Sprintf(
				"bridge %q is lxm-managed but no longer declared; left in place (lxm never deletes OVS bridges — re-declare it to manage it again, delete it manually, or pass --quiet-warnings)",
				bridge.Name)},
		})
	}

	sortActions(actions)
	return actions, nil
}

// sortActions orders actions deterministically: bridge creation before its
// contents, contents before telemetry, observations last (OVS-SPEC §7.2).
func sortActions(actions []*action) {
	sort.SliceStable(actions, func(i, j int) bool {
		orderI := plan.OVSStepKindOrder(actions[i].kind)
		orderJ := plan.OVSStepKindOrder(actions[j].kind)
		if orderI != orderJ {
			return orderI < orderJ
		}
		if actions[i].host != actions[j].host {
			return actions[i].host < actions[j].host
		}
		if actions[i].bridge != actions[j].bridge {
			return actions[i].bridge < actions[j].bridge
		}
		return actions[i].kind < actions[j].kind
	})
}

// reconcileBridge produces the steps for one declared bridge.
func reconcileBridge(bridge config.OvsBridge, prefix uint16, live *LiveState) ([]*action, error) {
	liveBridge := live.Bridges[LiveKey(bridge.Member, bridge.Name)]
	exists := liveBridge != nil && liveBridge.Exists
	if !exists {
		liveBridge = &LiveBridge{
			Host:        bridge.Member,
			Name:        bridge.Name,
			PortTypes:   map[string]string{},
			PortNumbers: map[string]int{},
		}
	}

	actions := make([]*action, 0, 6)
	if !exists {
		actions = append(actions, createBridgeAction(bridge))
	} else {
		if err := checkImmutableDrift(bridge, liveBridge); err != nil {
			return nil, err
		}
		if !liveBridge.Managed {
			actions = append(actions, &action{
				kind:    "update_bridge",
				host:    bridge.Member,
				bridge:  bridge.Name,
				changed: false,
				summary: "bridge exists but is not marked lxm-managed",
				warnings: []string{fmt.Sprintf(
					"bridge %q exists and is not marked lxm-managed; it may be owned by Incus — verify before applying",
					bridge.Name)},
			})
		}
	}

	declaredL3 := make(map[string]bool, len(bridge.L3Ports))
	for _, port := range bridge.L3Ports {
		declaredL3[port.Name] = true
	}

	l3Action, err := reconcileL3(bridge, liveBridge, exists, declaredL3)
	if err != nil {
		return nil, err
	}
	appendAction(&actions, l3Action)

	flowsAction, err := reconcileFlows(bridge, liveBridge, prefix)
	if err != nil {
		return nil, err
	}
	appendAction(&actions, flowsAction)

	mirrorsAction, err := reconcileMirrors(bridge, liveBridge, exists, declaredL3)
	if err != nil {
		return nil, err
	}
	appendAction(&actions, mirrorsAction)

	qosAction, err := reconcileQoS(bridge, liveBridge, exists, declaredL3)
	if err != nil {
		return nil, err
	}
	appendAction(&actions, qosAction)

	appendAction(&actions, reconcileNetFlow(bridge, liveBridge, exists))
	appendAction(&actions, reconcileSFlow(bridge, liveBridge, exists))

	return actions, nil
}

func appendAction(actions *[]*action, candidate *action) {
	if candidate != nil {
		*actions = append(*actions, candidate)
	}
}

// checkImmutableDrift enforces the immutable-after-create attributes
// (OVS-SPEC §6.1): fail_mode and datapath_id cannot be changed on a live
// bridge, so drift is a hard plan error (exit 3 at the CLI).
func checkImmutableDrift(bridge config.OvsBridge, live *LiveBridge) error {
	if bridge.FailMode != "" && live.FailMode != bridge.FailMode {
		return &ConfigError{Err: fmt.Errorf(
			"bridge %q: fail_mode is immutable after creation (declared %q, live %q); delete and recreate the bridge out of band to change it",
			bridge.Name, bridge.FailMode, live.FailMode)}
	}
	if bridge.DatapathID != "" && !datapathIDEqual(bridge.DatapathID, live.DatapathID) {
		return &ConfigError{Err: fmt.Errorf(
			"bridge %q: datapath_id is immutable after creation (declared %q, live %q); delete and recreate the bridge out of band to change it",
			bridge.Name, bridge.DatapathID, live.DatapathID)}
	}
	return nil
}

func datapathIDEqual(declared, live string) bool {
	parse := func(value string) (uint64, bool) {
		trimmed := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(value)), "0x")
		if trimmed == "" {
			return 0, false
		}
		n, err := strconv.ParseUint(trimmed, 16, 64)
		return n, err == nil
	}
	declaredID, declaredOK := parse(declared)
	liveID, liveOK := parse(live)
	return declaredOK && liveOK && declaredID == liveID
}

// createBridgeAction emits ovs-vsctl add-br plus the immutable attributes and
// the ownership marker.
func createBridgeAction(bridge config.OvsBridge) *action {
	argv := []string{"ovs-vsctl", "add-br", bridge.Name}
	summary := "create bridge"
	if bridge.FailMode != "" {
		argv = append(argv, "--", "set", "Bridge", bridge.Name, "fail-mode="+bridge.FailMode)
		summary += " fail-mode=" + bridge.FailMode
	}
	if bridge.DatapathID != "" {
		argv = append(argv, "--", "set", "Bridge", bridge.Name, "other-config:datapath-id="+bridge.DatapathID)
		summary += " datapath_id=" + bridge.DatapathID
	}
	argv = append(argv, "--", "set", "Bridge", bridge.Name, "other-config:lxm-managed=true")
	return &action{
		kind:     "create_bridge",
		host:     bridge.Member,
		bridge:   bridge.Name,
		changed:  true,
		summary:  summary,
		diff:     []plan.FieldDiff{{Field: "bridge", Old: "absent", New: "present"}},
		commands: [][]string{argv},
	}
}

// reconcileL3 reconciles declared OVS internal ports, their addresses and
// their gateway routes (OVS-SPEC §6.4). Undeclared internal ports are warned
// about and left in place.
func reconcileL3(bridge config.OvsBridge, live *LiveBridge, exists bool, declaredPorts map[string]bool) (*action, error) {
	commands := make([][]string, 0)
	added, updated, addrChanges, routeChanges := 0, 0, 0, 0
	warnings := make([]string, 0)

	for _, port := range bridge.L3Ports {
		onBridge := exists && live.hasPort(port.Name)
		if exists && onBridge && !live.isInternal(port.Name) {
			return nil, &ConfigError{Err: fmt.Errorf(
				"bridge %q l3 port %q: an OVS port with that name already exists and is not an internal interface; refusing to hijack a foreign port",
				bridge.Name, port.Name)}
		}
		created := !onBridge
		if created {
			if port.Name == bridge.Name {
				// The bridge's own local port is created with the bridge itself
				// (OVS names it after the bridge, type=internal), so a
				// declaration for it is address/route-only: `add-port <br> <br>`
				// is rejected by ovs-vsctl (issue #41). It is an update of the
				// existing local interface, not a port addition, so it must not
				// be counted as one in the step summary.
				updated++
				commands = append(commands, []string{"ip", "link", "set", port.Name, "up"})
			} else {
				added++
				commands = append(commands,
					[]string{"ovs-vsctl", "add-port", bridge.Name, port.Name, "--", "set", "Interface", port.Name, "type=internal"},
					[]string{"ip", "link", "set", port.Name, "up"})
			}
		}

		wantAddrs, err := declaredAddresses(port)
		if err != nil {
			return nil, &ConfigError{Err: fmt.Errorf("bridge %q l3 port %q: %w", bridge.Name, port.Name, err)}
		}
		var liveAddrs []string
		if exists && onBridge {
			liveAddrs = live.Addresses[port.Name]
		}
		addAddrs, removeAddrs := diffAddresses(wantAddrs, liveAddrs)
		portChanged := created || len(addAddrs) > 0 || len(removeAddrs) > 0
		for _, addr := range addAddrs {
			commands = append(commands, []string{"ip", "addr", "replace", addr, "dev", port.Name})
		}
		for _, addr := range removeAddrs {
			commands = append(commands, []string{"ip", "addr", "del", addr, "dev", port.Name})
		}
		addrChanges += len(addAddrs) + len(removeAddrs)

		wantRoutes, err := declaredRoutes(port)
		if err != nil {
			return nil, &ConfigError{Err: fmt.Errorf("bridge %q l3 port %q: %w", bridge.Name, port.Name, err)}
		}
		var liveRoutes []LiveRoute
		if exists && onBridge {
			liveRoutes = live.Routes[port.Name]
		}
		missingRoutes := diffRoutes(wantRoutes, liveRoutes)
		if len(missingRoutes) > 0 {
			portChanged = true
		}
		for _, route := range missingRoutes {
			argv := []string{"ip"}
			if strings.HasPrefix(route.To, "::") || strings.Contains(route.To, ":") {
				argv = append(argv, "-6")
			}
			argv = append(argv, "route", "replace", route.To, "via", route.Via, "dev", port.Name)
			commands = append(commands, argv)
		}
		routeChanges += len(missingRoutes)

		if portChanged && !created {
			updated++
		}
	}

	if exists && live.Managed {
		for _, port := range live.internalPorts() {
			if !declaredPorts[port] {
				warnings = append(warnings, fmt.Sprintf(
					"internal port %q on bridge %q is not declared; left in place (lxm never deletes undeclared OVS ports — delete it manually or pass --quiet-warnings)",
					port, bridge.Name))
			}
		}
	}

	changed := added > 0 || updated > 0
	if !changed && len(warnings) == 0 {
		return nil, nil
	}
	summary := fmt.Sprintf("ports=+%d ~%d addrs=%d routes=%d", added, updated, addrChanges, routeChanges)
	return &action{
		kind:     "reconcile_l3",
		host:     bridge.Member,
		bridge:   bridge.Name,
		changed:  changed,
		summary:  summary,
		diff:     []plan.FieldDiff{{Field: "l3_ports", Old: fmt.Sprintf("%d live internal port(s)", len(live.internalPorts())), New: fmt.Sprintf("%d declared port(s)", len(bridge.L3Ports))}},
		warnings: warnings,
		commands: commands,
	}, nil
}

// declaredAddresses returns the canonical host CIDRs of an L3 port.
func declaredAddresses(port config.OvsL3Port) ([]string, error) {
	out := make([]string, 0, 2)
	if port.IPv4 != "" {
		addr, err := canonicalHostCIDR(port.IPv4)
		if err != nil {
			return nil, fmt.Errorf("invalid ipv4 %q: %w", port.IPv4, err)
		}
		out = append(out, addr)
	}
	if port.IPv6 != "" {
		addr, err := canonicalHostCIDR(port.IPv6)
		if err != nil {
			return nil, fmt.Errorf("invalid ipv6 %q: %w", port.IPv6, err)
		}
		out = append(out, addr)
	}
	slices.Sort(out)
	return out, nil
}

// diffAddresses returns the addresses to add/replace and the declared-family
// addresses to delete. Families that are not declared are never touched.
func diffAddresses(want, live []string) (add, remove []string) {
	wantSet := make(map[string]bool, len(want))
	wantV4, wantV6 := false, false
	for _, addr := range want {
		wantSet[addr] = true
		prefix, err := netip.ParsePrefix(addr)
		if err != nil {
			continue
		}
		if prefix.Addr().Is4() {
			wantV4 = true
		} else {
			wantV6 = true
		}
	}
	liveSet := make(map[string]bool, len(live))
	for _, addr := range live {
		prefix, err := netip.ParsePrefix(addr)
		if err != nil {
			continue
		}
		if (prefix.Addr().Is4() && !wantV4) || (prefix.Addr().Is6() && !wantV6) {
			continue
		}
		liveSet[addr] = true
		if !wantSet[addr] {
			remove = append(remove, addr)
		}
	}
	for _, addr := range want {
		if !liveSet[addr] {
			add = append(add, addr)
		}
	}
	slices.Sort(add)
	slices.Sort(remove)
	return add, remove
}

// declaredRoutes returns the canonical route set of an L3 port.
func declaredRoutes(port config.OvsL3Port) ([]LiveRoute, error) {
	out := make([]LiveRoute, 0, len(port.Routes))
	for _, route := range port.Routes {
		to, err := canonicalPrefix(route.To)
		if err != nil {
			return nil, fmt.Errorf("invalid route destination %q: %w", route.To, err)
		}
		via, err := netip.ParseAddr(route.Via)
		if err != nil {
			return nil, fmt.Errorf("invalid route gateway %q: %w", route.Via, err)
		}
		out = append(out, LiveRoute{To: to, Via: via.String()})
	}
	SortRoutes(out)
	return out, nil
}

// diffRoutes returns the declared routes that are not installed. Undeclared
// installed routes are never deleted (unmanaged-by-omission, OVS-SPEC §6.3).
func diffRoutes(want, live []LiveRoute) []LiveRoute {
	liveSet := make(map[LiveRoute]bool, len(live))
	for _, route := range live {
		liveSet[route] = true
	}
	var missing []LiveRoute
	for _, route := range want {
		if !liveSet[route] {
			missing = append(missing, route)
		}
	}
	SortRoutes(missing)
	return missing
}

// reconcileFlows reconciles OpenFlow rules by id -> cookie (OVS-SPEC §5): add
// missing cookies, delete-then-add drifted cookies, delete orphaned lxm cookies
// by cookie, and never touch foreign or cookie-0 flows.
func reconcileFlows(bridge config.OvsBridge, live *LiveBridge, prefix uint16) (*action, error) {
	ports := live.portMap()
	ours := make(map[uint64][]string)
	foreign := 0
	for _, flow := range live.Flows {
		if flow.Cookie == 0 {
			// Cookie 0 is the datapath's implicit table-miss flow: neither
			// ours nor foreign (prototype finding #2).
			continue
		}
		if !IsOurs(flow.Cookie, prefix) {
			foreign++
			continue
		}
		canonical, _, err := canonicalInstalled(flow.Line, ports)
		if err != nil {
			continue
		}
		ours[flow.Cookie] = append(ours[flow.Cookie], canonical)
	}

	want := make(map[uint64]config.OvsFlow, len(bridge.Flows))
	for _, flow := range bridge.Flows {
		cookie := CookieFor(prefix, flow.ID)
		if previous, duplicate := want[cookie]; duplicate {
			return nil, &ConfigError{Err: fmt.Errorf(
				"bridge %q: flow ids %q and %q compile to the same cookie %s; choose distinct ids or a different cookie_prefix",
				bridge.Name, previous.ID, flow.ID, FormatCookie(cookie))}
		}
		want[cookie] = flow
	}

	var add, update, orphaned []uint64
	for cookie, flow := range want {
		desiredForm, err := canonicalDesired(flow, prefix, ports)
		if err != nil {
			return nil, &ConfigError{Err: fmt.Errorf("bridge %q flow %q: %w", bridge.Name, flow.ID, err)}
		}
		forms, present := ours[cookie]
		if !present {
			add = append(add, cookie)
			continue
		}
		matched := false
		for _, form := range forms {
			if form == desiredForm {
				matched = true
				break
			}
		}
		if !matched {
			update = append(update, cookie)
		}
	}
	for cookie := range ours {
		if _, declared := want[cookie]; !declared {
			orphaned = append(orphaned, cookie)
		}
	}
	slices.Sort(add)
	slices.Sort(update)
	slices.Sort(orphaned)

	warnings := make([]string, 0)
	if foreign > 0 {
		warnings = append(warnings, fmt.Sprintf(
			"%d foreign flow(s) on bridge %s are outside the lxm cookie range and were left untouched",
			foreign, bridge.Name))
	}
	for _, flow := range bridge.Flows {
		for _, action := range flow.Actions {
			if action.RawText != "" {
				warnings = append(warnings, fmt.Sprintf("flow %s uses raw actions; modelled actions are preferred", flow.ID))
			}
		}
	}

	changed := len(add)+len(update)+len(orphaned) > 0
	if !changed && len(warnings) == 0 {
		return nil, nil
	}

	commands := make([][]string, 0, len(add)+len(update)*2+len(orphaned))
	deletes := append(slices.Clone(orphaned), update...)
	slices.Sort(deletes)
	for _, cookie := range deletes {
		commands = append(commands, []string{
			"ovs-ofctl", "del-flows", bridge.Name,
			"cookie=" + FormatCookie(cookie) + "/-1",
		})
	}
	adds := append(slices.Clone(add), update...)
	slices.Sort(adds)
	for _, cookie := range adds {
		spec, err := flowSpec(want[cookie], prefix)
		if err != nil {
			return nil, &ConfigError{Err: fmt.Errorf("bridge %q flow %q: %w", bridge.Name, want[cookie].ID, err)}
		}
		commands = append(commands, []string{"ovs-ofctl", "add-flow", bridge.Name, spec})
	}

	return &action{
		kind:    "reconcile_flows",
		host:    bridge.Member,
		bridge:  bridge.Name,
		changed: changed,
		summary: fmt.Sprintf("add=%d update=%d orphaned=%d foreign=%d", len(add), len(update), len(orphaned), foreign),
		diff: []plan.FieldDiff{{
			Field: "flows",
			Old:   fmt.Sprintf("%d lxm flow(s), %d foreign flow(s)", len(ours), foreign),
			New:   fmt.Sprintf("%d declared flow(s)", len(want)),
		}},
		warnings: warnings,
		commands: commands,
	}, nil
}

// reconcileMirrors reconciles SPAN mirrors by name (OVS-SPEC §6.5). A drifted
// mirror is recreated; undeclared mirrors are warned about and left attached.
func reconcileMirrors(bridge config.OvsBridge, live *LiveBridge, exists bool, declaredPorts map[string]bool) (*action, error) {
	resolvable := func(port string) bool {
		if port == "" {
			return true
		}
		return (exists && live.hasPort(port)) || declaredPorts[port]
	}

	commands := make([][]string, 0)
	created, updated := 0, 0
	for _, mirror := range bridge.Mirrors {
		for _, port := range []struct {
			label string
			name  string
		}{
			{"select_src_port", mirror.SelectSrcPort},
			{"select_dst_port", mirror.SelectDstPort},
			{"output_port", mirror.OutputPort},
		} {
			if !resolvable(port.name) {
				return nil, &ConfigError{Err: fmt.Errorf(
					"bridge %q mirror %q: %s %q is not attached to the bridge and is not a declared l3 port",
					bridge.Name, mirror.Name, port.label, port.name)}
			}
		}

		want := LiveMirror{
			Name:          mirror.Name,
			SelectAll:     mirror.SelectAll,
			SelectSrcPort: mirror.SelectSrcPort,
			SelectDstPort: mirror.SelectDstPort,
			OutputPort:    mirror.OutputPort,
		}
		liveMirror, present := live.Mirrors[mirror.Name]
		if present && mirrorSpecEqual(want, liveMirror) {
			continue
		}
		if present {
			updated++
			commands = append(commands,
				[]string{"ovs-vsctl", "remove", "Bridge", bridge.Name, "mirrors", liveMirror.UUID},
				[]string{"ovs-vsctl", "destroy", "Mirror", liveMirror.UUID},
			)
		} else {
			created++
		}

		argv := []string{"ovs-vsctl", "--id=@mirror", "create", "Mirror", "name=" + mirror.Name}
		if mirror.SelectAll {
			argv = append(argv, "select_all=true")
		} else {
			argv = append(argv, "select_all=false")
		}
		if mirror.SelectSrcPort != "" {
			argv = append(argv, "select_src_port="+portUUIDPlaceholder(mirror.SelectSrcPort))
		}
		if mirror.SelectDstPort != "" {
			argv = append(argv, "select_dst_port="+portUUIDPlaceholder(mirror.SelectDstPort))
		}
		argv = append(argv,
			"output_port="+portUUIDPlaceholder(mirror.OutputPort),
			"--", "add", "Bridge", bridge.Name, "mirrors", "@mirror")
		commands = append(commands, argv)
	}

	warnings := make([]string, 0)
	if exists {
		declaredMirrors := make(map[string]bool, len(bridge.Mirrors))
		for _, mirror := range bridge.Mirrors {
			declaredMirrors[mirror.Name] = true
		}
		names := make([]string, 0, len(live.Mirrors))
		for name := range live.Mirrors {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			if !declaredMirrors[name] {
				warnings = append(warnings, fmt.Sprintf(
					"mirror %q on bridge %q is not declared; left in place (lxm never deletes undeclared mirrors — delete it manually or pass --quiet-warnings)",
					name, bridge.Name))
			}
		}
	}

	changed := created > 0 || updated > 0
	if !changed && len(warnings) == 0 {
		return nil, nil
	}
	return &action{
		kind:    "reconcile_mirrors",
		host:    bridge.Member,
		bridge:  bridge.Name,
		changed: changed,
		summary: fmt.Sprintf("create=%d update=%d foreign=%d", created, updated, len(warnings)),
		diff: []plan.FieldDiff{{
			Field: "mirrors",
			Old:   fmt.Sprintf("%d attached mirror(s)", len(live.Mirrors)),
			New:   fmt.Sprintf("%d declared mirror(s)", len(bridge.Mirrors)),
		}},
		warnings: warnings,
		commands: commands,
	}, nil
}

func mirrorSpecEqual(want, have LiveMirror) bool {
	return want.SelectAll == have.SelectAll &&
		want.SelectSrcPort == have.SelectSrcPort &&
		want.SelectDstPort == have.SelectDstPort &&
		want.OutputPort == have.OutputPort
}

// reconcileQoS reconciles per-port ingress policing (OVS-SPEC §6.6). Policing
// configured on undeclared ports is warned about and left in place.
func reconcileQoS(bridge config.OvsBridge, live *LiveBridge, exists bool, declaredPorts map[string]bool) (*action, error) {
	resolvable := func(port string) bool {
		return (exists && live.hasPort(port)) || declaredPorts[port]
	}
	commands := make([][]string, 0)
	changed := 0
	for _, qos := range bridge.QoS {
		if !resolvable(qos.Port) {
			return nil, &ConfigError{Err: fmt.Errorf(
				"bridge %q qos port %q is not attached to the bridge and is not a declared l3 port",
				bridge.Name, qos.Port)}
		}
		want := QoSState{Rate: qos.IngressPolicingRate}
		if qos.IngressPolicingBurst != nil {
			want.Burst = *qos.IngressPolicingBurst
		}
		have := live.QoS[qos.Port]
		if want == have {
			continue
		}
		changed++
		argv := []string{"ovs-vsctl", "set", "Interface", qos.Port, "ingress_policing_rate=" + strconv.Itoa(want.Rate)}
		if qos.IngressPolicingBurst != nil {
			argv = append(argv, "ingress_policing_burst="+strconv.Itoa(want.Burst))
		} else if have.Burst != 0 {
			argv = append(argv, "ingress_policing_burst=0")
		}
		commands = append(commands, argv)
	}

	warnings := make([]string, 0)
	if exists && live.Managed {
		declaredQoS := make(map[string]bool, len(bridge.QoS))
		for _, qos := range bridge.QoS {
			declaredQoS[qos.Port] = true
		}
		for _, port := range live.Ports {
			if _, ok := live.QoS[port]; ok && !declaredQoS[port] {
				warnings = append(warnings, fmt.Sprintf(
					"port %q on bridge %q has ingress policing configured but is not declared; left in place (clear it manually or pass --quiet-warnings)",
					port, bridge.Name))
			}
		}
	}

	if changed == 0 && len(warnings) == 0 {
		return nil, nil
	}
	return &action{
		kind:     "reconcile_qos",
		host:     bridge.Member,
		bridge:   bridge.Name,
		changed:  changed > 0,
		summary:  fmt.Sprintf("set=%d", changed),
		warnings: warnings,
		commands: commands,
	}, nil
}

// ovsSetOfStrings renders a set-of-strings column value for an ovs-vsctl
// command-line argument. OVS's CLI value parser treats ':' as the map
// key/value separator, so an unquoted collector target -- the canonical
// host:port form -- is rejected with `unexpected ":" parsing set of 1 or more
// strings` (issue #41). Each element is therefore quoted and the set is
// bracketed; ovs-vsctl 3.7.1 accepts this form for one and for multiple
// targets.
func ovsSetOfStrings(values []string) string {
	quoted := make([]string, len(values))
	for i, value := range values {
		quoted[i] = strconv.Quote(value)
	}
	return "[" + strings.Join(quoted, ",") + "]"
}

// reconcileNetFlow reconciles the single NetFlow exporter of a bridge
// (OVS-SPEC §6.7). Bridge.netflow references a non-root table, so replacing
// the reference garbage-collects the previous row.
func reconcileNetFlow(bridge config.OvsBridge, live *LiveBridge, exists bool) *action {
	if bridge.NetFlow == nil {
		if !exists || !live.Managed || live.NetFlow == nil {
			return nil
		}
		return &action{
			kind:    "reconcile_netflow",
			host:    bridge.Member,
			bridge:  bridge.Name,
			changed: false,
			summary: "netflow no longer declared; left in place",
			warnings: []string{fmt.Sprintf(
				"bridge %q has a NetFlow configuration that is no longer declared; left in place (lxm never deletes undeclared telemetry — clear it manually or pass --quiet-warnings)",
				bridge.Name)},
		}
	}

	wantTargets := slices.Clone(bridge.NetFlow.Targets)
	slices.Sort(wantTargets)
	equal := live.NetFlow != nil && slices.Equal(live.NetFlow.Targets, wantTargets)
	if equal && bridge.NetFlow.ActiveTimeout != nil {
		equal = live.NetFlow.ActiveTimeout == *bridge.NetFlow.ActiveTimeout
	}
	if equal {
		return nil
	}

	argv := []string{"ovs-vsctl", "--id=@netflow", "create", "NetFlow",
		"targets=" + ovsSetOfStrings(bridge.NetFlow.Targets)}
	if bridge.NetFlow.ActiveTimeout != nil {
		argv = append(argv, "active_timeout="+strconv.Itoa(*bridge.NetFlow.ActiveTimeout))
	}
	argv = append(argv, "--", "set", "Bridge", bridge.Name, "netflow=@netflow")
	verb := "create"
	if live.NetFlow != nil {
		verb = "update"
	}
	return &action{
		kind:     "reconcile_netflow",
		host:     bridge.Member,
		bridge:   bridge.Name,
		changed:  true,
		summary:  fmt.Sprintf("%s targets=%s", verb, strings.Join(bridge.NetFlow.Targets, ",")),
		commands: [][]string{argv},
	}
}

// reconcileSFlow reconciles the single sFlow exporter of a bridge (OVS-SPEC
// §6.7). OVSDB requires the agent column, so the bridge name is used.
func reconcileSFlow(bridge config.OvsBridge, live *LiveBridge, exists bool) *action {
	if bridge.SFlow == nil {
		if !exists || !live.Managed || live.SFlow == nil {
			return nil
		}
		return &action{
			kind:    "reconcile_sflow",
			host:    bridge.Member,
			bridge:  bridge.Name,
			changed: false,
			summary: "sflow no longer declared; left in place",
			warnings: []string{fmt.Sprintf(
				"bridge %q has an sFlow configuration that is no longer declared; left in place (lxm never deletes undeclared telemetry — clear it manually or pass --quiet-warnings)",
				bridge.Name)},
		}
	}

	wantTargets := slices.Clone(bridge.SFlow.Targets)
	slices.Sort(wantTargets)
	equal := live.SFlow != nil && slices.Equal(live.SFlow.Targets, wantTargets)
	if equal && bridge.SFlow.Sampling != nil {
		equal = live.SFlow.Sampling == *bridge.SFlow.Sampling
	}
	if equal && bridge.SFlow.Polling != nil {
		equal = live.SFlow.Polling == *bridge.SFlow.Polling
	}
	if equal {
		return nil
	}

	argv := []string{"ovs-vsctl", "--id=@sflow", "create", "sFlow",
		"agent=" + bridge.Name,
		"targets=" + ovsSetOfStrings(bridge.SFlow.Targets)}
	if bridge.SFlow.Sampling != nil {
		argv = append(argv, "sampling="+strconv.Itoa(*bridge.SFlow.Sampling))
	}
	if bridge.SFlow.Polling != nil {
		argv = append(argv, "polling="+strconv.Itoa(*bridge.SFlow.Polling))
	}
	argv = append(argv, "--", "set", "Bridge", bridge.Name, "sflow=@sflow")
	verb := "create"
	if live.SFlow != nil {
		verb = "update"
	}
	return &action{
		kind:     "reconcile_sflow",
		host:     bridge.Member,
		bridge:   bridge.Name,
		changed:  true,
		summary:  fmt.Sprintf("%s targets=%s", verb, strings.Join(bridge.SFlow.Targets, ",")),
		commands: [][]string{argv},
	}
}
