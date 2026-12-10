package plan

import (
	"fmt"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/aiyor/lxm/internal/network"
	"github.com/aiyor/lxm/internal/provider"
)

// NetworkStep is a reconciliation step for a LXD/Incus network or network ACL.
// Executed before instance steps, in order: ACL steps, then vswitch steps
// (§7.4, driven by C8).
type NetworkStep struct {
	Kind      string                            `json:"kind"` // create_acl | update_acl | create_vswitch | update_vswitch | delete_vswitch
	Name      string                            `json:"name"`
	Changed   bool                              `json:"changed"`
	Diff      []FieldDiff                       `json:"diff,omitempty"`
	Tightened bool                              `json:"tightened,omitzero"` // update_acl narrows/removes allows (conntrack warning)
	ACLPost   *provider.NetworkACLCreateRequest `json:"acl_post,omitempty"`
	ACLPut    *provider.NetworkACLUpdateRequest `json:"acl_put,omitempty"`
	NetPost   *provider.NetworkCreateRequest    `json:"network_post,omitempty"`
	NetPut    *provider.NetworkUpdateRequest    `json:"network_put,omitempty"`

	// Member is the segment's home cluster member when the vswitch declares
	// `member:` (issue #45). It is informational on the provider step (the
	// network remains cluster-wide by daemon contract); the derived override
	// routes are separate route_steps.
	Member string `json:"member,omitempty"`

	// Cluster staging surface (issue #23). On a clustered provider a bridge
	// network is created in two phases: a pending stage on every member
	// (member-specific config only), then one targetless commit carrying the
	// cluster-wide config. StageMembers is empty on a single node.
	StageMembers []string          `json:"stage_members,omitempty"`
	ClusterWide  map[string]string `json:"commit_config,omitempty"`
	MemberConfig map[string]string `json:"member_config,omitempty"`
}

// NetworkPlan is the fleet-scoped reconciliation plan for vswitches and ACLs.
type NetworkPlan struct {
	Steps    []NetworkStep
	Warnings []string
}

// NetworkLiveState snapshots the live networks and ACLs at plan time.
type NetworkLiveState struct {
	Networks map[string]*provider.Network
	ACLs     map[string]*provider.NetworkACL

	// Cluster shape at plan time (issue #23, NETWORK-SPEC §8.6). Clustered is
	// set only when the provider daemon reports a cluster; ClusterMembers then
	// lists the member names. Both stay empty on a single node or when cluster
	// discovery failed — a discovery error never fails a plan.
	Clustered      bool
	ClusterMembers []string
}

// NetworkReconciler computes the fleet-scoped network reconciliation plan.
type NetworkReconciler interface {
	ComputeNetworks(fleet *network.Fleet, live *NetworkLiveState) (*NetworkPlan, error)
}

// NewNetworkReconciler returns a reconciler for the fleet-scoped network plan.
func NewNetworkReconciler() NetworkReconciler {
	return &defaultReconciler{}
}

