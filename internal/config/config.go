package config

import (
	"fmt"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/aiyor/lxm/internal/ports"
	"github.com/aiyor/lxm/internal/sockets"
)

var cpuRegex = regexp.MustCompile(`^[0-9]+(-[0-9]+)?(,[0-9]+(-[0-9]+)?)*$`)

var portNameRe = regexp.MustCompile(PortNameRegexp)

var socketNameRe = regexp.MustCompile(SocketNameRegexp)

// imageRemoteNameRe locks the image_remotes remote-name charset, mirroring the
// remote part of #RemoteAlias (IMAGE-SPEC §2.2). CUE enforces the rule as the
// resolved-form contract (#LXM_RESOLVED pairs #ImageRemoteName with
// #ImageRemoteNameInvalid); this Go-side check is the precise-diagnostic
// layer — CUE's _|_ error does not name the offending key — and it also covers
// no-schema (v1-compat) manifests, which skip CUE entirely.
var imageRemoteNameRe = regexp.MustCompile(`^[a-zA-Z0-9_.-]+$`)

// CPUCount handles custom unmarshaling and validation for int or string CPU allocations.
type CPUCount string

func (c *CPUCount) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		if value.Tag == "!!int" {
			val, err := strconv.Atoi(value.Value)
			if err != nil || val <= 0 {
				return fmt.Errorf("cpu count must be a positive integer, got %q", value.Value)
			}
			*c = CPUCount(value.Value)
			return nil
		}
		if value.Value == "0" || !cpuRegex.MatchString(value.Value) {
			return fmt.Errorf("invalid cpu count or cpuset format %q", value.Value)
		}
		*c = CPUCount(value.Value)
		return nil
	}
	return fmt.Errorf("invalid cpu count format")
}

// LimitsConfig models CPU, Memory, and Root Disk constraints.
type LimitsConfig struct {
	CPU      CPUCount        `yaml:"cpu,omitempty"`
	Memory   string          `yaml:"memory,omitempty"`
	Disk     string          `yaml:"disk,omitempty"`
	Presence map[string]bool `yaml:"-" json:"-"`
}

func (l *LimitsConfig) UnmarshalYAML(value *yaml.Node) error {
	type rawLimits LimitsConfig
	var rl rawLimits
	if err := value.Decode(&rl); err != nil {
		return err
	}
	*l = LimitsConfig(rl)
	l.Presence = extractPresenceMap(value)
	return nil
}

// VMConfig models hypervisor-specific firmware and boot flags.
type VMConfig struct {
	SecureBoot *bool           `yaml:"secureboot,omitempty"`
	BootMode   string          `yaml:"boot_mode,omitempty"`
	Hugepages  bool            `yaml:"hugepages,omitempty"`
	RawQEMU    string          `yaml:"raw_qemu,omitempty"`
	Presence   map[string]bool `yaml:"-" json:"-"`
}

func (v *VMConfig) UnmarshalYAML(value *yaml.Node) error {
	type rawVM VMConfig
	var rv rawVM
	if err := value.Decode(&rv); err != nil {
		return err
	}
	*v = VMConfig(rv)
	v.Presence = extractPresenceMap(value)
	return nil
}

// WaitConfig specifies timeout and polling deadlines for readiness gates.
type WaitConfig struct {
	Agent     string          `yaml:"agent,omitempty"`
	CloudInit string          `yaml:"cloud_init,omitempty"`
	Network   string          `yaml:"network,omitempty"`
	Exec      string          `yaml:"exec,omitempty"`
	Poll      string          `yaml:"poll,omitempty"`
	Required  bool            `yaml:"required,omitempty"`
	Presence  map[string]bool `yaml:"-" json:"-"`
}

// DefaultWaitConfig returns standard default wait policy deadlines.
func DefaultWaitConfig() WaitConfig {
	return WaitConfig{
		Agent:     "",
		CloudInit: "10m",
		Network:   "60s",
		Poll:      "5s",
		Required:  true,
		Presence:  make(map[string]bool),
	}
}

// UnmarshalYAML implements custom unmarshaling for WaitConfig to support bool shorthand or map.
func (w *WaitConfig) UnmarshalYAML(value *yaml.Node) error {
	*w = DefaultWaitConfig()
	w.Presence = make(map[string]bool)

	if value.Kind == yaml.ScalarNode {
		var b bool
		if err := value.Decode(&b); err != nil {
			return fmt.Errorf("invalid wait scalar: %w", err)
		}
		w.Required = b
		w.Presence["required"] = true
		return nil
	}

	if value.Kind == yaml.MappingNode {
		type rawWait WaitConfig
		var rw rawWait
		if err := value.Decode(&rw); err != nil {
			return err
		}

		w.Presence = extractPresenceMap(value)

		if w.Presence["agent"] {
			w.Agent = rw.Agent
		}
		if w.Presence["cloud_init"] {
			w.CloudInit = rw.CloudInit
		}
		if w.Presence["network"] {
			w.Network = rw.Network
		}
		if w.Presence["exec"] {
			w.Exec = rw.Exec
		}
		if w.Presence["poll"] {
			w.Poll = rw.Poll
		}
		if w.Presence["required"] {
			w.Required = rw.Required
		}
		return nil
	}

	return fmt.Errorf("invalid wait policy (expected bool or wait config map)")
}

// RemoveDirective defines items to drop from inherited lists.
type RemoveDirective struct {
	Mounts   []string `yaml:"mounts,omitempty"`
	Networks []string `yaml:"networks,omitempty"`
	Recipes  []string `yaml:"recipes,omitempty"`
	Disks    []string `yaml:"disks,omitempty"`
	Ports    []string `yaml:"ports,omitempty"`
	Sockets  []string `yaml:"sockets,omitempty"`
	Devices  []string `yaml:"devices,omitempty"`
	Volumes  []string `yaml:"volumes,omitempty"`
}

// ReplaceDirective defines wholesale replacements for inherited lists.
type ReplaceDirective struct {
	Mounts   []Mount         `yaml:"mounts,omitempty"`
	Networks []NetworkConfig `yaml:"networks,omitempty"`
	Recipes  []RecipeGroup   `yaml:"recipes,omitempty"`
	Disks    []DiskConfig    `yaml:"disks,omitempty"`
	Ports    []PortConfig    `yaml:"ports,omitempty"`
	Sockets  []SocketConfig  `yaml:"sockets,omitempty"`
	Devices  []DeviceConfig  `yaml:"devices,omitempty"`
}

// RemoteConfig models remote daemon connection metadata declared in a manifest.
type RemoteConfig struct {
	Address           string `yaml:"address"`
	Provider          string `yaml:"provider,omitempty"`
	Project           string `yaml:"project,omitempty"`
	Insecure          bool   `yaml:"insecure,omitempty"`
	Protocol          string `yaml:"protocol,omitempty"`
	ServerCertificate string `yaml:"server_certificate,omitempty"`
	ServerFingerprint string `yaml:"server_fingerprint,omitempty"`
}

// Config defines the desired state for an instance.
type Config struct {
	Schema   string                  `yaml:"schema,omitempty"`
	Name     string                  `yaml:"name,omitempty"`
	Type     string                  `yaml:"type,omitempty"` // container | virtual-machine
	Status   string                  `yaml:"status,omitempty"`
	State    string                  `yaml:"state,omitempty"` // running | stopped (F2)
	Provider string                  `yaml:"provider,omitempty"`
	Remote   string                  `yaml:"remote,omitempty"`
	Target   string                  `yaml:"target,omitempty"`
	Project  string                  `yaml:"project,omitempty"`
	Remotes  map[string]RemoteConfig `yaml:"remotes,omitempty"`
	// Config is an explicit provider instance-config passthrough (security.nesting,
	// raw.lxc, ...). Keys managed by lxm are rejected; see validateProviderConfig.
	Config           map[string]string       `yaml:"config,omitempty"`
	Limits           *LimitsConfig           `yaml:"limits,omitempty"`
	VM               *VMConfig               `yaml:"vm,omitempty"`
	WaitPolicy       WaitConfig              `yaml:"wait"`
	LegacyWaitPolicy *WaitConfig             `yaml:"wait_config,omitempty"` // v1-compat legacy tag
	Image            string                  `yaml:"image,omitempty"`
	User             string                  `yaml:"user,omitempty"`
	Mounts           Mounts                  `yaml:"mounts,omitempty"`
	Volumes          map[string]VolumeConfig `yaml:"volumes,omitempty"`
	Devices          []DeviceConfig          `yaml:"devices,omitempty"`
	Networks         []NetworkConfig         `yaml:"networks,omitempty"`
	Disks            []DiskConfig            `yaml:"disks,omitempty"`
	Ports            []PortConfig            `yaml:"ports,omitempty"`
	Sockets          []SocketConfig          `yaml:"sockets,omitempty"`
	VSwitches        []VSwitchConfig         `yaml:"vswitches,omitempty"`
	NetworkPolicy    *NetworkPolicy          `yaml:"network_policy,omitempty"`
	Ovs              *OvsConfig              `yaml:"ovs,omitempty"`         // raw OVS state owned by lxm (OVS-SPEC)
	Hosts            map[string]string       `yaml:"hosts,omitempty"`       // fleet host transport registry (ROUTES-SPEC)
	HostRoutes       *HostRoutesConfig       `yaml:"host_routes,omitempty"` // kernel host routes owned by lxm (ROUTES-SPEC)
	Routing          *RoutingConfig          `yaml:"routing,omitempty"`     // routing intent (ROUTING-SPEC)
	Assertions       []AssertionConfig       `yaml:"assertions,omitempty"`  // data-plane assertions (ROUTING-SPEC)
	ImageRemotes     map[string]string       `yaml:"image_remotes,omitempty"`
	CloudInitInclude []string                `yaml:"cloud-init-include,omitempty"`
	CloudInit        string                  `yaml:"cloud-init,omitempty"`
	CloudInitFile    string                  `yaml:"cloud-init-file,omitempty"`
	NetworkConfig    string                  `yaml:"network-config,omitempty"`
	Recipes          Recipes                 `yaml:"recipes,omitempty"`
	Include          []string                `yaml:"include,omitempty"` // consumed during resolution
	Base             bool                    `yaml:"base,omitempty"`    // file-level metadata
	Groups           []string                `yaml:"groups,omitempty"`
	Sudo             bool                    `yaml:"sudo,omitempty"`            // opt-in passwordless sudo (D9)
	InjectSSHKeys    bool                    `yaml:"inject_ssh_keys,omitempty"` // opt-in auto host-key injection (D9)
	SSHKeys          []string                `yaml:"ssh_keys,omitempty"`        // explicit identity public keys (D9)
	Vars             map[string]string       `yaml:"vars,omitempty"`
	Remove           *RemoveDirective        `yaml:"remove,omitempty"`
	Replace          *ReplaceDirective       `yaml:"replace,omitempty"`

	ConfigBaseDir string          `yaml:"-"` // directory of root manifest for relative file resolution
	ConfigFile    string          `yaml:"-"` // root manifest file path (fleet-union conflict attribution)
	UserAbsent    bool            `yaml:"-"` // manifest omitted user: (adoption keeps the live value, issue #33)
	presence      map[string]bool `yaml:"-"`
}

// nodeKindName returns a readable name for a yaml.Node kind, used in
// unmarshaling error messages.
func nodeKindName(k yaml.Kind) string {
	switch k {
	case yaml.DocumentNode:
		return "document"
	case yaml.SequenceNode:
		return "list"
	case yaml.MappingNode:
		return "map"
	case yaml.ScalarNode:
		return "scalar"
	case yaml.AliasNode:
		return "alias"
	}
	return fmt.Sprintf("kind %d", k)
}

// Mounts is the authoring surface for mounts. It normalizes the list and map
// forms into a canonical list of Mount objects.
//
//	mounts:                       # list form: string shorthand or objects
//	  - "/tmp/a:/var/a:rw"
//	  - source: /tmp/b
//	    path: /var/b
//	mounts:                       # map form (Style 2): container path -> host source or object
//	  /var/log: /tmp/host-logs
type Mounts []Mount

