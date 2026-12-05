package ovs

import (
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/aiyor/lxm/internal/config"
)

// ----------------------------------------------------------------------------
// Flow canonicalisation (OVS-SPEC §5)
//
// dump-flows returns volatile state (duration, n_packets, n_bytes, idle_age,
// hard_age, packets, bytes) and OVS rewrites the installed form on its way in
// (ip,nw_proto=6 becomes tcp; table=0 is not printed). Comparing whole lines
// therefore always reports drift, so both the declared and the installed form
// are reduced to a config-only canonical representation: cookie, table when
// non-zero, priority, the match tokens (normalised and order-independent), and
// the actions clause. The four prototype findings that made this necessary are
// quoted in OVS-SPEC §5.2.
// ----------------------------------------------------------------------------

// Placeholders embedded in command argv and resolved by the Executor at
// execution time (the live snapshot may predate a port created earlier in the
// same apply).
const (
	ofPortPlaceholderPrefix   = "@@ofport:"
	portUUIDPlaceholderPrefix = "@@portuuid:"
	placeholderSuffix         = "@@"
)

var lookupPlaceholderRe = regexp.MustCompile(`@@(ofport|portuuid):([^@]+)@@`)

// portMap is the live OpenFlow port-number view of one bridge, used to
// normalise in_port the way OVS prints it: dump-flows prints the OpenFlow port
// number, while the manifest may name the port.
type portMap struct {
	nameToNumber map[string]int
	numberToName map[int]string
}

func newPortMap(names []string, numbers map[string]int) portMap {
	pm := portMap{
		nameToNumber: make(map[string]int, len(numbers)),
		numberToName: make(map[int]string, len(numbers)),
	}
	for _, name := range names {
		if n, ok := numbers[name]; ok && n > 0 {
			pm.nameToNumber[name] = n
			pm.numberToName[n] = name
		}
	}
	return pm
}

// protoNumberByKeyword maps every modelled IP protocol keyword to its number.
var protoNumberByKeyword = map[string]int{
	"icmp": 1, "tcp": 6, "udp": 17, "icmp6": 58,
	"gre": 47, "esp": 50, "ah": 51, "sctp": 132,
}

// protoKeywordByNumber holds the only protocols OVS prints in shorthand form in
// dump-flows (default OpenFlow 1.0 formatting): tcp, udp and icmp. Everything
// else is rendered as nw_proto=<number> over an explicit L3 base.
var protoKeywordByNumber = map[int]string{1: "icmp", 6: "tcp", 17: "udp"}

// protoKeywordByName is the inverse set used when normalising token lists.
var protoKeywordByName = map[string]bool{"icmp": true, "tcp": true, "udp": true}

// etherTypeKeywords maps numeric EtherTypes to the keyword spelling OVS uses.
var etherTypeKeywords = map[uint64]string{
	0x0800: "ip", 0x86dd: "ipv6", 0x0806: "arp", 0x8100: "vlan",
}

// canonicalDesired renders the config-only canonical form of a declared flow.
func canonicalDesired(flow config.OvsFlow, prefix uint16, ports portMap) (string, error) {
	tokens, err := compileMatch(flow.Match)
	if err != nil {
		return "", err
	}
	actions, err := compileActions(flow.Actions)
	if err != nil {
		return "", err
	}
	cookie := CookieFor(prefix, flow.ID)
	return renderCanonical(cookie, flow.EffectiveTable(), flow.Priority, normalizeMatchTokens(tokens, ports), actions), nil
}