// ComputeNetworks implements NetworkReconciler for defaultReconciler.
func (r *defaultReconciler) ComputeNetworks(f *network.Fleet, live *NetworkLiveState) (*NetworkPlan, error) {
	if f == nil {
		return nil, fmt.Errorf("fleet cannot be nil")
	}
	if live == nil {
		live = &NetworkLiveState{Networks: map[string]*provider.Network{}, ACLs: map[string]*provider.NetworkACL{}}
	}
	if live.Networks == nil {
		live.Networks = map[string]*provider.Network{}
	}
	if live.ACLs == nil {
		live.ACLs = map[string]*provider.NetworkACL{}
	}

	np := &NetworkPlan{Steps: []NetworkStep{}, Warnings: []string{}}

	// For OVN vswitches, auto-resolve parent DNS resolver /32 if not already populated.
	vswitchesToCompile := make([]*network.VSwitch, len(f.VSwitches))
	vswitchCopyNeeded := false
	for i, vs := range f.VSwitches {
		if vs.EffectiveType() == "ovn" {
			resolvers, warn := deriveDNSResolvers(vs, live)
			if len(vs.DNSResolvers) == 0 && len(resolvers) > 0 {
				vsCopy := *vs
				vsCopy.DNSResolvers = resolvers
				vswitchesToCompile[i] = &vsCopy
				vswitchCopyNeeded = true
			} else {
				vswitchesToCompile[i] = vs
			}
			if warn != "" {
				np.Warnings = append(np.Warnings, warn)
			}
		} else {
			vswitchesToCompile[i] = vs
		}
	}

	fleetToCompile := f
	if vswitchCopyNeeded {
		fCopy := *f
		fCopy.VSwitches = vswitchesToCompile
		fCopy.ByName = make(map[string]*network.VSwitch, len(f.ByName))
		for _, vs := range vswitchesToCompile {
			fCopy.ByName[vs.Name] = vs
		}
		fCopy.ByGroup = make(map[string][]*network.VSwitch, len(f.ByGroup))
		for _, vs := range vswitchesToCompile {
			if vs.Status != "absent" && vs.Group != "" {
				fCopy.ByGroup[vs.Group] = append(fCopy.ByGroup[vs.Group], vs)
			}
		}
		fleetToCompile = &fCopy
	}

	compiled := network.Compile(fleetToCompile)
	for _, acl := range compiled {
		if n := network.RejectRuleCount(acl); n > 256 {
			np.Warnings = append(np.Warnings, fmt.Sprintf("ACL %q has %d reject rules (>256); consider fewer inter-group carve-outs", acl.Name, n))
		}
	}
	aclByName := make(map[string]*network.CompiledACL)
	for _, acl := range compiled {
		aclByName[acl.Name] = acl
	}

	// 1. ACL reconciliation (must precede vswitch steps: C8).
	for _, acl := range compiled {
		ingress, egress := network.ACLToAPIRules(acl)
		desired := &provider.NetworkACLUpdateRequest{
			Description: acl.Description,
			Ingress:     ingress,
			Egress:      egress,
			Config:      map[string]string{"user.lxm.managed": "true"},
		}

		liveACL, ok := live.ACLs[acl.Name]
		if !ok {
			np.Steps = append(np.Steps, NetworkStep{
				Kind:    "create_acl",
				Name:    acl.Name,
				Changed: true,
				ACLPost: &provider.NetworkACLCreateRequest{
					Name:        acl.Name,
					Description: acl.Description,
					Ingress:     ingress,
					Egress:      egress,
					Config:      map[string]string{"user.lxm.managed": "true"},
				},
				Diff: []FieldDiff{
					{Field: "rules", Old: "0 rules", New: fmt.Sprintf("%d rules", len(ingress)+len(egress))},
				},
			})
			continue
		}

		if !aclRulesEqual(liveACL, desired) || liveACL.Description != desired.Description {
			diff := []FieldDiff{{
				Field: "rules",
				Old:   fmt.Sprintf("%d live rules", len(liveACL.Egress)+len(liveACL.Ingress)),
				New:   fmt.Sprintf("%d desired rules", len(egress)+len(ingress)),
			}}
			diff = append(diff, diffACLRules(liveACL, desired)...)
			step := NetworkStep{
				Kind:    "update_acl",
				Name:    acl.Name,
				Changed: true,
				ACLPut:  desired,
				Diff:    diff,
			}
			// D3: the conntrack warning applies only when the change removes or
			// narrows allows (§7.6), not on a pure widening.
			step.Tightened = allowsRemoved(liveACL, desired)
			// D6: surface a hand-created ACL that lxm is about to overwrite.
			if liveACL.Config == nil || liveACL.Config["user.lxm.managed"] != "true" {
				np.Warnings = append(np.Warnings, fmt.Sprintf("ACL %q exists without the lxm managed marker and will be overwritten (the lxm- prefix is reserved)", acl.Name))
			}
			np.Steps = append(np.Steps, step)
		}
	}

	// 2. Vswitch reconciliation.
	for _, vs := range f.VSwitches {
		liveNet, ok := live.Networks[vs.Name]
		aclName := network.ACLName(vs.Name)
		_, aclExists := live.ACLs[aclName]

		if vs.Status == "absent" {
			if ok && len(liveNet.UsedBy) > 0 {
				return nil, fmt.Errorf("vswitch %q cannot be deleted (status: absent); %d instance(s) still attached: %s", vs.Name, len(liveNet.UsedBy), strings.Join(liveNet.UsedBy, ", "))
			}
			if ok || aclExists {
				np.Steps = append(np.Steps, NetworkStep{
					Kind:    "delete_vswitch",
					Name:    vs.Name,
					Changed: true,
					Member:  vs.Member,
					Diff: []FieldDiff{
						{Field: "status", Old: "present", New: "absent"},
					},
				})
			}
			continue
		}

		if !ok {
			// missing -> create
			post := buildNetworksPost(vs)
			step := NetworkStep{
				Kind:    "create_vswitch",
				Name:    vs.Name,
				Changed: true,
				Member:  vs.Member,
				NetPost: post,
			}
			// Cluster staging surface (issue #23, NETWORK-SPEC §8.6): on a
			// clustered provider a bridge is staged pending on every member
			// with only its member-specific config, then committed once with
			// the cluster-wide config. OVN networks are daemon-wide objects
			// and are never staged per member, so they carry no staging
			// surface.
			if post.Type != "ovn" && live.Clustered && len(live.ClusterMembers) > 0 {
				memberConfig, clusterWide := provider.SplitStagedNetworkConfig(*post)
				step.StageMembers = sortedClusterMembers(live.ClusterMembers)
				step.ClusterWide = clusterWide
				if len(memberConfig) > 0 {
					step.MemberConfig = memberConfig
				}
			}
			np.Steps = append(np.Steps, step)
			continue
		}

		// exists -> immutable drift refusal
		if err := checkImmutableDrift(vs, liveNet); err != nil {
			return nil, err
		}

		// adoption: refuse foreign ACL
		if liveNet.Config["user.lxm.managed"] != "true" && !aclReferenced(liveNet, network.ACLName(vs.Name)) {
			if foreign := foreignACLs(liveNet, network.ACLName(vs.Name)); len(foreign) > 0 {
				return nil, fmt.Errorf("vswitch %q exists unmanaged by lxm with foreign security.acls %s; refusing to clobber hand-written policy (adopt manually or rename)", vs.Name, strings.Join(foreign, ","))
			}
		}

		// mutable drift -> update
		if put, diff := buildNetworkUpdate(vs, liveNet); put != nil {
			np.Steps = append(np.Steps, NetworkStep{
				Kind:    "update_vswitch",
				Name:    vs.Name,
				Changed: true,
				Member:  vs.Member,
				NetPut:  put,
				Diff:    diff,
			})
		}

		// D4a: when a group is removed, annotate the now-orphaned lxm ACL so
		// its description records that it is unattached (§7.3 un-grouping row).
		if vs.Group == "" {
			aclName := network.ACLName(vs.Name)
			if liveACL, ok := live.ACLs[aclName]; ok && liveACL.Config["user.lxm.managed"] == "true" {
				annotated := liveACL.Description
				if !strings.Contains(annotated, "unattached") {
					if annotated != "" {
						annotated += "; "
					}
					annotated += "lxm managed ACL; unattached (group removed)"
				}
				if annotated != liveACL.Description {
					np.Steps = append(np.Steps, NetworkStep{
						Kind:    "update_acl",
						Name:    aclName,
						Changed: true,
						ACLPut: &provider.NetworkACLUpdateRequest{
							Description: annotated,
							Ingress:     liveACL.Ingress,
							Egress:      liveACL.Egress,
							Config:      liveACL.Config,
						},
					})
				}
			}
		}
	}

	// 3. Unmanage warning: lxm-managed networks/ACLs no longer declared.
	// Names are sorted so repeated runs produce byte-identical stderr and JSON
	// (map iteration order was nondeterministic, issue #47 D4/N7).
	for _, name := range slices.Sorted(maps.Keys(live.Networks)) {
		liveNet := live.Networks[name]
		if liveNet.Config["user.lxm.managed"] != "true" {
			continue
		}
		if _, desired := f.ByName[name]; !desired {
			np.Warnings = append(np.Warnings, fmt.Sprintf(
				"vswitch %q no longer declared; left unmanaged (lxm never deletes networks — re-declare it to manage it again, delete it manually, or pass --quiet-warnings)",
				name))
		}
	}
	for _, aclName := range slices.Sorted(maps.Keys(live.ACLs)) {
		liveACL := live.ACLs[aclName]
		if liveACL.Config["user.lxm.managed"] != "true" {
			continue
		}
		if _, desired := aclByName[aclName]; !desired {
			np.Warnings = append(np.Warnings, fmt.Sprintf(
				"network ACL %q no longer declared; left unmanaged (plan/apply never delete ACLs — run 'lxm vswitch gc' to delete it, re-declare the vswitch to re-adopt it, or pass --quiet-warnings)",
				aclName))
		}
	}

	return np, nil
}