// UnmarshalYAML implements custom unmarshaling for Mounts so both the list and
// the Style 2 map form decode into a canonical list of Mount objects.
func (ms *Mounts) UnmarshalYAML(value *yaml.Node) error {
	switch value.Kind {
	case yaml.SequenceNode:
		var out []Mount
		for _, elem := range value.Content {
			var m Mount
			if err := elem.Decode(&m); err != nil { // reuses Mount.UnmarshalYAML
				return err
			}
			out = append(out, m)
		}
		*ms = out
	case yaml.MappingNode:
		var out []Mount
		for i := 0; i+1 < len(value.Content); i += 2 {
			pathNode, valNode := value.Content[i], value.Content[i+1]
			var m Mount
			if valNode.Kind == yaml.ScalarNode {
				m = Mount{Source: valNode.Value, Path: pathNode.Value}
			} else {
				if err := valNode.Decode(&m); err != nil {
					return err
				}
				if m.Path == "" {
					m.Path = pathNode.Value
				}
			}
			out = append(out, m)
		}
		*ms = out
	default:
		return fmt.Errorf("mounts must be a list or a map, got %s", nodeKindName(value.Kind))
	}
	return nil
}

// Mount defines a host-to-container directory mapping.
type Mount struct {
	Source    string `yaml:"source,omitempty"`
	Path      string `yaml:"path"`
	Recursive bool   `yaml:"recursive,omitempty"`
	Readonly  bool   `yaml:"readonly,omitempty"`
	Shift     *bool  `yaml:"shift,omitempty"`
	// Volume references a fleet-scoped volumes: entry (issue #60). The loader
	// resolves it into Source/policy before plan/apply; volume mounts carry no
	// source/readonly/shift of their own.
	Volume string `yaml:"volume,omitempty"`
	// FromVolume marks an already-resolved volume mount. It keeps resolution
	// idempotent (a resolved mount must not be re-checked as a literal mount)
	// and is not authoring state.
	FromVolume bool `yaml:"-" json:"-"`
	// SourceTilde reports that the manifest authored the source as `~` or
	// `~/...` and it was expanded against the home directory of the machine
	// running lxm during load. The expanded path is member-relative when the
	// instance is placed on another member, so the placement-aware validation
	// warns about it (issue #53).
	SourceTilde bool `yaml:"-" json:"-"`
}

// DeviceConfig models a provider device passthrough (issue #59). The first
// increment intentionally supports the two Unix device types; the provider,
// not lxm, validates whether the host node exists and is usable on the member.
type DeviceConfig struct {
	Name     string `yaml:"name" json:"name"`
	Type     string `yaml:"type" json:"type"`
	Path     string `yaml:"path,omitempty" json:"path,omitempty"`
	Source   string `yaml:"source,omitempty" json:"source,omitempty"`
	Mode     string `yaml:"mode,omitempty" json:"mode,omitempty"`
	UID      *int   `yaml:"uid,omitempty" json:"uid,omitempty"`
	GID      *int   `yaml:"gid,omitempty" json:"gid,omitempty"`
	Required *bool  `yaml:"required,omitempty" json:"required,omitempty"`
}

// String renders a device for human-readable plan/diff output without pointer
// addresses (uid/gid/required are pointers in the model).
func (d DeviceConfig) String() string {
	out := fmt.Sprintf("%s %s path=%s", d.Type, d.Name, d.Path)
	if d.Source != "" {
		out += " source=" + d.Source
	}
	if d.Mode != "" {
		out += " mode=" + d.Mode
	}
	if d.UID != nil {
		out += fmt.Sprintf(" uid=%d", *d.UID)
	}
	if d.GID != nil {
		out += fmt.Sprintf(" gid=%d", *d.GID)
	}
	if d.Required != nil {
		out += fmt.Sprintf(" required=%t", *d.Required)
	}
	return out
}

// DeviceNameRegexp constrains manifest device names to valid daemon device
// names. The provider key is device-<name> (lxm-owned namespace).
const DeviceNameRegexp = `^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$`

// VolumeNameRegexp constrains fleet-scoped volume registry keys.
const VolumeNameRegexp = DeviceNameRegexp

// VolumeConfig is one fleet-scoped mount source with policy (issue #60). Scope
// is a group name: instances may reference a scoped volume only when their
// groups: contains it. An empty Scope marks a shared/unrestricted volume.
type VolumeConfig struct {
	Source    string `yaml:"source"`
	Readonly  bool   `yaml:"readonly,omitempty"`
	Recursive bool   `yaml:"recursive,omitempty"`
	Shift     *bool  `yaml:"shift,omitempty"`
	Scope     string `yaml:"scope,omitempty"`
	// SourceTilde mirrors Mount.SourceTilde for the placement-aware warning.
	SourceTilde bool `yaml:"-" json:"-"`
}

// UnmarshalYAML implements custom unmarshaling for Mount to support compact string shorthand.
func (m *Mount) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		parts := strings.Split(value.Value, ":")
		if len(parts) < 2 {
			return fmt.Errorf("invalid mount shorthand %q", value.Value)
		}
		m.Source = parts[0]
		m.Path = parts[1]
		if len(parts) > 2 {
			for _, opt := range parts[2:] {
				switch opt {
				case "ro", "readonly":
					m.Readonly = true
				case "recursive":
					m.Recursive = true
				}
			}
		}
		return nil
	}

	type rawMount Mount
	var rm rawMount
	if err := value.Decode(&rm); err != nil {
		return err
	}
	*m = Mount(rm)
	return nil
}

// NetworkConfig defines a network interface configuration.
type NetworkConfig struct {
	Name   string `yaml:"name"`             // Defaults to eth0
	IPv4   string `yaml:"ipv4,omitempty"`   // e.g., 10.0.0.10
	Parent string `yaml:"parent,omitempty"` // Defaults to lxdbr0
}

// PortConfig models one published host -> instance port (issue #11). Each entry
// compiles to a native LXD/Incus proxy device named proxy-<name>.
type PortConfig struct {
	Name    string `yaml:"name" json:"name"`
	Listen  string `yaml:"listen" json:"listen"`   // canonical "<ip>:<port>" (IPv6 bracketed)
	Connect string `yaml:"connect" json:"connect"` // canonical
	Proto   string `yaml:"proto" json:"proto"`     // materialized "tcp"|"udp"
	NAT     bool   `yaml:"nat" json:"nat"`         // materialized; no omitempty (false must marshal)
}

// PortNameRegexp constrains port names to valid device names on both daemons.
// Incus requires device names to start and end with an alphanumeric character.
const PortNameRegexp = `^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$`

// String renders a port for human-readable plan/diff output.
func (p PortConfig) String() string {
	nat := ""
	if p.NAT {
		nat = " (nat)"
	}
	return fmt.Sprintf("%s %s -> %s%s", p.Proto, p.Listen, p.Connect, nat)
}

// SocketConfig models one Unix-domain socket proxy (issue #17). Each entry
// compiles to a native LXD/Incus proxy device named socket-<name>; the device
// is also stamped with the sockets namespace marker so it can never be claimed
// by the TCP/UDP ports reconciler.
type SocketConfig struct {
	Name    string     `yaml:"name" json:"name"`
	Listen  string     `yaml:"listen" json:"listen"`   // canonical "unix:<abs path>"
	Connect string     `yaml:"connect" json:"connect"` // canonical "unix:<abs path>"
	Bind    string     `yaml:"bind" json:"bind"`       // materialized "host"|"instance"
	UID     *int       `yaml:"uid,omitempty" json:"uid,omitempty"`
	GID     *int       `yaml:"gid,omitempty" json:"gid,omitempty"`
	Mode    SocketMode `yaml:"mode,omitempty" json:"mode,omitempty"` // canonical octal "0660"
}

// SocketNameRegexp constrains socket names to valid device names on both
// daemons (the same rule as PortNameRegexp): names must start and end with an
// alphanumeric character.
const SocketNameRegexp = `^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$`

// SocketMode is a Unix-socket file mode. It accepts either a quoted octal
// string ("0660") or a YAML integer (0660) so unquoted authoring does not fail
// in the YAML decoder; the loader canonicalizes it to a quoted octal string.
type SocketMode string

// UnmarshalYAML preserves the raw scalar spelling so "660", "0660" and 0660
// are all normalized identically by LoadConfig (sockets.ParseMode is
// authoritative).
func (m *SocketMode) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind != yaml.ScalarNode {
		return fmt.Errorf("mode must be a scalar octal file mode (for example \"0660\")")
	}
	*m = SocketMode(strings.TrimSpace(value.Value))
	return nil
}

// String renders a socket proxy for human-readable plan/diff output.
func (s SocketConfig) String() string {
	details := []string{"bind=" + s.Bind}
	if s.UID != nil {
		details = append(details, "uid="+strconv.Itoa(*s.UID))
	}
	if s.GID != nil {
		details = append(details, "gid="+strconv.Itoa(*s.GID))
	}
	if s.Mode != "" {
		details = append(details, "mode="+string(s.Mode))
	}
	return fmt.Sprintf("%s -> %s (%s)", s.Listen, s.Connect, strings.Join(details, ", "))
}

// DiskConfig models an additional managed storage disk (VMs only). The two
// orthogonal axes — mode (filesystem vs block, by Path) and ownership (managed
// vs external, by Source) — are documented in STORAGE-SPEC.md §3.
type DiskConfig struct {
	Name     string `yaml:"name"`
	Status   string `yaml:"status,omitempty"` // "present" (default) | "absent"
	Attach   *bool  `yaml:"attach,omitempty"` // true (default) | false (disks only)
	Size     string `yaml:"size,omitempty"`
	Pool     string `yaml:"pool,omitempty"`
	Path     string `yaml:"path,omitempty"`
	Source   string `yaml:"source,omitempty"`
	Readonly bool   `yaml:"readonly,omitempty"`
	Bus      string `yaml:"bus,omitempty"`
	Managed  bool   `yaml:"-" json:"-"`
}

// VSwitchConfig models a managed virtual switch (fleet-scoped).
type VSwitchConfig struct {
	Name       string            `yaml:"name"`
	Status     string            `yaml:"status,omitempty"` // "present" (default) | "absent"
	Type       string            `yaml:"type,omitempty"`   // "" = "bridge" | "ovn"
	Parent     string            `yaml:"parent,omitempty"` // Uplink parent network for OVN (e.g. "lxdbr0")
	Driver     string            `yaml:"driver,omitempty"` // "" = "native" (bridge.driver)
	IPv4       string            `yaml:"ipv4,omitempty"`
	IPv6       string            `yaml:"ipv6,omitempty"` // "" = "none"
	NAT        *bool             `yaml:"nat,omitempty"`  // nil = true
	Group      string            `yaml:"group,omitempty"`
	Internet   *bool             `yaml:"internet,omitempty"`    // nil = true
	MTU        int               `yaml:"mtu,omitempty"`         // Maps to bridge.mtu on OVN
	Config     map[string]string `yaml:"config,omitempty"`      // Backend passthrough options
	HostAccess bool              `yaml:"host_access,omitempty"` // ingress allow from the vswitch gateway
	// Member homes a segment on one cluster member (issue #45). Incus/LXD
	// cannot create a member-local managed network (a --target create only
	// stages a pending, unusable definition), so lxm keeps the network
	// cluster-wide and installs managed override routes on every *other*
	// member pointing the subnet at this member (NETWORK-SPEC §8.7,
	// ROUTES-SPEC §6).
	Member string `yaml:"member,omitempty"`
	// Via optionally pins the IPv4 underlay address other members use as the
	// next hop for this segment's derived routes. It overrides the address
	// derived from hosts: or the cluster member URL, which is useful when the
	// home member is local or its API URL is not the routing underlay.
	Via string `yaml:"via,omitempty"`
}

func (v *VSwitchConfig) EffectiveType() string {
	if v.Type == "" {
		return "bridge"
	}
	return v.Type
}

func (v *VSwitchConfig) EffectiveParent() string {
	return v.Parent
}

// NetworkPolicyRule models one inter-group allowance.
type NetworkPolicyRule struct {
	From      string `yaml:"from"`
	To        string `yaml:"to"`
	Direction string `yaml:"direction,omitempty"` // "" = "both"
}

