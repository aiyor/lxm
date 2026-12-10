package config

import (
	"fmt"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// ----------------------------------------------------------------------------
// Raw Open vSwitch provider model (OVS-SPEC, issue #26).
//
// The `ovs:` block is fleet-scoped and unioned across loaded manifests, like
// `vswitches:` and `network_policy:`. It declares OVS state that lxm owns
// outright: bridges, OpenFlow flows (identified by a declared `id` compiled
// into an lxm-owned cookie), L3 internal ports, SPAN mirrors, per-port QoS and
// NetFlow/sFlow telemetry.
//
// Ownership invariant: a bridge is either Incus-managed (`vswitches[]` with
// `driver: openvswitch`) or lxm-managed (`ovs.bridges[]`), never both.
// ----------------------------------------------------------------------------

// DefaultOvsCookiePrefix is the reserved 16-bit OpenFlow cookie tag used for
// lxm-owned flows unless the manifest overrides it. The full cookie layout is
// `<prefix>0000'0000 | crc32(flow id)` (OVS-SPEC §4).
const DefaultOvsCookiePrefix = "0x6c78"

var (
	ovsBridgeNameRe = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]{0,14}$`)
	ovsPortNameRe   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,14}$`)
	ovsFlowIDRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,63}$`)
	ovsCookieRe     = regexp.MustCompile(`^0x[0-9a-fA-F]{1,6}$`)
	ovsActionRe     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(:[A-Za-z0-9_.=/@+-]+)?$`)
	ovsMACRe        = regexp.MustCompile(`^([0-9a-fA-F]{2}:){5}[0-9a-fA-F]{2}$`)
	ovsCtStateRe    = regexp.MustCompile(`^([+-][a-z0-9]+)+$`)
	ovsMirrorNameRe = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]{0,30}$`)
	ovsHostKeyRe    = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]{0,30}$`)
)

// OvsConfig is the fleet-scoped raw-OVS declaration.
type OvsConfig struct {
	CookiePrefix string            `yaml:"cookie_prefix,omitempty" json:"cookie_prefix,omitempty"`
	Hosts        map[string]string `yaml:"hosts,omitempty" json:"hosts,omitempty"`
	Bridges      []OvsBridge       `yaml:"bridges,omitempty" json:"bridges,omitempty"`
}

// OvsBridge declares one OVS bridge owned by lxm on one OVS host.
type OvsBridge struct {
	Name       string      `yaml:"name" json:"name"`
	Member     string      `yaml:"member,omitempty" json:"member,omitempty"`
	FailMode   string      `yaml:"fail_mode,omitempty" json:"fail_mode,omitempty"`
	DatapathID string      `yaml:"datapath_id,omitempty" json:"datapath_id,omitempty"`
	Flows      []OvsFlow   `yaml:"flows,omitempty" json:"flows,omitempty"`
	L3Ports    []OvsL3Port `yaml:"l3_ports,omitempty" json:"l3_ports,omitempty"`
	Mirrors    []OvsMirror `yaml:"mirrors,omitempty" json:"mirrors,omitempty"`
	QoS        []OvsQoS    `yaml:"qos,omitempty" json:"qos,omitempty"`
	NetFlow    *OvsNetFlow `yaml:"netflow,omitempty" json:"netflow,omitempty"`
	SFlow      *OvsSFlow   `yaml:"sflow,omitempty" json:"sflow,omitempty"`
}

// OvsFlow is one declared OpenFlow rule. ID is the reconciliation identity:
// the compiled cookie is derived from it, so changing actions updates the
// existing flow instead of recreating it (OVS-SPEC §4).
type OvsFlow struct {
	ID       string      `yaml:"id" json:"id"`
	Priority int         `yaml:"priority" json:"priority"`
	Table    *int        `yaml:"table,omitempty" json:"table,omitempty"`
	Match    *OvsMatch   `yaml:"match,omitempty" json:"match,omitempty"`
	Actions  []OvsAction `yaml:"actions" json:"actions"`
}

// EffectiveTable returns the flow table (default 0).
func (f OvsFlow) EffectiveTable() int {
	if f.Table == nil {
		return 0
	}
	return *f.Table
}

// OvsL3Port is an OVS internal port that becomes a routed host interface.
type OvsL3Port struct {
	Name   string       `yaml:"name" json:"name"`
	IPv4   string       `yaml:"ipv4,omitempty" json:"ipv4,omitempty"`
	IPv6   string       `yaml:"ipv6,omitempty" json:"ipv6,omitempty"`
	Routes []OvsL3Route `yaml:"routes,omitempty" json:"routes,omitempty"`
}

// OvsL3Route is a host route installed for an L3 internal port.
type OvsL3Route struct {
	To  string `yaml:"to" json:"to"`
	Via string `yaml:"via" json:"via"`
}

