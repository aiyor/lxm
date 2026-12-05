package ovs

import (
	"context"
	"sort"
	"strings"
)

// Bridge ownership classifications reported by Status. OVS itself cannot say
// whether a bridge is Incus-managed: Incus records that in its own database.
// Anything without the lxm marker is therefore reported as unmanaged, with an
// explicit note that its owner is unknown from OVS alone (OVS-SPEC §2, §10).
const (
	OwnershipLxm       = "lxm-managed"
	OwnershipUnmanaged = "unmanaged"
)

// Status is the raw-OVS doctor report: per-host daemon/datapath capability and
// per-bridge ownership classification.
type Status struct {
	Hosts []HostStatus `json:"hosts"`
}

// HostStatus is the observed state of one OVS host.
type HostStatus struct {
	Host                 string         `json:"host"`
	Target               string         `json:"target"`
	Available            bool           `json:"available"`
	Version              string         `json:"version,omitempty"`
	Datapaths            []string       `json:"datapaths,omitempty"`
	DatapathTypes        []string       `json:"datapath_types,omitempty"`
	DatapathCapabilities []string       `json:"datapath_capabilities,omitempty"`
	Conntrack            bool           `json:"conntrack"`
	Bridges              []BridgeStatus `json:"bridges,omitempty"`
	Warnings             []string       `json:"warnings,omitempty"`
	Error                string         `json:"error,omitempty"`
}

// BridgeStatus is one bridge's ownership classification.
type BridgeStatus struct {
	Name       string `json:"name"`
	Ownership  string `json:"ownership"`
	Note       string `json:"note,omitempty"`
	FailMode   string `json:"fail_mode,omitempty"`
	DatapathID string `json:"datapath_id,omitempty"`
}

// Status probes each host in order and returns the combined report. Per-host
// failures are captured in HostStatus.Error rather than failing the whole
// report, so `lxm ovs status` can show a partially reachable fleet.
func (c *Client) Status(ctx context.Context, hosts []string) (*Status, error) {
	ordered := make([]string, 0, len(hosts))
	seen := make(map[string]bool, len(hosts))
	for _, host := range hosts {
		if seen[host] {
			continue
		}
		seen[host] = true
		ordered = append(ordered, host)
	}
	sort.Strings(ordered)
	if len(ordered) == 0 {
		ordered = []string{""}
	}
	status := &Status{Hosts: make([]HostStatus, 0, len(ordered))}
	for _, host := range ordered {
		status.Hosts = append(status.Hosts, c.hostStatus(ctx, host))
	}
	return status, nil
}

// hostStatus probes one host: ovs-vsctl version, datapath, capability columns
// and the bridge table.
func (c *Client) hostStatus(ctx context.Context, host string) HostStatus {
	status := HostStatus{
		Host:    host,
		Target:  c.Target(host),
		Bridges: make([]BridgeStatus, 0),
	}
	versionOut, err := c.run(ctx, host, "ovs-vsctl", "--version")
	if err != nil {
		status.Error = err.Error()
		return status
	}
	status.Available = true
	status.Version = firstNonEmptyLine(versionOut)

	if out, dpErr := c.run(ctx, host, "ovs-dpctl", "show"); dpErr != nil {
		status.Warnings = append(status.Warnings, "ovs-dpctl show failed: "+dpErr.Error())
	} else {
		status.Datapaths = parseDatapaths(out)
	}

	if out, typesErr := c.run(ctx, host, "ovs-vsctl", "get", "Open_vSwitch", ".", "datapath_types"); typesErr != nil {
		status.Warnings = append(status.Warnings, "reading Open_vSwitch.datapath_types failed: "+typesErr.Error())
	} else {
		status.DatapathTypes = parseOVSDBStringList(out)
	}
	// Datapath capabilities live on the Datapath rows, not on Open_vSwitch
	// (issue #41): Open_vSwitch has no datapath_capabilities column, so the old
	// probe failed on every real host and Conntrack was always false. The
	// ct_state capability is documented as the signal for stateful OpenFlow
	// matches (vswitch.xml "Datapath.capabilities").
	if out, capsErr := c.run(ctx, host, "ovs-vsctl", "--format=json", "--columns=capabilities", "list", "Datapath"); capsErr != nil {
		status.Warnings = append(status.Warnings, "reading Datapath.capabilities failed: "+capsErr.Error())
	} else if capabilities, conntrack, parseErr := parseDatapathCapabilities(out); parseErr != nil {
		status.Warnings = append(status.Warnings, "parsing Datapath.capabilities failed: "+parseErr.Error())
	} else {
		status.DatapathCapabilities = capabilities
		status.Conntrack = conntrack
	}

	out, err := c.run(ctx, host, "ovs-vsctl", "--format=json",
		"--columns=name,fail_mode,datapath_id,other_config", "list", "Bridge")
	if err != nil {
		status.Warnings = append(status.Warnings, "listing bridges failed: "+err.Error())
		return status
	}
	rows, err := parseOvsdbTable(out)
	if err != nil {
		status.Warnings = append(status.Warnings, "parsing bridge table failed: "+err.Error())
		return status
	}
	for _, row := range rows {
		name := ovsdbAtom(row["name"])
		if name == "" {
			continue
		}
		managed := ovsdbMap(row["other_config"])["lxm-managed"] == "true"
		bridge := BridgeStatus{
			Name:       name,
			Ownership:  OwnershipUnmanaged,
			FailMode:   ovsdbAtom(row["fail_mode"]),
			DatapathID: ovsdbAtom(row["datapath_id"]),
		}
		if managed {
			bridge.Ownership = OwnershipLxm
		} else {
			bridge.Note = "not marked lxm-managed; ownership cannot be determined from OVS alone (may be Incus-managed)"
		}
		status.Bridges = append(status.Bridges, bridge)
	}
	sort.SliceStable(status.Bridges, func(i, j int) bool {
		return status.Bridges[i].Name < status.Bridges[j].Name
	})
	return status
}