// IngressAllowRule models one external-source ingress allowance into a group.
type IngressAllowRule struct {
	To       string   `yaml:"to"`
	Source   string   `yaml:"source"`
	Protocol string   `yaml:"protocol,omitempty"` // "" = "tcp"
	Ports    []string `yaml:"ports,omitempty"`    // empty = all ports
}

// EgressAllowRule models one scoped external-egress allowance from a group
// (issue #75), the symmetric counterpart of IngressAllowRule. It is meaningful
// for internet: false groups; internet: true groups already allow all egress.
type EgressAllowRule struct {
	From        string   `yaml:"from"`
	Destination string   `yaml:"destination"`
	Protocol    string   `yaml:"protocol,omitempty"` // "" = "tcp"
	Ports       []string `yaml:"ports,omitempty"`    // empty = all ports
}

// NetworkPolicy is a fleet-scoped, group-based traffic policy.
type NetworkPolicy struct {
	InternalCIDRs []string            `yaml:"internal_cidrs,omitempty"`
	Allow         []NetworkPolicyRule `yaml:"allow"`
	IngressAllow  []IngressAllowRule  `yaml:"ingress_allow,omitempty"`
	EgressAllow   []EgressAllowRule   `yaml:"egress_allow,omitempty"`
}

// Recipes is the authoring surface for recipes. It normalizes string, root:,
// run_as, and legacy scripts-only forms into canonical RecipeGroups.
//
//	recipes:
//	  - recipes/bootstrap.sh          # string shorthand  -> run_as root
//	  - root: [recipes/setup.sh]      # root shorthand     -> run_as root
//	  - run_as: dev                   # object form
//	    scripts: [recipes/user.sh]
//	  - scripts: [recipes/legacy.sh]  # v1-compat scripts-only -> run_as root
type Recipes []RecipeGroup

// runnableScript reports whether a script entry is a real script rather than
// an empty or comment-only line. It mirrors the migrator's Transform 8
// hasScripts check so the loader and compiler agree on what counts as an
// empty recipe group.
func runnableScript(script string) bool {
	clean := strings.TrimSpace(script)
	return clean != "" && !strings.HasPrefix(clean, "#")
}

// UnmarshalYAML implements custom unmarshaling for Recipes so string and root:
// shorthands and legacy scripts-only groups decode into canonical RecipeGroups.
func (rs *Recipes) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind != yaml.SequenceNode {
		return fmt.Errorf("recipes must be a list, got %s", nodeKindName(value.Kind))
	}
	var out []RecipeGroup
	for _, elem := range value.Content {
		if elem.Kind == yaml.AliasNode {
			if elem.Alias == nil {
				return fmt.Errorf("recipe group references a missing YAML anchor")
			}
			elem = elem.Alias
		}
		var rg RecipeGroup
		switch elem.Kind {
		case yaml.ScalarNode:
			if !runnableScript(elem.Value) {
				continue // empty/comment-only shorthand: pruned like Transform 8
			}
			rg = RecipeGroup{RunAs: "root", Scripts: []string{elem.Value}}
		case yaml.MappingNode:
			runAs := "root"
			rerun := ""
			var scripts, rootScripts []string
			for i := 0; i+1 < len(elem.Content); i += 2 {
				switch elem.Content[i].Value {
				case "run_as", "run-as":
					if err := elem.Content[i+1].Decode(&runAs); err != nil {
						return err
					}
				case "rerun":
					if err := elem.Content[i+1].Decode(&rerun); err != nil {
						return err
					}
				case "scripts":
					if err := elem.Content[i+1].Decode(&scripts); err != nil {
						return err
					}
				case "root":
					if err := elem.Content[i+1].Decode(&rootScripts); err != nil {
						return err
					}
				}
			}
			if !validRecipeRerun(rerun) {
				return fmt.Errorf("recipe group rerun %q: expected %q or %q", rerun, RecipeRerunOnChange, RecipeRerunAlways)
			}
			rg = RecipeGroup{RunAs: runAs, Scripts: filterRunnableScriptList(append(scripts, rootScripts...)), Rerun: rerun}
			if !hasRunnableScript(rg.Scripts) {
				continue // empty/comment-only group: pruned like Transform 8
			}
		default:
			return fmt.Errorf("recipe group must be a script path or an object, got %s", nodeKindName(elem.Kind))
		}
		out = append(out, rg)
	}
	*rs = out
	return nil
}

// Recipe rerun policies. The empty string means "unset" and behaves like
// on_change; canonicalising an unset policy is the responsibility of the
// config author (the resolved schema keeps it optional for byte-compatible
// compile output).
const (
	RecipeRerunOnChange = "on_change"
	RecipeRerunAlways   = "always"
)

// validRecipeRerun reports whether value is an accepted rerun policy.
func validRecipeRerun(value string) bool {
	switch value {
	case "", RecipeRerunOnChange, RecipeRerunAlways:
		return true
	}
	return false
}

func hasRunnableScript(scripts []string) bool {
	for _, s := range scripts {
		if runnableScript(s) {
			return true
		}
	}
	return false
}

// filterRunnableScriptList drops empty/comment-only entries from a script
// list, mirroring the migrator's compiled-output filtering so load and
// compile agree on what is kept.
func filterRunnableScriptList(scripts []string) []string {
	var kept []string
	for _, s := range scripts {
		if runnableScript(s) {
			kept = append(kept, s)
		}
	}
	return kept
}

// RecipeGroup defines a set of scripts to execute as a specific user.
type RecipeGroup struct {
	RunAs   string   `yaml:"run_as"`
	Scripts []string `yaml:"scripts"`
	// Rerun is the rerun policy for this group: "" (unset = on_change),
	// "on_change", or "always" (the explicit opt-out of digest idempotency for
	// genuinely imperative scripts).
	Rerun string `yaml:"rerun,omitempty"`
}

// RerunAlways reports whether the group opts out of change detection and
// re-runs on every apply.
func (rg RecipeGroup) RerunAlways() bool {
	return rg.Rerun == RecipeRerunAlways
}

// RecipeHashKey returns a path-qualified key for recipe idempotency tracking.
func RecipeHashKey(scriptPath, metadataName string) string {
	if metadataName != "" {
		return "user.lxm.recipe." + metadataName + ".hash"
	}
	clean := filepath.Clean(scriptPath)
	clean = strings.TrimPrefix(clean, "./")
	clean = strings.ReplaceAll(clean, "/", "_")
	clean = strings.ReplaceAll(clean, ".", "_")
	clean = strings.ReplaceAll(clean, "-", "_")
	return "user.lxm.recipe." + clean + ".hash"
}

// Validate checks that the config is valid before acting on it.
func (conf *Config) Validate(configBaseDir string) error {
	if configBaseDir == "" {
		configBaseDir = conf.ConfigBaseDir
	}
	if err := ResolveVolumeMounts(conf); err != nil {
		return err
	}

	if conf.Base {
		if conf.Name != "" {
			return fmt.Errorf("base config must not have a name (got %q)", conf.Name)
		}
		if conf.Image != "" {
			return fmt.Errorf("base config must not have an image (got %q)", conf.Image)
		}
		return conf.validateCommon(configBaseDir)
	}

	if conf.Name == "" {
		if conf.declaresFleetScopedState() {
			return fmt.Errorf("name must be specified in config or via --name flag: this manifest declares fleet-scoped network state but no instance — mark it 'base: true' and include it from an instance manifest")
		}
		return fmt.Errorf("name must be specified in config or via --name flag")
	}

	if conf.Status == "" {
		conf.Status = "present"
	}

	if conf.Status != "present" && conf.Status != "absent" {
		return fmt.Errorf("status must be 'present' or 'absent', got %q", conf.Status)
	}

	if conf.Status == "present" && conf.Image == "" {
		if conf.declaresFleetScopedState() {
			return fmt.Errorf("image must be specified when status is 'present': this manifest declares fleet-scoped state (vswitches/network_policy/ovs/hosts/host_routes/assertions) but no image — did you mean to mark it 'base: true' and include it from an instance manifest?")
		}
		return fmt.Errorf("image must be specified when status is 'present'")
	}

	if conf.Status == "absent" && conf.State != "" {
		return fmt.Errorf("state cannot be specified when status is 'absent'")
	}

	return conf.validateCommon(configBaseDir)
}

// declaresFleetScopedState reports whether a manifest carries only fleet-scoped
// declarations (no instance identity). It drives the base-manifest
// discoverability hints (issue #24).
func (conf *Config) declaresFleetScopedState() bool {
	if conf == nil {
		return false
	}
	return len(conf.VSwitches) > 0 || conf.NetworkPolicy != nil || conf.Ovs != nil ||
		len(conf.Hosts) > 0 || conf.HostRoutes != nil ||
		len(conf.Assertions) > 0 || conf.Routing != nil || len(conf.Volumes) > 0
}

func (conf *Config) validateCommon(configBaseDir string) error {
	if conf.User == "" {
		conf.User = "ubuntu"
	}
	if err := validateVolumeRegistry(conf.Volumes); err != nil {
		return err
	}
	if len(conf.Devices) > 0 && conf.Type == "virtual-machine" {
		return fmt.Errorf("devices: unix-char/unix-block passthrough is only supported for containers (instance %q is a virtual machine)", conf.Name)
	}
	if err := validateDevices(conf.Devices); err != nil {
		return err
	}
	mountPaths := make(map[string]string, len(conf.Mounts))
	for i := range conf.Mounts {
		mountPaths[filepath.Clean(conf.Mounts[i].Path)] = fmt.Sprintf("mount %d", i)
	}
	for i := range conf.Devices {
		clean := filepath.Clean(conf.Devices[i].Path)
		if owner, ok := mountPaths[clean]; ok {
			return fmt.Errorf("device %q shares container path %q with %s", conf.Devices[i].Name, clean, owner)
		}
	}
	if err := validateProviderConfig(conf.Config); err != nil {
		return err
	}

	for i := range conf.Mounts {
		m := &conf.Mounts[i]
		if m.Source == "" && m.Volume != "" && conf.Status == "absent" {
			continue // unresolvable deletion reference; not used (issue #60 review)
		}
		if m.Source == "" || m.Path == "" {
			return fmt.Errorf("mount %d: source and path are required", i)
		}
		if strings.HasPrefix(m.Source, "~/") || m.Source == "~" {
			home, err := os.UserHomeDir()
			if err == nil {
				m.SourceTilde = true
				if rest, ok := strings.CutPrefix(m.Source, "~/"); ok {
					m.Source = filepath.Join(home, rest)
				} else {
					m.Source = home
				}
			}
		}

		cleanPath := filepath.Clean(m.Path)
		if cleanPath == "/" || cleanPath == "/proc" || cleanPath == "/sys" || cleanPath == "/dev" {
			return fmt.Errorf("mount %d: invalid instance destination path %q", i, m.Path)
		}

		if !filepath.IsAbs(m.Source) {
			return fmt.Errorf("mount %d: source path %q must be absolute", i, m.Source)
		}
		if !filepath.IsAbs(m.Path) {
			return fmt.Errorf("mount %d: instance destination path %q must be absolute", i, m.Path)
		}
	}

	if conf.CloudInitFile != "" {
		p := conf.CloudInitFile
		if !filepath.IsAbs(p) && configBaseDir != "" {
			p = filepath.Join(configBaseDir, p)
		}
		if _, err := os.Stat(p); err != nil {
			return fmt.Errorf("cloud-init file %q does not exist: %w", p, err)
		}
	}

	for i, n := range conf.Networks {
		if n.IPv4 != "" && net.ParseIP(n.IPv4) == nil {
			return fmt.Errorf("network %d: invalid IPv4 address %q", i, n.IPv4)
		}
	}

	if err := conf.validateVSwitches(); err != nil {
		return err
	}

	if err := NormalizeOvs(conf.Ovs, conf.Hosts); err != nil {
		return err
	}
	if err := ValidateHosts(conf.Hosts); err != nil {
		return err
	}
	if conf.Ovs != nil {
		if err := ValidateHostTransportConflicts(conf.Hosts, conf.Ovs.Hosts); err != nil {
			return err
		}
	}
	if err := NormalizeHostRoutes(conf.HostRoutes); err != nil {
		return err
	}

	if err := ValidateRouting(conf.Name, conf.Routing); err != nil {
		return err
	}

	for i := range conf.Assertions {
		if err := ValidateAssertion(&conf.Assertions[i]); err != nil {
			return err
		}
	}

	if conf.Image != "" {
		if err := ValidateImageRef(conf.Image); err != nil {
			return err
		}
	}

	if err := conf.validatePorts(); err != nil {
		return err
	}

	if err := conf.validateSockets(); err != nil {
		return err
	}

	return nil
}

