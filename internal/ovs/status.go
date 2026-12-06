package ovs

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sort"
	"strings"
	"syscall"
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
	versionOut, err := c.run(ctx, host, "ovs-vsctl", "--timeout="+ovsCLITimeout, "--version")
	if err != nil {
		status.Error = err.Error()
		return status
	}
	status.Available = true
	status.Version = firstNonEmptyLine(versionOut)

	if out, dpErr := c.run(ctx, host, "ovs-dpctl", "--timeout="+ovsCLITimeout, "show"); dpErr != nil {
		status.Warnings = append(status.Warnings, "ovs-dpctl show failed: "+dpErr.Error())
	} else {
		status.Datapaths = parseDatapaths(out)
	}

	if out, typesErr := c.run(ctx, host, "ovs-vsctl", "--timeout="+ovsCLITimeout, "get", "Open_vSwitch", ".", "datapath_types"); typesErr != nil {
		status.Warnings = append(status.Warnings, "reading Open_vSwitch.datapath_types failed: "+typesErr.Error())
	} else {
		status.DatapathTypes = parseOVSDBStringList(out)
	}
	// Conntrack support cannot be read from Open_vSwitch (there is no
	// datapath_capabilities column — issue #41). The OVSDB Datapath rows carry
	// the documented ct_state capability, but stock ovs-vswitchd only updates
	// rows that already exist; it never creates them. So when no capability
	// row is configured (the normal case) probe the datapath functionally: a
	// datapath that supports conntrack can dump its conntrack table, one that
	// does not returns an error (read-only command, see detectConntrack).
	if capabilities, conntrack, ok := c.configuredDatapathCapabilities(ctx, host); ok {
		status.DatapathCapabilities = capabilities
		status.Conntrack = conntrack
	} else {
		conntrack, warning := c.detectConntrack(ctx, host)
		status.Conntrack = conntrack
		if warning != "" {
			status.Warnings = append(status.Warnings, warning)
		}
	}

	out, err := c.run(ctx, host, "ovs-vsctl", "--timeout="+ovsCLITimeout, "--format=json",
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

// configuredDatapathCapabilities reads the optional OVSDB Datapath capability
// rows (an external monitoring application may create/populate them; stock
// ovs-vswitchd only fills rows it finds, it never creates them — issue #41).
//
// ok is false unless some row actually advertises ct_state, in which case the
// caller falls back to the functional conntrack probe. Rows that exist but are
// empty, or that carry only unrelated keys (a monitoring app may create rows
// for datapaths this host is not running), are not evidence about conntrack and
// must not mask the probe.
func (c *Client) configuredDatapathCapabilities(ctx context.Context, host string) (capabilities []string, conntrack bool, ok bool) {
	out, err := c.run(ctx, host, "ovs-vsctl", "--timeout="+ovsCLITimeout, "--format=json", "--columns=capabilities", "list", "Datapath")
	if err != nil {
		return nil, false, false
	}
	rows, err := parseOvsdbTable(out)
	if err != nil {
		return nil, false, false
	}
	seen := make(map[string]bool)
	advertised := false
	for _, row := range rows {
		capabilityMap := ovsdbMap(row["capabilities"])
		for key := range capabilityMap {
			seen[key] = true
		}
		ctState, hasCtState := capabilityMap["ct_state"]
		if !hasCtState {
			continue
		}
		advertised = true
		if ctState == "true" {
			conntrack = true
		}
	}
	if !advertised {
		return nil, false, false
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, conntrack, true
}

// ovsCLITimeout bounds every OVS CLI query issued by the status/doctor probe.
// Both `ovs-appctl` and `ovs-vsctl`/`ovs-dpctl` otherwise wait indefinitely for
// a daemon response, so a wedged `ovsdb-server` or `ovs-vswitchd` must not hang
// `lxm ovs status`/`lxm doctor`. The option has existed for these tools since
// well before any OVS that can produce the output this probe reads.
const ovsCLITimeout = "5"

// detectConntrack probes conntrack support functionally on every datapath
// reported by ovs-vswitchd: dumping the conntrack table succeeds only when the
// datapath implements conntrack (the command is registered read-only). A
// failed dump is the expected "not supported" answer; only an unusable
// ovs-appctl control channel (vswitchd down, missing binary, permission
// denied, unresponsive daemon) is surfaced as a warning, because then
// conntrack is merely unknown.
func (c *Client) detectConntrack(ctx context.Context, host string) (supported bool, warning string) {
	out, err := c.run(ctx, host, "ovs-appctl", "--timeout="+ovsCLITimeout, "dpctl/show")
	if err != nil {
		return false, "conntrack probe unavailable: " + err.Error()
	}
	datapaths := parseDatapathNames(out)
	if len(datapaths) == 0 {
		// A running ovs-vswitchd with no datapath yet (no bridge has been
		// created) says nothing about conntrack; claiming "unsupported" would
		// be wrong as soon as the first bridge appears.
		return false, "no datapath present; conntrack support is unknown"
	}
	for _, datapath := range datapaths {
		_, err := c.run(ctx, host, "ovs-appctl", "--timeout="+ovsCLITimeout, "dpctl/ct-stats-show", datapath)
		if err == nil {
			return true, ""
		}
		if isProbeTimeout(err) {
			// A dump that timed out says nothing about the datapath's
			// capabilities; report the capability as unknown rather than
			// silently claiming conntrack is unsupported.
			return false, fmt.Sprintf("conntrack probe timed out on datapath %q; conntrack support is unknown", datapath)
		}
	}
	return false, ""
}

// isProbeTimeout reports whether a failed ovs-appctl query failed because the
// command hit its --timeout bound (SIGALRM) instead of answering. Locally the
// process is signalled; over ssh it exits 128+14 ("exit status 142") with
// "Alarm clock" on stderr, so the captured stderr must be inspected too.
func isProbeTimeout(err error) bool {
	if err == nil {
		return false
	}
	stderr := ""
	var runnerErr *RunnerError
	if errors.As(err, &runnerErr) {
		stderr = runnerErr.Stderr
		err = runnerErr.Err
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() && status.Signal() == syscall.SIGALRM {
			return true
		}
		if code := exitErr.ExitCode(); code == 128+int(syscall.SIGALRM) {
			return true
		}
	}
	msg := strings.ToLower(stderr + " " + err.Error())
	return strings.Contains(msg, "alarm clock") || strings.Contains(msg, "signal: alarm")
}

// parseDatapathNames extracts datapath names from `ovs-appctl dpctl/show`
// output: each datapath starts an unindented "name:" line, followed by
// indented statistics and port lines.
func parseDatapathNames(out string) []string {
	names := make([]string, 0)
	for _, line := range strings.Split(out, "\n") {
		if line == "" || line[0] == ' ' || line[0] == '\t' {
			continue
		}
		if strings.HasSuffix(line, ":") {
			names = append(names, strings.TrimSuffix(line, ":"))
		}
	}
	return names
}
