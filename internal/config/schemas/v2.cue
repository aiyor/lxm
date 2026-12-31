package config

import (
	"strings"
)

// ============================================================================
// Shared Reference Grammars
// ============================================================================

#Fingerprint: =~"^[0-9a-f]{12,64}$"
#LocalAlias:  =~"^[a-zA-Z0-9_\\.\\-]+$"
#RemoteAlias: =~"^[a-zA-Z0-9_\\.\\-]+:[a-zA-Z0-9_\\.\\-/]+$"

// Provider-local image reference (issue #21): the reserved "local:" prefix
// means "use the managed provider's own image store; never resolve through
// image_remotes and never fetch". Accepts a fingerprint or a local alias.
// Go validates the inner reference (IMAGE-SPEC §2.1).
#ProviderLocalImageRef: =~"^local:[a-zA-Z0-9_./\\-]+$"

// LXD Image identity: hex fingerprint, local alias, remote:alias, or an
// explicit provider-local reference.
#ImageRef: #Fingerprint | #LocalAlias | #RemoteAlias | #ProviderLocalImageRef

// POSIX Environment Variable identifier
#EnvKey: =~"^[a-zA-Z_][a-zA-Z0-9_]*$"

// Sub-resource existence status (disks, vswitches)
#DiskStatus:    "present" | "absent"
#VSwitchStatus: "present" | "absent"

// Simplestreams image remote name (the remote part of image: remote:alias)
#ImageRemoteName: =~"^[a-zA-Z0-9_\\.\\-]+$"

// Provider type: Incus, LXD, or auto-detection
#ProviderType: "incus" | "lxd" | "auto"

// Remote name charset
#RemoteName: =~"^[a-zA-Z0-9_\\.\\-]+$"
#RemoteNameInvalid: !~"^[a-zA-Z0-9_\\.\\-]+$"

// Project and Target charsets
#ProjectName: =~"^[a-zA-Z0-9_\\.\\-]+$"
#ClusterTarget: =~"^[a-zA-Z0-9_\\.\\-]+$"

#RemoteObjAuthoring: close({
	address:            string
	provider?:          #ProviderType
	project?:           #ProjectName
	insecure?:          bool
	protocol?:          "https" | "unix"
	server_certificate?: string
	server_fingerprint?: string

	if insecure != _|_ {
		if insecure == true {
			server_certificate?: _|_
			server_fingerprint?: _|_
		}
	}
})

// #ImageRemoteNameInvalid rejects keys that do not fully match #ImageRemoteName.
// It is needed because a map carrying only a positive key-pattern constraint is
// NOT enforced when the struct is wrapped in close() (a CUE quirk); pairing the
// positive pattern with a [!~...]: _|_ rejection makes the charset rule
// concrete, so a key like "bad name!" fails validation.
#ImageRemoteNameInvalid: !~"^[a-zA-Z0-9_\\.\\-]+$"

// Mount path restrictions: absolute, cleaned, non-root system path
#CleanMountPath: string & {
	strings.MinRunes(2)
	!~"^/(proc|sys|dev)(/|$)"
	!~"^/$"
}

// Compact string mount: "HostPath:ContainerPath[:ro|:rw]"
#MountStr: =~"^.+:.+(:(ro|rw))?$"

#InstanceType: "container" | "virtual-machine"
#InstanceTypeAuthoring: #InstanceType | "vm"

// Strict integer byte sizes aligned with LXD shared/units.ParseByteSizeString
#ByteSize: =~"^[0-9]+(B|kB|MB|GB|TB|PB|EB|KiB|MiB|GiB|TiB|PiB|EiB)?$"

#CPUCountAuthoring: (int & >0) | (=~"^[0-9]+(-[0-9]+)?(,[0-9]+(-[0-9]+)?)*$" & !~"^0$")
#CPUCountResolved:  =~"^[0-9]+(-[0-9]+)?(,[0-9]+(-[0-9]+)?)*$" & !~"^0$"

