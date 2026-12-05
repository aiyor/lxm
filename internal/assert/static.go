// Package assert evaluates routing and data-plane assertions, in two layers
// (ROUTING-SPEC, issues #27–#32):
//
//   - StaticChecks performs manifest-only topology analysis at plan time. It is
//     pure: it never connects to a provider, never generates routing
//     configuration and never fails a run — every finding is an advisory
//     CheckResult (issues #28–#31).
//   - Run executes the declared live probes inside the target instances through
//     the provider exec API, for `lxm verify` (issues #27, #29, #31, #32).
//
// The package follows the feature's observation model: lxm sees declared intent
// and reports whether the data plane honours it; FRR configuration generation
// and daemon lifecycle are explicitly out of scope (ISSUES-ASSESSMENT §E).
package assert

import (
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"

	"github.com/aiyor/lxm/internal/config"
	"github.com/aiyor/lxm/internal/plan"
)

// Check kinds shared by static and live results. These are part of the plan
// output schema (plan.CheckResult.Kind).
const (
	kindRouting   = "routing"
	kindTopology  = "topology"
	kindMTU       = "mtu"
	kindAssertion = "rt-assertion"
)

// defaultVSwitchMTU is the MTU an LXD/Incus managed bridge uses when the
// manifest does not declare one (NETWORK-SPEC §3: MTU 0/absent = 1500).
const defaultVSwitchMTU = 1500

// defaultNICParent is the parent an undeclared NIC falls back to (config
// NetworkConfig.Parent defaults to lxdbr0).
const defaultNICParent = "lxdbr0"

// StaticChecks evaluates every static routing/topology rule against the loaded
// fleet and returns the findings sorted by name and deduplicated. The result
// contains only warnings (ok is the absence of a warning), and the function is
// total: malformed declarations are skipped rather than turned into errors.
func StaticChecks(configs []*config.Config) []plan.CheckResult {
	idx := newFleetIndex(configs)
	var out []plan.CheckResult
	out = append(out, idx.checkSingleReflector()...)
	out = append(out, idx.checkReflectorRedundancy()...)
	out = append(out, idx.checkUnresolvedPeers()...)
	out = append(out, idx.checkPrefixOverlap()...)
	out = append(out, idx.checkDegenerateTopology()...)
	out = append(out, idx.checkNextHop()...)
	out = append(out, idx.checkMixedMTU()...)
	out = append(out, idx.checkAssertionStatics(configs)...)
	return sortAndDedup(out)
}

// fleetIndex is the read-only view of the loaded fleet the static rules share.
type fleetIndex struct {
	instances  map[string]*config.Config
	routing    map[string]*config.RoutingDecl
	ipToName   map[string]string
	vswitchMTU map[string]int
}

func newFleetIndex(configs []*config.Config) *fleetIndex {
	idx := &fleetIndex{
		instances:  make(map[string]*config.Config, len(configs)),
		routing:    config.CollectRouting(configs),
		ipToName:   make(map[string]string),
		vswitchMTU: make(map[string]int),
	}
	for _, conf := range configs {
		if conf == nil || conf.Name == "" {
			continue
		}
		idx.instances[conf.Name] = conf
		for _, n := range conf.Networks {
			if n.IPv4 != "" {
				// First declaration wins, matching the manifest-order
				// semantics of the fleet union.
				if _, seen := idx.ipToName[n.IPv4]; !seen {
					idx.ipToName[n.IPv4] = conf.Name
				}
			}
		}
		if conf.Routing != nil {
			// Peer addresses resolve against the instance's declared addresses.
			// routing.address is the explicit peer-visible address; router_id
			// is the FRR identity used as a fallback convention.
			for _, addr := range []string{conf.Routing.Address, conf.Routing.RouterID} {
				if addr == "" {
					continue
				}
				if _, seen := idx.ipToName[addr]; !seen {
					idx.ipToName[addr] = conf.Name
				}
			}
		}
		for _, vs := range conf.VSwitches {
			if vs.Status == "absent" || vs.Name == "" {
				continue
			}
			if _, seen := idx.vswitchMTU[vs.Name]; seen {
				continue
			}
			mtu := vs.MTU
			if mtu == 0 {
				mtu = defaultVSwitchMTU
			}
			idx.vswitchMTU[vs.Name] = mtu
		}
	}
	return idx
}