// sortedClusterMembers returns a deterministic, duplicate-free copy of the
// cluster member names used by the two-phase staging surface (issue #23). The
// daemon's member ordering is not guaranteed, so plan output must not depend on
// it.
func sortedClusterMembers(members []string) []string {
	out := slices.Clone(members)
	slices.Sort(out)
	return slices.Compact(out)
}

// directedAllow is one allow rule tagged with its ACL direction.
type directedAllow struct {
	direction string
	rule      provider.NetworkACLRule
}

// allowsRemoved reports whether an ACL update removes or narrows an allow rule
// relative to the live ACL (D3 — the §7.6 tightening signal). A live allow is
// considered preserved only if a desired allow in the same direction covers it
// (same subjects and protocol/ports, with an empty desired field meaning "any").
func allowsRemoved(live *provider.NetworkACL, desired *provider.NetworkACLUpdateRequest) bool {
	liveAllows := collectAllows(live.Ingress, live.Egress)
	desiredAllows := collectAllows(desired.Ingress, desired.Egress)

	for _, liveAllow := range liveAllows {
		covered := false
		for _, desiredAllow := range desiredAllows {
			if allowCovers(desiredAllow, liveAllow) {
				covered = true
				break
			}
		}
		if !covered {
			return true
		}
	}
	return false
}

