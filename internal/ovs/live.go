package ovs

import (
	"sort"
)

// LiveState is the observed raw-OVS state the reconciler plans against. It is
// host- and bridge-scoped because OVS state is host-local (OVS-SPEC §8).
type LiveState struct {
	Bridges map[string]*LiveBridge `json:"bridges"`
}

// LiveKey is the canonical LiveState map key for a bridge on a host. The NUL
// separator cannot appear in valid bridge or host names.
func LiveKey(host, bridge string) string { return host + "\x00" + bridge }

// LiveBridge is one observed OVS bridge. Flows, L3 addresses/routes, mirrors,
// QoS and telemetry are populated for declared bridges; undeclared bridges are
// observed only far enough to classify ownership (the unmanaged-by-omission
// warning, OVS-SPEC §6).
type LiveBridge struct {
	Host       string `json:"host,omitempty"` // ovs.hosts key; empty = local
	Name       string `json:"name"`
	Exists     bool   `json:"exists"`
	Managed    bool   `json:"managed"` // other-config:lxm-managed=true
	FailMode   string `json:"fail_mode,omitempty"`
	DatapathID string `json:"datapath_id,omitempty"`

	Ports       []string          `json:"ports,omitempty"`        // sorted port names
	PortTypes   map[string]string `json:"port_types,omitempty"`   // port name -> Interface type
	PortNumbers map[string]int    `json:"port_numbers,omitempty"` // port name -> OpenFlow ofport

	Flows []LiveFlow `json:"flows,omitempty"`

	Addresses map[string][]string    `json:"addresses,omitempty"` // L3 port -> canonical interface CIDRs
	Routes    map[string][]LiveRoute `json:"routes,omitempty"`    // L3 port -> routes with a gateway

	Mirrors map[string]LiveMirror `json:"mirrors,omitempty"` // mirror name -> state
	QoS     map[string]QoSState   `json:"qos,omitempty"`     // port -> ingress policing

	NetFlow *NetFlowState `json:"netflow,omitempty"`
	SFlow   *SFlowState   `json:"sflow,omitempty"`
}

// LiveFlow is one flow as dumped by ovs-ofctl. Only the cookie is parsed
// eagerly; the raw line feeds the canonicalisation comparison.
type LiveFlow struct {
	Cookie uint64 `json:"cookie"`
	Line   string `json:"line"`
}

// LiveRoute is one installed route with a gateway on an L3 port.
type LiveRoute struct {
	To  string `json:"to"`
	Via string `json:"via"`
}

// LiveMirror is one attached OVSDB Mirror row with port UUIDs resolved to
// names where possible.
type LiveMirror struct {
	UUID          string `json:"uuid,omitempty"`
	Name          string `json:"name"`
	SelectAll     bool   `json:"select_all,omitempty"`
	SelectSrcPort string `json:"select_src_port,omitempty"`
	SelectDstPort string `json:"select_dst_port,omitempty"`
	OutputPort    string `json:"output_port,omitempty"`
}

// QoSState is the observed ingress policing of one interface.
type QoSState struct {
	Rate  int `json:"rate"`
	Burst int `json:"burst"`
}

// NetFlowState is the observed NetFlow exporter configuration of one bridge.
type NetFlowState struct {
	Targets       []string `json:"targets"`
	ActiveTimeout int      `json:"active_timeout,omitempty"`
}

// SFlowState is the observed sFlow exporter configuration of one bridge.
type SFlowState struct {
	Targets  []string `json:"targets"`
	Sampling int      `json:"sampling,omitempty"`
	Polling  int      `json:"polling,omitempty"`
	Agent    string   `json:"agent,omitempty"`
}

// portMap builds the OpenFlow port-number view used by flow canonicalisation.
func (b *LiveBridge) portMap() portMap {
	if b == nil {
		return portMap{}
	}
	return newPortMap(b.Ports, b.PortNumbers)
}

// hasPort reports whether the bridge has the named port.
func (b *LiveBridge) hasPort(name string) bool {
	if b == nil {
		return false
	}
	for _, port := range b.Ports {
		if port == name {
			return true
		}
	}
	return false
}

// isInternal reports whether the named port is an OVS internal interface.
func (b *LiveBridge) isInternal(name string) bool {
	if b == nil {
		return false
	}
	return b.PortTypes[name] == "internal"
}

// internalPorts returns the sorted internal port names on the bridge, excluding
// the bridge's own local port.
//
// OVS creates the local port automatically with the bridge's name and
// type=internal; it is switch infrastructure, not user state. Reporting it as an
// undeclared lxm-managed port kept plan permanently noisy for every bridge lxm
// owns once the ownership marker became readable (issue #38 follow-up), so it
// is never part of the undeclared-port surface.
func (b *LiveBridge) internalPorts() []string {
	if b == nil {
		return nil
	}
	var out []string
	for _, port := range b.Ports {
		if port == b.Name {
			continue // the OVS bridge's own local port
		}
		if b.isInternal(port) {
			out = append(out, port)
		}
	}
	sort.Strings(out)
	return out
}

// hasFlow reports whether any observed flow carries the given cookie.
func (b *LiveBridge) hasFlow(cookie uint64) bool {
	for _, flow := range b.Flows {
		if flow.Cookie == cookie {
			return true
		}
	}
	return false
}