// canonicalInstalled reduces one dump-flows line to its config-only canonical
// form and returns the parsed cookie (used to classify ownership).
func canonicalInstalled(line string, ports portMap) (string, uint64, error) {
	body := strings.TrimSpace(line)
	if body == "" {
		return "", 0, fmt.Errorf("empty dump-flows line")
	}
	m := flowActionsRe.FindStringSubmatchIndex(body)
	if m == nil {
		return "", 0, fmt.Errorf("dump-flows line has no actions clause: %q", body)
	}
	actions := body[m[2]:m[3]]
	head := body[:m[0]]

	parts := strings.Split(head, ",")
	priorityIdx := -1
	var cookie uint64
	haveCookie := false
	table := 0
	for i, part := range parts {
		part = strings.TrimSpace(part)
		key, value, _ := strings.Cut(part, "=")
		if key == "priority" {
			priorityIdx = i
			break
		}
		switch key {
		case "cookie":
			n, err := strconv.ParseUint(strings.TrimPrefix(strings.TrimSpace(value), "0x"), 16, 64)
			if err != nil {
				return "", 0, fmt.Errorf("dump-flows line has an invalid cookie: %q", body)
			}
			cookie = n
			haveCookie = true
		case "table":
			if n, err := strconv.Atoi(strings.TrimSpace(value)); err == nil {
				table = n
			}
		}
	}
	if priorityIdx < 0 {
		return "", 0, fmt.Errorf("dump-flows line has no priority: %q", body)
	}
	if !haveCookie {
		return "", 0, fmt.Errorf("dump-flows line has no cookie: %q", body)
	}
	priorityPart := strings.TrimSpace(parts[priorityIdx])
	priority, err := strconv.Atoi(strings.TrimPrefix(priorityPart, "priority="))
	if err != nil {
		return "", 0, fmt.Errorf("dump-flows line has an invalid priority: %q", body)
	}
	matchTokens := parts[priorityIdx+1:]
	return renderCanonical(cookie, table, priority, normalizeMatchTokens(matchTokens, ports), actions), cookie, nil
}

var flowActionsRe = regexp.MustCompile(`\sactions=(.*)$`)

// renderCanonical joins the canonical components with a separator that cannot
// appear inside an OpenFlow token list, so equality is exact and debuggable.
func renderCanonical(cookie uint64, table, priority int, matchTokens []string, actions string) string {
	parts := make([]string, 0, len(matchTokens)+4)
	parts = append(parts, "cookie="+FormatCookie(cookie))
	if table != 0 {
		parts = append(parts, "table="+strconv.Itoa(table))
	}
	parts = append(parts, "priority="+strconv.Itoa(priority))
	parts = append(parts, matchTokens...)
	parts = append(parts, "actions="+normalizeActions(actions))
	return strings.Join(parts, "|")
}

// normalizeActions upper-cases the actions clause and strips spaces, matching
// the way ovs-ofctl renders actions in dump-flows (NORMAL, DROP, output:2, …).
// Comparing case- and space-insensitively keeps the declaration authorable.
func normalizeActions(actions string) string {
	return strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(actions), " ", ""))
}

// compileActions renders the ordered action list into one OpenFlow clause.
func compileActions(actions []config.OvsAction) (string, error) {
	if len(actions) == 0 {
		return "", fmt.Errorf("flow has no actions")
	}
	parts := make([]string, 0, len(actions))
	for _, action := range actions {
		fragment := strings.TrimSpace(action.OpenFlow())
		if fragment == "" {
			return "", fmt.Errorf("flow has an empty action")
		}
		parts = append(parts, fragment)
	}
	return strings.Join(parts, ","), nil
}