// routingNames returns the routing-participating instance names in sorted
// order, so every rule emits deterministic results.
func (f *fleetIndex) routingNames() []string {
	return slices.Sorted(maps.Keys(f.routing))
}

// resolvePeer maps a declared peer address to the fleet instance that owns that
// address. An instance's addresses come from its networks[].ipv4 declarations,
// its routing.address and its routing.router_id (ROUTING-SPEC §3.1). Unknown
// addresses (off-fleet routers, undeclared fabric addresses) resolve to
// ok == false; checkUnresolvedPeers surfaces unresolved iBGP peers so the
// remaining rules can never silently pass on an unresolvable topology.
func (f *fleetIndex) resolvePeer(address string) (string, bool) {
	name, ok := f.ipToName[address]
	return name, ok
}

// peerIdentity canonicalises a declared peer address into a stable topology
// identity: the resolved instance name when the address belongs to a declared
// instance, otherwise the raw address. The raw-address fallback keeps an
// annotated reflector meaningful even when no instance declares its address —
// the SPOF/redundancy structure is still expressible without names
// (ROUTING-SPEC §3.1).
func (f *fleetIndex) peerIdentity(address string) (string, bool) {
	if address == "" {
		return "", false
	}
	if name, ok := f.resolvePeer(address); ok {
		return name, true
	}
	return address, true
}

// reflectors returns the set of instances treated as route reflectors: an
// instance whose own routing declaration says role: reflector, plus any
// instance targeted by a peer entry whose role annotation is "reflector" (the
// session's role annotation is authoritative for the far side, ROUTING-SPEC
// §3.1).
func (f *fleetIndex) reflectors() map[string]bool {
	reflectors := make(map[string]bool)
	for name, d := range f.routing {
		if d.Config.IsReflector() {
			reflectors[name] = true
		}
	}
	for _, d := range f.routing {
		for _, p := range d.Config.Peers {
			if p.Role != "reflector" {
				continue
			}
			if identity, ok := f.peerIdentity(p.Address); ok {
				reflectors[identity] = true
			}
		}
	}
	return reflectors
}

// namedReflectors returns the reflectors whose owning instance is known
// (instances declaring role: reflector, plus resolved targets of peer entries
// annotated role: reflector). The partial-redundancy rule needs per-instance
// identity to name the missing reflector, so it uses this set rather than the
// opaque identities checkSingleReflector can accept.
func (f *fleetIndex) namedReflectors() map[string]bool {
	reflectors := make(map[string]bool)
	for name, d := range f.routing {
		if d.Config.IsReflector() {
			reflectors[name] = true
		}
	}
	for _, d := range f.routing {
		for _, p := range d.Config.Peers {
			if p.Role != "reflector" {
				continue
			}
			if target, ok := f.resolvePeer(p.Address); ok {
				reflectors[target] = true
			}
		}
	}
	return reflectors
}

// segment returns the instance's L2 segment: the parent of its first declared
// NIC (config defaults an omitted parent to lxdbr0).
func (f *fleetIndex) segment(instance string) (string, bool) {
	conf := f.instances[instance]
	if conf == nil || len(conf.Networks) == 0 {
		return "", false
	}
	parent := conf.Networks[0].Parent
	if parent == "" {
		parent = defaultNICParent
	}
	return parent, true
}

// ----------------------------------------------------------------------------
// R1 — single route reflector SPOF (#30)
// ----------------------------------------------------------------------------