// firstNonEmptyLine returns the first non-blank line of command output.
func firstNonEmptyLine(out string) string {
	for _, line := range strings.Split(out, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// parseDatapaths extracts the datapath names from ovs-dpctl show output. Each
// datapath starts an unindented "name:" line; its statistics are indented.
func parseDatapaths(out string) []string {
	datapaths := make([]string, 0)
	for _, line := range strings.Split(out, "\n") {
		if line == "" || line[0] == ' ' || line[0] == '\t' {
			continue
		}
		trimmed := strings.TrimSpace(line)
		if strings.HasSuffix(trimmed, ":") {
			datapaths = append(datapaths, strings.TrimSuffix(trimmed, ":"))
		}
	}
	return datapaths
}

// parseOVSDBStringList parses `ovs-vsctl get` output for a set- or map-typed
// column: "[a, b]", "{k=v, ...}", a single atom, or an empty set.
func parseOVSDBStringList(out string) []string {
	value := strings.TrimSpace(out)
	if value == "" || value == "[]" || value == "{}" {
		return nil
	}
	switch {
	case strings.HasPrefix(value, "[") && strings.HasSuffix(value, "]"):
		return splitOVSDBList(value[1 : len(value)-1])
	case strings.HasPrefix(value, "{") && strings.HasSuffix(value, "}"):
		inner := value[1 : len(value)-1]
		parts := splitOVSDBList(inner)
		keys := make([]string, 0, len(parts))
		for _, part := range parts {
			key, _, _ := strings.Cut(part, "=")
			if key = strings.TrimSpace(key); key != "" {
				keys = append(keys, key)
			}
		}
		return keys
	}
	return splitOVSDBList(value)
}

// splitOVSDBList splits a comma-separated OVSDB syntax list, trimming quotes.
func splitOVSDBList(inner string) []string {
	inner = strings.TrimSpace(inner)
	if inner == "" {
		return nil
	}
	parts := strings.Split(inner, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		atom := strings.TrimSpace(part)
		atom = strings.Trim(atom, "\"")
		if atom != "" {
			out = append(out, atom)
		}
	}
	return out
}

// parseDatapathCapabilities extracts the datapath capability keys (union over
// the Datapath rows) and whether any datapath advertises ct_state=true, the
// documented signal that stateful OpenFlow matches are supported
// (vswitch.xml "Datapath.capabilities"). The Datapath table is populated by
// ovs-vswitchd; a host with ovsdb-server only has no rows and therefore no
// advertised conntrack support.
func parseDatapathCapabilities(out string) ([]string, bool, error) {
	rows, err := parseOvsdbTable(out)
	if err != nil {
		return nil, false, err
	}
	seen := make(map[string]bool)
	conntrack := false
	for _, row := range rows {
		capabilities := ovsdbMap(row["capabilities"])
		for key := range capabilities {
			seen[key] = true
		}
		if capabilities["ct_state"] == "true" {
			conntrack = true
		}
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, conntrack, nil
}