// compileMatch renders the modelled match allow-list to OpenFlow tokens in a
// deterministic, CLI-valid order. The same tokens feed both the installed-form
// comparison (after normalisation) and the ovs-ofctl add-flow command line.
func compileMatch(m *config.OvsMatch) ([]string, error) {
	if m == nil {
		m = &config.OvsMatch{}
	}
	tokens := make([]string, 0, 8)
	if m.InPort != "" {
		tokens = append(tokens, "in_port="+m.InPort)
	}
	if m.DlSrc != "" {
		tokens = append(tokens, "dl_src="+strings.ToLower(m.DlSrc))
	}
	if m.DlDst != "" {
		tokens = append(tokens, "dl_dst="+strings.ToLower(m.DlDst))
	}

	base := ""
	if m.DlType != "" {
		base = dlTypeToken(m.DlType)
	} else {
		switch {
		case m.ARP:
			base = "arp"
		case m.IPv6:
			base = "ipv6"
		case m.IP:
			base = "ip"
		}
	}

	protoKeyword := ""
	protoNumber := 0
	switch {
	case m.IPProto != "":
		p := strings.ToLower(m.IPProto)
		if n, ok := protoNumberByKeyword[p]; ok {
			if _, keyword := protoKeywordByNumber[n]; keyword && (base == "" || base == "ip") {
				protoKeyword = p
			} else {
				protoNumber = n
				base = baseForProtocol(n, base)
			}
		} else if n, err := strconv.Atoi(p); err == nil && n >= 0 && n <= 255 {
			protoNumber = n
			base = baseForProtocol(n, base)
		} else {
			return nil, fmt.Errorf("ip_proto %q is not modelled", m.IPProto)
		}
	case m.TCP:
		protoKeyword = "tcp"
	case m.UDP:
		protoKeyword = "udp"
	case m.ICMP:
		protoKeyword = "icmp"
	}

	hasTCPPorts := m.TCPSrc != nil || m.TCPDst != nil
	hasUDPPorts := m.UDPSrc != nil || m.UDPDst != nil
	hasICMPFields := m.ICMPType != nil || m.ICMPCode != nil
	if protoKeyword == "" && protoNumber == 0 {
		switch {
		case hasTCPPorts:
			protoKeyword = "tcp"
		case hasUDPPorts:
			protoKeyword = "udp"
		case hasICMPFields:
			protoKeyword = "icmp"
		}
	}
	if protoKeyword == "tcp" && (hasUDPPorts || hasICMPFields) {
		return nil, fmt.Errorf("match mixes tcp with udp/icmp port fields")
	}
	if protoKeyword == "udp" && (hasTCPPorts || hasICMPFields) {
		return nil, fmt.Errorf("match mixes udp with tcp/icmp port fields")
	}
	if protoKeyword == "icmp" && (hasTCPPorts || hasUDPPorts) {
		return nil, fmt.Errorf("match mixes icmp with tcp/udp port fields")
	}
	if hasTCPPorts && protoKeyword != "tcp" && protoKeyword != "" {
		return nil, fmt.Errorf("tcp port fields require protocol tcp, got %q", protoKeyword)
	}
	if hasUDPPorts && protoKeyword != "udp" && protoKeyword != "" {
		return nil, fmt.Errorf("udp port fields require protocol udp, got %q", protoKeyword)
	}
	if hasICMPFields && protoKeyword != "icmp" && protoKeyword != "" {
		return nil, fmt.Errorf("icmp fields require protocol icmp, got %q", protoKeyword)
	}
	if base == "arp" && (protoKeyword != "" || protoNumber != 0 || hasTCPPorts || hasUDPPorts || hasICMPFields) {
		return nil, fmt.Errorf("arp match cannot carry an IP protocol or port fields")
	}
	// The tcp/udp/icmp shorthand in dump-flows is IPv4 spellings; combining it
	// with an explicit non-IPv4 EtherType would silently change the match.
	if protoKeyword != "" && base != "" && base != "ip" {
		return nil, fmt.Errorf("%s shorthand cannot be combined with dl_type %q (IPv6 L4 shorthand is not modelled)", protoKeyword, base)
	}
	// OVS requires match prerequisites to be present in the same flow: an
	// nw_* field needs an L3 EtherType and vlan_vid needs an 802.1Q frame.
	if base == "" && protoKeyword == "" && protoNumber == 0 {
		base = impliedNetworkBase(m.NwSrc, m.NwDst)
	}
	if m.VlanVid != nil && base == "" {
		base = "vlan"
	}

	switch {
	case protoKeyword != "":
		tokens = append(tokens, protoKeyword)
	case protoNumber != 0:
		if base == "" {
			base = "ip"
		}
		tokens = append(tokens, base, "nw_proto="+strconv.Itoa(protoNumber))
	case base != "":
		tokens = append(tokens, base)
	}

	if m.VlanVid != nil {
		tokens = append(tokens, "vlan_vid="+strconv.Itoa(*m.VlanVid))
	}
	if m.NwSrc != "" {
		tokens = append(tokens, "nw_src="+canonicalNetwork(m.NwSrc))
	}
	if m.NwDst != "" {
		tokens = append(tokens, "nw_dst="+canonicalNetwork(m.NwDst))
	}
	// Port and ICMP fields follow the negotiated L4 protocol even when the
	// author spelled it numerically (ip_proto: 6 -> tcp shorthand).
	portProtocol := protoKeyword
	if portProtocol == "" && protoNumber != 0 {
		switch protoNumber {
		case 6:
			portProtocol = "tcp"
		case 17:
			portProtocol = "udp"
		case 1:
			portProtocol = "icmp"
		}
	}
	if portProtocol == "tcp" || portProtocol == "udp" {
		src, dst := m.TCPSrc, m.TCPDst
		if portProtocol == "udp" {
			src, dst = m.UDPSrc, m.UDPDst
		}
		if src != nil {
			tokens = append(tokens, "tp_src="+strconv.Itoa(*src))
		}
		if dst != nil {
			tokens = append(tokens, "tp_dst="+strconv.Itoa(*dst))
		}
	}
	if portProtocol == "icmp" {
		if m.ICMPType != nil {
			tokens = append(tokens, "icmp_type="+strconv.Itoa(*m.ICMPType))
		}
		if m.ICMPCode != nil {
			tokens = append(tokens, "icmp_code="+strconv.Itoa(*m.ICMPCode))
		}
	}
	if m.CTState != "" {
		tokens = append(tokens, "ct_state="+strings.ToLower(m.CTState))
	}
	return tokens, nil
}