// checkSingleReflector reports a fleet whose routing fabric depends on exactly
// one reachable reflector. iBGP route reflection is a control-plane single
// point of failure: losing the reflector withdraws every reflected route even
// though the data plane is intact. The recommendation scales the topology with
// the fabric size (full mesh at 3–4 nodes, >= 2 reflectors with a shared
// cluster-id above that).
func (f *fleetIndex) checkSingleReflector() []plan.CheckResult {
	if len(f.routing) < 3 {
		return nil
	}
	reflectors := f.reflectors()
	if len(reflectors) == 0 {
		return nil
	}

	// reflector -> client instances for which it is the ONLY reflector they
	// peer with.
	single := make(map[string][]string)
	for _, client := range f.routingNames() {
		if reflectors[client] {
			continue // reflectors are not clients of the reflector layer
		}
		d := f.routing[client]
		peered := make(map[string]bool)
		for _, p := range d.Config.Peers {
			identity, ok := f.peerIdentity(p.Address)
			if ok && reflectors[identity] {
				peered[identity] = true
			}
		}
		if len(peered) != 1 {
			continue
		}
		for r := range peered {
			single[r] = append(single[r], client)
		}
	}

	var out []plan.CheckResult
	for _, reflector := range slices.Sorted(maps.Keys(single)) {
		clients := single[reflector]
		slices.Sort(clients)
		out = append(out, warnCheck("routing/single-reflector", kindRouting, fmt.Sprintf(
			"single route reflector %s is a control-plane SPOF for %d client(s); at 3–4 nodes prefer full-mesh iBGP or eBGP to every border, at larger sizes run at least two reflectors with the same cluster-id",
			reflector, len(clients))))
	}
	return out
}

// ----------------------------------------------------------------------------
// R2 — partial reflector redundancy (fabric finding B2)
// ----------------------------------------------------------------------------

// checkReflectorRedundancy reports clients that peer with only a subset of the
// declared reflectors. Peering with every reflector is what makes the fabric
// tolerate one reflector failure; a client that misses a reflector still loses
// that reflector's routes when it fails.
func (f *fleetIndex) checkReflectorRedundancy() []plan.CheckResult {
	reflectors := f.namedReflectors()
	if len(reflectors) < 2 {
		return nil
	}
	names := slices.Sorted(maps.Keys(reflectors))

	var out []plan.CheckResult
	for _, client := range f.routingNames() {
		if reflectors[client] {
			continue
		}
		d := f.routing[client]
		peered := make(map[string]bool)
		for _, p := range d.Config.Peers {
			identity, ok := f.peerIdentity(p.Address)
			if ok && reflectors[identity] {
				peered[identity] = true
			}
		}
		if len(peered) == 0 || len(peered) >= len(reflectors) {
			// No reflector sessions at all is an eBGP/full-mesh topology, not
			// partial redundancy; complete peering needs no warning.
			continue
		}
		var missing []string
		for _, r := range names {
			if !peered[r] {
				missing = append(missing, r)
			}
		}
		out = append(out, warnCheck("routing/reflector-redundancy", kindRouting, fmt.Sprintf(
			"client %s peers with %d of %d reflectors (%s missing); every client must peer with EVERY reflector or a reflector failure still withdraws its routes",
			client, len(peered), len(reflectors), strings.Join(missing, ", "))))
	}
	return out
}

// ----------------------------------------------------------------------------
// R2b — unresolved iBGP peers (F3: never let an unresolvable topology pass)
// ----------------------------------------------------------------------------

