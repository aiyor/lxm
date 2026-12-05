package ovs

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/aiyor/lxm/internal/config"
)

// Client speaks to one or more OVS hosts through a Runner. It is the only
// component that executes commands; the reconciler is pure (OVS-SPEC §8).
type Client struct {
	runner Runner
	hosts  map[string]string
}

// NewClient returns a Client that executes locally and over ssh according to
// the ovs.hosts map (name -> "local" | "ssh://[user@]host[:port]").
func NewClient(hosts map[string]string) *Client {
	return NewClientWithRunner(NewRunner(hosts), hosts)
}

// NewClientWithRunner returns a Client using the supplied Runner. It exists so
// tests (and future OVSDB transports) can drive the provider without a shell.
func NewClientWithRunner(runner Runner, hosts map[string]string) *Client {
	if runner == nil {
		runner = NewRunner(nil)
	}
	copied := make(map[string]string, len(hosts))
	for name, target := range hosts {
		copied[name] = target
	}
	return &Client{runner: runner, hosts: copied}
}

// Target returns the declared transport for a host key, for display in status
// and error output.
func (c *Client) Target(host string) string {
	if c != nil {
		if raw, ok := c.hosts[host]; ok && raw != "" {
			return raw
		}
	}
	if host == "" || host == LocalHost {
		return LocalHost
	}
	return host
}

// run executes argv on host and wraps failures as RunnerError.
func (c *Client) run(ctx context.Context, host string, argv ...string) (string, error) {
	stdout, stderr, err := c.runner.Run(ctx, host, argv)
	if err != nil {
		return "", runnerErrorf(host, CommandLine(argv), stderr, err)
	}
	return stdout, nil
}

// FetchState observes the live raw-OVS state for every bridge the desired
// configuration names, plus the bridge inventory of every declared OVS host so
// the reconciler can warn about lxm-managed bridges no longer declared
// (OVS-SPEC §6.3).
func (c *Client) FetchState(ctx context.Context, desired *config.OvsConfig) (*LiveState, error) {
	state := &LiveState{Bridges: map[string]*LiveBridge{}}
	if desired == nil {
		return state, nil
	}

	declaredByHost := make(map[string][]config.OvsBridge)
	strictHosts := make(map[string]bool)
	hostSet := make(map[string]bool)
	addHost := func(host string, strict bool) {
		hostSet[host] = true
		if strict {
			strictHosts[host] = true
		}
	}
	for _, bridge := range desired.Bridges {
		addHost(bridge.Member, true)
		declaredByHost[bridge.Member] = append(declaredByHost[bridge.Member], bridge)
	}
	for host := range desired.Hosts {
		addHost(host, false)
	}
	if len(hostSet) == 0 {
		addHost("", false)
	}
	hosts := make([]string, 0, len(hostSet))
	for host := range hostSet {
		hosts = append(hosts, host)
	}
	slices.Sort(hosts)

	for _, host := range hosts {
		snapshot, err := c.fetchHostSnapshot(ctx, host)
		if err != nil {
			if strictHosts[host] {
				return nil, err
			}
			// A host that declares no bridge is probed only for the
			// unmanaged-by-omission warning; an unreachable host must not
			// fail the plan.
			continue
		}
		for _, live := range snapshot.liveBridges(host) {
			state.Bridges[LiveKey(host, live.Name)] = live
		}
		for _, bridge := range declaredByHost[host] {
			key := LiveKey(host, bridge.Name)
			live := state.Bridges[key]
			if live == nil {
				live = &LiveBridge{Host: host, Name: bridge.Name}
				state.Bridges[key] = live
			}
			if !live.Exists {
				continue
			}
			flows, err := c.fetchFlows(ctx, host, bridge.Name)
			if err != nil {
				return nil, err
			}
			live.Flows = flows
			if live.Addresses == nil {
				live.Addresses = map[string][]string{}
			}
			if live.Routes == nil {
				live.Routes = map[string][]LiveRoute{}
			}
			for _, port := range bridge.L3Ports {
				if !live.hasPort(port.Name) || !live.isInternal(port.Name) {
					continue
				}
				addrs, routes, err := c.fetchL3State(ctx, host, port)
				if err != nil {
					return nil, err
				}
				live.Addresses[port.Name] = addrs
				live.Routes[port.Name] = routes
			}
		}
	}
	return state, nil
}