// OvsMirror is a SPAN mirror (OVSDB Mirror table).
type OvsMirror struct {
	Name          string `yaml:"name" json:"name"`
	SelectAll     bool   `yaml:"select_all,omitempty" json:"select_all,omitempty"`
	SelectSrcPort string `yaml:"select_src_port,omitempty" json:"select_src_port,omitempty"`
	SelectDstPort string `yaml:"select_dst_port,omitempty" json:"select_dst_port,omitempty"`
	OutputPort    string `yaml:"output_port" json:"output_port"`
}

// OvsQoS is per-port ingress policing (OVSDB Interface ingress_policing_*).
type OvsQoS struct {
	Port                 string `yaml:"port" json:"port"`
	IngressPolicingRate  int    `yaml:"ingress_policing_rate" json:"ingress_policing_rate"`
	IngressPolicingBurst *int   `yaml:"ingress_policing_burst,omitempty" json:"ingress_policing_burst,omitempty"`
}

// OvsNetFlow is one NetFlow exporter configuration per bridge.
type OvsNetFlow struct {
	Targets       []string `yaml:"targets" json:"targets"`
	ActiveTimeout *int     `yaml:"active_timeout,omitempty" json:"active_timeout,omitempty"`
}

// OvsSFlow is one sFlow exporter configuration per bridge.
type OvsSFlow struct {
	Targets  []string `yaml:"targets" json:"targets"`
	Sampling *int     `yaml:"sampling,omitempty" json:"sampling,omitempty"`
	Polling  *int     `yaml:"polling,omitempty" json:"polling,omitempty"`
}

// OvsAction is one ordered OpenFlow action. Exactly one of Symbol or RawText
// is set. Symbol is the modelled form ("drop", "normal", "output:3",
// "ct.table=0"); RawText is the escape hatch for anything not modelled.
type OvsAction struct {
	Symbol  string `yaml:"-" json:"symbol,omitempty"`
	RawText string `yaml:"-" json:"raw,omitempty"`
}

// UnmarshalYAML accepts either a symbolic string or `{raw: "<openflow>"}`.
func (a *OvsAction) UnmarshalYAML(value *yaml.Node) error {
	switch value.Kind {
	case yaml.ScalarNode:
		a.Symbol = strings.TrimSpace(value.Value)
		a.RawText = ""
		return nil
	case yaml.MappingNode:
		var raw struct {
			Raw string `yaml:"raw"`
		}
		if err := value.Decode(&raw); err != nil {
			return fmt.Errorf("action must be a string or {raw: <openflow>}: %w", err)
		}
		if strings.TrimSpace(raw.Raw) == "" {
			return fmt.Errorf("action raw form requires a non-empty raw: value")
		}
		a.RawText = strings.TrimSpace(raw.Raw)
		a.Symbol = ""
		return nil
	default:
		return fmt.Errorf("action must be a string or {raw: <openflow>}")
	}
}

// MarshalYAML round-trips the authoring form.
func (a OvsAction) MarshalYAML() (any, error) {
	if a.RawText != "" {
		return map[string]string{"raw": a.RawText}, nil
	}
	return a.Symbol, nil
}

// OpenFlow returns the action fragment used on the ovs-ofctl command line.
func (a OvsAction) OpenFlow() string {
	if a.RawText != "" {
		return a.RawText
	}
	if rest, ok := strings.CutPrefix(a.Symbol, "ct."); ok {
		return "ct(" + rest + ")"
	}
	return a.Symbol
}

// String renders the action for plan output.
func (a OvsAction) String() string {
	if a.RawText != "" {
		return "raw:" + a.RawText
	}
	return a.Symbol
}

// OvsMatch is the modelled OpenFlow match allow-list. Scalars that accept both
// numeric and keyword spellings are normalised by NormalizeOvs: ip_proto
// becomes a keyword where one exists (6 -> "tcp"), dl_type likewise
// (2048 -> "ip"), and port names stay symbolic.
type OvsMatch struct {
	InPort   string `yaml:"in_port,omitempty" json:"in_port,omitempty"`
	DlSrc    string `yaml:"dl_src,omitempty" json:"dl_src,omitempty"`
	DlDst    string `yaml:"dl_dst,omitempty" json:"dl_dst,omitempty"`
	DlType   string `yaml:"dl_type,omitempty" json:"dl_type,omitempty"`
	VlanVid  *int   `yaml:"vlan_vid,omitempty" json:"vlan_vid,omitempty"`
	IPProto  string `yaml:"ip_proto,omitempty" json:"ip_proto,omitempty"`
	NwSrc    string `yaml:"nw_src,omitempty" json:"nw_src,omitempty"`
	NwDst    string `yaml:"nw_dst,omitempty" json:"nw_dst,omitempty"`
	TCPSrc   *int   `yaml:"tcp_src,omitempty" json:"tcp_src,omitempty"`
	TCPDst   *int   `yaml:"tcp_dst,omitempty" json:"tcp_dst,omitempty"`
	UDPSrc   *int   `yaml:"udp_src,omitempty" json:"udp_src,omitempty"`
	UDPDst   *int   `yaml:"udp_dst,omitempty" json:"udp_dst,omitempty"`
	ICMPType *int   `yaml:"icmp_type,omitempty" json:"icmp_type,omitempty"`
	ICMPCode *int   `yaml:"icmp_code,omitempty" json:"icmp_code,omitempty"`
	CTState  string `yaml:"ct_state,omitempty" json:"ct_state,omitempty"`
	IP       bool   `yaml:"ip,omitempty" json:"ip,omitempty"`
	TCP      bool   `yaml:"tcp,omitempty" json:"tcp,omitempty"`
	UDP      bool   `yaml:"udp,omitempty" json:"udp,omitempty"`
	ICMP     bool   `yaml:"icmp,omitempty" json:"icmp,omitempty"`
	IPv6     bool   `yaml:"ipv6,omitempty" json:"ipv6,omitempty"`
	ARP      bool   `yaml:"arp,omitempty" json:"arp,omitempty"`
}