// checkUnresolvedPeers reports iBGP peers whose address cannot be resolved to a
// declared instance. Ignoring them would silently disable every other topology
// rule for that fabric — a check that passes because it cannot resolve a peer
// is worse than no check (ROUTING-SPEC §4.2). eBGP peers are deliberately
// excluded: an off-fleet eBGP neighbour is a normal topology.
func (f *fleetIndex) checkUnresolvedPeers() []plan.CheckResult {
	declaredBy := make(map[string][]string)
	for _, name := range f.routingNames() {
		d := f.routing[name]
		if d.Config.LocalAS == 0 {
			continue
		}
		for _, p := range d.Config.Peers {
			if p.RemoteAS != d.Config.LocalAS {
				continue // eBGP: off-fleet neighbours are expected
			}
			if _, ok := f.resolvePeer(p.Address); ok {
				continue
			}
			declaredBy[p.Address] = append(declaredBy[p.Address], name)
		}
	}
	var out []plan.CheckResult
	for _, address := range slices.Sorted(maps.Keys(declaredBy)) {
		instances := declaredBy[address]
		slices.Sort(instances)
		out = append(out, warnCheck("routing/unresolved-peer", kindRouting, fmt.Sprintf(
			"iBGP peer %s (declared by %s) cannot be resolved to a declared instance; declare that address on the owning instance via routing.address (or networks[].ipv4 / routing.router_id), otherwise the topology checks cannot analyse this fabric",
			address, strings.Join(instances, ", "))))
	}
	return out
}

// ----------------------------------------------------------------------------
// R3 — originated-prefix overlap (#29, prefix-hijack finding G3)
// ----------------------------------------------------------------------------

// checkPrefixOverlap reports two instances that originate the same or nested
// prefixes. Overlapping origination silently hijacks or blackholes address
// space and makes best-path selection depend on BGP tie-breaking rather than
// intent.
func (f *fleetIndex) checkPrefixOverlap() []plan.CheckResult {
	origins := f.sortedOrigins()
	instances := slices.Sorted(maps.Keys(origins))

	var out []plan.CheckResult
	for i := 0; i < len(instances); i++ {
		for j := i + 1; j < len(instances); j++ {
			a, b := instances[i], instances[j]
			pa, pb, ok := firstOverlap(origins[a], origins[b])
			if !ok {
				continue
			}
			out = append(out, warnCheck("routing/prefix-overlap", kindRouting, fmt.Sprintf(
				"instances %s and %s originate overlapping prefixes (%s); overlapping origination can silently hijack or blackhole address space and creates ambiguous best-path selection",
				a, b, overlapRelation(pa, pb))))
		}
	}
	return out
}

// sortedOrigins maps instance -> canonical originated prefixes, sorted for
// deterministic rule evaluation.
func (f *fleetIndex) sortedOrigins() map[string][]string {
	origins := make(map[string][]string)
	for name, d := range f.routing {
		if len(d.Config.Originate) == 0 {
			continue
		}
		prefixes := slices.Clone(d.Config.Originate)
		slices.Sort(prefixes)
		origins[name] = prefixes
	}
	return origins
}

// firstOverlap returns the first overlapping prefix pair in sorted order.
func firstOverlap(a, b []string) (string, string, bool) {
	for _, pa := range a {
		na := parsePrefix(pa)
		if na == nil {
			continue
		}
		for _, pb := range b {
			nb := parsePrefix(pb)
			if nb == nil {
				continue
			}
			if cidrsOverlap(na, nb) {
				return pa, pb, true
			}
		}
	}
	return "", "", false
}

// overlapRelation renders the containment relation used in warning messages:
// "10.0.0.0/24 ⊂ 10.0.0.0/16" reads "the first prefix is inside the second".
func overlapRelation(a, b string) string {
	if a == b {
		return fmt.Sprintf("%s ≈ %s", a, b)
	}
	na, nb := parsePrefix(a), parsePrefix(b)
	switch {
	case na == nil || nb == nil:
		return fmt.Sprintf("%s ≈ %s", a, b)
	case na.Contains(nb.IP):
		return fmt.Sprintf("%s ⊂ %s", b, a)
	default:
		return fmt.Sprintf("%s ⊂ %s", a, b)
	}
}

// ----------------------------------------------------------------------------
// R4 — degenerate policy-test topology (#29)
// ----------------------------------------------------------------------------