// Authoring mount object (allows raw tilde '~' and '{{ .Vars.* }}' template sources)
#MountObjAuthoring: close({
	source:     string
	path:       #CleanMountPath
	readonly?:  bool | *false
	recursive?: bool | *false
	shift?:     bool | *true
})

// Authoring mount object for the Style 2 map form: the map key supplies the
// container path when path is omitted (the loader fills it in).
#MountMapObjAuthoring: close({
	source:     string
	path?:      #CleanMountPath
	readonly?:  bool | *false
	recursive?: bool | *false
	shift?:     bool | *true
})

// Resolved mount object (strictly enforces absolute host source path)
#MountObjResolved: close({
	source:     string & =~"^/"
	path:       #CleanMountPath
	readonly?:  bool | *false
	recursive?: bool | *false
	shift?:     bool | *true
})

// Fleet-scoped mount volume registry (issue #60). The name is a stable
// reference; Scope is a group name and an empty Scope means shared.
#VolumeName: =~"^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$"
#VolumeObjAuthoring: close({
	source:     string
	readonly?:  bool | *false
	recursive?: bool | *false
	shift?:     bool | *true
	scope?:     string & strings.MinRunes(1)
})
#VolumeObjResolved: close({
	source:     string & =~"^/"
	readonly?:  bool | *false
	recursive?: bool | *false
	shift?:     bool | *true
	scope?:     string & strings.MinRunes(1)
})

// Mount object that references a registered volume (issue #60). Policy comes
// from the volume; only the container path is instance-specific.
#MountVolumeObjAuthoring: close({
	volume: #VolumeName
	path:   #CleanMountPath
})
#MountVolumeObjResolved: close({
	volume: #VolumeName
	path:   #CleanMountPath
})

// Provider device passthrough (issue #59): first increment covers the Unix
// device types. The provider validates whether the host node exists and is
// usable on the member that runs the instance.
#DeviceType: "unix-char" | "unix-block"
#CleanDevicePath: string & {
	=~"^/"
	strings.MinRunes(2)
	!~"^/$"
}
#DeviceObjAuthoring: close({
	name:      string & =~"^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$"
	type:      #DeviceType
	path:      #CleanDevicePath
	source?:   string & =~"^/"
	mode?:     string
	uid?:      int & >=0
	gid?:      int & >=0
	required?: bool
})
#DeviceObjResolved: close({
	name:      string & =~"^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$"
	type:      #DeviceType
	path:      #CleanDevicePath
	source?:   string & =~"^/"
	mode?:     string
	uid?:      int & >=0
	gid?:      int & >=0
	required?: bool
})

// Authoring disk object (VM-only data disk, STORAGE-SPEC §3). Two orthogonal
// axes: mode (filesystem vs block, by `path`) and ownership (managed vs
// external, by `source`). `path` and `source` are NOT mutually exclusive
// (external filesystem volumes carry both); `size` and `bus` are conditional.
// Forbidden-field guards use the established `!= _|_` pattern; the
// complementary "size REQUIRED when source is unset" guard runs Go-side in
// LoadConfig normalization (managed disks must declare a size).
#DiskObjAuthoring: close({
	name:      string & =~"^[a-z][a-z0-9-]{0,30}$" & != "root"
	status?:   #DiskStatus | *"present"
	attach?:   bool | *true
	size?:     #ByteSize
	pool?:     string | *"default"
	P1="path"?:     #CleanMountPath
	S1="source"?:   string
	readonly?: bool | *false
	B1="bus"?:      "virtio-scsi" | "virtio-blk" | "nvme"

	// size is FORBIDDEN when the disk is external (source set)
	if S1 != _|_ && size != _|_ {
		_|_
	}

	// bus is FORBIDDEN in filesystem mode (path set)
	if P1 != _|_ && B1 != _|_ {
		_|_
	}
})

// Resolved disk object (defaults materialized by the Go normalizer).
#DiskObjResolved: close({
	name:      string & =~"^[a-z][a-z0-9-]{0,30}$" & != "root"
	status:    #DiskStatus
	attach?:   bool
	size?:     #ByteSize
	pool:      string
	path?:     #CleanMountPath
	source?:   string
	readonly?: bool | *false
	bus?:      "virtio-scsi" | "virtio-blk" | "nvme"
})