// fetchFlows dumps the flow table of one bridge. Volatile columns are stripped
// later by canonicalInstalled, so --no-stats is a bandwidth optimisation only.
func (c *Client) fetchFlows(ctx context.Context, host, bridge string) ([]LiveFlow, error) {
	out, err := c.run(ctx, host, "ovs-ofctl", "dump-flows", bridge, "--no-stats")
	if err != nil {
		return nil, err
	}
	return parseFlows(out), nil
}

// fetchL3State reads the interface addresses and gateway routes of one internal
// port. IPv6 routes are read with ip -6 only when the declaration has an IPv6
// destination, so the command set is deterministic per declaration.
func (c *Client) fetchL3State(ctx context.Context, host string, port config.OvsL3Port) ([]string, []LiveRoute, error) {
	addrOut, err := c.run(ctx, host, "ip", "-j", "addr", "show", "dev", port.Name)
	if err != nil {
		return nil, nil, err
	}
	addrs, err := parseIPAddrs(addrOut)
	if err != nil {
		return nil, nil, &RunnerError{Host: host, Command: "ip -j addr show dev " + port.Name, Err: err}
	}

	routeOut, err := c.run(ctx, host, "ip", "-j", "route", "show", "dev", port.Name)
	if err != nil {
		return nil, nil, err
	}
	routes, err := parseIPRoutes(routeOut, false)
	if err != nil {
		return nil, nil, &RunnerError{Host: host, Command: "ip -j route show dev " + port.Name, Err: err}
	}

	needV6 := false
	for _, route := range port.Routes {
		if prefix, parseErr := netip.ParsePrefix(route.To); parseErr == nil && prefix.Addr().Is6() {
			needV6 = true
			break
		}
	}
	if needV6 {
		v6Out, err := c.run(ctx, host, "ip", "-j", "-6", "route", "show", "dev", port.Name)
		if err != nil {
			return nil, nil, err
		}
		v6Routes, err := parseIPRoutes(v6Out, true)
		if err != nil {
			return nil, nil, &RunnerError{Host: host, Command: "ip -j -6 route show dev " + port.Name, Err: err}
		}
		routes = append(routes, v6Routes...)
	}
	SortRoutes(routes)
	return addrs, routes, nil
}

// SortRoutes orders routes deterministically (destination, then gateway).
func SortRoutes(routes []LiveRoute) {
	sort.Slice(routes, func(i, j int) bool {
		if routes[i].To != routes[j].To {
			return routes[i].To < routes[j].To
		}
		return routes[i].Via < routes[j].Via
	})
}

// parseFlows keeps the parseable cookie-bearing lines of an ovs-ofctl
// dump-flows response. Header lines ("NXST_FLOW reply …") are skipped.
func parseFlows(out string) []LiveFlow {
	flows := make([]LiveFlow, 0)
	for _, raw := range strings.Split(out, "\n") {
		line := strings.TrimSpace(raw)
		idx := strings.Index(line, "cookie=")
		if idx < 0 {
			continue
		}
		rest := line[idx+len("cookie="):]
		end := len(rest)
		if pos := strings.IndexAny(rest, ", \t"); pos >= 0 {
			end = pos
		}
		cookie, err := strconv.ParseUint(strings.TrimPrefix(rest[:end], "0x"), 16, 64)
		if err != nil {
			continue
		}
		flows = append(flows, LiveFlow{Cookie: cookie, Line: line})
	}
	return flows
}