// ovsMatchKeys is the accepted authoring key set. Unknown keys are rejected
// loudly rather than silently ignored (the schema is closed for the same
// reason).
var ovsMatchKeys = map[string]bool{
	"in_port": true, "dl_src": true, "dl_dst": true, "dl_type": true,
	"vlan_vid": true, "ip_proto": true, "nw_src": true, "nw_dst": true,
	"tcp_src": true, "tcp_dst": true, "udp_src": true, "udp_dst": true,
	"icmp_type": true, "icmp_code": true, "ct_state": true,
	"ip": true, "tcp": true, "udp": true, "icmp": true, "ipv6": true, "arp": true,
}

// UnmarshalYAML decodes and validates the match mapping with precise errors.
func (m *OvsMatch) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		// `match: {}` and bare wildcard forms arrive as an empty scalar in
		// some YAML writers; treat null/empty as the wildcard match.
		if value.Tag == "!!null" || strings.TrimSpace(value.Value) == "" {
			*m = OvsMatch{}
			return nil
		}
		return fmt.Errorf("match must be a mapping of OpenFlow fields, got %q", value.Value)
	}
	if value.Kind != yaml.MappingNode {
		return fmt.Errorf("match must be a mapping of OpenFlow fields")
	}
	out := OvsMatch{}
	for i := 0; i+1 < len(value.Content); i += 2 {
		key := value.Content[i].Value
		val := value.Content[i+1]
		if !ovsMatchKeys[key] {
			return fmt.Errorf("match: unknown field %q (modelled fields: in_port, dl_src, dl_dst, dl_type, vlan_vid, ip_proto, nw_src, nw_dst, tcp_src, tcp_dst, udp_src, udp_dst, icmp_type, icmp_code, ct_state, ip, tcp, udp, icmp, ipv6, arp)", key)
		}
		if err := out.setMatchField(key, val); err != nil {
			return err
		}
	}
	*m = out
	return nil
}

func (m *OvsMatch) setMatchField(key string, val *yaml.Node) error {
	switch key {
	case "in_port":
		if val.Tag == "!!int" {
			n, err := strconv.Atoi(val.Value)
			if err != nil {
				return fmt.Errorf("match in_port: invalid value %q", val.Value)
			}
			m.InPort = strconv.Itoa(n)
			return nil
		}
		m.InPort = val.Value
	case "dl_src":
		m.DlSrc = val.Value
	case "dl_dst":
		m.DlDst = val.Value
	case "dl_type":
		m.DlType = val.Value
	case "vlan_vid":
		n, err := strconv.Atoi(val.Value)
		if err != nil {
			return fmt.Errorf("match vlan_vid: invalid integer %q", val.Value)
		}
		m.VlanVid = &n
	case "ip_proto":
		m.IPProto = val.Value
	case "nw_src":
		m.NwSrc = val.Value
	case "nw_dst":
		m.NwDst = val.Value
	case "tcp_src", "tcp_dst", "udp_src", "udp_dst", "icmp_type", "icmp_code":
		n, err := strconv.Atoi(val.Value)
		if err != nil {
			return fmt.Errorf("match %s: invalid integer %q", key, val.Value)
		}
		m.setPortish(key, n)
	case "ct_state":
		m.CTState = val.Value
	case "ip", "tcp", "udp", "icmp", "ipv6", "arp":
		b, err := strconv.ParseBool(val.Value)
		if err != nil {
			return fmt.Errorf("match %s: invalid boolean %q", key, val.Value)
		}
		switch key {
		case "ip":
			m.IP = b
		case "tcp":
			m.TCP = b
		case "udp":
			m.UDP = b
		case "icmp":
			m.ICMP = b
		case "ipv6":
			m.IPv6 = b
		case "arp":
			m.ARP = b
		}
	}
	return nil
}

func (m *OvsMatch) setPortish(key string, n int) {
	switch key {
	case "tcp_src":
		m.TCPSrc = &n
	case "tcp_dst":
		m.TCPDst = &n
	case "udp_src":
		m.UDPSrc = &n
	case "udp_dst":
		m.UDPDst = &n
	case "icmp_type":
		m.ICMPType = &n
	case "icmp_code":
		m.ICMPCode = &n
	}
}