// checkDegenerateTopology reports a vantage instance that both originates a
// prefix and peers with an instance originating an overlapping prefix. BGP
// advertises only the best path, so if the vantage learns the peer's path first
// it never advertises its own local origination — the comparison the assertion
// was meant to make can never happen.
func (f *fleetIndex) checkDegenerateTopology() []plan.CheckResult {
	origins := f.sortedOrigins()

	var out []plan.CheckResult
	for _, vantage := range slices.Sorted(maps.Keys(origins)) {
		d := f.routing[vantage]
		for _, p := range d.Config.Peers {
			peer, ok := f.resolvePeer(p.Address)
			if !ok || peer == vantage {
				continue
			}
			if _, ok := origins[peer]; !ok {
				continue
			}
			pv, pp, ok := firstOverlap(origins[vantage], origins[peer])
			if !ok {
				continue
			}
			out = append(out, warnCheck("routing/degenerate-topology", kindRouting, fmt.Sprintf(
				"instance %s both originates %s and peers with %s which originates overlapping %s; if %s learns a path before its own origination it never advertises its local path (BGP advertises only the best path), so a linear/chain topology cannot exercise path selection — add an independent origin or use a path-diversity assertion",
				vantage, pv, peer, pp, vantage)))
		}
	}
	return out
}

// ----------------------------------------------------------------------------
// R5 — next-hop topology (#28)
// ----------------------------------------------------------------------------

// checkNextHop reports reflector/client sessions that cross L2 segment
// boundaries without next_hop_self. Reflected iBGP routes keep the origin
// next-hop, which is only resolvable when both ends share a segment.
func (f *fleetIndex) checkNextHop() []plan.CheckResult {
	reflectors := f.reflectors()

	var out []plan.CheckResult
	for _, reflector := range f.routingNames() {
		if !reflectors[reflector] {
			continue
		}
		d := f.routing[reflector]
		rParent, rKnown := f.segment(reflector)
		for _, p := range d.Config.Peers {
			client, ok := f.resolvePeer(p.Address)
			if !ok || client == reflector {
				continue
			}
			if !f.isReflectorClientPeer(p, client, reflector) {
				continue
			}
			cParent, cKnown := f.segment(client)
			if !rKnown || !cKnown || rParent == cParent || p.NextHopSelf {
				continue
			}
			out = append(out, warnCheck("topology/next-hop", kindTopology, fmt.Sprintf(
				"reflector %s and client %s are on different segments (%s vs %s): reflected routes keep the origin next-hop, which may be unreachable from %s; set next_hop_self: true on the RR client sessions or attach both to a shared segment",
				reflector, client, rParent, cParent, client)))
		}
	}
	return out
}

// isReflectorClientPeer reports whether peer entry p on reflector's
// declaration denotes the reflector->client session: the entry is annotated
// role: client, or the far side is a speaker whose own peer entry is annotated
// role: reflector and points back at the reflector.
func (f *fleetIndex) isReflectorClientPeer(p config.RoutingPeer, client, reflector string) bool {
	if p.Role == "client" {
		return true
	}
	clientDecl := f.routing[client]
	if clientDecl == nil || clientDecl.Config.EffectiveRole() != "speaker" {
		return false
	}
	for _, cp := range clientDecl.Config.Peers {
		if cp.Role != "reflector" {
			continue
		}
		if target, ok := f.resolvePeer(cp.Address); ok && target == reflector {
			return true
		}
	}
	return false
}

// ----------------------------------------------------------------------------
// R6 — mixed-MTU paths (#31)
// ----------------------------------------------------------------------------