#LimitsAuthoring: close({
	cpu?:    #CPUCountAuthoring
	memory?: #ByteSize
	disk?:   #ByteSize
})

#LimitsResolved: close({
	cpu?:    #CPUCountResolved
	memory?: #ByteSize
	disk?:   #ByteSize
})

#VMConfigAuthoring: close({
	Z1="secureboot"?: bool
	Z2="boot_mode"?:  "uefi-secureboot" | "uefi-nosecureboot" | "bios"
	hugepages?:       bool | *false
	raw_qemu?:        string

	if Z1 != _|_ && Z2 != _|_ {
		_|_
	}
})

#VMConfigResolved: close({
	boot_mode?: "uefi-secureboot" | "uefi-nosecureboot" | "bios"
	hugepages?: bool | *false
	raw_qemu?:  string
})

// Wait policy struct with recursive presence tracking
#WaitConfig: close({
	agent?:      string
	cloud_init?: string | *"10m"
	network?:    string | *"60s"
	// exec adds an explicit exec-reachability gate (poll `/bin/sh -c "exit 0"`
	// every `poll` up to this duration). Empty = no exec gate. With
	// `required: true` a timeout fails closed (WAIT_TIMEOUT); otherwise it is a
	// soft warning. This is the opt-in fail-loud fallback for images without
	// cloud-init.
	exec?:       string
	poll?:       string | *"5s"
	required?:   bool   | *true
})

// Managed virtual switch (v1: only "bridge" networks with an explicit IPv4
// subnet). The ipv4 regex is a coarse authoring gate; numeric checks
// (first usable host, /8–/29 mask bounds) run in Go after merge.
#VSwitchObjAuthoring: close({
	name:      string & =~"^[a-z][a-z0-9-]{0,30}$"
	status?:   #VSwitchStatus | *"present"
	type?:     "bridge" | "ovn" | *"bridge"
	parent?:   string & =~"^[a-z][a-z0-9-]{0,30}$"
	driver?:   "native" | "openvswitch" | *"native"
	ipv4?:     string & =~"^([0-9]{1,3}\\.[0-9]{1,3}\\.[0-9]{1,3}\\.[0-9]{1,3})/[0-9]{1,2}$"
	ipv6?:     "none" | *"none"
	nat?:      bool | *true
	group?:    string
	internet?: bool | *true
	mtu?:      int
	config?:   {[string]: string}
	host_access?: bool | *false
	// member homes a segment on one cluster member (issue #45). The Incus
	// network stays cluster-wide; lxm derives managed override routes on the
	// other members (NETWORK-SPEC §8.7).
	member?:   #ClusterTarget
	// via optionally pins the IPv4 underlay address other members use as the
	// next hop for the segment's derived routes (overrides the address derived
	// from hosts: or the cluster member URL).
	via?:      string & =~"^([0-9]{1,3}\\.){3}[0-9]{1,3}$"
})

// Published ports (issue #11): a host -> instance proxy device.
// #PortEndpoint is a coarse authoring gate only; internal/ports.ParseEndpoint
// is authoritative (explicit IP literal, port 1-65535, no protocol prefix).
#PortProto:    "tcp" | "udp"
#PortEndpoint: string & =~"^.+:[0-9]{1,5}$"

// Port names must be valid device names on BOTH daemons: Incus requires
// device names to start and end with an alphanumeric character.
#PortName: string & =~"^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$"

#PortObjAuthoring: close({
	name:    #PortName
	listen:  #PortEndpoint
	connect: #PortEndpoint
	proto?:  #PortProto | *"tcp"
	nat?:    bool | *false
})

// Defaults are materialized Go-side in LoadConfig before this schema is used.
#PortObjResolved: close({
	name:    #PortName
	listen:  string
	connect: string
	proto:   #PortProto
	nat:     bool
})