func collectAllows(ingress, egress []provider.NetworkACLRule) []directedAllow {
	var out []directedAllow
	for _, r := range ingress {
		if r.Action == "allow" {
			out = append(out, directedAllow{direction: "ingress", rule: r})
		}
	}
	for _, r := range egress {
		if r.Action == "allow" {
			out = append(out, directedAllow{direction: "egress", rule: r})
		}
	}
	return out
}

// allowCovers reports whether desired admits at least every flow live admits.
func allowCovers(desired, live directedAllow) bool {
	if desired.direction != live.direction {
		return false
	}
	return cidrFieldCovers(desired.rule.Source, live.rule.Source, true) &&
		cidrFieldCovers(desired.rule.Destination, live.rule.Destination, false) &&
		allowFieldCovers(desired.rule.Protocol, live.rule.Protocol) &&
		portFieldCovers(desired.rule.SourcePort, live.rule.SourcePort) &&
		portFieldCovers(desired.rule.DestinationPort, live.rule.DestinationPort) &&
		allowFieldCovers(desired.rule.ICMPType, live.rule.ICMPType) &&
		allowFieldCovers(desired.rule.ICMPCode, live.rule.ICMPCode)
}

// allowFieldCovers reports whether a desired scalar field covers the live
// field: an empty desired value means "any"; otherwise exact equality is
// required (used for protocol/ICMP fields).
func allowFieldCovers(desired, live string) bool {
	return desired == "" || desired == live
}

// cidrFieldCovers reports whether desired CIDR/subject covers live. An empty
// value means "any"; concrete CIDRs are compared by prefix containment.
// wildcardCovers controls whether a desired 0.0.0.0/0 covers a narrower live
// subject. Destination wildcards are handled conservatively: a G7 internet
// allow (0.0.0.0/0) is shadowed on internal destinations by explicit G8 reject
// rules, so it must not be treated as preserving a narrower live internal
// allow (that would suppress the tightening warning on a removed allow).
func cidrFieldCovers(desired, live string, wildcardCovers bool) bool {
	if desired == "" {
		return true
	}
	if live == "" || desired == live {
		return desired == live
	}
	desiredPrefix, err := netip.ParsePrefix(desired)
	if err != nil {
		return false
	}
	livePrefix, err := netip.ParsePrefix(live)
	if err != nil {
		return false
	}
	if desiredPrefix.Addr().Is4() != livePrefix.Addr().Is4() {
		return false
	}
	if desiredPrefix.Bits() == 0 && !wildcardCovers {
		return false
	}
	return desiredPrefix.Bits() <= livePrefix.Bits() && desiredPrefix.Contains(livePrefix.Addr())
}

// portFieldCovers reports whether desired's comma-separated port set contains
// every port/range in live. An empty value means "any".
func portFieldCovers(desired, live string) bool {
	if desired == "" {
		return true
	}
	if live == "" {
		return false
	}
	if desired == live {
		return true
	}
	desiredRanges, desiredOK := parsePortField(desired)
	liveRanges, liveOK := parsePortField(live)
	if !desiredOK || !liveOK {
		return false
	}
	merged := mergePortRanges(desiredRanges)
	for _, liveRange := range liveRanges {
		covered := false
		for _, desiredRange := range merged {
			if desiredRange.start <= liveRange.start && desiredRange.end >= liveRange.end {
				covered = true
				break
			}
		}
		if !covered {
			return false
		}
	}
	return true
}

type portRange struct {
	start uint16
	end   uint16
}