// checkMixedMTU reports instances and routing peers that span declared
// vswitches with different MTUs. LXD/Incus does not perform PMTUD repair for
// traffic it forwards, so a larger packet crossing into the smaller segment is
// silently dropped.
func (f *fleetIndex) checkMixedMTU() []plan.CheckResult {
	var out []plan.CheckResult

	// Instances with NICs on vswitches declared with different MTUs.
	for _, instance := range slices.Sorted(maps.Keys(f.instances)) {
		if a, b, mtuA, mtuB, ok := f.mixedSegments(f.instances[instance]); ok {
			out = append(out, warnCheck("mtu/mixed-path", kindMTU, fmt.Sprintf(
				"instance %s spans vswitches %s (mtu %d) and %s (mtu %d); cross-segment traffic caps at %d and larger packets are silently dropped",
				instance, a, mtuA, b, mtuB, min(mtuA, mtuB))))
		}
	}

	// Routing sessions whose two endpoints sit on different declared MTUs.
	for _, instance := range f.routingNames() {
		d := f.routing[instance]
		for _, p := range d.Config.Peers {
			peer, ok := f.resolvePeer(p.Address)
			if !ok || peer == instance {
				continue
			}
			a, mtuA, okA := f.segmentMTU(instance)
			b, mtuB, okB := f.segmentMTU(peer)
			if !okA || !okB || mtuA == mtuB {
				continue
			}
			first, second := instance, peer
			firstParent, secondParent := a, b
			firstMTU, secondMTU := mtuA, mtuB
			if second < first {
				first, second = second, first
				firstParent, secondParent = secondParent, firstParent
				firstMTU, secondMTU = secondMTU, firstMTU
			}
			out = append(out, warnCheck("mtu/mixed-path", kindMTU, fmt.Sprintf(
				"routing peers %s (vswitch %s, mtu %d) and %s (vswitch %s, mtu %d) sit on segments with different MTUs; cross-segment BGP traffic caps at %d and larger packets are silently dropped",
				first, firstParent, firstMTU, second, secondParent, secondMTU, min(firstMTU, secondMTU))))
		}
	}
	return out
}

// mixedSegments returns the first pair of declared vswitch segments (sorted by
// name) with different MTUs that the instance is attached to.
func (f *fleetIndex) mixedSegments(conf *config.Config) (a string, b string, mtuA int, mtuB int, ok bool) {
	if conf == nil {
		return "", "", 0, 0, false
	}
	segments := make(map[string]int)
	for _, n := range conf.Networks {
		parent := n.Parent
		if parent == "" {
			parent = defaultNICParent
		}
		mtu, known := f.vswitchMTU[parent]
		if !known {
			continue
		}
		segments[parent] = mtu
	}
	if len(segments) < 2 {
		return "", "", 0, 0, false
	}
	parents := slices.Sorted(maps.Keys(segments))
	for i := 0; i < len(parents); i++ {
		for j := i + 1; j < len(parents); j++ {
			if segments[parents[i]] != segments[parents[j]] {
				return parents[i], parents[j], segments[parents[i]], segments[parents[j]], true
			}
		}
	}
	return "", "", 0, 0, false
}

// segmentMTU returns the instance's segment and that segment's declared MTU.
func (f *fleetIndex) segmentMTU(instance string) (string, int, bool) {
	parent, ok := f.segment(instance)
	if !ok {
		return "", 0, false
	}
	mtu, ok := f.vswitchMTU[parent]
	if !ok {
		return "", 0, false
	}
	return parent, mtu, true
}

// ----------------------------------------------------------------------------
// R7 — assertion sanity statics
// ----------------------------------------------------------------------------