// ValidateMountSources checks that every filesystem mount source exists on the
// machine that will host the instance. The caller supplies check because the
// placement host is not necessarily the machine running lxm (issue #53):
// cluster members can carry the source while the controller does not. Callers
// must only invoke this when the placement host is known to be local; the
// placement decision and the "not validated" warning live in cmd/lxm.
func (conf *Config) ValidateMountSources(check func(source string) error) error {
	if conf == nil || check == nil {
		return nil
	}
	for i := range conf.Mounts {
		source := conf.Mounts[i].Source
		if source == "" {
			continue // structural validation reports the missing field
		}
		if err := check(source); err != nil {
			return fmt.Errorf("mount %d: source path %q does not exist on the placement host: %w", i, source, err)
		}
	}
	return nil
}

// ValidatePostMerge checks constraints that only make sense after config resolution.
func ValidatePostMerge(conf *Config) error {
	// Union of mount and filesystem-disk destination paths must be unique
	// (STORAGE-SPEC §7.2): LXD rejects duplicate device paths, and silently
	// shadowing one with the other would be a correctness hazard.
	seenPaths := make(map[string]string) // cleaned path -> origin
	for _, m := range conf.Mounts {
		cleanP := filepath.Clean(m.Path)
		if origin, exists := seenPaths[cleanP]; exists {
			return fmt.Errorf("duplicate mount path %q (defined in %s and mounts)", m.Path, origin)
		}
		seenPaths[cleanP] = "mounts"
	}
	for _, d := range conf.Disks {
		if d.Path == "" || d.Status == "absent" {
			continue
		}
		cleanP := filepath.Clean(d.Path)
		if origin, exists := seenPaths[cleanP]; exists {
			return fmt.Errorf("duplicate mount path %q (defined in %s and disk %q)", d.Path, origin, d.Name)
		}
		seenPaths[cleanP] = fmt.Sprintf("disk %q", d.Name)
	}

	seenNetworks := make(map[string]bool)
	for i, n := range conf.Networks {
		name := n.Name
		if name == "" {
			name = "eth0"
		}
		if seenNetworks[name] {
			return fmt.Errorf("duplicate network name %q (network %d)", name, i)
		}
		seenNetworks[name] = true
	}

	// Recipe rerun policies are validated here as well as in the YAML loader so
	// programmatically constructed configs fail at load time, not at plan time
	// with a confusing "always" vs "on_change" typo.
	for i, rg := range conf.Recipes {
		if !validRecipeRerun(rg.Rerun) {
			return fmt.Errorf("recipe group %d: rerun %q: expected %q or %q", i, rg.Rerun, RecipeRerunOnChange, RecipeRerunAlways)
		}
	}

	seenDisks := make(map[string]bool)
	for i, d := range conf.Disks {
		if d.Name == "" {
			return fmt.Errorf("disk %d: name is required", i)
		}
		if d.Name == "root" {
			return fmt.Errorf("disk %d: name %q is reserved for the root volume", i, d.Name)
		}
		if seenDisks[d.Name] {
			return fmt.Errorf("duplicate disk name %q (disk %d)", d.Name, i)
		}
		seenDisks[d.Name] = true
	}

	seenPorts := make(map[string]bool)
	for i, p := range conf.Ports {
		if p.Name == "" {
			return fmt.Errorf("port %d: name is required", i)
		}
		if !portNameRe.MatchString(p.Name) {
			return fmt.Errorf("port %q: name must match %s", p.Name, PortNameRegexp)
		}
		if seenPorts[p.Name] {
			return fmt.Errorf("duplicate port name %q (port %d)", p.Name, i)
		}
		seenPorts[p.Name] = true
	}

	seenSockets := make(map[string]bool)
	for i, sock := range conf.Sockets {
		if sock.Name == "" {
			return fmt.Errorf("socket %d: name is required", i)
		}
		if !socketNameRe.MatchString(sock.Name) {
			return fmt.Errorf("socket %q: name must match %s", sock.Name, SocketNameRegexp)
		}
		if seenSockets[sock.Name] {
			return fmt.Errorf("duplicate socket name %q (socket %d)", sock.Name, i)
		}
		seenSockets[sock.Name] = true
	}

	// image_remotes validation + canonicalization (§7.2): every value must be
	// a valid https (or loopback http) URL with a non-empty host, and every
	// key must match the remote-name charset (CUE enforces it as the
	// resolved-form contract; validateImageRemoteNames gives the precise
	// message, since CUE's _|_ error does not name the key). Values are
	// canonicalized in place so the fleet-union conflict check and resolution
	// both operate on a stable canonical form.
	if err := validateImageRemoteNames(conf.ImageRemotes); err != nil {
		return err
	}
	for name, raw := range conf.ImageRemotes {
		canon, err := CanonicalizeImageRemoteURL(name, raw)
		if err != nil {
			return err
		}
		conf.ImageRemotes[name] = canon
	}

	if conf.Provider != "" && conf.Provider != "incus" && conf.Provider != "lxd" && conf.Provider != "auto" {
		return fmt.Errorf("invalid provider %q: must be 'incus', 'lxd', or 'auto'", conf.Provider)
	}

	// Validate manifest-declared remotes applicability and mutual exclusivity.
	// Validation is layered across:
	// 1. CUE (#RemoteObjAuthoring): structural schema constraint forbidding
	//    server_certificate and server_fingerprint when insecure: true.
	// 2. Go (ValidatePostMerge): semantic manifest validation catching invalid
	//    provider names, UNIX socket pinning, and insecure mutual exclusivity.
	//    (Cryptographic checks like PEM parsing, fingerprint matching, and HTTPS
	//    scheme probe are deferred to runtime ResolveDriver).
	// 3. Runtime (ResolveDriver): TLS probe, fingerprint verification, and SDK connect.
	for name, rem := range conf.Remotes {
		if rem.Address == "" {
			return fmt.Errorf("remote %q: address is required", name)
		}
		if rem.Provider != "" && rem.Provider != "incus" && rem.Provider != "lxd" && rem.Provider != "auto" {
			return fmt.Errorf("remote %q: invalid provider %q (must be 'incus', 'lxd', or 'auto')", name, rem.Provider)
		}
		u, parseErr := url.Parse(rem.Address)
		isUnix := (parseErr == nil && u.Scheme == "unix") || strings.HasPrefix(rem.Address, "/") || rem.Protocol == "unix"
		if isUnix && (rem.ServerCertificate != "" || rem.ServerFingerprint != "") {
			return fmt.Errorf("remote %q: server_certificate and server_fingerprint cannot be used with a UNIX socket endpoint", name)
		}
		if rem.Insecure && (rem.ServerCertificate != "" || rem.ServerFingerprint != "") {
			return fmt.Errorf("remote %q: contradictory configuration: insecure: true cannot be combined with certificate or fingerprint pinning (remove server_certificate/server_fingerprint from manifest remotes)", name)
		}
	}

	return nil
}

// ResolveCloudInit reads and deep-merges cloud-init data from the Config.
func (conf *Config) ResolveCloudInit(configBaseDir string) (string, error) {
	if configBaseDir == "" {
		configBaseDir = conf.ConfigBaseDir
	}

	var merged map[string]any

	for _, inc := range conf.CloudInitInclude {
		incPath := inc
		if !filepath.IsAbs(incPath) && configBaseDir != "" {
			incPath = filepath.Join(configBaseDir, incPath)
		}
		data, err := os.ReadFile(incPath)
		if err != nil {
			return "", fmt.Errorf("reading cloud-init-include %q: %w", incPath, err)
		}
		if err := mergeYAMLData(&merged, data); err != nil {
			return "", fmt.Errorf("merging cloud-init-include %q: %w", incPath, err)
		}
	}

	var localData []byte
	if conf.CloudInitFile != "" {
		p := conf.CloudInitFile
		if !filepath.IsAbs(p) && configBaseDir != "" {
			p = filepath.Join(configBaseDir, p)
		}
		var err error
		localData, err = os.ReadFile(p)
		if err != nil {
			return "", fmt.Errorf("reading cloud-init-file %q: %w", p, err)
		}
	} else if conf.CloudInit != "" {
		localData = []byte(conf.CloudInit)
	}

	if len(localData) > 0 {
		if err := mergeYAMLData(&merged, localData); err != nil {
			return "", fmt.Errorf("merging local cloud-init: %w", err)
		}
	}

	if merged == nil {
		if conf.User == "" {
			return "", nil
		}
		merged = make(map[string]any)
	}

	if conf.User != "" {
		injectUserConfig(conf, merged)
	}

	out, err := yaml.Marshal(merged)
	if err != nil {
		return "", fmt.Errorf("marshaling merged cloud-init: %w", err)
	}

	result := "#cloud-config\n" + string(out)
	return result, nil
}

func injectUserConfig(conf *Config, merged map[string]any) {
	user := conf.User
	userEntry := map[string]any{
		"name":   user,
		"groups": "sudo",
		"shell":  "/bin/bash",
	}

	if conf.Sudo {
		userEntry["sudo"] = []any{"ALL=(ALL) NOPASSWD:ALL"}
	}

	if len(conf.SSHKeys) > 0 {
		userEntry["ssh_authorized_keys"] = conf.SSHKeys
	} else if conf.InjectSSHKeys {
		if keys := DiscoverHostPublicKeys(); len(keys) > 0 {
			userEntry["ssh_authorized_keys"] = keys
		}
	}

	if existing, ok := merged["users"]; ok {
		if existingList, ok := existing.([]any); ok {
			merged["users"] = append(existingList, userEntry)
		}
	} else {
		merged["users"] = []any{"default", userEntry}
	}

	envFile := map[string]any{
		"path":        "/etc/profile.d/lxm-env.sh",
		"permissions": "0644",
		"content":     fmt.Sprintf("export LXM_USER=%s\n", user),
	}

	if existing, ok := merged["write_files"]; ok {
		if existingList, ok := existing.([]any); ok {
			merged["write_files"] = append(existingList, envFile)
		}
	} else {
		merged["write_files"] = []any{envFile}
	}
}

func DiscoverHostPublicKeys() []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}

	sshDir := filepath.Join(home, ".ssh")
	files, err := os.ReadDir(sshDir)
	if err != nil {
		return nil
	}

	var keys []string
	for _, f := range files {
		if strings.HasSuffix(f.Name(), ".pub") {
			data, err := os.ReadFile(filepath.Join(sshDir, f.Name()))
			if err == nil {
				keys = append(keys, strings.TrimSpace(string(data)))
			}
		}
	}
	return keys
}

func DiscoverHostPrivateKeys() []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}

	sshDir := filepath.Join(home, ".ssh")
	files, err := os.ReadDir(sshDir)
	if err != nil {
		return nil
	}

	var keys []string
	for _, f := range files {
		if strings.HasSuffix(f.Name(), ".pub") {
			privKey, _ := strings.CutSuffix(f.Name(), ".pub")
			privPath := filepath.Join(sshDir, privKey)
			if _, err := os.Stat(privPath); err == nil {
				keys = append(keys, privPath)
			}
		}
	}
	return keys
}

func mergeYAMLData(dst *map[string]any, srcData []byte) error {
	strData := strings.TrimPrefix(string(srcData), "#cloud-config")

	var src map[string]any
	if err := yaml.Unmarshal([]byte(strData), &src); err != nil {
		return err
	}

	if *dst == nil {
		*dst = src
		return nil
	}

	mergedVal := deepMerge(*dst, src)
	if merged, ok := mergedVal.(map[string]any); ok {
		*dst = merged
		return nil
	}
	return fmt.Errorf("unexpected merged config type %T", mergedVal)
}