// parsePortField parses LXD ACL destination/source port syntax
// ("22,3000-3999").
func parsePortField(value string) ([]portRange, bool) {
	var ranges []portRange
	for token := range strings.SplitSeq(value, ",") {
		token = strings.TrimSpace(token)
		if token == "" {
			return nil, false
		}
		startStr, endStr, hasRange := strings.Cut(token, "-")
		start, err := strconv.ParseUint(startStr, 10, 16)
		if err != nil || start < 1 {
			return nil, false
		}
		end := start
		if hasRange {
			end, err = strconv.ParseUint(endStr, 10, 16)
			if err != nil || end < start {
				return nil, false
			}
		}
		ranges = append(ranges, portRange{start: uint16(start), end: uint16(end)})
	}
	return ranges, true
}

// mergePortRanges sorts and merges overlapping/adjacent port ranges.
func mergePortRanges(ranges []portRange) []portRange {
	if len(ranges) == 0 {
		return nil
	}
	sorted := slices.Clone(ranges)
	slices.SortFunc(sorted, func(a, b portRange) int {
		if a.start != b.start {
			return int(a.start) - int(b.start)
		}
		return int(a.end) - int(b.end)
	})
	merged := []portRange{sorted[0]}
	for _, current := range sorted[1:] {
		last := &merged[len(merged)-1]
		if current.start <= last.end+1 {
			if current.end > last.end {
				last.end = current.end
			}
			continue
		}
		merged = append(merged, current)
	}
	return merged
}

// buildNetworksPost constructs the create payload for a vswitch.
func buildNetworksPost(vs *network.VSwitch) *provider.NetworkCreateRequest {
	netType := vs.EffectiveType()
	cfg := maps.Clone(vs.Config)
	if cfg == nil {
		cfg = make(map[string]string)
	}

	description := ""
	if vs.Group != "" {
		description = fmt.Sprintf("lxm managed vswitch (group %s)", vs.Group)
	}

	if netType == "ovn" {
		cfg := maps.Clone(vs.Config)
		if cfg == nil {
			cfg = make(map[string]string)
		}
		cfg["network"] = vs.EffectiveParent()
		cfg["ipv4.address"] = vs.IPv4
		cfg["ipv6.address"] = "none"
		cfg["ipv4.nat"] = strconv.FormatBool(vs.EffectiveNAT())
		if vs.MTU > 0 {
			cfg["bridge.mtu"] = strconv.Itoa(vs.MTU)
		}
		cfg["dns.domain"] = "lxd"
		cfg["user.lxm.managed"] = "true"
		if vs.Group != "" {
			cfg["security.acls"] = network.ACLName(vs.Name)
			cfg["security.acls.default.ingress.action"] = "reject"
			cfg["security.acls.default.egress.action"] = "reject"
		}
		return &provider.NetworkCreateRequest{
			Name:        vs.Name,
			Type:        "ovn",
			Description: description,
			Config:      cfg,
		}
	}

	cfg["bridge.driver"] = vs.EffectiveDriver()
	cfg["ipv4.address"] = vs.IPv4
	cfg["ipv4.nat"] = strconv.FormatBool(vs.EffectiveNAT())
	cfg["ipv4.dhcp"] = "true"
	cfg["ipv6.address"] = "none"
	cfg["dns.domain"] = "lxd"
	cfg["user.lxm.managed"] = "true"
	if vs.MTU > 0 {
		cfg["bridge.mtu"] = strconv.Itoa(vs.MTU)
	}

	if vs.Group != "" {
		cfg["security.acls"] = network.ACLName(vs.Name)
		cfg["security.acls.default.ingress.action"] = "reject"
		cfg["security.acls.default.egress.action"] = "reject"
	}
	return &provider.NetworkCreateRequest{
		Name:        vs.Name,
		Type:        "bridge",
		Description: description,
		Config:      cfg,
	}
}