// baseForProtocol ensures a numeric protocol has an L3 base. icmp6 implies
// IPv6; everything else defaults to IPv4 unless the match already named a base.
func baseForProtocol(proto int, base string) string {
	if base != "" {
		return base
	}
	if proto == 58 {
		return "ipv6"
	}
	return "ip"
}

// impliedNetworkBase returns the EtherType context an nw_src/nw_dst match
// needs: IPv6 when the declared address is IPv6, IPv4 otherwise.
func impliedNetworkBase(nwSrc, nwDst string) string {
	if nwSrc == "" && nwDst == "" {
		return ""
	}
	for _, field := range []string{nwSrc, nwDst} {
		if field == "" {
			continue
		}
		if addr, err := netip.ParseAddr(strings.TrimSpace(field)); err == nil {
			if addr.Is6() {
				return "ipv6"
			}
			continue
		}
		if prefix, err := netip.ParsePrefix(strings.TrimSpace(field)); err == nil && prefix.Addr().Is6() {
			return "ipv6"
		}
	}
	return "ip"
}

// dlTypeToken renders a normalised config dl_type to a match token.
func dlTypeToken(value string) string {
	v := strings.ToLower(strings.TrimSpace(value))
	switch v {
	case "ip", "ipv6", "arp", "vlan":
		return v
	}
	return "dl_type=" + v
}

// normalizeMatchTokens reduces one token list (declared or installed) to the
// canonical, order-independent token set OVS itself would print. in_port is
// expressed as a port name when the live port number is known.
func normalizeMatchTokens(tokens []string, ports portMap) []string {
	converted := make([]string, 0, len(tokens))
	for _, raw := range tokens {
		token := strings.TrimSpace(raw)
		if token == "" {
			continue
		}
		key, value, hasValue := strings.Cut(token, "=")
		if !hasValue {
			token = strings.ToLower(token)
			converted = append(converted, token)
			continue
		}
		switch strings.ToLower(key) {
		case "in_port":
			token = "in_port=" + canonicalInPort(value, ports)
		case "dl_type":
			if keyword, ok := normalizeEtherTypeValue(value); ok {
				token = keyword
			} else {
				token = "dl_type=" + strings.ToLower(value)
			}
		case "nw_proto":
			if n, err := strconv.Atoi(strings.TrimSpace(value)); err == nil {
				if keyword, ok := protoKeywordByNumber[n]; ok {
					token = keyword
				} else {
					token = "nw_proto=" + strconv.Itoa(n)
				}
			} else {
				token = "nw_proto=" + strings.ToLower(value)
			}
		case "nw_src", "nw_dst":
			token = strings.ToLower(key) + "=" + canonicalNetwork(value)
		case "tcp_src", "udp_src":
			token = "tp_src=" + strings.TrimSpace(value)
		case "tcp_dst", "udp_dst":
			token = "tp_dst=" + strings.TrimSpace(value)
		default:
			token = strings.ToLower(key) + "=" + strings.ToLower(strings.TrimSpace(value))
		}
		converted = append(converted, token)
	}

	protocolPresent := false
	for _, token := range converted {
		if protoKeywordByName[token] {
			protocolPresent = true
			break
		}
	}
	seen := make(map[string]bool, len(converted))
	out := make([]string, 0, len(converted))
	for _, token := range converted {
		// "ip" is implied by the tcp/udp/icmp shorthand OVS prints.
		if protocolPresent && token == "ip" {
			continue
		}
		if seen[token] {
			continue
		}
		seen[token] = true
		out = append(out, token)
	}
	slices.Sort(out)
	return out
}