func deepMerge(dst, src any) any {
	switch dstTyped := dst.(type) {
	case map[string]any:
		srcTyped, ok := src.(map[string]any)
		if !ok {
			return src
		}
		out := make(map[string]any)
		for k, v := range dstTyped {
			out[k] = v
		}
		for k, v := range srcTyped {
			if existing, found := out[k]; found {
				out[k] = deepMerge(existing, v)
			} else {
				out[k] = v
			}
		}
		return out
	case []any:
		srcTyped, ok := src.([]any)
		if !ok {
			return src
		}
		return append(dstTyped, srcTyped...)
	default:
		if isZeroValue(src) {
			return dst
		}
		return src
	}
}

func isZeroValue(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	if !rv.IsValid() {
		return true
	}
	return rv.IsZero()
}

func isPresent(c *Config, fieldName string, val any) bool {
	if c == nil {
		return false
	}
	if c.presence != nil {
		return c.presence[fieldName]
	}
	return !isZeroValue(val)
}

// MergeConfigs merges two Config structs using presence-wins scalar & recursive struct rules (D5).
func MergeConfigs(base, overlay *Config) (*Config, error) {
	if base == nil {
		return overlay, nil
	}
	if overlay == nil {
		return base, nil
	}

	res := &Config{
		WaitPolicy:    base.WaitPolicy,
		ConfigBaseDir: base.ConfigBaseDir,
		ConfigFile:    base.ConfigFile,
		presence:      make(map[string]bool),
	}
	if overlay.ConfigBaseDir != "" {
		res.ConfigBaseDir = overlay.ConfigBaseDir
	}
	if overlay.ConfigFile != "" {
		res.ConfigFile = overlay.ConfigFile
	}

	res.WaitPolicy.Presence = make(map[string]bool)
	for k, v := range base.WaitPolicy.Presence {
		res.WaitPolicy.Presence[k] = v
	}

	if base.presence != nil {
		for k, v := range base.presence {
			res.presence[k] = v
		}
	}
	if overlay.presence != nil {
		for k, v := range overlay.presence {
			res.presence[k] = v
		}
	}

	// Support v1-compat legacy wait_config tag
	effectiveOverlayWait := overlay.WaitPolicy
	if overlay.LegacyWaitPolicy != nil {
		effectiveOverlayWait = *overlay.LegacyWaitPolicy
	}

	// Recursive struct merge for WaitPolicy
	if isPresent(overlay, "wait", effectiveOverlayWait) || isPresent(overlay, "wait_config", effectiveOverlayWait) || len(effectiveOverlayWait.Presence) > 0 {
		if effectiveOverlayWait.Presence != nil {
			if effectiveOverlayWait.Presence["agent"] {
				res.WaitPolicy.Agent = effectiveOverlayWait.Agent
				res.WaitPolicy.Presence["agent"] = true
			}
			if effectiveOverlayWait.Presence["cloud_init"] {
				res.WaitPolicy.CloudInit = effectiveOverlayWait.CloudInit
				res.WaitPolicy.Presence["cloud_init"] = true
			}
			if effectiveOverlayWait.Presence["network"] {
				res.WaitPolicy.Network = effectiveOverlayWait.Network
				res.WaitPolicy.Presence["network"] = true
			}
			if effectiveOverlayWait.Presence["exec"] {
				res.WaitPolicy.Exec = effectiveOverlayWait.Exec
				res.WaitPolicy.Presence["exec"] = true
			}
			if effectiveOverlayWait.Presence["poll"] {
				res.WaitPolicy.Poll = effectiveOverlayWait.Poll
				res.WaitPolicy.Presence["poll"] = true
			}
			if effectiveOverlayWait.Presence["required"] {
				res.WaitPolicy.Required = effectiveOverlayWait.Required
				res.WaitPolicy.Presence["required"] = true
			}
		}
	}

	// Presence-wins scalar merge
	if isPresent(overlay, "type", overlay.Type) {
		res.Type = overlay.Type
	} else {
		res.Type = base.Type
	}

	// Recursive struct merge for Limits
	if base.Limits != nil || overlay.Limits != nil {
		res.Limits = &LimitsConfig{Presence: make(map[string]bool)}
		if base.Limits != nil {
			res.Limits.CPU = base.Limits.CPU
			res.Limits.Memory = base.Limits.Memory
			res.Limits.Disk = base.Limits.Disk
			for k, v := range base.Limits.Presence {
				res.Limits.Presence[k] = v
			}
		}
		if overlay.Limits != nil {
			if overlay.Limits.Presence["cpu"] {
				res.Limits.CPU = overlay.Limits.CPU
				res.Limits.Presence["cpu"] = true
			}
			if overlay.Limits.Presence["memory"] {
				res.Limits.Memory = overlay.Limits.Memory
				res.Limits.Presence["memory"] = true
			}
			if overlay.Limits.Presence["disk"] {
				res.Limits.Disk = overlay.Limits.Disk
				res.Limits.Presence["disk"] = true
			}
		}
	}

	// Recursive struct merge for VM
	if base.VM != nil || overlay.VM != nil {
		res.VM = &VMConfig{Presence: make(map[string]bool)}
		if base.VM != nil {
			res.VM.SecureBoot = base.VM.SecureBoot
			res.VM.BootMode = base.VM.BootMode
			res.VM.Hugepages = base.VM.Hugepages
			res.VM.RawQEMU = base.VM.RawQEMU
			for k, v := range base.VM.Presence {
				res.VM.Presence[k] = v
			}
		}
		if overlay.VM != nil {
			if overlay.VM.Presence["secureboot"] {
				res.VM.SecureBoot = overlay.VM.SecureBoot
				res.VM.Presence["secureboot"] = true
			}
			if overlay.VM.Presence["boot_mode"] {
				res.VM.BootMode = overlay.VM.BootMode
				res.VM.Presence["boot_mode"] = true
			}
			if overlay.VM.Presence["hugepages"] {
				res.VM.Hugepages = overlay.VM.Hugepages
				res.VM.Presence["hugepages"] = true
			}
			if overlay.VM.Presence["raw_qemu"] {
				res.VM.RawQEMU = overlay.VM.RawQEMU
				res.VM.Presence["raw_qemu"] = true
			}
		}
	}

	// Presence-wins scalar merge
	if isPresent(overlay, "name", overlay.Name) {
		res.Name = overlay.Name
	} else {
		res.Name = base.Name
	}

	if isPresent(overlay, "schema", overlay.Schema) {
		res.Schema = overlay.Schema
	} else {
		res.Schema = base.Schema
	}

	if isPresent(overlay, "status", overlay.Status) {
		res.Status = overlay.Status
	} else {
		res.Status = base.Status
	}

	if isPresent(overlay, "state", overlay.State) {
		res.State = overlay.State
	} else {
		res.State = base.State
	}

	if isPresent(overlay, "provider", overlay.Provider) {
		res.Provider = overlay.Provider
	} else {
		res.Provider = base.Provider
	}

	if isPresent(overlay, "remote", overlay.Remote) {
		res.Remote = overlay.Remote
	} else {
		res.Remote = base.Remote
	}

	if isPresent(overlay, "target", overlay.Target) {
		res.Target = overlay.Target
	} else {
		res.Target = base.Target
	}

	if isPresent(overlay, "project", overlay.Project) {
		res.Project = overlay.Project
	} else {
		res.Project = base.Project
	}

	if len(base.Remotes) > 0 || len(overlay.Remotes) > 0 {
		res.Remotes = maps.Clone(base.Remotes)
		if res.Remotes == nil {
			res.Remotes = make(map[string]RemoteConfig, len(overlay.Remotes))
		}
		maps.Copy(res.Remotes, overlay.Remotes)
	}

	if isPresent(overlay, "image", overlay.Image) {
		res.Image = overlay.Image
	} else {
		res.Image = base.Image
	}

	if isPresent(overlay, "user", overlay.User) {
		res.User = overlay.User
	} else {
		res.User = base.User
	}

	if isPresent(overlay, "cloud-init", overlay.CloudInit) {
		res.CloudInit = overlay.CloudInit
	} else {
		res.CloudInit = base.CloudInit
	}

	if isPresent(overlay, "cloud-init-file", overlay.CloudInitFile) {
		res.CloudInitFile = overlay.CloudInitFile
	} else {
		res.CloudInitFile = base.CloudInitFile
	}

	if isPresent(overlay, "network-config", overlay.NetworkConfig) {
		res.NetworkConfig = overlay.NetworkConfig
	} else {
		res.NetworkConfig = base.NetworkConfig
	}

	if isPresent(overlay, "include", overlay.Include) {
		res.Include = overlay.Include
	} else {
		res.Include = base.Include
	}

	if isPresent(overlay, "sudo", overlay.Sudo) {
		res.Sudo = overlay.Sudo
	} else {
		res.Sudo = base.Sudo
	}

	if isPresent(overlay, "inject_ssh_keys", overlay.InjectSSHKeys) {
		res.InjectSSHKeys = overlay.InjectSSHKeys
	} else {
		res.InjectSSHKeys = base.InjectSSHKeys
	}

	if isPresent(overlay, "ssh_keys", overlay.SSHKeys) {
		res.SSHKeys = overlay.SSHKeys
	} else {
		res.SSHKeys = base.SSHKeys
	}

	// Base metadata is file-level: merged config of base + leaf is NOT a base config (Base=false)
	if isPresent(overlay, "base", overlay.Base) {
		res.Base = overlay.Base
	} else {
		res.Base = false
	}

	// List merge: replace vs concat
	if overlay.Replace != nil && len(overlay.Replace.Mounts) > 0 {
		res.Mounts = overlay.Replace.Mounts
	} else {
		res.Mounts = append(append(Mounts(nil), base.Mounts...), overlay.Mounts...)
	}

	if overlay.Replace != nil && len(overlay.Replace.Networks) > 0 {
		res.Networks = overlay.Replace.Networks
	} else {
		res.Networks = append(append([]NetworkConfig(nil), base.Networks...), overlay.Networks...)
	}

	if overlay.Replace != nil && len(overlay.Replace.Disks) > 0 {
		res.Disks = overlay.Replace.Disks
	} else {
		res.Disks = mergeDisksByName(base.Disks, overlay.Disks)
	}

	// devices: name-identity merge within an include chain (whole-entry
	// replacement, like disks/ports), issue #59.
	if overlay.Replace != nil && len(overlay.Replace.Devices) > 0 {
		if err := validateDeviceLayer(overlay.Devices); err != nil {
			return nil, err
		}
		if err := validateDeviceLayer(overlay.Replace.Devices); err != nil {
			return nil, err
		}
		res.Devices = make([]DeviceConfig, len(overlay.Replace.Devices))
		for i := range overlay.Replace.Devices {
			res.Devices[i] = cloneDevice(overlay.Replace.Devices[i])
		}
	} else {
		merged, err := mergeDevicesByName(base.Devices, overlay.Devices)
		if err != nil {
			return nil, err
		}
		res.Devices = merged
	}

	// ports: name-identity merge within an include chain (whole-entry
	// replacement, like disks). Duplicate names are rejected per source layer
	// before merging; ValidatePostMerge alone cannot see them because the
	// merge collapses duplicates once an inherited layer exists.
	if overlay.Replace != nil && len(overlay.Replace.Ports) > 0 {
		// Validate the ignored local list too: a non-empty replace wins, but a
		// malformed/duplicate local ports list is still an authoring error.
		if err := validatePortLayer(overlay.Ports); err != nil {
			return nil, err
		}
		if err := validatePortLayer(overlay.Replace.Ports); err != nil {
			return nil, err
		}
		res.Ports = slices.Clone(overlay.Replace.Ports)
	} else {
		merged, err := mergePortsByName(base.Ports, overlay.Ports)
		if err != nil {
			return nil, err
		}
		res.Ports = merged
	}

	// sockets: name-identity merge, mirroring ports (whole-entry replacement).
	if overlay.Replace != nil && len(overlay.Replace.Sockets) > 0 {
		// Validate the ignored local list too: a non-empty replace wins, but a
		// malformed/duplicate local sockets list is still an authoring error.
		if err := validateSocketLayer(overlay.Sockets); err != nil {
			return nil, err
		}
		if err := validateSocketLayer(overlay.Replace.Sockets); err != nil {
			return nil, err
		}
		res.Sockets = slices.Clone(overlay.Replace.Sockets)
	} else {
		merged, err := mergeSocketsByName(base.Sockets, overlay.Sockets)
		if err != nil {
			return nil, err
		}
		res.Sockets = merged
	}

	if overlay.Replace != nil && len(overlay.Replace.Recipes) > 0 {
		res.Recipes = overlay.Replace.Recipes
	} else {
		res.Recipes = append(append(Recipes(nil), base.Recipes...), overlay.Recipes...)
	}

	// vswitches: list-concat within an include chain (like mounts/networks).
	// Dedup + conflict resolution happen at the fleet union (§7.2).
	res.VSwitches = append(append([]VSwitchConfig(nil), base.VSwitches...), overlay.VSwitches...)

	// network_policy: whole-value presence-wins replacement within a tree
	// (§2.2). Across sibling manifests the allow/internal_cidrs lists are
	// unioned at the fleet union.
	if isPresent(overlay, "network_policy", overlay.NetworkPolicy) {
		res.NetworkPolicy = copyNetworkPolicy(overlay.NetworkPolicy)
	} else {
		res.NetworkPolicy = copyNetworkPolicy(base.NetworkPolicy)
	}

	// ovs: fleet-scoped raw-OVS state; presence-wins within an include chain
	// (like network_policy). Across sibling manifests bridges/hosts are unioned
	// at the fleet union (CollectOvs).
	if isPresent(overlay, "ovs", overlay.Ovs) {
		res.Ovs = CopyOvs(overlay.Ovs)
	} else {
		res.Ovs = CopyOvs(base.Ovs)
	}

	// hosts: fleet-wide transport registry; presence-wins within an include
	// chain (like ovs:). Across sibling manifests the maps are unioned at the
	// fleet union (CollectHosts / EffectiveHostTransports).
	if isPresent(overlay, "hosts", overlay.Hosts) {
		res.Hosts = maps.Clone(overlay.Hosts)
	} else {
		res.Hosts = maps.Clone(base.Hosts)
	}

	// host_routes: fleet-scoped kernel routes owned by lxm; presence-wins
	// within an include chain (like ovs:). Across sibling manifests entries are
	// unioned at the fleet union (CollectHostRoutes).
	if isPresent(overlay, "host_routes", overlay.HostRoutes) {
		res.HostRoutes = CopyHostRoutes(overlay.HostRoutes)
	} else {
		res.HostRoutes = CopyHostRoutes(base.HostRoutes)
	}

	// routing: per-instance intent, presence-wins.
	if isPresent(overlay, "routing", overlay.Routing) {
		res.Routing = CopyRouting(overlay.Routing)
	} else {
		res.Routing = CopyRouting(base.Routing)
	}

	// assertions: fleet-scoped list concatenation within an include chain
	// (like vswitches); the fleet union dedups by assertion name.
	res.Assertions = append(append([]AssertionConfig(nil), base.Assertions...), overlay.Assertions...)

	// config: key-wise instance-config passthrough merge within an include
	// chain (overlay wins per key). lxm-managed keys are rejected later.
	if len(base.Config) > 0 || len(overlay.Config) > 0 {
		res.Config = maps.Clone(base.Config)
		if res.Config == nil {
			res.Config = make(map[string]string, len(overlay.Config))
		}
		maps.Copy(res.Config, overlay.Config)
	}

	// volumes: key-wise fleet-scoped registry merge within an include chain
	// (issue #60); fleet-wide conflict detection happens in
	// ValidateFleetVolumes, and references are resolved after the merge.
	res.Volumes = mergeVolumes(base.Volumes, overlay.Volumes)

	// image_remotes: key-wise merge within an include chain (IMAGE-SPEC §2.2)
	// — a presence-wins merge per remote name, so an overlay redeclares only
	// the remotes it overrides and inherits the rest. Fleet-wide dedup +
	// conflict resolution happen at the fleet union (EffectiveImageRemotes).
	if len(base.ImageRemotes) > 0 || len(overlay.ImageRemotes) > 0 {
		res.ImageRemotes = maps.Clone(base.ImageRemotes)
		if res.ImageRemotes == nil {
			res.ImageRemotes = make(map[string]string, len(overlay.ImageRemotes))
		}
		maps.Copy(res.ImageRemotes, overlay.ImageRemotes)
	}

	res.CloudInitInclude = append(append([]string(nil), base.CloudInitInclude...), overlay.CloudInitInclude...)
	res.Groups = append(append([]string(nil), base.Groups...), overlay.Groups...)

	// Apply Remove Directives (D5, C3)
	if overlay.Remove != nil {
		if err := applyRemoveDirectives(res, overlay.Remove); err != nil {
			return nil, err
		}
	}

	return res, nil
}