// ipProtoKeywords maps numeric IP protocols to OpenFlow keyword spellings.
var ipProtoKeywords = map[string]string{
	"1": "icmp", "6": "tcp", "17": "udp", "58": "icmp6", "47": "gre", "50": "esp", "51": "ah",
}

// dlTypeKeywords maps numeric EtherTypes to OpenFlow keyword spellings.
var dlTypeKeywords = map[string]string{
	"2048": "ip", "0x800": "ip", "34525": "ipv6", "0x86dd": "ipv6", "2054": "arp", "0x806": "arp",
	"33024": "vlan", "0x8100": "vlan",
}

// NormalizeOvs validates and canonicalises the ovs: block in place. Defaults
// are materialised here (cookie prefix), names and cross-references are
// checked, and match scalars are canonicalised so plan/apply compare stable
// forms.
// NormalizeOvs validates and canonicalises the ovs: block in place. fallbackHosts
// is the fleet-scoped top-level hosts: registry: a bridge member may be
// declared there instead of under ovs.hosts (the merged transport view is what
// the runner uses), and a key declared with two different targets is an error.
func NormalizeOvs(ovs *OvsConfig, fallbackHosts ...map[string]string) error {
	if ovs == nil {
		return nil
	}
	var extraHosts map[string]string
	if len(fallbackHosts) > 0 {
		extraHosts = fallbackHosts[0]
	}
	if ovs.CookiePrefix == "" {
		ovs.CookiePrefix = DefaultOvsCookiePrefix
	}
	if !ovsCookieRe.MatchString(ovs.CookiePrefix) {
		return fmt.Errorf("ovs.cookie_prefix: %q is not a hex cookie prefix (e.g. 0x6c78)", ovs.CookiePrefix)
	}
	prefix, err := strconv.ParseUint(strings.TrimPrefix(ovs.CookiePrefix, "0x"), 16, 32)
	if err != nil || prefix == 0 || prefix > 0xffff {
		return fmt.Errorf("ovs.cookie_prefix: %q must be a non-zero 16-bit value (0x0001–0xffff)", ovs.CookiePrefix)
	}

	for name, target := range ovs.Hosts {
		if !ovsHostKeyRe.MatchString(name) {
			return fmt.Errorf("ovs.hosts: invalid host name %q (allowed: [a-zA-Z][a-zA-Z0-9_-]{0,30})", name)
		}
		if target != "local" && !strings.HasPrefix(target, "ssh://") {
			return fmt.Errorf("ovs.hosts[%q]: target %q must be exactly 'local' or 'ssh://[user@]host[:port]'", name, target)
		}
		if strings.HasPrefix(target, "ssh://") && len(strings.TrimPrefix(target, "ssh://")) == 0 {
			return fmt.Errorf("ovs.hosts[%q]: ssh target %q has no host", name, target)
		}
	}

	seenBridges := make(map[string]string)
	for bi := range ovs.Bridges {
		b := &ovs.Bridges[bi]
		if err := normalizeOvsBridge(b, ovs.Hosts, extraHosts); err != nil {
			return err
		}
		if prev, ok := seenBridges[b.Name]; ok {
			return fmt.Errorf("ovs: bridge %q declared twice (members %q and %q)", b.Name, prev, b.Member)
		}
		seenBridges[b.Name] = b.Member
	}
	return nil
}