// checkAssertionStatics validates that declared assertions can be evaluated:
// references resolve to declared instances, a declared path MTU is not larger
// than the declared segment MTU it must cross, and daemon-state assertions name
// an instance that declares routing intent at all.
func (f *fleetIndex) checkAssertionStatics(configs []*config.Config) []plan.CheckResult {
	assertions, err := config.CollectAssertions(configs)
	if err != nil {
		return []plan.CheckResult{warnCheck("assertion/invalid", kindAssertion, err.Error())}
	}

	var out []plan.CheckResult
	for _, a := range assertions {
		name := "assertion/" + a.Name

		// Unknown from/to instance references (literal IPs and CIDRs are
		// valid targets and skipped by AssertionReferences).
		for _, ref := range a.AssertionReferences() {
			if _, ok := f.instances[ref]; !ok {
				out = append(out, warnCheck(name, kindAssertion, fmt.Sprintf(
					"assertion %s: from/to %s is not a declared instance", a.Name, ref)))
			}
		}

		// A path-mtu probe can never pass when the declared MTU exceeds the
		// smallest MTU among the endpoint segments (the path's real minimum
		// may be lower still; this is the statically knowable bound).
		if a.Type == config.AssertionPathMTU && a.MTU > 0 {
			if limit, ok := f.pathMTULimit(a.From, a.To); ok && a.MTU > limit {
				out = append(out, warnCheck(name, kindAssertion, fmt.Sprintf(
					"assertion %s: declared path MTU %d exceeds the minimum declared segment MTU %d on the %s–%s path; the payload probe cannot pass",
					a.Name, a.MTU, limit, a.From, a.To)))
			}
		}

		// Daemon-state assertions are meaningless on an instance that never
		// declared routing: lxm cannot distinguish "FRR absent" from
		// "unmanaged", so it warns instead of silently probing.
		switch a.Type {
		case config.AssertionBGPPeer, config.AssertionBGPOriginate, config.AssertionBGPRIBFail, config.AssertionPathDiversity:
			for _, ref := range a.AssertionReferences() {
				conf, ok := f.instances[ref]
				if !ok {
					continue // already reported as an unknown reference
				}
				if conf.Routing == nil {
					out = append(out, warnCheck(name, kindAssertion, fmt.Sprintf(
						"assertion %s: instance %s has no routing: declaration (daemon state is unknown)",
						a.Name, ref)))
				}
			}
		}
	}
	return out
}

// pathMTULimit returns the minimum declared segment MTU across the endpoint
// instances of an assertion path. Both ends must name declared instances on
// declared vswitches; otherwise the limit is unknowable and ok is false.
func (f *fleetIndex) pathMTULimit(from, to string) (int, bool) {
	limit := 0
	for _, ref := range []string{from, to} {
		conf, ok := f.instances[ref]
		if !ok {
			return 0, false
		}
		found := false
		for _, n := range conf.Networks {
			parent := n.Parent
			if parent == "" {
				parent = defaultNICParent
			}
			mtu, known := f.vswitchMTU[parent]
			if !known {
				continue
			}
			found = true
			if limit == 0 || mtu < limit {
				limit = mtu
			}
		}
		if !found {
			return 0, false
		}
	}
	if limit == 0 {
		return 0, false
	}
	return limit, true
}

// ----------------------------------------------------------------------------
// Helpers
// ----------------------------------------------------------------------------

func warnCheck(name, kind, message string) plan.CheckResult {
	return plan.CheckResult{
		Name:    name,
		Kind:    kind,
		Status:  plan.CheckWarn,
		Message: message,
		Static:  true,
	}
}

// sortAndDedup orders checks by (name, kind, message) and drops exact
// duplicates. Ordering by name first keeps the output stable regardless of map
// iteration order; the extra keys keep same-name findings in a stable order.
func sortAndDedup(in []plan.CheckResult) []plan.CheckResult {
	if len(in) == 0 {
		return []plan.CheckResult{}
	}
	slices.SortFunc(in, func(a, b plan.CheckResult) int {
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		if c := strings.Compare(a.Kind, b.Kind); c != 0 {
			return c
		}
		return strings.Compare(a.Message, b.Message)
	})
	out := in[:0]
	for _, c := range in {
		if len(out) > 0 && out[len(out)-1] == c {
			continue
		}
		out = append(out, c)
	}
	return out
}

func parsePrefix(raw string) *net.IPNet {
	_, ipnet, err := net.ParseCIDR(raw)
	if err != nil {
		return nil
	}
	return ipnet
}

// cidrsOverlap reports whether two CIDRs intersect (equal, nested either way).
func cidrsOverlap(a, b *net.IPNet) bool {
	return a.Contains(b.IP) || b.Contains(a.IP)
}