func applyRemoveDirectives(res *Config, remove *RemoveDirective) error {
	for _, dropPath := range remove.Mounts {
		cleanDrop := filepath.Clean(dropPath)
		matched := false
		var filtered []Mount
		for _, m := range res.Mounts {
			if filepath.Clean(m.Path) == cleanDrop {
				matched = true
			} else {
				filtered = append(filtered, m)
			}
		}
		if !matched {
			return fmt.Errorf("remove.mounts: path %q matched no mount", dropPath)
		}
		res.Mounts = filtered
	}

	for _, dropName := range remove.Networks {
		matched := false
		var filtered []NetworkConfig
		for _, n := range res.Networks {
			name := n.Name
			if name == "" {
				name = "eth0"
			}
			if name == dropName {
				matched = true
			} else {
				filtered = append(filtered, n)
			}
		}
		if !matched {
			return fmt.Errorf("remove.networks: name %q matched no network", dropName)
		}
		res.Networks = filtered
	}

	for _, dropRecipe := range remove.Recipes {
		cleanDrop := filepath.Clean(dropRecipe)
		matched := false
		var filtered []RecipeGroup
		for _, rg := range res.Recipes {
			var keptScripts []string
			for _, script := range rg.Scripts {
				if filepath.Clean(script) == cleanDrop || script == dropRecipe {
					matched = true
				} else {
					keptScripts = append(keptScripts, script)
				}
			}
			if len(keptScripts) > 0 {
				rg.Scripts = keptScripts
				filtered = append(filtered, rg)
			}
		}
		if !matched {
			return fmt.Errorf("remove.recipes: %q matched no recipe", dropRecipe)
		}
		res.Recipes = filtered
	}

	for _, dropName := range remove.Disks {
		matched := false
		var filtered []DiskConfig
		for _, d := range res.Disks {
			if d.Name == dropName {
				matched = true
			} else {
				filtered = append(filtered, d)
			}
		}
		if !matched {
			return fmt.Errorf("remove.disks: name %q matched no disk", dropName)
		}
		res.Disks = filtered
	}

	for _, dropName := range remove.Ports {
		matched := false
		var filtered []PortConfig
		for _, p := range res.Ports {
			if p.Name == dropName {
				matched = true
			} else {
				filtered = append(filtered, p)
			}
		}
		if !matched {
			return fmt.Errorf("remove.ports: name %q matched no port", dropName)
		}
		res.Ports = filtered
	}

	for _, dropName := range remove.Sockets {
		matched := false
		var filtered []SocketConfig
		for _, sock := range res.Sockets {
			if sock.Name == dropName {
				matched = true
			} else {
				filtered = append(filtered, sock)
			}
		}
		if !matched {
			return fmt.Errorf("remove.sockets: name %q matched no socket", dropName)
		}
		res.Sockets = filtered
	}

	var err error
	res.Devices, err = removeDevicesByName(res.Devices, remove.Devices)
	if err != nil {
		return err
	}
	for _, dropName := range remove.Volumes {
		if _, ok := res.Volumes[dropName]; !ok {
			return fmt.Errorf("remove.volumes: name %q matched no volume", dropName)
		}
		delete(res.Volumes, dropName)
	}

	return nil
}

// copyNetworkPolicy deep-copies a NetworkPolicy so merged configs never share
// mutable slices with their inheritance parents.
func copyNetworkPolicy(p *NetworkPolicy) *NetworkPolicy {
	if p == nil {
		return nil
	}
	cp := &NetworkPolicy{
		InternalCIDRs: slices.Clone(p.InternalCIDRs),
		Allow:         slices.Clone(p.Allow),
		IngressAllow:  slices.Clone(p.IngressAllow),
		EgressAllow:   slices.Clone(p.EgressAllow),
	}
	for i := range cp.IngressAllow {
		cp.IngressAllow[i].Ports = slices.Clone(cp.IngressAllow[i].Ports)
	}
	for i := range cp.EgressAllow {
		cp.EgressAllow[i].Ports = slices.Clone(cp.EgressAllow[i].Ports)
	}
	return cp
}

// validatePortLayer rejects malformed or duplicate port names within a single
// source layer before merging. The merged list is name-deduplicated, so this is
// the only place duplicates can be detected reliably.
func validatePortLayer(ports []PortConfig) error {
	seen := make(map[string]bool, len(ports))
	for i, p := range ports {
		if p.Name == "" {
			return fmt.Errorf("port %d: name is required", i)
		}
		if seen[p.Name] {
			return fmt.Errorf("duplicate port name %q (port %d)", p.Name, i)
		}
		seen[p.Name] = true
	}
	return nil
}

// mergePortsByName merges base and overlay published ports using name-identity:
// an overlay entry whose Name matches a base entry replaces it wholesale, while
// new entries are appended. Duplicate names within the overlay layer are an
// error (see validatePortLayer).
func mergePortsByName(base, overlay []PortConfig) ([]PortConfig, error) {
	// Validate both layers so direct MergeConfigs callers cannot smuggle
	// duplicates in through the base (the loader has already checked it once,
	// so this is a cheap idempotent guard).
	if err := validatePortLayer(base); err != nil {
		return nil, err
	}
	if err := validatePortLayer(overlay); err != nil {
		return nil, err
	}
	if len(base) == 0 {
		return slices.Clone(overlay), nil
	}
	if len(overlay) == 0 {
		return slices.Clone(base), nil
	}
	res := slices.Clone(base)
	indexByName := make(map[string]int, len(res))
	for i, p := range res {
		indexByName[p.Name] = i
	}
	for _, op := range overlay {
		if idx, ok := indexByName[op.Name]; ok {
			res[idx] = op
			continue
		}
		indexByName[op.Name] = len(res)
		res = append(res, op)
	}
	return res, nil
}

// validateSocketLayer rejects malformed or duplicate socket names within a
// single source layer before merging. The merged list is name-deduplicated, so
// this is the only place duplicates can be detected reliably.
func validateSocketLayer(socks []SocketConfig) error {
	seen := make(map[string]bool, len(socks))
	for i, sock := range socks {
		if sock.Name == "" {
			return fmt.Errorf("socket %d: name is required", i)
		}
		if seen[sock.Name] {
			return fmt.Errorf("duplicate socket name %q (socket %d)", sock.Name, i)
		}
		seen[sock.Name] = true
	}
	return nil
}

// mergeSocketsByName merges base and overlay socket proxies using name-identity:
// an overlay entry whose Name matches a base entry replaces it wholesale, while
// new entries are appended. Duplicate names within a source layer are rejected
// by validateSocketLayer.
func mergeSocketsByName(base, overlay []SocketConfig) ([]SocketConfig, error) {
	// Validate both layers so direct MergeConfigs callers cannot smuggle
	// duplicates in through the base (cheap idempotent guard).
	if err := validateSocketLayer(base); err != nil {
		return nil, err
	}
	if err := validateSocketLayer(overlay); err != nil {
		return nil, err
	}
	if len(base) == 0 {
		return slices.Clone(overlay), nil
	}
	if len(overlay) == 0 {
		return slices.Clone(base), nil
	}
	res := slices.Clone(base)
	indexByName := make(map[string]int, len(res))
	for i, sock := range res {
		indexByName[sock.Name] = i
	}
	for _, overlaySock := range overlay {
		if idx, ok := indexByName[overlaySock.Name]; ok {
			res[idx] = overlaySock
			continue
		}
		indexByName[overlaySock.Name] = len(res)
		res = append(res, overlaySock)
	}
	return res, nil
}