func normalizeOvsBridge(b *OvsBridge, hosts, fallbackHosts map[string]string) error {
	if !ovsBridgeNameRe.MatchString(b.Name) {
		return fmt.Errorf("ovs: invalid bridge name %q (1–15 chars: letters, digits, '_' or '-', starting with a letter)", b.Name)
	}
	if b.Member != "" {
		_, inOvs := hosts[b.Member]
		_, inFleet := fallbackHosts[b.Member]
		if !inOvs && !inFleet {
			return fmt.Errorf("ovs bridge %q: member %q is not declared under ovs.hosts or hosts: (declare it, or omit member for the local host)", b.Name, b.Member)
		}
	}
	switch b.FailMode {
	case "", "standalone", "secure":
	default:
		return fmt.Errorf("ovs bridge %q: fail_mode %q must be 'standalone' or 'secure'", b.Name, b.FailMode)
	}
	if b.DatapathID != "" && !regexp.MustCompile(`^[0-9a-fA-F]{1,16}$`).MatchString(b.DatapathID) {
		return fmt.Errorf("ovs bridge %q: datapath_id %q must be 1–16 hex digits", b.Name, b.DatapathID)
	}

	// Port names known to the bridge (for reference checks): declared L3
	// internal ports, mirror ports and QoS ports. Physical/foreign ports are
	// resolved at apply time by the engine.
	knownPorts := make(map[string]bool)
	for _, p := range b.L3Ports {
		knownPorts[p.Name] = true
	}
	for _, m := range b.Mirrors {
		knownPorts[m.OutputPort] = true
		if m.SelectSrcPort != "" {
			knownPorts[m.SelectSrcPort] = true
		}
		if m.SelectDstPort != "" {
			knownPorts[m.SelectDstPort] = true
		}
	}

	seenFlows := make(map[string]bool)
	for fi := range b.Flows {
		f := &b.Flows[fi]
		if !ovsFlowIDRe.MatchString(f.ID) {
			return fmt.Errorf("ovs bridge %q: flow id %q must match %s", b.Name, f.ID, ovsFlowIDRe.String())
		}
		if seenFlows[f.ID] {
			return fmt.Errorf("ovs bridge %q: duplicate flow id %q", b.Name, f.ID)
		}
		seenFlows[f.ID] = true
		if f.Priority < 0 || f.Priority > 65535 {
			return fmt.Errorf("ovs bridge %q flow %q: priority %d out of range 0–65535", b.Name, f.ID, f.Priority)
		}
		if f.Table != nil && (*f.Table < 0 || *f.Table > 254) {
			return fmt.Errorf("ovs bridge %q flow %q: table %d out of range 0–254", b.Name, f.ID, *f.Table)
		}
		if len(f.Actions) == 0 {
			return fmt.Errorf("ovs bridge %q flow %q: at least one action is required", b.Name, f.ID)
		}
		for ai := range f.Actions {
			a := &f.Actions[ai]
			if a.RawText != "" {
				continue // escape hatch; plan warns
			}
			if !ovsActionRe.MatchString(a.Symbol) {
				return fmt.Errorf("ovs bridge %q flow %q: action %q is not a valid action (use a symbolic action like drop/normal/output:<port>, or {raw: \"...\"})", b.Name, f.ID, a.Symbol)
			}
		}
		if f.Match == nil {
			continue
		}
		if err := normalizeOvsMatch(b.Name, f.ID, f.Match, knownPorts); err != nil {
			return err
		}
	}

	seenPorts := make(map[string]bool)
	for pi := range b.L3Ports {
		p := &b.L3Ports[pi]
		if !ovsPortNameRe.MatchString(p.Name) {
			return fmt.Errorf("ovs bridge %q: invalid l3 port name %q", b.Name, p.Name)
		}
		if seenPorts[p.Name] {
			return fmt.Errorf("ovs bridge %q: duplicate l3 port name %q", b.Name, p.Name)
		}
		seenPorts[p.Name] = true
		if p.IPv4 == "" && p.IPv6 == "" {
			return fmt.Errorf("ovs bridge %q l3 port %q: at least one of ipv4/ipv6 is required", b.Name, p.Name)
		}
		if p.IPv4 != "" {
			if _, _, err := net.ParseCIDR(p.IPv4); err != nil {
				return fmt.Errorf("ovs bridge %q l3 port %q: invalid ipv4 %q: %w", b.Name, p.Name, p.IPv4, err)
			}
		}
		if p.IPv6 != "" {
			if _, _, err := net.ParseCIDR(p.IPv6); err != nil {
				return fmt.Errorf("ovs bridge %q l3 port %q: invalid ipv6 %q: %w", b.Name, p.Name, p.IPv6, err)
			}
		}
		for _, r := range p.Routes {
			if _, _, err := net.ParseCIDR(r.To); err != nil {
				return fmt.Errorf("ovs bridge %q l3 port %q: invalid route destination %q: %w", b.Name, p.Name, r.To, err)
			}
			if net.ParseIP(r.Via) == nil {
				return fmt.Errorf("ovs bridge %q l3 port %q: invalid route gateway %q", b.Name, p.Name, r.Via)
			}
		}
	}

	seenMirrors := make(map[string]bool)
	for mi := range b.Mirrors {
		m := &b.Mirrors[mi]
		if !ovsMirrorNameRe.MatchString(m.Name) {
			return fmt.Errorf("ovs bridge %q: invalid mirror name %q", b.Name, m.Name)
		}
		if seenMirrors[m.Name] {
			return fmt.Errorf("ovs bridge %q: duplicate mirror name %q", b.Name, m.Name)
		}
		seenMirrors[m.Name] = true
		if m.OutputPort == "" {
			return fmt.Errorf("ovs bridge %q mirror %q: output_port is required", b.Name, m.Name)
		}
		selectors := 0
		if m.SelectAll {
			selectors++
		}
		if m.SelectSrcPort != "" {
			selectors++
		}
		if m.SelectDstPort != "" {
			selectors++
		}
		if selectors > 1 {
			return fmt.Errorf("ovs bridge %q mirror %q: select_all, select_src_port and select_dst_port are mutually exclusive", b.Name, m.Name)
		}
	}

	seenQoS := make(map[string]bool)
	for qi := range b.QoS {
		q := &b.QoS[qi]
		if !ovsPortNameRe.MatchString(q.Port) {
			return fmt.Errorf("ovs bridge %q: invalid qos port name %q", b.Name, q.Port)
		}
		if seenQoS[q.Port] {
			return fmt.Errorf("ovs bridge %q: duplicate qos entry for port %q", b.Name, q.Port)
		}
		seenQoS[q.Port] = true
		if q.IngressPolicingRate <= 0 {
			return fmt.Errorf("ovs bridge %q qos port %q: ingress_policing_rate must be > 0 (kbps)", b.Name, q.Port)
		}
		if q.IngressPolicingBurst != nil && *q.IngressPolicingBurst < 0 {
			return fmt.Errorf("ovs bridge %q qos port %q: ingress_policing_burst must be >= 0 (kbits)", b.Name, q.Port)
		}
	}

	for _, list := range [][]string{netflowTargets(b.NetFlow), sflowTargets(b.SFlow)} {
		for _, target := range list {
			if err := validateCollectorTarget(target); err != nil {
				return fmt.Errorf("ovs bridge %q: %w", b.Name, err)
			}
		}
	}
	if b.NetFlow != nil && len(b.NetFlow.Targets) == 0 {
		return fmt.Errorf("ovs bridge %q: netflow.targets must not be empty", b.Name)
	}
	if b.SFlow != nil && len(b.SFlow.Targets) == 0 {
		return fmt.Errorf("ovs bridge %q: sflow.targets must not be empty", b.Name)
	}
	return nil
}