// parseIPAddrs extracts canonical interface addresses from ip -j addr output,
// skipping link-local and host-scope addresses (they are not declared).
func parseIPAddrs(out string) ([]string, error) {
	if strings.TrimSpace(out) == "" {
		return nil, nil
	}
	var ifaces []struct {
		AddrInfo []struct {
			Family    string `json:"family"`
			Local     string `json:"local"`
			PrefixLen int    `json:"prefixlen"`
			Scope     string `json:"scope"`
		} `json:"addr_info"`
	}
	if err := json.Unmarshal([]byte(out), &ifaces); err != nil {
		return nil, fmt.Errorf("parsing ip addr JSON: %w", err)
	}
	addrs := make([]string, 0)
	for _, iface := range ifaces {
		for _, info := range iface.AddrInfo {
			if info.Scope == "link" || info.Scope == "host" {
				continue
			}
			addr, err := netip.ParseAddr(info.Local)
			if err != nil {
				continue
			}
			addrs = append(addrs, netip.PrefixFrom(addr, info.PrefixLen).String())
		}
	}
	slices.Sort(addrs)
	return slices.Compact(addrs), nil
}

// parseIPRoutes extracts routes that carry a gateway from ip -j route output.
// Multipath (array gateway) entries are ignored: they are not modelled.
func parseIPRoutes(out string, ipv6 bool) ([]LiveRoute, error) {
	if strings.TrimSpace(out) == "" {
		return nil, nil
	}
	var raw []struct {
		Dst     string `json:"dst"`
		Gateway any    `json:"gateway"`
		Dev     string `json:"dev"`
	}
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		return nil, fmt.Errorf("parsing ip route JSON: %w", err)
	}
	routes := make([]LiveRoute, 0, len(raw))
	for _, route := range raw {
		viaText := anyString(route.Gateway)
		if viaText == "" {
			continue
		}
		via, err := netip.ParseAddr(viaText)
		if err != nil {
			continue
		}
		var to string
		if route.Dst == "" || route.Dst == "default" {
			if ipv6 || via.Is6() {
				to = "::/0"
			} else {
				to = "0.0.0.0/0"
			}
		} else {
			to, err = canonicalPrefix(route.Dst)
			if err != nil {
				continue
			}
		}
		routes = append(routes, LiveRoute{To: to, Via: via.String()})
	}
	SortRoutes(routes)
	return routes, nil
}

// anyString renders a scalar JSON value as a string; composite values (such as
// the multipath gateway array) return "".
func anyString(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(typed)
	}
	return ""
}

// ----------------------------------------------------------------------------
// OVSDB JSON parsing (ovs-vsctl --format=json list <table>)
// ----------------------------------------------------------------------------

// ovsdbRow is one OVSDB row keyed by canonical OVSDB column name.
type ovsdbRow map[string]any

// canonicalOvsdbColumn maps a JSON heading to the OVSDB schema column name.
//
// `list` emits each JSON heading as the schema column name (`list_make_table`
// uses column->name in OVS 1.10–3.7; verified against the v2.5/v3.7 sources and
// the issue #38 live 3.7.1 capture). OVSDB schema identifiers cannot contain
// '-' (RFC 7047 §3.1), so real headings are already underscore-based and this
// function is a no-op for genuine ovs-vsctl output.
//
// It is deliberately kept as the single place where row keys are produced: rows
// are keyed by canonical schema names and every lookup uses them, so a
// consumer/producer that ever emits the CLI alias spelling cannot make a
// lookup silently return nil (the class of bug in issue #38, where the
// Bridge.other_config ownership marker was read as row["other-config"]).
func canonicalOvsdbColumn(heading string) string {
	return strings.ReplaceAll(heading, "-", "_")
}

type ovsdbTable struct {
	Data     [][]any  `json:"data"`
	Headings []string `json:"headings"`
}