// mergeDisksByName merges base and overlay disks using name-identity: an overlay
// disk whose Name matches a base entry replaces it in place, while new overlay
// disks are appended (STORAGE-SPEC §3.8 / feat_removal §1.6).
func mergeDisksByName(base, overlay []DiskConfig) []DiskConfig {
	if len(base) == 0 {
		return slices.Clone(overlay)
	}
	if len(overlay) == 0 {
		return slices.Clone(base)
	}
	res := slices.Clone(base)
	indexByName := make(map[string]int, len(res))
	for i, d := range res {
		indexByName[d.Name] = i
	}
	for _, od := range overlay {
		if idx, ok := indexByName[od.Name]; ok {
			res[idx] = od
		} else {
			indexByName[od.Name] = len(res)
			res = append(res, od)
		}
	}
	return res
}

// LoadConfig reads a YAML config file and resolves includes/templates.
func LoadConfig(configFile string) (*Config, error) {
	conf, err := loadConfigRecursive(configFile, nil)
	if err != nil {
		return nil, err
	}
	// Volume references are resolved only after the full include tree has
	// merged (groups, volumes and inherited mounts all available). Doing it in
	// loadConfigRecursive would enforce scope on a partial base before the
	// leaf's groups: arrive.
	if err := ResolveVolumeMounts(conf); err != nil {
		return nil, err
	}

	if conf.Status == "" && !isPresent(conf, "status", conf.Status) {
		conf.Status = "present"
	}
	// Adoption semantics (issue #33): a manifest that omits user: keeps the
	// live instance's user value instead of forcing the default onto an
	// adopted container. Creation still defaults to ubuntu, so non-adopted
	// manifests behave exactly as before.
	conf.UserAbsent = conf.User == ""
	if conf.User == "" && !isPresent(conf, "user", conf.User) {
		conf.User = "ubuntu"
	}
	conf.Include = nil

	// Normalization Pipeline (VM, Limits, Mounts, WaitPolicy)
	switch conf.Type {
	case "vm", "virtual-machine":
		conf.Type = "virtual-machine"
		if conf.VM == nil {
			conf.VM = &VMConfig{BootMode: "uefi-secureboot"}
		} else {
			if conf.VM.BootMode == "" && conf.VM.SecureBoot != nil {
				if *conf.VM.SecureBoot {
					conf.VM.BootMode = "uefi-secureboot"
				} else {
					conf.VM.BootMode = "uefi-nosecureboot"
				}
			}
			if conf.VM.BootMode == "" && conf.VM.SecureBoot == nil {
				conf.VM.BootMode = "uefi-secureboot"
			}
			conf.VM.SecureBoot = nil
		}
		if !conf.WaitPolicy.Presence["agent"] || conf.WaitPolicy.Agent == "" {
			conf.WaitPolicy.Agent = "2m"
		}
	default:
		conf.Type = "container"
		conf.VM = nil
		if !conf.WaitPolicy.Presence["agent"] {
			conf.WaitPolicy.Agent = ""
		}
	}

	// Container disks (issue #72): a container can attach a *filesystem* custom
	// volume at a path, but block-mode devices remain VM-only (LXD/Incus reject
	// "Custom block volumes cannot be used on containers"). Go-side rather than
	// CUE-side because type normalization (vm → virtual-machine) happens before
	// CUE resolved validation and a CUE cross-field guard on sibling top-level
	// keys with defaults is brittle here.
	if len(conf.Disks) > 0 && conf.Type == "container" {
		for i := range conf.Disks {
			d := &conf.Disks[i]
			if d.Status == "absent" {
				continue
			}
			if d.Path == "" {
				return nil, fmt.Errorf(`disk %q of instance %q: block-mode disks require type: virtual-machine (a container can only attach a filesystem custom volume at a path)`, d.Name, conf.Name)
			}
			if d.Bus != "" {
				return nil, fmt.Errorf(`disk %q of instance %q: bus is only supported for block-mode VM disks (containers attach filesystem volumes at a path)`, d.Name, conf.Name)
			}
		}
	}

	if conf.Status != "absent" {
		for i := range conf.Mounts {
			if conf.Mounts[i].Shift == nil {
				t := true
				conf.Mounts[i].Shift = &t
			}
		}
	}

	// disks default normalization (mirrors #LXM_RESOLVED defaults so the
	// strict resolved schema round-trips deterministically, STORAGE-SPEC §4).
	for i := range conf.Disks {
		d := &conf.Disks[i]
		if d.Status == "" {
			d.Status = "present"
		}
		if d.Status != "present" && d.Status != "absent" {
			return nil, fmt.Errorf("disk %q of instance %q: invalid status %q (must be 'present' or 'absent')", d.Name, conf.Name, d.Status)
		}
		if d.Pool == "" {
			d.Pool = "default"
		}
		if d.Status == "absent" {
			if d.Attach != nil {
				return nil, fmt.Errorf("disk %q of instance %q: attach is not allowed when status is absent", d.Name, conf.Name)
			}
			d.Managed = (d.Source == "")
			d.Size = ""
			d.Path = ""
			d.Bus = ""
			if d.Source == "" && conf.Name != "" && d.Name != "" {
				d.Source = conf.Name + "-" + d.Name
			}
			continue
		}

		if d.Attach == nil {
			t := true
			d.Attach = &t
		}
		if d.Source == "" {
			// Managed disk: derive the volume name from the instance and
			// materialize the size it provisions.
			d.Managed = true
			if conf.Name != "" && d.Name != "" {
				d.Source = conf.Name + "-" + d.Name
			}
			if d.Size == "" {
				return nil, fmt.Errorf("disk %q of instance %q: size is required when source is unset (managed disk)", d.Name, conf.Name)
			}
		} else {
			// External disk: the volume size is managed outside lxm.
			d.Managed = false
			d.Size = ""
		}
		if d.Path == "" {
			// Block mode: default io.bus.
			if d.Bus == "" {
				d.Bus = "virtio-scsi"
			}
		} else {
			// Filesystem mode: io.bus is forbidden (CUE-enforced).
			d.Bus = ""
		}
	}

	// vswitch default normalization (mirrors #LXM_RESOLVED defaults so the
	// strict resolved schema round-trips deterministically).
	for i := range conf.VSwitches {
		vs := &conf.VSwitches[i]
		if vs.Status == "" {
			vs.Status = "present"
		}
		if vs.Status != "present" && vs.Status != "absent" {
			return nil, fmt.Errorf("vswitch %q: invalid status %q (must be 'present' or 'absent')", vs.Name, vs.Status)
		}
		if vs.Status == "present" && vs.IPv4 == "" {
			return nil, fmt.Errorf("vswitch %q: ipv4 is required when status is present", vs.Name)
		}
		if vs.Type == "" {
			vs.Type = "bridge"
		}
		if vs.Type == "bridge" && vs.Driver == "" {
			vs.Driver = "native"
		}
		if vs.IPv6 == "" {
			vs.IPv6 = "none"
		}
		if vs.NAT == nil {
			t := true
			vs.NAT = &t
		}
		if vs.Internet == nil {
			t := true
			vs.Internet = &t
		}
	}

	// port default normalization + endpoint canonicalization (mirrors
	// #LXM_RESOLVED defaults so the strict resolved schema round-trips
	// deterministically, and guarantees canonical strings for plan and fleet
	// comparisons).
	for i := range conf.Ports {
		p := &conf.Ports[i]
		if p.Proto == "" {
			p.Proto = "tcp"
		}
		listen, err := ports.ParseEndpoint(p.Proto, p.Listen)
		if err != nil {
			return nil, fmt.Errorf("port %q of instance %q: invalid listen %q: %w", p.Name, conf.Name, p.Listen, err)
		}
		connect, err := ports.ParseEndpoint(p.Proto, p.Connect)
		if err != nil {
			return nil, fmt.Errorf("port %q of instance %q: invalid connect %q: %w", p.Name, conf.Name, p.Connect, err)
		}
		p.Proto = listen.Proto
		p.Listen = listen.HostPort()
		p.Connect = connect.HostPort()
	}

	// socket default normalization + endpoint/mode canonicalization (mirrors
	// #LXM_RESOLVED defaults so the strict resolved schema round-trips
	// deterministically, and guarantees canonical strings for plan and fleet
	// comparisons). Grammar errors are reported here even for v1 manifests and
	// base fragments; cross-field rules run in validateSockets.
	for i := range conf.Sockets {
		sock := &conf.Sockets[i]
		bind, ok := sockets.ParseBind(sock.Bind)
		if !ok {
			return nil, fmt.Errorf("socket %q of instance %q: invalid bind %q (must be host or instance)", sock.Name, conf.Name, sock.Bind)
		}
		sock.Bind = bind

		listen, err := sockets.ParseEndpoint(sock.Listen)
		if err != nil {
			return nil, fmt.Errorf("socket %q of instance %q: invalid listen %q: %w", sock.Name, conf.Name, sock.Listen, err)
		}
		connect, err := sockets.ParseEndpoint(sock.Connect)
		if err != nil {
			return nil, fmt.Errorf("socket %q of instance %q: invalid connect %q: %w", sock.Name, conf.Name, sock.Connect, err)
		}
		sock.Listen = listen.DeviceString()
		sock.Connect = connect.DeviceString()

		if sock.Mode != "" {
			mode, err := sockets.ParseMode(string(sock.Mode))
			if err != nil {
				return nil, fmt.Errorf("socket %q of instance %q: %w", sock.Name, conf.Name, err)
			}
			sock.Mode = SocketMode(mode)
		}
		if sock.UID != nil {
			if err := sockets.ValidateID("uid", *sock.UID); err != nil {
				return nil, fmt.Errorf("socket %q of instance %q: %w", sock.Name, conf.Name, err)
			}
		}
		if sock.GID != nil {
			if err := sockets.ValidateID("gid", *sock.GID); err != nil {
				return nil, fmt.Errorf("socket %q of instance %q: %w", sock.Name, conf.Name, err)
			}
		}
	}

	// network_policy rule direction default ("both") and ingress grant
	// canonicalization/validation.
	if conf.NetworkPolicy != nil {
		for i := range conf.NetworkPolicy.Allow {
			if conf.NetworkPolicy.Allow[i].Direction == "" {
				conf.NetworkPolicy.Allow[i].Direction = "both"
			}
		}
		if err := normalizeIngressAllow(conf.NetworkPolicy); err != nil {
			return nil, err
		}
		if err := normalizeEgressAllow(conf.NetworkPolicy); err != nil {
			return nil, err
		}
	}

	// Validate resolved manifest against CUE resolved schema (#LXM_RESOLVED) when schema is lxm/config/v2
	if conf.Schema == "lxm/config/v2" {
		v, err := NewValidator()
		if err == nil {
			resolvedBytes, err := yaml.Marshal(conf)
			if err == nil {
				if err := v.ValidateResolved(resolvedBytes); err != nil {
					return nil, fmt.Errorf("resolved schema validation failed: %w", err)
				}
			}
		}
	}

	return conf, nil
}