func netflowTargets(n *OvsNetFlow) []string {
	if n == nil {
		return nil
	}
	return n.Targets
}

func sflowTargets(s *OvsSFlow) []string {
	if s == nil {
		return nil
	}
	return s.Targets
}

func validateCollectorTarget(target string) error {
	host, port, err := net.SplitHostPort(target)
	if err != nil {
		return fmt.Errorf("collector target %q must be <ip>:<port>", target)
	}
	if net.ParseIP(host) == nil {
		return fmt.Errorf("collector target %q: %q is not an IP address", target, host)
	}
	p, err := strconv.Atoi(port)
	if err != nil || p < 1 || p > 65535 {
		return fmt.Errorf("collector target %q: invalid port %q", target, port)
	}
	return nil
}

// normalizeOvsMatch validates match field values and canonicalises the scalar
// spellings.
func normalizeOvsMatch(bridge, flow string, m *OvsMatch, knownPorts map[string]bool) error {
	prefix := fmt.Sprintf("ovs bridge %q flow %q: match", bridge, flow)
	if m.InPort != "" {
		if _, err := strconv.Atoi(m.InPort); err != nil && !knownPorts[m.InPort] {
			if !ovsPortNameRe.MatchString(m.InPort) {
				return fmt.Errorf("%s: invalid in_port %q (port name or OF port number)", prefix, m.InPort)
			}
		}
	}
	for label, mac := range map[string]string{"dl_src": m.DlSrc, "dl_dst": m.DlDst} {
		if mac != "" && !ovsMACRe.MatchString(mac) {
			return fmt.Errorf("%s: %s %q is not a MAC address", prefix, label, mac)
		}
	}
	if m.DlType != "" {
		norm, err := normalizeDlType(m.DlType)
		if err != nil {
			return fmt.Errorf("%s: %w", prefix, err)
		}
		m.DlType = norm
	}
	if m.IPProto != "" {
		norm, err := normalizeIPProto(m.IPProto)
		if err != nil {
			return fmt.Errorf("%s: %w", prefix, err)
		}
		m.IPProto = norm
	}
	if m.VlanVid != nil && (*m.VlanVid < 0 || *m.VlanVid > 4095) {
		return fmt.Errorf("%s: vlan_vid %d out of range 0–4095", prefix, *m.VlanVid)
	}
	for label, addr := range map[string]string{"nw_src": m.NwSrc, "nw_dst": m.NwDst} {
		if addr == "" {
			continue
		}
		if net.ParseIP(addr) == nil {
			if _, _, err := net.ParseCIDR(addr); err != nil {
				return fmt.Errorf("%s: %s %q is not an IP address or CIDR", prefix, label, addr)
			}
		}
	}
	for label, p := range map[string]*int{"tcp_src": m.TCPSrc, "tcp_dst": m.TCPDst, "udp_src": m.UDPSrc, "udp_dst": m.UDPDst} {
		if p != nil && (*p < 1 || *p > 65535) {
			return fmt.Errorf("%s: %s %d out of range 1–65535", prefix, label, *p)
		}
	}
	if m.ICMPType != nil && (*m.ICMPType < 0 || *m.ICMPType > 255) {
		return fmt.Errorf("%s: icmp_type %d out of range 0–255", prefix, *m.ICMPType)
	}
	if m.ICMPCode != nil && (*m.ICMPCode < 0 || *m.ICMPCode > 255) {
		return fmt.Errorf("%s: icmp_code %d out of range 0–255", prefix, *m.ICMPCode)
	}
	if m.CTState != "" && !ovsCtStateRe.MatchString(m.CTState) {
		return fmt.Errorf("%s: ct_state %q must be a sequence of +flag/-flag tokens (e.g. \"+est+trk\")", prefix, m.CTState)
	}
	// Boolean shorthands are mutually exclusive with contradictory explicit
	// fields: catch the obvious mistakes early.
	if m.IP && m.IPv6 {
		return fmt.Errorf("%s: ip and ipv6 are mutually exclusive", prefix)
	}
	if m.TCP && m.UDP {
		return fmt.Errorf("%s: tcp and udp are mutually exclusive", prefix)
	}
	return nil
}