// Unix-domain socket proxies (issue #17): a native proxy device with unix
// endpoints. #SocketEndpoint is a coarse authoring gate only;
// internal/sockets.ParseEndpoint is authoritative (absolute clean path within
// the Linux sun_path limit; no abstract sockets, no non-unix schemes).
#SocketEndpoint: string & =~"^unix:/"
// Socket names share the daemons' device-name rule with ports (a socket
// compiles to the device name socket-<name>).
#SocketName: #PortName
#SocketBind: "host" | "instance"

// uid/gid are range-checked Go-side against the daemons' uint32 parse; mode
// accepts a string or integer spelling and is canonicalized Go-side by
// internal/sockets.ParseMode (quoted octal "0660").
#SocketObjAuthoring: close({
	name:    #SocketName
	listen:  #SocketEndpoint
	connect: #SocketEndpoint
	bind?:   #SocketBind | *"host"
	uid?:    int & >=0
	gid?:    int & >=0
	mode?:   string | (int & >=0)
})

// Defaults are materialized Go-side in LoadConfig before this schema is used.
#SocketObjResolved: close({
	name:    #SocketName
	listen:  string & =~"^unix:/"
	connect: string & =~"^unix:/"
	bind:    #SocketBind
	uid?:    int & >=0 & <=2147483647
	gid?:    int & >=0 & <=2147483647
	mode?:   string & =~"^0[0-7]{3}$"
})

// One inter-group allowance in network_policy.
#PolicyRuleAuthoring: close({
	from:      string
	to:        string
	direction?: "both" | "egress" | *"both"
})

// External-source ingress grant into a group. The source is validated and
// canonicalized Go-side with net/netip (IPv4 CIDR only) so errors are precise.
#IngressAllowObjAuthoring: close({
	to:       string
	source:   string
	protocol?: string
	ports?:   [...string]
})

// Defaults/canonicalization are materialized Go-side in LoadConfig.
#IngressAllowObjResolved: close({
	to:       string
	source:   string
	protocol: "tcp" | "udp"
	ports?:   [...string]
})

// Scoped external egress from a group (issue #75): the symmetric counterpart
// of ingress_allow, meaningful for internet: false groups.
#EgressAllowObjAuthoring: close({
	from:        string
	destination: string
	protocol?:   string
	ports?:      [...string]
})

// Defaults/canonicalization are materialized Go-side in LoadConfig.
#EgressAllowObjResolved: close({
	from:        string
	destination: string
	protocol:    "tcp" | "udp"
	ports?:      [...string]
})

// ============================================================================
// Raw Open vSwitch provider (OVS-SPEC, issue #26)
//
// The regexes are coarse authoring gates; semantic validation (uniqueness,
// port references, action grammar, normalisation) runs Go-side in
// internal/config/ovs.go so errors name the offending flow/port.
// ============================================================================

#OvsBridgeName:  string & =~"^[a-zA-Z][a-zA-Z0-9_-]{0,14}$"
#OvsPortName:    string & =~"^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,14}$"
#OvsFlowID:      string & =~"^[a-z0-9][a-z0-9_.-]{0,63}$"
#OvsCookiePrefix: string & =~"^0x[0-9a-fA-F]{1,6}$"
#OvsHostURL:     string & =~"^(local|ssh://[A-Za-z0-9_.@:/-]+)$"
#OvsCIDR:        string & =~"^[0-9a-fA-F:.]+/[0-9]{1,3}$"

// OpenFlow match fields: the modelled L2–L4 allow-list (OVS-SPEC §3).
// Scalars that accept both numeric and keyword spellings are normalised
// Go-side (ip_proto: 6 -> "tcp", dl_type: 2048 -> "ip").
#OvsMatch: close({
	in_port?:   int | string
	dl_src?:    string
	dl_dst?:    string
	dl_type?:   int | string
	vlan_vid?:  int
	ip_proto?:  int | string
	nw_src?:    string
	nw_dst?:    string
	tcp_src?:   int
	tcp_dst?:   int
	udp_src?:   int
	udp_dst?:   int
	icmp_type?: int
	icmp_code?: int
	ct_state?:  string
	ip?:        bool
	tcp?:       bool
	udp?:       bool
	icmp?:      bool
	ipv6?:      bool
	arp?:       bool
})