// checkImmutableDrift returns a plan error when a live vswitch's immutable
// keys (ipv4.address, driver, network parent) drift from the desired spec (§7.3).
func checkImmutableDrift(vs *network.VSwitch, live *provider.Network) error {
	if live.Type != "" && vs.EffectiveType() != "" && live.Type != vs.EffectiveType() {
		return fmt.Errorf("vswitch %q: type change %q -> %q is immutable after create", vs.Name, live.Type, vs.EffectiveType())
	}

	liveAddr := live.Config["ipv4.address"]
	if !isUnmanagedAddress(liveAddr) && liveAddr != vs.IPv4 {
		return fmt.Errorf("vswitch %q: subnet change %q -> %q would renumber attached instances; lxm does not renumber in place — declare the new subnet under a new vswitch name and migrate, or drop the ipv4: field to adopt the existing (unmanaged) addressing", vs.Name, liveAddr, vs.IPv4)
	}

	if vs.EffectiveType() == "bridge" || vs.EffectiveType() == "" {
		liveDriver := live.Config["bridge.driver"]
		if liveDriver == "" {
			liveDriver = "native"
		}
		desiredDriver := vs.EffectiveDriver()
		if liveDriver != desiredDriver {
			return fmt.Errorf("vswitch %q: bridge.driver change %q -> %q is immutable after create (migrate to a new vswitch name)", vs.Name, liveDriver, desiredDriver)
		}
	}

	if vs.EffectiveType() == "ovn" {
		liveParent := live.Config["network"]
		desiredParent := vs.EffectiveParent()
		if liveParent != "" && desiredParent != "" && liveParent != desiredParent {
			return fmt.Errorf("vswitch %q: uplink parent change %q -> %q requires migrating instances to a new vswitch name (uplink parent is immutable in lxm policy)", vs.Name, liveParent, desiredParent)
		}
	}
	return nil
}

// isUnmanagedAddress reports whether a live ipv4.address means "no managed
// addressing" rather than a concrete subnet: the key is absent (empty) or
// explicitly disabled with `none` (Incus/LXD's disable value, case-insensitive).
// A bridge with unmanaged addressing has no subnet to renumber, so adopting it
// under a declared subnet is a safe update (issue #33 finding 2).
func isUnmanagedAddress(addr string) bool {
	return addr == "" || strings.EqualFold(addr, "none")
}

// aclReferenced reports whether the network's security.acls references the
// given ACL name.
func aclReferenced(live *provider.Network, name string) bool {
	return slices.Contains(splitACLs(live.Config["security.acls"]), name)
}