// parseOvsdbTable decodes ovs-vsctl's JSON table output. Column order is taken
// from the response headings, never assumed.
func parseOvsdbTable(out string) ([]ovsdbRow, error) {
	trimmed := strings.TrimSpace(out)
	if trimmed == "" {
		return nil, nil
	}
	var table ovsdbTable
	if err := json.Unmarshal([]byte(trimmed), &table); err != nil {
		return nil, fmt.Errorf("parsing ovs-vsctl JSON: %w", err)
	}
	rows := make([]ovsdbRow, 0, len(table.Data))
	for _, values := range table.Data {
		row := make(ovsdbRow, len(table.Headings))
		for i, heading := range table.Headings {
			if i < len(values) {
				row[canonicalOvsdbColumn(heading)] = values[i]
			}
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// ovsdbAtom renders a scalar OVSDB JSON value (string, UUID reference, or an
// empty set) as a string.
func ovsdbAtom(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case []any:
		if len(typed) == 2 {
			if tag, ok := typed[0].(string); ok && (tag == "uuid" || tag == "named-uuid") {
				if atom, ok := typed[1].(string); ok {
					return atom
				}
			}
		}
	}
	return ""
}

// ovsdbSet renders an OVSDB set column as a string slice.
func ovsdbSet(value any) []string {
	switch typed := value.(type) {
	case nil:
		return nil
	case string:
		if typed == "" {
			return nil
		}
		return []string{typed}
	case []any:
		if len(typed) == 2 {
			if tag, ok := typed[0].(string); ok {
				switch tag {
				case "set":
					inner, _ := typed[1].([]any)
					out := make([]string, 0, len(inner))
					for _, element := range inner {
						if atom := ovsdbAtom(element); atom != "" {
							out = append(out, atom)
						}
					}
					return out
				case "uuid", "named-uuid":
					if atom := ovsdbAtom(value); atom != "" {
						return []string{atom}
					}
				}
			}
		}
		out := make([]string, 0, len(typed))
		for _, element := range typed {
			if atom := ovsdbAtom(element); atom != "" {
				out = append(out, atom)
			}
		}
		return out
	}
	return nil
}

// ovsdbMap renders an OVSDB map column as a string map.
func ovsdbMap(value any) map[string]string {
	out := map[string]string{}
	switch typed := value.(type) {
	case nil:
		return out
	case []any:
		if len(typed) != 2 {
			return out
		}
		if tag, ok := typed[0].(string); !ok || tag != "map" {
			return out
		}
		pairs, _ := typed[1].([]any)
		for _, pair := range pairs {
			entry, _ := pair.([]any)
			if len(entry) != 2 {
				continue
			}
			key, _ := entry[0].(string)
			val, _ := entry[1].(string)
			if key != "" {
				out[key] = val
			}
		}
	}
	return out
}

// ovsdbInt renders an OVSDB integer column, treating an empty set as zero.
func ovsdbInt(value any) int {
	switch typed := value.(type) {
	case float64:
		return int(typed)
	case string:
		if n, err := strconv.Atoi(typed); err == nil {
			return n
		}
	case []any:
		if len(typed) == 0 {
			return 0
		}
		if len(typed) == 2 {
			if tag, ok := typed[0].(string); ok && tag == "set" {
				return 0
			}
		}
	}
	return 0
}

// hostSnapshot is the raw per-host OVSDB inventory shared by all bridges of
// that host.
type hostSnapshot struct {
	bridges        []ovsdbRow
	portNameByUUID map[string]string
	interfaceType  map[string]string
	interfacePort  map[string]int
	qos            map[string]QoSState
	mirrorByUUID   map[string]ovsdbRow
	netflowByUUID  map[string]ovsdbRow
	sflowByUUID    map[string]ovsdbRow
}

// fetchHostSnapshot reads the Bridge, Port, Interface, Mirror, NetFlow and
// sFlow tables of one host with JSON output (OVS-SPEC §7.1).
func (c *Client) fetchHostSnapshot(ctx context.Context, host string) (*hostSnapshot, error) {
	snapshot := &hostSnapshot{
		portNameByUUID: map[string]string{},
		interfaceType:  map[string]string{},
		interfacePort:  map[string]int{},
		qos:            map[string]QoSState{},
		mirrorByUUID:   map[string]ovsdbRow{},
		netflowByUUID:  map[string]ovsdbRow{},
		sflowByUUID:    map[string]ovsdbRow{},
	}

	out, err := c.run(ctx, host, "ovs-vsctl", "--format=json",
		"--columns=name,fail_mode,datapath_id,other_config,ports,mirrors,netflow,sflow",
		"list", "Bridge")
	if err != nil {
		return nil, err
	}
	if snapshot.bridges, err = parseOvsdbTable(out); err != nil {
		return nil, &RunnerError{Host: host, Command: "ovs-vsctl list Bridge", Err: err}
	}

	out, err = c.run(ctx, host, "ovs-vsctl", "--format=json", "--columns=name,_uuid", "list", "Port")
	if err != nil {
		return nil, err
	}
	portRows, err := parseOvsdbTable(out)
	if err != nil {
		return nil, &RunnerError{Host: host, Command: "ovs-vsctl list Port", Err: err}
	}
	for _, row := range portRows {
		uuid := ovsdbAtom(row["_uuid"])
		name := ovsdbAtom(row["name"])
		if uuid != "" && name != "" {
			snapshot.portNameByUUID[uuid] = name
		}
	}

	out, err = c.run(ctx, host, "ovs-vsctl", "--format=json",
		"--columns=name,_uuid,type,ingress_policing_rate,ingress_policing_burst,ofport",
		"list", "Interface")
	if err != nil {
		return nil, err
	}
	ifaceRows, err := parseOvsdbTable(out)
	if err != nil {
		return nil, &RunnerError{Host: host, Command: "ovs-vsctl list Interface", Err: err}
	}
	for _, row := range ifaceRows {
		name := ovsdbAtom(row["name"])
		if name == "" {
			continue
		}
		if ifaceType := ovsdbAtom(row["type"]); ifaceType != "" {
			snapshot.interfaceType[name] = ifaceType
		}
		if ofport := ovsdbInt(row["ofport"]); ofport > 0 {
			snapshot.interfacePort[name] = ofport
		}
		rate := ovsdbInt(row["ingress_policing_rate"])
		burst := ovsdbInt(row["ingress_policing_burst"])
		if rate > 0 || burst > 0 {
			snapshot.qos[name] = QoSState{Rate: rate, Burst: burst}
		}
	}

	out, err = c.run(ctx, host, "ovs-vsctl", "--format=json",
		"--columns=_uuid,name,select_all,select_src_port,select_dst_port,output_port",
		"list", "Mirror")
	if err != nil {
		return nil, err
	}
	mirrorRows, err := parseOvsdbTable(out)
	if err != nil {
		return nil, &RunnerError{Host: host, Command: "ovs-vsctl list Mirror", Err: err}
	}
	for _, row := range mirrorRows {
		if uuid := ovsdbAtom(row["_uuid"]); uuid != "" {
			snapshot.mirrorByUUID[uuid] = row
		}
	}

	out, err = c.run(ctx, host, "ovs-vsctl", "--format=json",
		"--columns=_uuid,targets,active_timeout", "list", "NetFlow")
	if err != nil {
		return nil, err
	}
	netflowRows, err := parseOvsdbTable(out)
	if err != nil {
		return nil, &RunnerError{Host: host, Command: "ovs-vsctl list NetFlow", Err: err}
	}
	for _, row := range netflowRows {
		if uuid := ovsdbAtom(row["_uuid"]); uuid != "" {
			snapshot.netflowByUUID[uuid] = row
		}
	}

	out, err = c.run(ctx, host, "ovs-vsctl", "--format=json",
		"--columns=_uuid,agent,targets,sampling,polling", "list", "sFlow")
	if err != nil {
		return nil, err
	}
	sflowRows, err := parseOvsdbTable(out)
	if err != nil {
		return nil, &RunnerError{Host: host, Command: "ovs-vsctl list sFlow", Err: err}
	}
	for _, row := range sflowRows {
		if uuid := ovsdbAtom(row["_uuid"]); uuid != "" {
			snapshot.sflowByUUID[uuid] = row
		}
	}
	return snapshot, nil
}

// liveBridges materialises the snapshot's bridges as LiveBridge records. Only
// inventory-level attributes are populated; the caller fills flows and L3
// state for declared bridges.
func (s *hostSnapshot) liveBridges(host string) []*LiveBridge {
	out := make([]*LiveBridge, 0, len(s.bridges))
	for _, row := range s.bridges {
		name := ovsdbAtom(row["name"])
		if name == "" {
			continue
		}
		live := &LiveBridge{
			Host:        host,
			Name:        name,
			Exists:      true,
			FailMode:    ovsdbAtom(row["fail_mode"]),
			DatapathID:  ovsdbAtom(row["datapath_id"]),
			Ports:       make([]string, 0),
			PortTypes:   map[string]string{},
			PortNumbers: map[string]int{},
			Mirrors:     map[string]LiveMirror{},
			QoS:         map[string]QoSState{},
		}
		if other := ovsdbMap(row["other_config"]); other["lxm-managed"] == "true" {
			live.Managed = true
		}
		for _, uuid := range ovsdbSet(row["ports"]) {
			port := s.portNameByUUID[uuid]
			if port == "" {
				continue
			}
			live.Ports = append(live.Ports, port)
			if ifaceType := s.interfaceType[port]; ifaceType != "" {
				live.PortTypes[port] = ifaceType
			}
			if ofport := s.interfacePort[port]; ofport > 0 {
				live.PortNumbers[port] = ofport
			}
			if qos, ok := s.qos[port]; ok {
				live.QoS[port] = qos
			}
		}
		sort.Strings(live.Ports)
		for _, uuid := range ovsdbSet(row["mirrors"]) {
			mirrorRow, ok := s.mirrorByUUID[uuid]
			if !ok {
				continue
			}
			name := ovsdbAtom(mirrorRow["name"])
			if name == "" {
				continue
			}
			live.Mirrors[name] = LiveMirror{
				UUID:          uuid,
				Name:          name,
				SelectAll:     ovsdbBool(mirrorRow["select_all"]),
				SelectSrcPort: s.portNameOrUUID(ovsdbSet(mirrorRow["select_src_port"])),
				SelectDstPort: s.portNameOrUUID(ovsdbSet(mirrorRow["select_dst_port"])),
				OutputPort:    s.portNameOrUUID(ovsdbSet(mirrorRow["output_port"])),
			}
		}
		if uuid := ovsdbAtom(row["netflow"]); uuid != "" {
			if netflowRow, ok := s.netflowByUUID[uuid]; ok {
				targets := ovsdbSet(netflowRow["targets"])
				slices.Sort(targets)
				live.NetFlow = &NetFlowState{
					Targets:       targets,
					ActiveTimeout: ovsdbInt(netflowRow["active_timeout"]),
				}
			}
		}
		if uuid := ovsdbAtom(row["sflow"]); uuid != "" {
			if sflowRow, ok := s.sflowByUUID[uuid]; ok {
				targets := ovsdbSet(sflowRow["targets"])
				slices.Sort(targets)
				live.SFlow = &SFlowState{
					Targets:  targets,
					Sampling: ovsdbInt(sflowRow["sampling"]),
					Polling:  ovsdbInt(sflowRow["polling"]),
					Agent:    ovsdbAtom(sflowRow["agent"]),
				}
			}
		}
		out = append(out, live)
	}
	return out
}

// portNameOrUUID resolves the first UUID of an OVSDB port reference set to its
// port name, falling back to the raw UUID when the port table has no entry.
func (s *hostSnapshot) portNameOrUUID(refs []string) string {
	if len(refs) == 0 {
		return ""
	}
	if name := s.portNameByUUID[refs[0]]; name != "" {
		return name
	}
	return refs[0]
}

// ovsdbBool renders an OVSDB boolean column.
func ovsdbBool(value any) bool {
	switch typed := value.(type) {
	case bool:
		return typed
	case string:
		b, _ := strconv.ParseBool(typed)
		return b
	}
	return false
}