// canonicalInPort resolves an installed port number back to its port name when
// the live interface table knows it; both directions of the comparison then
// agree regardless of which spelling the author used.
func canonicalInPort(value string, ports portMap) string {
	v := strings.TrimSpace(value)
	if n, err := strconv.Atoi(v); err == nil {
		if name, ok := ports.numberToName[n]; ok {
			return name
		}
		return strconv.Itoa(n)
	}
	return v
}

// normalizeEtherTypeValue converts a numeric or keyword EtherType to OVS's
// keyword spelling when one exists.
func normalizeEtherTypeValue(value string) (string, bool) {
	v := strings.ToLower(strings.TrimSpace(value))
	switch v {
	case "ip", "ipv6", "arp", "vlan":
		return v, true
	}
	n, err := strconv.ParseUint(strings.TrimPrefix(v, "0x"), 16, 32)
	if err != nil {
		return "", false
	}
	keyword, ok := etherTypeKeywords[n]
	return keyword, ok
}

// canonicalNetwork canonicalises an IP address or CIDR match value: addresses
// compare textually canonical, prefixes are masked (OVS stores masked values).
func canonicalNetwork(value string) string {
	v := strings.TrimSpace(value)
	if strings.Contains(v, "/") {
		if prefix, err := netip.ParsePrefix(v); err == nil {
			return prefix.Masked().String()
		}
		return strings.ToLower(v)
	}
	if addr, err := netip.ParseAddr(v); err == nil {
		return addr.String()
	}
	return strings.ToLower(v)
}

// canonicalHostCIDR canonicalises an interface address (host bits preserved,
// unlike a route prefix).
func canonicalHostCIDR(value string) (string, error) {
	prefix, err := netip.ParsePrefix(strings.TrimSpace(value))
	if err != nil {
		return "", err
	}
	return netip.PrefixFrom(prefix.Addr(), prefix.Bits()).String(), nil
}

// canonicalPrefix canonicalises a route destination, masking host bits.
func canonicalPrefix(value string) (string, error) {
	prefix, err := netip.ParsePrefix(strings.TrimSpace(value))
	if err != nil {
		return "", err
	}
	return prefix.Masked().String(), nil
}

// flowSpec renders the ovs-ofctl add-flow flow specification for a declared
// flow. in_port names become @@ofport:NAME@@ placeholders resolved at execution
// time, because the OpenFlow port number is assigned when the port is attached.
func flowSpec(flow config.OvsFlow, prefix uint16) (string, error) {
	tokens, err := compileMatch(flow.Match)
	if err != nil {
		return "", err
	}
	for i, token := range tokens {
		key, value, ok := strings.Cut(token, "=")
		if !ok || key != "in_port" {
			continue
		}
		if _, err := strconv.Atoi(value); err != nil {
			tokens[i] = "in_port=" + ofPortPlaceholder(value)
		}
	}
	actions, err := compileActions(flow.Actions)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("cookie=")
	b.WriteString(FormatCookie(CookieFor(prefix, flow.ID)))
	b.WriteString(",priority=")
	b.WriteString(strconv.Itoa(flow.Priority))
	if table := flow.EffectiveTable(); table != 0 {
		b.WriteString(",table=")
		b.WriteString(strconv.Itoa(table))
	}
	if len(tokens) > 0 {
		b.WriteString(",")
		b.WriteString(strings.Join(tokens, ","))
	}
	b.WriteString(",actions=")
	b.WriteString(actions)
	return b.String(), nil
}

func ofPortPlaceholder(name string) string {
	return ofPortPlaceholderPrefix + name + placeholderSuffix
}

func portUUIDPlaceholder(name string) string {
	return portUUIDPlaceholderPrefix + name + placeholderSuffix
}