// One ordered OpenFlow action. Symbolic strings are the modelled form;
// close({raw: string}) is the escape hatch (plan warns when it is used).
#OvsAction: =~"^[A-Za-z_][A-Za-z0-9_]*(:[A-Za-z0-9_.=/@+-]+)?$" | close({raw: string})

#OvsFlowObj: close({
	id:       #OvsFlowID
	priority: int & >=0 & <=65535
	table?:   int & >=0 & <=254
	match?:   #OvsMatch
	actions:  [...#OvsAction] & [_, ...]
})

#OvsL3RouteObj: close({
	to:  #OvsCIDR
	via: string
})

#OvsL3PortObj: close({
	name:    #OvsPortName
	ipv4?:   #OvsCIDR
	ipv6?:   #OvsCIDR
	routes?: [...#OvsL3RouteObj]
})

#OvsMirrorObj: close({
	name:            string & =~"^[a-zA-Z][a-zA-Z0-9_-]{0,30}$"
	select_all?:     bool
	select_src_port?: #OvsPortName
	select_dst_port?: #OvsPortName
	output_port:     #OvsPortName
})

#OvsQoSObj: close({
	port:                    #OvsPortName
	ingress_policing_rate:   int & >0
	ingress_policing_burst?: int & >=0
})

#OvsNetFlowObj: close({
	targets:        [...string] & [_, ...]
	active_timeout?: int & >=0
})

#OvsSFlowObj: close({
	targets:  [...string] & [_, ...]
	sampling?: int & >0
	polling?:  int & >0
})

#OvsBridgeObj: close({
	name:        #OvsBridgeName
	member?:     string
	fail_mode?:  "standalone" | "secure"
	datapath_id?: string & =~"^[0-9a-fA-F]{1,16}$"
	flows?:      [...#OvsFlowObj]
	l3_ports?:   [...#OvsL3PortObj]
	mirrors?:    [...#OvsMirrorObj]
	qos?:        [...#OvsQoSObj]
	netflow?:    #OvsNetFlowObj
	sflow?:      #OvsSFlowObj
})

#OvsConfigObj: close({
	cookie_prefix?: #OvsCookiePrefix
	hosts?: {[=~"^[a-zA-Z][a-zA-Z0-9_-]{0,30}$"]: #OvsHostURL}
	bridges?: [...#OvsBridgeObj]
})

// ============================================================================
// Fleet host transport registry and host static routes (ROUTES-SPEC, issue #46)
//
// `hosts:` maps a fleet member name to the transport lxm uses for privileged
// host commands (`local` or `ssh://[user@]host[:port]`); `host_routes:` declares
// kernel FIB entries owned by lxm (tagged with a reserved RTPROT value).
// Semantic validation (CIDR masking, family match, reserved proto values,
// duplicate identity) runs Go-side in internal/config/host_routes.go.
// ============================================================================

#HostTarget: string & =~"^(local|ssh://[A-Za-z0-9_.@:/-]+)$"
// #HostKey follows the Incus/LXD API-name rule for cluster member names
// (<=64 chars, letters/digits/dot/underscore/hyphen, may start with a digit).
#HostKey:    string & =~"^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$"

#HostRoutesProto: int & >=1 & <=255
#HostRouteCIDR:   string & =~"^[0-9a-fA-F:.]+/[0-9]{1,3}$"
#HostRouteAddr:   string & =~"^[0-9a-fA-F:.]+$"
#HostRouteDevice: string & =~"^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,14}$"

#HostRouteObj: close({
	member:      #HostKey
	destination: #HostRouteCIDR
	via:         #HostRouteAddr
	metric?:     int & >=0 & <=4294967295
	device?:     #HostRouteDevice
	override?:   bool
})