func loadConfigRecursive(configFile string, visited map[string]bool) (*Config, error) {
	absPath, err := filepath.Abs(configFile)
	if err != nil {
		return nil, fmt.Errorf("resolving config path %q: %w", configFile, err)
	}

	if visited == nil {
		visited = make(map[string]bool)
	}
	if visited[absPath] {
		return nil, fmt.Errorf("circular include detected: %s", configFile)
	}
	visited[absPath] = true

	data, err := os.ReadFile(absPath)
	if err != nil {
		return nil, fmt.Errorf("reading config %q: %w", configFile, err)
	}

	// Step 1: YAML parse with presence tracking
	var docNode yaml.Node
	if err := yaml.Unmarshal(data, &docNode); err != nil {
		return nil, fmt.Errorf("parsing config %q: %w", configFile, err)
	}

	var raw Config
	if err := docNode.Decode(&raw); err != nil {
		return nil, fmt.Errorf("decoding config %q: %w", configFile, err)
	}
	raw.presence = extractPresenceMap(&docNode)
	baseDir := filepath.Dir(absPath)
	raw.ConfigBaseDir = baseDir

	if raw.LegacyWaitPolicy != nil && raw.WaitPolicy.Presence == nil {
		raw.WaitPolicy = *raw.LegacyWaitPolicy
	}

	// Step 2: Anchored Templating (vars, env, Protect-Sentinel-Restore)
	expandedData, err := expandTemplates(string(data), raw.Vars, raw.Name, "")
	if err != nil {
		return nil, fmt.Errorf("template expansion in %q: %w", configFile, err)
	}

	// If templates expanded, re-decode raw from expandedData so values are substituted!
	if expandedData != string(data) {
		var expDoc yaml.Node
		if err := yaml.Unmarshal([]byte(expandedData), &expDoc); err == nil {
			var expRaw Config
			if err := expDoc.Decode(&expRaw); err == nil {
				expRaw.presence = extractPresenceMap(&expDoc)
				expRaw.ConfigBaseDir = baseDir
				if expRaw.LegacyWaitPolicy != nil && expRaw.WaitPolicy.Presence == nil {
					expRaw.WaitPolicy = *expRaw.LegacyWaitPolicy
				}
				raw = expRaw
			}
		}
	}

	// Expand tilde '~' in mount sources immediately after decoding
	for i := range raw.Mounts {
		m := &raw.Mounts[i]
		if strings.HasPrefix(m.Source, "~/") || m.Source == "~" {
			if home, err := os.UserHomeDir(); err == nil {
				m.SourceTilde = true
				if rest, ok := strings.CutPrefix(m.Source, "~/"); ok {
					m.Source = filepath.Join(home, rest)
				} else {
					m.Source = home
				}
			}
		}
	}

	// Volume sources (issue #60) use the same authoring expansion and carry the
	// same placement-aware tilde marker when mounted.
	for name, v := range raw.Volumes {
		if strings.HasPrefix(v.Source, "~/") || v.Source == "~" {
			if home, err := os.UserHomeDir(); err == nil {
				v.SourceTilde = true
				if rest, ok := strings.CutPrefix(v.Source, "~/"); ok {
					v.Source = filepath.Join(home, rest)
				} else {
					v.Source = home
				}
				raw.Volumes[name] = v
			}
		}
	}

	fileName := filepath.Base(absPath)
	hasUnderscorePrefix := strings.HasPrefix(fileName, "_")
	if hasUnderscorePrefix && !raw.Base {
		return nil, fmt.Errorf("file %q has '_' prefix but base is not true; add 'base: true' to the file", fileName)
	}

	// Legacy (non-v2) manifests bypass CUE authoring validation, which is the
	// only closed-object gate for sockets: entries. Reject unknown socket fields
	// explicitly so nat/proto/proxy_protocol are never silently dropped.
	if raw.Schema != "lxm/config/v2" {
		if err := validateLegacySocketFields(&docNode); err != nil {
			return nil, fmt.Errorf("config %q: %w", configFile, err)
		}
		// New security-relevant blocks (volumes/devices/config) must not be
		// silently dropped by the v1 compat decoder: a typo'd volumes block
		// would otherwise disable the #60 tenant gate (fail-open).
		if err := validateLegacyNewFeatureFields(&docNode); err != nil {
			return nil, fmt.Errorf("config %q: %w", configFile, err)
		}
	}

	// Schema detection (D13) & CUE Authoring validation (on expandedData so templates are substituted!)
	switch raw.Schema {
	case "":
		fmt.Fprintf(os.Stderr, "notice: %s declares no schema (lxm/config/v1 compat mode) — run lxm compile to migrate to lxm/config/v2\n", fileName)
	case "lxm/config/v2":
		v, err := NewValidator()
		if err == nil {
			if err := v.ValidateAuthoring([]byte(expandedData)); err != nil {
				return nil, fmt.Errorf("schema validation %s: %w", fileName, err)
			}
		}
	case "lxm/config/v1":
		// Supported v1 schema
	default:
		return nil, fmt.Errorf("unknown schema version %q in %s", raw.Schema, fileName)
	}

	// Resolve includes depth-first
	accumulated := &Config{WaitPolicy: DefaultWaitConfig(), ConfigBaseDir: baseDir, presence: make(map[string]bool)}
	for _, includePath := range raw.Include {
		resolved := resolveConfigPath(includePath, baseDir)
		included, err := loadConfigRecursive(resolved, visited)
		if err != nil {
			return nil, fmt.Errorf("in include %q from %q: %w", includePath, configFile, err)
		}
		var mergeErr error
		accumulated, mergeErr = MergeConfigs(accumulated, included)
		if mergeErr != nil {
			return nil, fmt.Errorf("merging include %q: %w", includePath, mergeErr)
		}
	}

	var mergeErr error
	accumulated, mergeErr = MergeConfigs(accumulated, &raw)
	if mergeErr != nil {
		return nil, fmt.Errorf("merging %q: %w", configFile, mergeErr)
	}

	if err := ValidatePostMerge(accumulated); err != nil {
		return nil, err
	}

	accumulated.ConfigFile = absPath
	return accumulated, nil
}

func extractPresenceMap(doc *yaml.Node) map[string]bool {
	presence := make(map[string]bool)
	if doc == nil {
		return presence
	}
	root := doc
	if doc.Kind == yaml.DocumentNode && len(doc.Content) > 0 {
		root = doc.Content[0]
	}
	if root.Kind == yaml.MappingNode {
		for i := 0; i < len(root.Content)-1; i += 2 {
			keyNode := root.Content[i]
			presence[keyNode.Value] = true
		}
	}
	return presence
}

// 3-Pass Protect-Sentinel-Restore Anchored Template Expansion (D4, Step 4)
func expandTemplates(input string, vars map[string]string, containerName string, containerGroup string) (string, error) {
	return expandTemplatesOpt(input, vars, containerName, containerGroup, false)
}

// expandTemplatesPreserveEscapes expands templates but leaves \{{ \}} escape
// markers intact in the output. The loader consumes the un-escaped form
// (escapes become literal braces in the parsed value); artifacts that will be
// re-loaded by the loader — compiled manifests — must keep the escape markers
// so a later load un-escapes exactly once instead of substituting a live
// template a second time (UG5 B3 regression).
func expandTemplatesPreserveEscapes(input string, vars map[string]string, containerName string, containerGroup string) (string, error) {
	return expandTemplatesOpt(input, vars, containerName, containerGroup, true)
}

func expandTemplatesOpt(input string, vars map[string]string, containerName string, containerGroup string, preserveEscapes bool) (string, error) {
	// Protect escapes before substitution. Two forms are honored: the
	// documented `\{{` / `\}}` (3-char, reference/manifest.md +
	// reference/environment-variables.md) and the legacy 4-char `\{{` /
	// `\}}\` form the original implementation and its tests used. The
	// 4-char form is replaced first so its trailing backslash is consumed by
	// the sentinel instead of leaving a stray `\` before a live template.
	protected := strings.ReplaceAll(input, "\\{{\\", "\x00LXM_ESC_OPEN\x00")
	protected = strings.ReplaceAll(protected, "\\}}\\", "\x00LXM_ESC_CLOSE\x00")
	protected = strings.ReplaceAll(protected, "\\{{", "\x00LXM_ESC_OPEN\x00")
	protected = strings.ReplaceAll(protected, "\\}}", "\x00LXM_ESC_CLOSE\x00")

	var expandErr error

	reVars := regexp.MustCompile(`\{\{\s*\.Vars\.([A-Za-z0-9_]+)\s*\}\}`)
	protected = reVars.ReplaceAllStringFunc(protected, func(m string) string {
		match := reVars.FindStringSubmatch(m)
		if len(match) > 1 {
			k := match[1]
			if v, ok := vars[k]; ok {
				return v
			}
			expandErr = fmt.Errorf("unbound template variable .Vars.%s", k)
		}
		return m
	})
	if expandErr != nil {
		return "", expandErr
	}

	reEnv := regexp.MustCompile(`\{\{\s*\.Env\.([A-Za-z0-9_]+)\s*\}\}`)
	protected = reEnv.ReplaceAllStringFunc(protected, func(m string) string {
		match := reEnv.FindStringSubmatch(m)
		if len(match) > 1 {
			k := match[1]
			v := os.Getenv(k)
			if v == "" {
				expandErr = fmt.Errorf("unbound environment variable .Env.%s", k)
			}
			return v
		}
		return m
	})
	if expandErr != nil {
		return "", expandErr
	}

	reName := regexp.MustCompile(`\{\{\s*\.Name\s*\}\}`)
	protected = reName.ReplaceAllString(protected, containerName)

	reGroup := regexp.MustCompile(`\{\{\s*\.Group\s*\}\}`)
	protected = reGroup.ReplaceAllString(protected, containerGroup)

	openRepl, closeRepl := "{{", "}}"
	if preserveEscapes {
		openRepl, closeRepl = "\\{{", "\\}}"
	}
	restored := strings.ReplaceAll(protected, "\x00LXM_ESC_OPEN\x00", openRepl)
	restored = strings.ReplaceAll(restored, "\x00LXM_ESC_CLOSE\x00", closeRepl)

	return restored, nil
}

func resolveConfigPath(includePath, baseDir string) string {
	if filepath.IsAbs(includePath) {
		return includePath
	}
	return filepath.Join(baseDir, includePath)
}

// AddIncludeToYAMLFile adds an include path to a YAML config file.
func AddIncludeToYAMLFile(filePath string, includePath string) (bool, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return false, fmt.Errorf("reading file: %w", err)
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return false, fmt.Errorf("parsing YAML: %w", err)
	}

	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return false, fmt.Errorf("invalid YAML document")
	}

	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return false, fmt.Errorf("file does not appear to be an lxm config; refusing to modify")
	}

	for i := 0; i < len(root.Content)-1; i += 2 {
		key := root.Content[i]
		if key.Value == "include" {
			seq := root.Content[i+1]
			if seq.Kind != yaml.SequenceNode {
				return false, fmt.Errorf("include field is not a sequence")
			}
			for _, item := range seq.Content {
				if item.Value == includePath {
					return false, nil
				}
			}
			newItem := &yaml.Node{Kind: yaml.ScalarNode, Value: includePath}
			seq.Content = append(seq.Content, newItem)
			return true, writeYAMLNode(filePath, &doc)
		}
	}

	includeKey := &yaml.Node{Kind: yaml.ScalarNode, Value: "include"}
	includeSeq := &yaml.Node{Kind: yaml.SequenceNode}
	includeVal := &yaml.Node{Kind: yaml.ScalarNode, Value: includePath}
	includeSeq.Content = append(includeSeq.Content, includeVal)

	root.Content = append(root.Content, includeKey, includeSeq)
	return true, writeYAMLNode(filePath, &doc)
}

func writeYAMLNode(filePath string, doc *yaml.Node) error {
	out, err := yaml.Marshal(doc)
	if err != nil {
		return fmt.Errorf("marshaling YAML: %w", err)
	}

	info, err := os.Stat(filePath)
	if err == nil && info.Mode().Perm()&0200 == 0 {
		return fmt.Errorf("file %q is read-only", filePath)
	}

	dir := filepath.Dir(filePath)
	tmp, err := os.CreateTemp(dir, ".lxm-write-*.tmp")
	if err != nil {
		return fmt.Errorf("creating temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer func() {
		_ = os.Remove(tmpName)
	}()

	if _, err := tmp.Write(out); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("writing temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("syncing temp file: %w", err)
	}
	mode := os.FileMode(0644)
	if info != nil {
		mode = info.Mode().Perm()
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("setting temp file permissions: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("closing temp file: %w", err)
	}

	if err := os.Rename(tmpName, filePath); err != nil {
		return fmt.Errorf("renaming temp file to target: %w", err)
	}
	return nil
}

// HasIncludeInYAMLFile checks whether a YAML config file already has the given include path.
func HasIncludeInYAMLFile(filePath string, includePath string) (bool, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return false, fmt.Errorf("reading file: %w", err)
	}

	var raw Config
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return false, fmt.Errorf("parsing YAML: %w", err)
	}

	return slices.Contains(raw.Include, includePath), nil
}