// foreignACLs returns the network's security.acls entries other than name.
func foreignACLs(live *provider.Network, name string) []string {
	var out []string
	for _, n := range splitACLs(live.Config["security.acls"]) {
		if n != name {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}

func splitACLs(s string) []string {
	var out []string
	for part := range strings.SplitSeq(s, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

// buildNetworkUpdate diffs the mutable keys of a live vswitch against the
// desired spec. Returns nil when no drift exists.
func buildNetworkUpdate(vs *network.VSwitch, live *provider.Network) (*provider.NetworkUpdateRequest, []FieldDiff) {
	desired := desiredNetworkConfig(vs, live)
	diff := diffNetworkConfig(live.Config, desired)

	// Reconcile the description too, so adding/removing a group leaves a
	// truthful one (minor finding: update_vswitch previously pinned the live
	// value forever). A foreign bridge's own description is preserved on
	// adoption rather than clobbered.
	desiredDesc := vswitchDescription(vs)
	if live.Description != "" && live.Config["user.lxm.managed"] != "true" {
		desiredDesc = live.Description
	}
	if live.Description != desiredDesc {
		diff = append(diff, FieldDiff{Field: "description", Old: live.Description, New: desiredDesc})
	}

	if len(diff) == 0 {
		return nil, nil
	}
	put := &provider.NetworkUpdateRequest{
		Config:      desired,
		Description: desiredDesc,
	}
	return put, diff
}

// vswitchDescription is the deterministic description for a managed vswitch.
func vswitchDescription(vs *network.VSwitch) string {
	if vs.Group == "" {
		return ""
	}
	return fmt.Sprintf("lxm managed vswitch (group %s)", vs.Group)
}

// desiredNetworkConfig computes the full desired config for an existing
// vswitch: live mutable values preserved, lxm-managed keys reconciled,
// foreign ACLs preserved verbatim.
func desiredNetworkConfig(vs *network.VSwitch, live *provider.Network) map[string]string {
	out := maps.Clone(live.Config)
	for k, v := range vs.Config {
		out[k] = v
	}
	if vs.EffectiveType() == "bridge" || vs.EffectiveType() == "" {
		out["bridge.driver"] = vs.EffectiveDriver()
		out["ipv4.dhcp"] = "true"
	}
	if vs.MTU > 0 {
		out["bridge.mtu"] = strconv.Itoa(vs.MTU)
	} else if live.Config["user.lxm.managed"] == "true" {
		delete(out, "bridge.mtu")
	}
	out["ipv4.address"] = vs.IPv4
	out["ipv4.nat"] = strconv.FormatBool(vs.EffectiveNAT())
	out["ipv6.address"] = "none"
	out["dns.domain"] = "lxd"
	out["user.lxm.managed"] = "true"

	own := network.ACLName(vs.Name)
	if vs.Group != "" {
		// Reconcile security.acls: own ACL + preserved foreign ACLs.
		names := []string{own}
		for _, n := range splitACLs(live.Config["security.acls"]) {
			if n != own {
				names = append(names, n)
			}
		}
		slices.Sort(names)
		out["security.acls"] = strings.Join(names, ",")
		out["security.acls.default.ingress.action"] = "reject"
		out["security.acls.default.egress.action"] = "reject"
	} else {
		// Ungrouped (or group removed): detach the lxm ACL, clear defaults.
		var names []string
		for _, n := range splitACLs(live.Config["security.acls"]) {
			if n != own {
				names = append(names, n)
			}
		}
		if len(names) > 0 {
			out["security.acls"] = strings.Join(names, ",")
		} else {
			delete(out, "security.acls")
		}
		delete(out, "security.acls.default.ingress.action")
		delete(out, "security.acls.default.egress.action")
	}
	return out
}

func diffNetworkConfig(live, desired map[string]string) []FieldDiff {
	var keys []string
	seen := make(map[string]bool)
	for k := range live {
		keys = append(keys, k)
		seen[k] = true
	}
	for k := range desired {
		if !seen[k] {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	var diff []FieldDiff
	for _, k := range keys {
		equal := live[k] == desired[k]
		if k == "security.acls" {
			// ACL references are a set: order must not cause perpetual
			// update churn (lxm writes them sorted, but LXD/operators may
			// reorder, and foreign ACLs can be appended in any order).
			equal = sameACLSet(live[k], desired[k])
		}
		if !equal {
			diff = append(diff, FieldDiff{Field: k, Old: live[k], New: desired[k]})
		}
	}
	return diff
}

// sameACLSet reports whether two comma-separated ACL reference lists name the
// same set of ACLs (order-insensitive).
func sameACLSet(a, b string) bool {
	sa, sb := splitACLs(a), splitACLs(b)
	if len(sa) != len(sb) {
		return false
	}
	mb := make(map[string]bool, len(sb))
	for _, n := range sb {
		mb[n] = true
	}
	for _, n := range sa {
		if !mb[n] {
			return false
		}
	}
	return true
}

// aclRulesEqual reports whether a live ACL matches the desired put payload.
func aclRulesEqual(live *provider.NetworkACL, desired *provider.NetworkACLUpdateRequest) bool {
	return network.RulesEqual(live.Ingress, desired.Ingress) &&
		network.RulesEqual(live.Egress, desired.Egress)
}

// diffACLRules renders per-rule additions/removals for an ACL update so grants
// such as host_access and ingress_allow are visible in the plan (the "rules"
// count alone is too opaque for access changes).
func diffACLRules(live *provider.NetworkACL, desired *provider.NetworkACLUpdateRequest) []FieldDiff {
	type directionRules struct {
		direction string
		live      []provider.NetworkACLRule
		desired   []provider.NetworkACLRule
	}
	sets := []directionRules{
		{direction: "ingress", live: live.Ingress, desired: desired.Ingress},
		{direction: "egress", live: live.Egress, desired: desired.Egress},
	}

	var diffs []FieldDiff
	for _, set := range sets {
		liveByKey := make(map[string]provider.NetworkACLRule, len(set.live))
		for _, r := range set.live {
			liveByKey[aclRuleKey(r)] = r
		}
		desiredByKey := make(map[string]provider.NetworkACLRule, len(set.desired))
		for _, r := range set.desired {
			desiredByKey[aclRuleKey(r)] = r
		}

		removed := make([]string, 0)
		for key := range liveByKey {
			if _, keep := desiredByKey[key]; !keep {
				removed = append(removed, key)
			}
		}
		slices.SortFunc(removed, func(a, b string) int {
			return strings.Compare(formatACLRule(liveByKey[a]), formatACLRule(liveByKey[b]))
		})
		for _, key := range removed {
			diffs = append(diffs, FieldDiff{Field: set.direction + ".removed", Old: formatACLRule(liveByKey[key]), New: nil})
		}

		added := make([]string, 0)
		for key := range desiredByKey {
			if _, keep := liveByKey[key]; !keep {
				added = append(added, key)
			}
		}
		slices.SortFunc(added, func(a, b string) int {
			return strings.Compare(formatACLRule(desiredByKey[a]), formatACLRule(desiredByKey[b]))
		})
		for _, key := range added {
			diffs = append(diffs, FieldDiff{Field: set.direction + ".added", Old: nil, New: formatACLRule(desiredByKey[key])})
		}
	}
	return diffs
}

// aclRuleKey is the semantic identity used for rule-level plan diffs and
// mirrors network.RulesEqual's fields (state included; SourcePort/ICMPCode
// are not emitted by the network compiler today).
func aclRuleKey(r provider.NetworkACLRule) string {
	return strings.Join([]string{
		r.Action,
		r.Source,
		r.Destination,
		r.Protocol,
		r.DestinationPort,
		r.ICMPType,
		r.State,
	}, "\x00")
}

// formatACLRule renders one ACL rule for plan output.
func formatACLRule(r provider.NetworkACLRule) string {
	parts := []string{r.Action}
	if r.Protocol != "" {
		parts = append(parts, r.Protocol)
	}
	parts = append(parts, fmt.Sprintf("%s -> %s", emptyAsAny(r.Source), emptyAsAny(r.Destination)))
	if r.DestinationPort != "" {
		parts = append(parts, "dport "+r.DestinationPort)
	}
	if r.ICMPType != "" {
		parts = append(parts, "icmp-type "+r.ICMPType)
	}
	return strings.Join(parts, " ")
}

func emptyAsAny(value string) string {
	if value == "" {
		return "any"
	}
	return value
}

// NetworkStepKindOrder orders network steps for execution (ACLs first).
func NetworkStepKindOrder(kind string) int {
	switch kind {
	case "create_acl", "update_acl":
		return 0
	case "create_vswitch", "update_vswitch":
		return 1
	default:
		return 2
	}
}

// deriveDNSResolvers extracts effective DNS resolver IPs for an OVN vswitch.
// Resolves in order: explicit vs.DNSResolvers -> vs.Config["dns.nameservers"] ->
// parentNet.Config["dns.nameservers"] -> parentNet.Config["ipv4.address"] (or volatile address if "auto").
func deriveDNSResolvers(vs *network.VSwitch, live *NetworkLiveState) ([]string, string) {
	if len(vs.DNSResolvers) > 0 {
		return vs.DNSResolvers, ""
	}
	var resolvers []string
	addIP := func(raw string) {
		raw = strings.TrimSpace(raw)
		if raw == "" || raw == "none" || raw == "auto" {
			return
		}
		if ip, _, err := net.ParseCIDR(raw); err == nil && ip.To4() != nil {
			resolvers = append(resolvers, ip.String()+"/32")
			return
		}
		if ip := net.ParseIP(raw); ip != nil && ip.To4() != nil {
			resolvers = append(resolvers, ip.String()+"/32")
			return
		}
	}

	if vs.Config != nil {
		if ns, ok := vs.Config["dns.nameservers"]; ok && ns != "" {
			for _, item := range strings.FieldsFunc(ns, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' }) {
				addIP(item)
			}
		}
	}

	if live != nil && live.Networks != nil {
		parentName := vs.EffectiveParent()
		if parentNet, ok := live.Networks[parentName]; ok && parentNet.Config != nil {
			if ns, ok := parentNet.Config["dns.nameservers"]; ok && ns != "" {
				for _, item := range strings.FieldsFunc(ns, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' }) {
					addIP(item)
				}
			}
			if ipStr, ok := parentNet.Config["ipv4.address"]; ok && ipStr != "" && ipStr != "none" {
				if ipStr == "auto" {
					if volIP, ok := parentNet.Config["volatile.network.ipv4.address"]; ok && volIP != "" {
						addIP(volIP)
					}
				} else {
					addIP(ipStr)
				}
			}
		}
	}

	var warn string
	if len(resolvers) == 0 {
		if vs.EffectiveInternet() {
			warn = fmt.Sprintf("vswitch %q: unable to derive uplink DNS resolver; private DNS queries may be rejected by G8 policy", vs.Name)
		} else {
			warn = fmt.Sprintf("vswitch %q: internet: false on OVN but unable to derive uplink DNS resolver to seal daemon baseline DNS; specify dns.nameservers to install port 53 reject rules", vs.Name)
		}
	}

	seen := make(map[string]bool)
	var deduped []string
	for _, r := range resolvers {
		if !seen[r] {
			seen[r] = true
			deduped = append(deduped, r)
		}
	}
	return deduped, warn
}