#HostRoutesObj: close({
	proto?:   #HostRoutesProto
	// members: explicit route-plane ownership scope. When set, observation and
	// orphan cleanup cover exactly these members (both address families) and
	// every declared/derived route member must be listed. When omitted, the
	// scope is the union of the declared route members only (never every
	// cluster member or every hosts: key).
	members?: [...#HostKey]
	// entries may be empty (or omitted for a proto-only block): the block's
	// presence enables the lxm route plane, so removing the last declaration
	// still cleans up orphaned managed routes.
	entries?: [...#HostRouteObj]
})

// ============================================================================
// Routing intent & data-plane assertions (ROUTING-SPEC, issues #27–#32)
//
// Observation-only model: lxm asserts invariants and reports drift. It does
// not generate FRR configuration or manage the routing daemon.
// ============================================================================

#RoutingPeerObj: close({
	address:       string
	remote_as:     int & >0 & <=4294967295
	role?:         "reflector" | "client" | "peer"
	next_hop_self?: bool
})

#RoutingObj: close({
	daemon?:     "frr"
	role?:       "speaker" | "reflector"
	local_as?:   int & >0 & <=4294967295
	router_id?:  string
	// The instance's own peer-visible IPv4 address, used by the static
	// topology checks to resolve peers (observation only; never configured).
	address?:    string & =~"^([0-9]{1,3}\\.){3}[0-9]{1,3}$"
	peers?:      [...#RoutingPeerObj]
	originate?:  [...string]
})

#AssertionName: string & =~"^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$"
#AssertionType: "reachability" | "path-mtu" | "bgp-peer" | "bgp-originate" | "bgp-rib-failure" | "path-diversity"

#AssertionObj: close({
	name:         #AssertionName
	type?:        #AssertionType
	from?:        string
	to?:          string
	protocol?:    "icmp" | "tcp"
	port?:        int & >=1 & <=65535
	mtu?:         int & >=68 & <=65535
	size?:        int & >=0 & <=65535
	peer?:        string
	remote_as?:   int & >0 & <=4294967295
	min_prefixes?: int & >=0
	prefix?:      string
	min_paths?:   int & >=1
	severity?:    "error" | "warn"
	timeout?:     string
})

// ============================================================================
// 1. #LXM_AUTHORING — Human Authoring Schema (Used for IDE JSON Schema Export)
// ============================================================================