func normalizeDlType(raw string) (string, error) {
	if kw, ok := dlTypeKeywords[strings.ToLower(raw)]; ok {
		return kw, nil
	}
	n, err := strconv.ParseUint(strings.TrimPrefix(strings.ToLower(raw), "0x"), 16, 32)
	if err != nil {
		if _, decErr := strconv.ParseUint(raw, 10, 32); decErr != nil {
			return "", fmt.Errorf("dl_type %q: expected an EtherType number or keyword (ip, ipv6, arp, vlan)", raw)
		}
	}
	return fmt.Sprintf("0x%04x", n), nil
}

func normalizeIPProto(raw string) (string, error) {
	lower := strings.ToLower(raw)
	if kw, ok := ipProtoKeywords[lower]; ok {
		return kw, nil
	}
	switch lower {
	case "icmp", "tcp", "udp", "icmp6", "gre", "esp", "ah", "sctp":
		return lower, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 || n > 255 {
		return "", fmt.Errorf("ip_proto %q: expected an IP protocol number 0–255 or keyword (icmp, tcp, udp, icmp6)", raw)
	}
	return strconv.Itoa(n), nil
}

// CopyOvs deep-copies an OvsConfig so merged/inherited configs never share
// mutable state.
func CopyOvs(ovs *OvsConfig) *OvsConfig {
	if ovs == nil {
		return nil
	}
	cp := &OvsConfig{
		CookiePrefix: ovs.CookiePrefix,
		Hosts:        make(map[string]string, len(ovs.Hosts)),
		Bridges:      make([]OvsBridge, len(ovs.Bridges)),
	}
	for k, v := range ovs.Hosts {
		cp.Hosts[k] = v
	}
	for i, b := range ovs.Bridges {
		nb := b
		nb.Flows = slices.Clone(b.Flows)
		for fi := range nb.Flows {
			nb.Flows[fi].Actions = slices.Clone(b.Flows[fi].Actions)
			if b.Flows[fi].Table != nil {
				t := *b.Flows[fi].Table
				nb.Flows[fi].Table = &t
			}
		}
		nb.L3Ports = slices.Clone(b.L3Ports)
		for pi := range nb.L3Ports {
			nb.L3Ports[pi].Routes = slices.Clone(b.L3Ports[pi].Routes)
		}
		nb.Mirrors = slices.Clone(b.Mirrors)
		nb.QoS = slices.Clone(b.QoS)
		if b.NetFlow != nil {
			nf := *b.NetFlow
			nf.Targets = slices.Clone(b.NetFlow.Targets)
			nb.NetFlow = &nf
		}
		if b.SFlow != nil {
			sf := *b.SFlow
			sf.Targets = slices.Clone(b.SFlow.Targets)
			nb.SFlow = &sf
		}
		cp.Bridges[i] = nb
	}
	return cp
}

// CollectOvs unions the fleet-scoped ovs: blocks across all loaded manifests,
// validates the ownership invariant against vswitches[], and returns
// conflict-attributed errors. Identical declarations dedupe silently.
func CollectOvs(configs []*Config) (*OvsConfig, error) {
	var out *OvsConfig
	hostAttrib := map[string]string{}
	bridgeAttrib := map[string]string{}
	bridgeSpec := map[string]OvsBridge{}
	// Incus-managed OVS bridges: ownership invariant (never both).
	incusManaged := map[string]string{}
	for _, conf := range configs {
		if conf == nil {
			continue
		}
		for _, vs := range conf.VSwitches {
			if vs.EffectiveDriverForConflict() == "openvswitch" {
				incusManaged[vs.Name] = conf.ConfigFile
			}
		}
		if conf.Ovs == nil {
			continue
		}
		file := conf.ConfigFile
		if file == "" {
			file = conf.ConfigBaseDir
		}
		if out == nil {
			out = &OvsConfig{CookiePrefix: conf.Ovs.CookiePrefix, Hosts: map[string]string{}}
		}
		if conf.Ovs.CookiePrefix != "" {
			// First non-empty declaration wins; conflicts are an error because
			// two cookie namespaces on one datapath would be unsafe.
			if out.CookiePrefix != "" && out.CookiePrefix != conf.Ovs.CookiePrefix {
				return nil, fmt.Errorf("ovs.cookie_prefix %q declared in %q conflicts with %q", conf.Ovs.CookiePrefix, file, out.CookiePrefix)
			}
			out.CookiePrefix = conf.Ovs.CookiePrefix
		}
		for name, target := range conf.Ovs.Hosts {
			if prev, ok := out.Hosts[name]; ok {
				if prev != target {
					return nil, fmt.Errorf("ovs.hosts[%q] declared with conflicting targets (%s in %s vs %s in %s)", name, prev, hostAttrib[name], target, file)
				}
				continue
			}
			out.Hosts[name] = target
			hostAttrib[name] = file
		}
		for _, b := range conf.Ovs.Bridges {
			if prevFile, ok := incusManaged[b.Name]; ok {
				return nil, fmt.Errorf(`ovs bridge %q is declared by both ovs.bridges[] (lxm-managed, %s) and vswitches[] with driver: openvswitch (Incus-managed, %s); a bridge must have exactly one owner`, b.Name, file, prevFile)
			}
			if prev, ok := bridgeSpec[b.Name]; ok {
				if !ovsBridgeEqual(prev, b) {
					return nil, fmt.Errorf("ovs bridge %q declared with conflicting specs in %q and %q", b.Name, bridgeAttrib[b.Name], file)
				}
				continue
			}
			bridgeSpec[b.Name] = b
			bridgeAttrib[b.Name] = file
			out.Bridges = append(out.Bridges, b)
		}
	}
	if out != nil {
		// Merge the fleet-scoped hosts: registry into the OVS transport view so
		// a bridge may be addressed through the general transport map; an OVS
		// bridge resolution must never fail on a transport the fleet declared
		// elsewhere. Conflicting targets for the same key are CONFIG_ERROR.
		merged, err := EffectiveHostTransports(configs)
		if err != nil {
			return nil, err
		}
		if merged != nil {
			out.Hosts = merged
		}
	}
	return out, nil
}

// EffectiveDriverForConflict returns the vswitch driver used for the OVS
// ownership check (nil-safe, defaulting to native).
func (v *VSwitchConfig) EffectiveDriverForConflict() string {
	if v == nil || v.Driver == "" {
		return "native"
	}
	return v.Driver
}

func ovsBridgeEqual(a, b OvsBridge) bool {
	// Deterministic structural comparison via marshalling is overkill; compare
	// the fields that participate in reconciliation.
	if a.Name != b.Name || a.Member != b.Member || a.FailMode != b.FailMode || a.DatapathID != b.DatapathID {
		return false
	}
	if len(a.Flows) != len(b.Flows) || len(a.L3Ports) != len(b.L3Ports) || len(a.Mirrors) != len(b.Mirrors) || len(a.QoS) != len(b.QoS) {
		return false
	}
	for i := range a.Flows {
		fa, fb := a.Flows[i], b.Flows[i]
		if fa.ID != fb.ID || fa.Priority != fb.Priority || fa.EffectiveTable() != fb.EffectiveTable() || len(fa.Actions) != len(fb.Actions) {
			return false
		}
		for j := range fa.Actions {
			if fa.Actions[j] != fb.Actions[j] {
				return false
			}
		}
		if !ovsMatchEqual(fa.Match, fb.Match) {
			return false
		}
	}
	for i := range a.L3Ports {
		if !ovsL3PortEqual(a.L3Ports[i], b.L3Ports[i]) {
			return false
		}
	}
	for i := range a.Mirrors {
		if a.Mirrors[i] != b.Mirrors[i] {
			return false
		}
	}
	for i := range a.QoS {
		qa, qb := a.QoS[i], b.QoS[i]
		if qa.Port != qb.Port || qa.IngressPolicingRate != qb.IngressPolicingRate {
			return false
		}
		if (qa.IngressPolicingBurst == nil) != (qb.IngressPolicingBurst == nil) {
			return false
		}
		if qa.IngressPolicingBurst != nil && *qa.IngressPolicingBurst != *qb.IngressPolicingBurst {
			return false
		}
	}
	if (a.NetFlow == nil) != (b.NetFlow == nil) || (a.SFlow == nil) != (b.SFlow == nil) {
		return false
	}
	if a.NetFlow != nil {
		if !slices.Equal(a.NetFlow.Targets, b.NetFlow.Targets) || !intPtrEqual(a.NetFlow.ActiveTimeout, b.NetFlow.ActiveTimeout) {
			return false
		}
	}
	if a.SFlow != nil {
		if !slices.Equal(a.SFlow.Targets, b.SFlow.Targets) || !intPtrEqual(a.SFlow.Sampling, b.SFlow.Sampling) || !intPtrEqual(a.SFlow.Polling, b.SFlow.Polling) {
			return false
		}
	}
	return true
}

func intPtrEqual(a, b *int) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	return a == nil || *a == *b
}

func ovsMatchEqual(a, b *OvsMatch) bool {
	if a == nil || b == nil {
		return a == b
	}
	ya, _ := yaml.Marshal(a)
	yb, _ := yaml.Marshal(b)
	return string(ya) == string(yb)
}

func ovsL3PortEqual(a, b OvsL3Port) bool {
	if a.Name != b.Name || a.IPv4 != b.IPv4 || a.IPv6 != b.IPv6 || len(a.Routes) != len(b.Routes) {
		return false
	}
	for i := range a.Routes {
		if a.Routes[i] != b.Routes[i] {
			return false
		}
	}
	return true
}