#LXM_AUTHORING: close({
	schema?: "lxm/config/v2"
	base?:   bool | *false
	name?:   string
	type?:   #InstanceTypeAuthoring | *"container"
	image?:  #ImageRef
	user?:   string | *"ubuntu"
	status?: "present" | "absent" | *"present"
	state?:  "running" | "stopped" // explicit power state; overrides status-derived default (F2)

	provider?: #ProviderType
	remote?:   #RemoteName
	target?:   #ClusterTarget
	project?:  #ProjectName
	remotes?: {
		[#RemoteName]: #RemoteObjAuthoring
		[#RemoteNameInvalid]: _|_
	}

	limits?: #LimitsAuthoring
	vm?:     #VMConfigAuthoring

	// Explicit provider instance-config passthrough (security.nesting, raw.lxc,
	// ...). lxm-managed keys are rejected Go-side.
	config?: {[string]: string}

	// Local template variables for host path reuse (file-local scope)
	vars?: {[#EnvKey]: string}

	// Mounts: accepts compact strings, closed map form, object form, or mixed list
	mounts?: [...(#MountStr | #MountObjAuthoring | #MountVolumeObjAuthoring)] | close({[#CleanMountPath]: (string | #MountMapObjAuthoring)})

	// Fleet-scoped mount volume registry with optional tenant scope (issue #60)
	volumes?: {[#VolumeName]: #VolumeObjAuthoring}

	// Provider device passthrough (issue #59)
	devices?: [...#DeviceObjAuthoring]

	// Networks: list of network interfaces
	networks?: [...close({
		name?:   string | *"eth0"
		ipv4?:   string
		parent?: string | *"lxdbr0"
	})]

	// Data disks (VM-only, STORAGE-SPEC §3)
	disks?: [...#DiskObjAuthoring]

	// Published host -> instance ports (issue #11)
	ports?: [...#PortObjAuthoring]

	// Unix-domain socket proxies (issue #17)
	sockets?: [...#SocketObjAuthoring]

	// Fleet-scoped managed virtual switches (unioned across loaded manifests)
	vswitches?: [...#VSwitchObjAuthoring]

	// Fleet-scoped group-based traffic policy (compiled to LXD network ACLs)
	network_policy?: close({
		internal_cidrs?: [...string]
		allow:           [...#PolicyRuleAuthoring]
		ingress_allow?:  [...#IngressAllowObjAuthoring]
		egress_allow?:   [...#EgressAllowObjAuthoring]
	})

	// Fleet-scoped raw Open vSwitch state owned outright by lxm (OVS-SPEC).
	// A bridge may be Incus-managed (vswitches[]) or lxm-managed (here), never
	// both; plan enforces the ownership invariant.
	ovs?: #OvsConfigObj

	// Fleet host transport registry (ROUTES-SPEC §3). General form of
	// ovs.hosts: shared by every host-executing provider feature.
	hosts?: {[#HostKey]: #HostTarget}

	// Fleet-scoped kernel host routes owned by lxm (ROUTES-SPEC §2).
	host_routes?: #HostRoutesObj

	// Per-instance routing intent (observation only; ROUTING-SPEC).
	routing?: #RoutingObj

	// Fleet-scoped data-plane assertions, evaluated statically at plan time
	// and live after apply / by `lxm verify` (ROUTING-SPEC).
	assertions?: [...#AssertionObj]

	// Fleet-scoped simplestreams image remotes (image: remote:alias). Rich
	// URL validation (scheme, host, loopback-http rule) and the remote-name
	// charset diagnostic run Go-side in ValidatePostMerge; the URL is a bare
	// string here and the charset is declared (enforced as the resolved-form
	// contract in #LXM_RESOLVED).
	image_remotes?: {[#ImageRemoteName]: string}

	// Wait policy: accepts scalar bool (shorthand) or struct
	wait?: bool | #WaitConfig

	// Recipes: accepts script paths, root shorthand, run_as objects, and
	// legacy scripts-only groups (run_as defaults to root, matching the
	// loader normalization and the recipe metadata schema). Empty or
	// comment-only script entries are rejected loudly (mirroring the
	// migrator's Transform 8 emptiness check).
	recipes?: [...((string & != "" & !~"^\\s*#") | close({root: [...(string & != "" & !~"^\\s*#")] & [_, ...], rerun?: "always" | "on_change"}) | close({
		run_as?: string | *"root"
		scripts: [...(string & != "" & !~"^\\s*#")] & [_, ...]
		// rerun: always opts this group out of digest idempotency and re-runs
		// it on every apply. Default (unset) is on_change.
		rerun?: "always" | "on_change"
	}))]

	// Cloud-Init inclusion & configuration (Hyphenated v1 keys preserved)
	"cloud-init-include"?: [...string]
	X1="cloud-init"?:      string
	X2="cloud-init-file"?: string
	"network-config"?:     string

	if X1 != _|_ && X2 != _|_ {
		_|_
	}

	// Inheritance & List Modification Directives
	include?: [...string]
	remove?: close({
		mounts?:   [...string]
		networks?: [...string]
		recipes?:  [...string]
		disks?:    [...string]
		ports?:    [...string]
		sockets?:  [...string]
		devices?:  [...string]
		volumes?:  [...#VolumeName]
	})
	replace?: close({
		mounts?:   [...(#MountStr | #MountObjAuthoring | #MountVolumeObjAuthoring)]
		networks?: [...]
		recipes?:  [...]
		disks?:    [...#DiskObjAuthoring]
		ports?:    [...#PortObjAuthoring]
		sockets?:  [...#SocketObjAuthoring]
		devices?:  [...#DeviceObjAuthoring]
	})

	groups?: [...string]

	// Security Posture Fields (D9)
	sudo?:              bool
	"inject_ssh_keys"?: bool
	"ssh_keys"?:        [...string]
})

// ============================================================================
// 2. #LXM_RESOLVED — Strict Canonical Manifest Schema (Consumed by Reconciler)
// ============================================================================

#LXM_RESOLVED: close({
	schema: "lxm/config/v2"
	name:   string & strings.MinRunes(1)
	type:   #InstanceType | *"container"
	image?: #ImageRef // Optional for status: absent; status: present => image required is a Go invariant (F1)
	user:   string & strings.MinRunes(1)
	status: "present" | "absent"
	state?: "running" | "stopped" // Go normalizer default "running"; state with status: absent is a Go ValidatePostMerge error (F2)

	provider?: #ProviderType
	remote?:   #RemoteName
	target?:   #ClusterTarget
	project?:  #ProjectName
	remotes?: {
		[#RemoteName]: #RemoteObjAuthoring
		[#RemoteNameInvalid]: _|_
	}

	limits?: #LimitsResolved
	vm?:     #VMConfigResolved

	// Explicit provider instance-config passthrough; lxm-managed keys rejected
	// Go-side.
	config?: {[string]: string}

	// Normalized mount objects ONLY (no strings, no maps). Volume references
	// remain references and are resolved by the loader (issue #60).
	// Authoritative Security Gate: literal sources MUST be absolute.
	mounts: [...(#MountObjResolved | #MountVolumeObjResolved)]

	// Fleet-scoped mount volume registry (issue #60)
	volumes?: {[#VolumeName]: #VolumeObjResolved}

	// Provider device passthrough, resolved shape (issue #59)
	devices?: [...#DeviceObjResolved]

	networks: [...close({
		name:   string
		ipv4?:  string
		parent: string
	})]

	disks?: [...#DiskObjResolved]

	ports?: [...#PortObjResolved]

	sockets?: [...#SocketObjResolved]

	vswitches?: [...close({
		name:      string
		status:    #VSwitchStatus
		type:      "bridge" | "ovn"
		parent?:   string
		driver?:   "native" | "openvswitch"
		ipv4?:     string
		ipv6:      "none"
		nat:       bool
		group?:    string
		internet:  bool
		mtu?:      int
		config?:   {[string]: string}
		host_access?: bool
		member?:   #ClusterTarget
		via?:      string & =~"^([0-9]{1,3}\\.){3}[0-9]{1,3}$"
	})]

	network_policy?: close({
		internal_cidrs?: [...string]
		allow: [...close({
			from:      string
			to:        string
			direction: "both" | "egress"
		})]
		ingress_allow?: [...#IngressAllowObjResolved]
		egress_allow?:  [...#EgressAllowObjResolved]
	})

	image_remotes?: {
		[#ImageRemoteName]: string
		[#ImageRemoteNameInvalid]: _|_
	}

	// New feature blocks are validated structurally here and semantically in
	// Go; the resolved form is the same shape (defaults are materialised
	// Go-side before this schema is consulted).
	ovs?: #OvsConfigObj

	// Fleet host transport registry (ROUTES-SPEC §3). General form of
	// ovs.hosts: shared by every host-executing provider feature.
	hosts?: {[#HostKey]: #HostTarget}

	// Fleet-scoped kernel host routes owned by lxm (ROUTES-SPEC §2).
	host_routes?: #HostRoutesObj
	routing?: #RoutingObj
	assertions?: [...#AssertionObj]

	wait: #WaitConfig

	recipes: [...close({
		run_as:  string
		scripts: [...string] & [_, ...]
		rerun?:  "always" | "on_change"
	})]

	"cloud-init-include"?: [...string]
	Y1="cloud-init"?:      string
	Y2="cloud-init-file"?: string
	"network-config"?:     string

	if Y1 != _|_ && Y2 != _|_ {
		_|_
	}

	groups?: [...string]

	// Security Posture Fields (D9)
	sudo?:              bool
	"inject_ssh_keys"?: bool
	"ssh_keys"?:        [...string]
})
