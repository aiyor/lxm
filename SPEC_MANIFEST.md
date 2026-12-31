# lxm v2 Manifest Specification

## 1. Overview & Schema Boundary

`lxm v2` manifests are declarative YAML documents defining desired LXD container fleet configurations. Manifest authoring is validated against two CUE schema definitions residing in `internal/config/schemas/v2.cue`:

1. **`#LXM_AUTHORING`**: The human authoring surface. Supports flexible shorthands, file-local variables (`vars:`), tilde expansion (`~`), and inheritance directives (`include`, `remove`, `replace`). Used for pre-compilation validation.
2. **`#LXM_RESOLVED`**: The strict, closed schema enforced on compiled manifests. Rejects all shorthands, directives, and unrecognized fields. Serves as the authoritative security gate enforcing clean mount destinations (`#CleanMountPath`) and absolute source paths (`source: =~"^/"`).

---

## 2. The 6-Step Compilation Pipeline

Manifest compilation converts raw YAML files into immutable `Manifest` objects through six sequential phases:

```mermaid
flowchart LR
    Step1["1. Parse YAML & Track Presence"] --> Step2["2. Normalize Shorthands & Defaults"]
    Step2 --> Step3["3. Merge Inheritance & Directives"]
    Step3 --> Step4["4. Anchored Regex Templating"]
    Step4 --> Step5["5. CUE Validation (#LXM_RESOLVED)"]
    Step5 --> Step6["6. Materialize Immutable Manifest"]
```

1. **Parse & Presence Tracking**: Parses YAML into `yaml.Node` trees while recording explicit key presence for presence-wins scalar merging.
2. **Normalize Shorthands & Defaults**: Normalizes mount authoring styles into `#MountObjResolved` structures, expands `wait` boolean shorthands into struct objects, and materializes default values.
3. **Merge Inheritance & Directives**: Resolves `include` / `base` manifests. Merges scalar values via presence-wins rules, recursive structs, and applies `remove` / `replace` list directives.
4. **Anchored Regex Templating**: Executes anchored regex parameter substitution for `{{ .Env.VAR }}`, `{{ .Vars.VAR }}`, `{{ .Group }}`, and `{{ .Name }}`. Unbound environment variables trigger **exit code 3**.
5. **CUE Validation**: Validates the merged structure against the strict `#LXM_RESOLVED` CUE schema.
6. **Immutable Manifest**: Instantiates an immutable `Manifest` struct ready for reconciler diff computation.

---

## 3. Merge & Inheritance Semantics

**Base manifest requirements.** An `include:`-able base file must satisfy all three properties; missing any one changes how the file is treated:

| Requirement | Consequence when missing |
| :-- | :-- |
| Filename starts with `_` | The file is loaded as an instance manifest (it needs `name`/`image`; it is not skipped as an inherited base). |
| `base: true` in the file | Load fails with `exit 3`: `file "..." has '_' prefix but base is not true; add 'base: true' to the file`. |
| At least one leaf `include:`s it | Directory discovery skips the file and it is never loaded, so the fleet-scoped state it declares (`vswitches:`, `network_policy:`, `ovs:`, `assertions:`) is not applied. |

Fleet-scoped declarations belong in an included base manifest, not in a standalone instance file: a non-`_` file that declares only fleet-scoped state and no `name`/`image` fails instance validation with a hint to mark it `base: true` and include it from an instance manifest (issue #24).

### 3.1 Instance Types (`type`)
The `type` field specifies the instance virtualization model:
* `type: container` (default): System container utilizing Linux kernel namespaces and cgroups.
* `type: virtual-machine` (or authoring shorthand `type: vm`): Hardware-isolated virtual machine running under QEMU/KVM.
* **Mutation Rule**: Switching `type` on an existing instance is non-transmutable and requires recreation (`RequiresRecreate = true`, forcing `RebuildFallback = true`).

### 3.2 Hardware Limits (`limits`)
Unified resource limits across containers and VMs:
```yaml
limits:
  cpu: 4             # Integer vCPU count (VM) / cgroup CFS quota (container), or cpuset range "0-3"
  memory: 8GiB       # Guest RAM size (VM) / memory cgroup limit (container)
  disk: 50GiB        # Root disk volume resize override
```

### 3.3 VM Hypervisor Settings (`vm`)
Exclusive configuration block for virtual machines:
```yaml
vm:
  boot_mode: uefi-secureboot  # "uefi-secureboot" | "uefi-nosecureboot" | "bios"
  secureboot: true            # Authoring shorthand for boot_mode (mutually exclusive with boot_mode)
  hugepages: false            # Back VM memory with host hugepages (limits.memory.hugepages)
  raw_qemu: ""                # QEMU hypervisor argument injection (raw.qemu)
```

### 3.4 Presence-Wins Scalar Merging
Scalar fields (e.g. `user`, `image`, `profiles`, `state`, `type`, `provider`, `remote`, `target`, `project`) merge according to node-level presence:
* **Omitted Field**: Inherits the base manifest value.
* **Explicitly Set Field**: Overrides the base manifest value, even when set to an explicit zero value. Note the `user` special case: a manifest that *omits* `user:` leaves the live instance's value alone (adoption); the `ubuntu` default applies only when lxm creates a new instance (issue #33).

### 3.5 Provider, Remote & Fleet Targeting (`provider`, `remote`, `target`, `project`, `remotes`)
`lxm` supports multi-provider execution (Incus 7.x and LXD), cluster member targeting, and remote
mTLS management:
```yaml
schema: lxm/config/v2
name: web-frontend
type: container
image: images:ubuntu/24.04

# Provider & Remote Routing
provider: incus       # "incus" | "lxd" | "auto" (default: auto-detected)
remote: lab-node1     # Target remote name declared in remotes.yaml or manifest
target: incus-node2   # Cluster member node for instance placement
project: production   # Incus/LXD project isolation boundary (default: "default")

# Manifest-Declared Remotes (Optional fleet-scoped endpoint definitions)
remotes:
  lab-node1:
    address: https://10.171.13.50:8443
    provider: incus
    project: production
    insecure: false
    server_certificate: "-----BEGIN CERTIFICATE-----\n...\n-----END CERTIFICATE-----" # optional pinned server PEM
    server_fingerprint: "64-char-sha256-hex"                                          # optional pinned SHA256 fingerprint
```

Fields allowed under each `remotes:<name>` entry: `address` (required string), `provider` (optional "incus" | "lxd"), `project` (optional string), `insecure` (optional bool), `protocol` (optional "https" | "unix"), `server_certificate` (optional PEM certificate string), `server_fingerprint` (optional 64-character SHA256 hex string; probes and pins the server certificate into the SDK connection when declared without server_certificate). Note: `insecure: true` is mutually exclusive with `server_certificate` and `server_fingerprint`. Neither certificate nor fingerprint pinning may be used with UNIX socket endpoints. Fingerprint probing requires an `https://` endpoint (or bare hostname without port). When both `server_certificate` and `server_fingerprint` are specified, the SHA-256 fingerprint computed from the certificate must match the declared `server_fingerprint`.

**Fleet-resolution hints, not placement attributes.** `provider:`, `remote:`, `target:` and
`project:` select the daemon connection for the invocation; they are not per-instance or per-object
placement controls:

* One invocation resolves exactly **one** value per plane. Every manifest loaded by the invocation
  must agree on each plane it declares; two different values (including `target:` values) fail with
  **exit 3** (`CONFIG_ERROR`) before any daemon mutation, naming both values and the workarounds
  (one directory per target, one manifest at a time, or a deliberate `--target` override).
* Per-instance placement within a single invocation is **not supported**. `target:` is a
  cluster-member selector for the whole invocation, not an instance-placement attribute.
* CLI flags (`--provider`, `--remote`, `--target`, `--project`) are the highest precedence and are
  invocation-wide: when any is passed it resolves the targeting planes for the run, and the
  manifests' targeting fields are not consulted. Otherwise manifest fields are used, falling back to
  `LXM_REMOTE`, the `remotes.yaml` default remote, and local provider auto-detection.

### 3.5.1 Network Schema (`#NetworkObj`)
Network interfaces are declared using the `#NetworkObj` schema:
```yaml
networks:
  - name: eth0
    ipv4: 10.10.10.50
    parent: lxdbr0
```
Fields allowed: `name` (required string), `ipv4` (optional IPv4 address string), `parent` (optional network bridge name string).

### 3.6 Virtual Switches (`#VSwitchObjAuthoring` / fleet-scoped)

> This section is the **canonical manifest-schema reference** for `vswitches:` and `network_policy:`
> (it mirrors the CUE schemas in `internal/config/schemas/v2.cue`). The feature-level spec — the
> generator matrix, CIDR decomposition, reconciliation/execution model, and verification — lives in
> [`NETWORK-SPEC.md`](NETWORK-SPEC.md). Keep the two schema tables in sync when either changes.

`vswitches:` declares provider managed virtual switches (Linux bridges or OVN overlay networks) that lxm creates and owns. It is **fleet-scoped**: the
union of every loaded manifest's `vswitches:` is compiled (identical duplicates dedup; conflicting
specs exit 3 citing both files). Usually declared in a `_base.yaml` and inherited via `include`.

```yaml
vswitches:
  - name: vmbr0
    type: bridge
    ipv4: 10.30.0.1/24
    group: vms

  - name: ovnbr0
    type: ovn
    parent: lxdbr0
    ipv4: 10.60.0.1/24
    group: ovnservices
    mtu: 1442

  - name: labbr0
    ipv4: 10.70.0.1/24
    group: lab
    host_access: true        # bridge-only: allow ingress from this bridge's gateway
```

| Field | Type | Default | Rules |
| :-- | :-- | :-- | :-- |
| `name` | string | — (required) | `=~"^[a-z][a-z0-9-]{0,30}$"`. |
| `type` | string | `"bridge"` | `"bridge"` \| `"ovn"`. `"bridge"` creates a local Linux bridge; `"ovn"` creates an Open Virtual Network overlay switch across cluster nodes. Immutable after create (exit 3). |
| `parent` | string | — | Uplink parent network (e.g. `lxdbr0` / `incusbr0`). Required on `type: ovn` (immutable after create, exit 3); optional/ignored on `type: bridge`. |
| `driver` | string | `"native"` | `"native" \| "openvswitch"`; bridge-only (forbidden on `type: ovn`); immutable after create (exit 3). |
| `ipv4` | string | — (required) | CIDR whose address is the **first usable host** (network `.1`); prefix `/8`–`/29` (Go-validated). Immutable after create (exit 3). |
| `ipv6` | string | `"none"` | v1 lock: only `"none"`. |
| `nat` | bool | `true` | → `ipv4.nat`. Setting `nat: false` while `internet: true` emits a plan warning that wildcard egress runs without source NAT. |
| `group` | string | — | Group membership; absence ⇒ managed for addressing only (no ACLs). |
| `internet` | bool | `true` | Only meaningful with `group`. `internet: false` on OVN virtual switches emits port 53 reject rules targeting derived upstream resolvers to block outbound DNS. |
| `mtu` | int | — | Optional MTU override (maps to `bridge.mtu` on OVN; must be ∈ [576, 65535]). |
| `host_access` | bool | `false` | Bridge-only opt-in: emit ingress `allow source=<gateway>/32 destination=<subnet>` (G10/R11) so the LXD host is not blocked by the ACL default-reject. Requires `group`; rejected on `type: ovn` in v1. |
| `config` | map[string]string | — | Optional backend-specific passthrough options (managed keys take strict precedence). |
| `member` | string | — | **Routing home** of a member-homed segment (issue #45): a cluster member name (or a `hosts:`/fleet transport key). Incus/LXD cannot create a member-local managed network (§3.6 clusters note; NETWORK-SPEC C10/§8.7), so the network object stays cluster-wide and lxm derives managed override routes for this subnet on every **other** cluster member, pointing at this member. The home member is part of the host-route observation scope while declared (ROUTES-SPEC §4.3). Requires a clustered provider (`type: ovn` is rejected). Immutable in practice — a re-home is detected and refused (ROUTES-SPEC §8.3). |
| `via` | string | — | Optional pinned IPv4 underlay address of the home member, used as the next hop of the derived routes. Overrides the address derived from `hosts[<home>]` / the cluster member URL; requires `member:`. Must be a usable unicast IPv4 literal (unspecified, multicast and loopback rejected). Never sent to the provider network config. |

An ungrouped vswitch gets no ACLs (stock routing). Removing `group` detaches the ACL; removing
the vswitch stops managing it (lxm never deletes networks).

**Clusters.** On a clustered Incus/LXD provider a vswitch bridge is created in two phases: lxm
stages a pending network on every member with only member-specific config (empty for today's field
set), then commits the full config in one targetless create. Every field above maps to a
cluster-wide key (`bridge.*`, `ipv4.*`, `ipv6.*`, `dns.*`, `security.*`, `user.*`); `user.*` keys
are illegal in a member-targeted request. **Per-member *network configuration* is not expressible**
— the network object is identical on every member by daemon contract. `member:` does **not** change
that: it declares only the segment's **routing home**, and the routing difference is carried by
derived host routes on the other members (ROUTES-SPEC §8; NETWORK-SPEC §8.7). The verified cluster
sequence, key table, and plan/apply surface are specified in
[`NETWORK-SPEC.md`](NETWORK-SPEC.md) §8.6 (issues #20/#23).

### 3.7 Network Policy (`network_policy` / fleet-scoped)

`network_policy:` is a group-based traffic policy compiled deterministically into LXD network ACLs
(`lxm-<vswitch>`, `reject` default). Fleet-scoped; `allow` entries, `ingress_allow`/`egress_allow`
grants, and `internal_cidrs` are unioned and deduplicated across manifests
(identical dedup; conflicting `(from,to)` with differing `direction` ⇒ exit 3). The feature-level
policy semantics and ACL compilation live in [`NETWORK-SPEC.md`](NETWORK-SPEC.md) §3.2/§4/§5
(R13/G12).

```yaml
network_policy:
  internal_cidrs:              # optional; ADDITIVE to the locked default internal set (§3.6/NETWORK-SPEC §5.2)
    - 192.168.77.0/24
  allow:
    - from: vms                # required; a group with ≥1 vswitch
      to: services             # required; a group with ≥1 vswitch
      direction: both          # "both" (default, mutual) | "egress" (one-way initiation)
  ingress_allow:
    - to: lab                  # required; target group
      source: 100.99.45.41/32  # required; explicit IPv4 CIDR
      protocol: tcp            # "tcp" (default) | "udp"
      ports: ["22", "3000-3999"] # optional; omitted = all ports
  egress_allow:                # issue #75: scoped external egress for internet: false groups
    - from: isolated-workers   # required; source group
      destination: 192.0.2.10/32 # required; explicit IPv4 CIDR, prefix length ≥ /8
      protocol: tcp            # "tcp" (default) | "udp"
      ports: ["443", "3128"]   # optional; omitted = all ports
```

`allow` entries reference network groups (from `vswitches[].group`):

| Field | Type | Default | Rules |
| :-- | :-- | :-- | :-- |
| `from` | string | — (required) | A group with ≥1 vswitch; unknown group ⇒ exit 3. |
| `to` | string | — (required) | A group with ≥1 vswitch; unknown group ⇒ exit 3. |
| `direction` | string | `"both"` | `"both"` (mutual) \| `"egress"` (one-way initiation). |

`ingress_allow` entries admit external client CIDRs into a target group:

| Field | Type | Default | Rules |
| :-- | :-- | :-- | :-- |
| `to` | string | — (required) | Target group with ≥1 present vswitch; unknown group ⇒ exit 3. |
| `source` | string | — (required) | Explicit IPv4 CIDR, canonicalized with `net/netip`; bare addresses/hostnames/zones/4-in-6/IPv6 ⇒ exit 3. A source overlapping the target vswitch subnet ⇒ exit 3 (intra-switch traffic is unfiltered); a source overlapping another managed vswitch subnet warns (use a group-to-group allow); `0.0.0.0/0` warns. |
| `protocol` | string | `"tcp"` | `"tcp"` \| `"udp"`. |
| `ports` | []string | — | Optional LXD ACL destination ports: single ports, `a-b` ranges, comma lists; canonicalized/sorted/deduped, 1–65535, range `start < end`; omitted/empty ⇒ all ports. |

`egress_allow` entries (issue #75) admit scoped external egress from a group — the symmetric
counterpart of `ingress_allow`, meaningful for `internet: false` groups:

| Field | Type | Default | Rules |
| :-- | :-- | :-- | :-- |
| `from` | string | — (required) | Source group with ≥1 present vswitch; unknown group ⇒ exit 3. Compiled into every `internet: false` vswitch of the group (an `internet: true` crowd is warned as ineffective). |
| `destination` | string | — (required) | Explicit IPv4 CIDR, canonicalized (`net/netip`, masked). Bare addresses/hostnames/zones/4-in-6/IPv6 ⇒ exit 3. `0.0.0.0/0` ⇒ exit 3 pointing at `internet: true`; **every prefix shorter than `/8` ⇒ exit 3** (no `/1`+`/1` bypass). A destination overlapping any declared vswitch subnet ⇒ exit 3 (use a group-to-group `allow`). A destination inside the locked internal/link-local set is allowed but warned. |
| `protocol` | string | `"tcp"` | `"tcp"` \| `"udp"`. |
| `ports` | []string | — | Same ACL destination-port syntax/canonicalization as `ingress_allow`; omitted/empty ⇒ all ports. |

Rules: `from == to` is a no-op (intra-group is already allowed; plan warning); `internal_cidrs`
entries must be valid CIDRs, are additive to the locked default internal set (RFC1918 supernets,
`100.64/10`, loopback, link-local) that `internet: true` groups may not reach, and duplicates dedup
silently. `ingress_allow` compiles to ingress-only allows on every vswitch of `to` (G11);
`egress_allow` compiles to egress-only allows on every `internet: false` vswitch of `from` (G12),
with **no ingress counterpart** because ACL allows are stateful (NETWORK-SPEC C5/R13). Duplicate
normalized rules within one manifest ⇒ exit 3 for both grant lists; identical rules across fleet
manifests dedup silently. `network_policy` is a whole-object inheritance field: a leaf that declares
any `network_policy` replaces the base object, so keep `allow`/`ingress_allow`/`egress_allow`
together in the same layer.

### 3.8 List Directives (`remove` and `replace`)
List fields (`mounts`, `networks`, `recipes`, `disks`, `ports`, `sockets`, `devices`) concatenate
by default; `ports`, `sockets`, `disks` and `devices` use name-identity merging (a same-named
overlay entry replaces the base entry wholesale), while the other lists concatenate. Fleet-scoped
maps (`volumes`, `image_remotes`, `hosts`) merge key-wise (overlay wins). Inheritance behavior can
be modified using directives:

```yaml
remove:
  mounts: ["/var/data"]
  recipes: ["recipes/db/install.sh"]
  disks: ["data"]
  ports: ["dns"]
  sockets: ["agent"]
  devices: ["kvm"]
  volumes: ["old-shared"]
replace:
  networks:
    - name: eth0
      ipv4: 10.10.10.50
      parent: lxdbr0
  disks:
    - name: data
      size: 100GiB
      path: /var/lib/postgresql
  ports:
    - {name: web, listen: 127.0.0.1:8080, connect: 127.0.0.1:80}
  sockets:
    - {name: broker, listen: "unix:/run/broker.sock", connect: "unix:/run/host-broker.sock", bind: instance}
  devices:
    - {name: kvm, type: unix-char, path: /dev/kvm}
```

* **`remove` Matching**: `remove.mounts` matches by normalized destination path (`filepath.Clean`),
  `remove.networks` matches by network interface `name`, `remove.recipes` matches by script path
  (the path as written in `scripts:`/the shorthand, compared with `filepath.Clean`; matching a
  recipe's metadata `name` is **not** implemented — remove by the referenced path instead),
  `remove.disks` matches by
  disk `name`, `remove.ports` matches by port `name`, `remove.sockets` matches by socket
  `name`, and `remove.devices`/`remove.volumes` match by manifest name. Non-matching `remove`
  directives fail compilation with **exit code 3**.
* **`replace` Directive**: Completely replaces inherited list items with the newly declared items.
* **`ports` merge**: same-named entries replace wholesale (omitted fields reset to defaults; `nat`
  does not leak from the base); duplicate names within one source layer are rejected before
  merging. An empty `replace.ports: []` is a no-op (the list-directive convention); use
  `remove.ports` to clear an inherited list. A non-empty `replace.ports` wins over the same
  manifest's local `ports:` list, matching the other list fields.
* **`sockets` merge**: the same name-identity, whole-entry rules as `ports` — an omitted `bind`
  resets to `host`, an omitted `uid`/`gid`/`mode` resets to the daemon default, `remove.sockets`
  drops by name, an empty `replace.sockets: []` is a no-op, and duplicate names within one source
  layer are rejected before merging.
* **`devices` merge**: name-identity whole-entry replacement like `ports`/`sockets`; duplicate
  names within one layer are rejected, `remove.devices` drops by name, and a non-empty
  `replace.devices` wins over the same manifest's local list.
* **`volumes` merge**: key-wise overlay-wins within an include chain, like `image_remotes`;
  `remove.volumes` deletes by name (a missing name is exit 3).

### 3.9 Data Disks (`disks` / containers & VMs)

> This section is the **canonical manifest-schema reference** for `disks:` (it mirrors the CUE
> schemas in `internal/config/schemas/v2.cue`). The feature-level spec — the mode × ownership
> matrix, verified LXD constraints, reconciliation/execution model, and locked behavioral rules —
> lives in [`STORAGE-SPEC.md`](STORAGE-SPEC.md). Keep the two schema tables in sync when either
> changes.

`disks:` attaches **additional storage-pool custom volumes** to containers and virtual machines. It
is **instance-scoped** (declared on the leaf manifest, inherited like other lists). Containers
support **filesystem volumes only** (a container can attach a filesystem custom volume at a path;
`path` is required and `bus` is forbidden). Virtual machines support both filesystem and block
mode. Each disk is one of four combinations of two orthogonal axes:

* **Mode** — filesystem (guest-mounted) vs block (raw device) — selected by `path` presence.
* **Ownership** — lxm-managed (lxm provisions the volume) vs external (a pre-existing custom volume)
  — selected by `source` presence.

```yaml
schema: lxm/config/v2
name: db-vm
type: vm

disks:
  - name: data                    # filesystem (managed)
    size: 100GiB                  # required (managed); forbidden when source set
    path: /var/lib/postgresql     # presence ⇒ filesystem mode; required on a container

  - name: wal                     # block (managed)
    size: 20GiB
    bus: nvme                     # block-only (VM-only); default "virtio-scsi"

  - name: shared-fs               # filesystem (external)
    source: web-root-vol          # pre-existing custom volume
    pool: fast-pool
    path: /srv/www
    readonly: true

  - name: shared-block            # block (external)
    source: ceph-osd-vol
    pool: fast-pool
```

A container attaches only the filesystem rows:

```yaml
name: archive-01
type: container
disks:
  - name: data                    # filesystem (managed): <instance>-<name> volume
    size: 50GiB
    path: /var/lib/archive        # required
  - name: assets                  # filesystem (external)
    source: shared-assets
    path: /srv/assets
    readonly: true
```

| Field | Type | Default | Rules |
| :-- | :-- | :-- | :-- |
| `name` | string | — (required) | `=~"^[a-z][a-z0-9-]{0,30}$"`, must not be `root`. Primary identity; LXD device key `disk-<name>`. |
| `status` | string | `"present"` | `"present"` \| `"absent"`. `absent` declares removal of the device and detaches only — lxm never deletes the volume (STORAGE-SPEC §7.5); the `path`/`bus` container guards are skipped for `absent`. `attach` is forbidden with `absent`. |
| `attach` | bool | `true` | `false` keeps the disk declared (a managed volume is still provisioned) but does not attach the device. |
| `size` | string | — | `#ByteSize` (same grammar as `limits.disk`). **Required** when `source` is unset (managed). **Forbidden** when `source` is set (external). Never written to the device map. |
| `pool` | string | `"default"` | Storage pool name. |
| `path` | string | — | Guest mount path (`#CleanMountPath`). **Presence selects filesystem mode**; absence selects block mode. Allowed with or without `source`. **Required on a container** (exit 3: block mode is VM-only). |
| `source` | string | — | Name of a pre-existing custom storage volume in `pool`. **Presence selects external ownership**; absence selects lxm-managed (volume `<instance>-<name>`). Mutually exclusive with `size`. |
| `readonly` | bool | `false` | Maps to device `readonly: "true"`. |
| `bus` | string | `"virtio-scsi"` | `"virtio-scsi"` \| `"virtio-blk"` \| `"nvme"` → device `io.bus`. **Block mode only**; rejected when `path` is set and **rejected on containers**. The default `virtio-scsi` is LXD's own bus default and is omitted from the device map (`io.bus` is emitted only for non-default buses). |

Mode × ownership matrix (see [`STORAGE-SPEC.md`](STORAGE-SPEC.md) §3 for the full device shape):

| Mode | `source` | `path` | `size` | Volume content type | Container? |
| :-- | :-- | :-- | :-- | :-- | :-- |
| FS (managed) | derived `<inst>-<name>` | set | required | `filesystem` | yes |
| FS (external) | set | set | forbidden | `filesystem` | yes |
| Block (managed) | derived `<inst>-<name>` | — | required | `block` | no — exit 3 |
| Block (external) | set | — | forbidden | `block` | no — exit 3 |

Post-merge validation (`ValidatePostMerge`): `name` required, `!= "root"`, unique within `disks`;
the union of `mounts[].path` and filesystem `disks[].path` (cleaned) has no duplicate mount paths
(exit 3). Size rules: `size` with `source` is forbidden by CUE; `size` required for managed disks
(`source` unset) is enforced Go-side in `LoadConfig` normalization.

Container normalization/guards (`status: present` entries, exit 3): a container disk with no
`path` fails with
`disk "<name>" of instance "<inst>": block-mode disks require type: virtual-machine (a container can only attach a filesystem custom volume at a path)`;
a container disk with `bus` fails with
`disk "<name>" of instance "<inst>": bus is only supported for block-mode VM disks (containers attach filesystem volumes at a path)`.
Both guards are Go-side (type normalization runs before resolved CUE validation). `status: absent`
entries skip them.

**Lifecycle (locked, STORAGE-SPEC §7).** Growing a managed volume is online (no restart); shrinking
and a filesystem ⇄ block switch are exit 3. Removing a disk — or `status: absent` — **detaches the
device only**: a managed volume is kept and reported as an orphan
(`… is detached but not deleted (lxm never deletes storage volumes); run 'lxm disk gc' to reclaim it`),
and `lxm disk gc` is the explicit reclamation path. Managed container volumes are
`content_type=filesystem` and carry `user.lxm.managed=true` (the GC/marker guard). Instance recreate
keeps managed volumes (create/grow ops only, never delete), so their data survives the rebuild.
`disks:` has **no `shift:` key** — custom volumes are idmapped by the provider automatically for
exclusive unprivileged attachment (a shared volume needs the external pre-step
`security.shifted=true`). Container disk paths also participate in the issue-#63 tmpfs shadow
advisory (`/run`, `/var/run`, `/tmp`, … — STORAGE-SPEC §7.7).

### 3.10 Image References & Remotes (`image` / `image_remotes` / fleet-scoped)

> This section is the **canonical manifest-schema reference** for `image:` and `image_remotes:`
> (it mirrors the CUE schemas in `internal/config/schemas/v2.cue`). The feature-level spec — remote
> resolution order, the canonical type-qualified local alias, the fetch decision, and the Phase −1
> execution model — lives in [`IMAGE-SPEC.md`](IMAGE-SPEC.md). Keep the two schema tables in sync
> when either changes.

`image:` is a LXD image reference. Its interpretation depends on its form:

| Form | CUE match | Behaviour |
| :-- | :-- | :-- |
| hex fingerprint (12–64 hex chars) | `#Fingerprint` | **Local only.** Never fetched. A miss fails at apply (exit 4) exactly as today. |
| bare alias (no `:`) | `#LocalAlias` | **Local only.** Never fetched. A miss fails at apply (exit 4) exactly as today. |
| `remote:alias` (exactly one `:`) | `#RemoteAlias` | **Remote.** When the canonical local alias is not cached, lxm looks the image up on the named remote (a simplestreams server) and fetches it before create/recreate. |
| `local:<fingerprint|alias>` | `#ProviderLocalImageRef` | **Explicit provider-local.** Never resolved through `image_remotes` and never fetched: the inner reference names an image already present in the managed provider's store. `local` is a reserved `image_remotes` name. See [IMAGE-SPEC §2.5](IMAGE-SPEC.md). |

```yaml
image: ubuntu:22.04        # remote:alias — fetched into the local store when uncached
image: jammy                # bare local alias
image: 8d3c…d7c             # fingerprint
image: local:8d3c…d7c       # explicit provider-local: never fetched (airgapped)
image: local:lab-ubuntu     # explicit provider-local alias (seeded with lxm image import)
```

The provider-local store is maintained with `lxm image list|import` (seeding) and, since issue #66,
`lxm image publish|delete` (publish a stopped instance as a local image / delete a superseded one).
See [IMAGE-SPEC §2.5–§2.6](IMAGE-SPEC.md).

The `remote:alias` form is resolved and fetched; the fetched image is tagged in the local LXD store
with a deterministic, **type-qualified** local alias — `ubuntu/22.04` for containers,
`ubuntu/22.04/vm` for virtual machines — which is what create/rebuild payloads use as
`Source.Alias`. Bare aliases and fingerprints keep their literal identity.

`image_remotes:` maps a remote **name** to a simplestreams **URL**. It is **fleet-scoped**: the
effective registry is the union of every loaded manifest's declarations plus the locked built-ins
(`ubuntu`, `ubuntu-daily`, `images`), with a same-named declaration overriding a built-in. Usually
declared in a `_base.yaml` and inherited via `include`. Rich URL validation (scheme, host,
loopback-http rule) and URL canonicalization run Go-side in `ValidatePostMerge`.

```yaml
schema: lxm/config/v2
image_remotes:
  ubuntu: https://cloud-images.ubuntu.com/releases   # overrides the built-in (e.g. to a mirror)
  corp-images: https://images.corp.example.com       # custom remote
```

| Field (map key) | Type | Default | Rules |
| :-- | :-- | :-- | :-- |
| `<remote>` | string | — | `=~"^[a-zA-Z0-9_.-]+$"` (same charset as the remote part of `#RemoteAlias`); `local` is reserved for provider-local image references (declaring it fails with exit 3). Declared in `#LXM_AUTHORING`; enforced by `#LXM_RESOLVED` (paired `#ImageRemoteName` / `#ImageRemoteNameInvalid` patterns) and by Go (`validateImageRemoteNames`, run from `ValidatePostMerge` and `MigrateManifest`), which reports the offending key with a precise message on every load and compile path. |
| `<url>` | string | — | `http://` or `https://` URL with a non-empty host. Scheme `https` required in production; `http` only for loopback hosts. Canonicalized (lowercase scheme+host, trailing `/` trimmed) before storage and comparison. Go-validated in `ValidatePostMerge`. |

Merge semantics: within an include chain `image_remotes` merges **key-wise** (overlay wins per
remote name); across sibling manifests identical `(name, url)` duplicates dedup silently and the
same name with a different canonical URL fails with **exit code 3** citing both files. Referencing
an undeclared remote in `image:` fails at plan time with **exit code 3**; disabling fetch
(`LXM_IMAGE_FETCH=0`) turns an uncached remote reference into the same plan-time error.

### 3.11 Published Ports (`ports:` / fleet-scoped listener uniqueness)

> Canonical feature specification: [`PORTS-SPEC.md`](PORTS-SPEC.md). This section is the manifest
> schema reference and must stay in sync with `internal/config/schemas/v2.cue`.

Each `ports:` entry compiles to one native LXD/Incus `proxy` device named `proxy-<name>` carrying
`user.lxm.managed: "true"`. Omission from the manifest deletes the device on the next apply.

| Field | Type | Default | Rules |
| :-- | :-- | :-- | :-- |
| `name` | string | — (required) | `^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$` (valid device name on both daemons), unique per instance/layer. |
| `listen` | string | — (required) | Explicit `IP:port` literal (IPv6 bracketed, port 1–65535, no hostname/zone/4-in-6/protocol prefix). |
| `connect` | string | — (required) | Explicit `IP:port` literal; wildcard is rejected. |
| `proto` | string | `"tcp"` | `tcp` \| `udp`; materialized by the loader. |
| `nat` | bool | `false` | DNAT mode; required for `type: virtual-machine`. IPv4 only, explicit non-loopback `listen`, explicit `connect` equal to a declared `networks[].ipv4`. Loopback + NAT is rejected (runtime-broken on both daemons). |

Inheritance: merged by `name` with **whole-entry replacement** (`replace.ports` replaces the list,
`remove.ports: [name]` drops entries; unmatched removes are errors; an empty `replace.ports: []` is
a no-op like every list directive — use `remove.ports` to clear). Duplicate names within one
source layer are rejected before merging. Cross-field rules: a NIC named `proxy-<name>` collides
with the port device; same-instance listeners must not conflict (wildcard-aware); `nat: true`
requires a static IPv4 NIC; VMs require `nat: true`; `nat: true` on a non-bridged/routed NIC (OVN,
macvlan, physical, sriov) is a hard error at the network layer. Fleet-wide, the same `(proto, addr, port)` listener may be
declared by only one instance (wildcard dual-stack rules; exit 3 citing both files), validated
over the full loaded manifest set before selector filtering.

```yaml
ports:
  - {name: web, listen: 127.0.0.1:8080, connect: 127.0.0.1:80}
  - {name: dns, listen: 127.0.0.1:5353, connect: 127.0.0.1:53, proto: udp}
```

Unmarked pre-existing `proxy-<name>` devices are never adopted: a declared collision is a plan-time
error (exit 3). Foreign proxy devices without the marker are preserved untouched; profile-provided
proxies are unmanaged and produce a plan warning when shadowed. See PORTS-SPEC.md §5–§11 for the
full validation, NAT, conflict, output and version-compatibility contracts.

### 3.12 Unix-Domain Socket Proxies (`sockets:` / container-only)

> Canonical feature specification: [`SOCKETS-SPEC.md`](SOCKETS-SPEC.md). This section is the manifest
> schema reference and must stay in sync with `internal/config/schemas/v2.cue`.

Each `sockets:` entry compiles to one native LXD/Incus `proxy` device named `socket-<name>` carrying
`user.lxm.managed: "true"` plus the namespace marker `user.lxm.kind: "socket"`. Omission from the
manifest deletes the device on the next apply. The block is **container-only**: both daemons support
proxy devices on VMs only with `nat: true`, and NAT cannot proxy Unix endpoints (exit 3).

| Field | Type | Default | Rules |
| :-- | :-- | :-- | :-- |
| `name` | string | — (required) | `^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$` (valid device name on both daemons), unique per instance/layer. Device key `socket-<name>`. |
| `listen` | string | — (required) | `unix:<absolute clean path>`; the instance side when `bind: instance` (created by the daemon), the host side when `bind: host`. |
| `connect` | string | — (required) | `unix:<absolute clean path>`; the host side when `bind: instance` (the service must already be listening), the instance side when `bind: host`. |
| `bind` | string | `"host"` | `host` \| `instance`; materialized by the loader and always emitted to the device. `host` listens on the host and forwards into the instance; `instance` listens inside the instance and forwards to the host. |
| `uid` | int | daemon `0` | Optional listening-socket owner uid, `0`–`2147483647`; emitted only when declared. This is the socket-owner option, **not** `security.uid` (which is out of scope). |
| `gid` | int | daemon `0` | Optional listening-socket group gid, `0`–`2147483647`; emitted only when declared. |
| `mode` | string | daemon `"0644"` | Optional quoted octal permission bits (`"0660"`; unquoted YAML integers are canonicalized). Accepted range `"0000"`–`"0777"`, canonical form `0[0-7]{3}`; only permission bits are accepted (setuid/sticky are dropped by the daemons). |

Inheritance: merged by `name` with **whole-entry replacement** (`replace.sockets` replaces the list,
`remove.sockets: [name]` drops entries; unmatched removes are errors; an empty `replace.sockets: []`
is a no-op like every list directive — use `remove.sockets` to clear). Duplicate names within one
source layer are rejected before merging; an override resets omitted `bind`/`uid`/`gid`/`mode` to
their defaults. Endpoints are validated as absolute, clean `unix:` paths within the Linux `sun_path`
limit (107 bytes); abstract `@` sockets, relative paths and `tcp:`/`udp:` endpoints are rejected.
Cross-field rules: a NIC named `socket-<name>` collides with the socket device; the **host-side**
path (`connect` for `bind: instance`, `listen` for `bind: host`) is a host-global resource and must
be unique across the whole loaded fleet (exit 3 citing both files); the instance-side `listen` path
must be unique within the instance (the same path on different instances is fine). The block is
closed: `nat`, `proto`, `proxy_protocol`, `security.*`, and per-socket `status` are rejected.

```yaml
sockets:
  - name: broker
    listen: unix:/run/sshigit/broker.sock
    connect: unix:/run/sshigit-broker/lab1.sock
    bind: instance
    uid: 1000
    gid: 1000
    mode: "0660"
```

`ports:` and `sockets:` share one ownership scheme because both compile to `proxy` devices: managed
port devices carry no `user.lxm.kind` (which preserves pre-existing devices in the ports namespace),
while managed socket devices carry `user.lxm.kind: "socket"`. Each namespace is diffed by its own
marker, so neither claims the other's devices; unmarked pre-existing `socket-<name>` devices are
never adopted (a declared collision is a plan-time error, exit 3). The feature needs the daemon
`proxy_unix` extension (and `proxy_unix_dac_properties` when `uid`/`gid`/`mode` are used); a missing
extension is exit 4. See SOCKETS-SPEC.md §2–§12 for the shared encoding, daemon-verified socket
semantics, output and version-compatibility contracts.

### 3.13 Routing Intent (`routing:` / per-instance)

`routing:` declares one instance's participation in a routing fabric. It is an **observation
model**: lxm asserts topology invariants and runs data-plane probes from it, but never generates
FRR configuration and never manages the routing daemon (see [`ROUTING-SPEC.md`](ROUTING-SPEC.md)).

| Field | Type | Default | Rules |
| :-- | :-- | :-- | :-- |
| `daemon` | string | `frr` | Only `frr` is modelled. |
| `role` | `speaker` \| `reflector` | `speaker` | Route reflector vs speaker/client. |
| `local_as` | int | — | 1–4294967295. Required when `peers:` or `originate:` are declared. |
| `router_id` | string | — | IPv4 address (FRR router-id identity). |
| `address` | string | — | This instance's own peer-visible IPv4 address, used only by the static topology checks to resolve peers (lxm never configures it). Set it when BGP session addresses differ from `router_id` and the NIC addresses; otherwise `networks[].ipv4`/`router_id` are used. |
| `peers[].address` | string | — | Peer IP. Duplicates rejected. |
| `peers[].remote_as` | int | — | 1–4294967295. |
| `peers[].role` | `reflector` \| `client` \| `peer` | — | Annotation used by the topology checks. |
| `peers[].next_hop_self` | bool | `false` | Whether this router sets next-hop-self on that session; feeds the #28 topology check. |
| `originate[]` | CIDR list | — | Prefixes the instance is expected to advertise (validated as CIDRs). |

```yaml
schema: lxm/config/v2
name: r1
image: local:lab-frr
routing:
  daemon: frr
  role: speaker
  local_as: 65001
  router_id: 10.30.4.11
  peers:
    - address: 10.30.4.1
      remote_as: 65000
      role: reflector
  originate: [10.30.16.0/20]
```

`routing:` is per-instance and merged presence-wins within an include chain (a leaf's block replaces
a base's block whole). There is no fleet-wide `routing:` key.

### 3.14 Data-Plane Assertions (`assertions:` / fleet-scoped)

`assertions:` is a fleet-scoped list of checks, typically declared in `_base.yaml` and inspected
from every leaf. Static checks run in `lxm plan` (advisory); live probes run after `lxm apply` and
on demand via `lxm verify` (see [`ROUTING-SPEC.md`](ROUTING-SPEC.md) §5).

| Field | Type | Default | Meaning |
| :-- | :-- | :-- | :-- |
| `name` | string | — | Unique check name (`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$`). Declared twice with different specs ⇒ exit 3. |
| `type` | enum | inferred | `reachability`, `path-mtu`, `bgp-peer`, `bgp-originate`, `bgp-rib-failure`, `path-diversity`. Inferred from the fields when omitted (see below). |
| `from` | string | — | Instance the probe runs inside (or the vantage router for BGP checks). |
| `to` | string | — | Target: an instance name or an IP/CIDR. |
| `protocol` | `icmp` \| `tcp` | `icmp` | `reachability` only; `tcp` requires `port`. |
| `port` | int | — | TCP port for `protocol: tcp`. |
| `mtu` | int | — | Declared Link MTU for `path-mtu` (payload = MTU − 28). |
| `size` | int | — | Explicit ICMP payload bytes (alternative to `mtu`). |
| `peer` | string | — | BGP neighbour address for `bgp-peer`. |
| `remote_as` | int | — | Expected remote AS (optional validation). |
| `min_prefixes` | int | `0` | Minimum received-prefix count for `bgp-peer` (catches Established-but-PfxRcd=0). |
| `prefix` | CIDR | — | Prefix for `bgp-originate`, `bgp-rib-failure`, `path-diversity`. |
| `min_paths` | int | `2` | Minimum BGP paths for `path-diversity` (must be ≥ 2). |
| `severity` | `error` \| `warn` | `error` | `warn` reports without failing `lxm verify`/`apply`. |
| `timeout` | duration | `10s` | Per-probe timeout. |

Inference rules (when `type:` is omitted): `peer` ⇒ `bgp-peer`; `prefix` + `min_paths` ⇒
`path-diversity`; `prefix` ⇒ `bgp-originate`; `from` + `to` + payload (`mtu`/`size`) ⇒ `path-mtu`;
`from` + `to` ⇒ `reachability`. Ambiguous declarations require an explicit `type:`.

```yaml
schema: lxm/config/v2
base: true
assertions:
  - name: pod-b-reachable-from-r1
    from: r1
    to: 10.30.32.1
    protocol: icmp
  - name: rr-prefixes
    type: bgp-peer
    from: r1
    peer: 10.30.4.1
    min_prefixes: 1
  - name: pod-b-originated
    type: bgp-originate
    from: r2
    prefix: 10.30.32.0/20
  - name: path-mtu-1450
    type: path-mtu
    from: r1
    to: r2
    mtu: 1450
```

Merge semantics: `assertions:` concatenates within an include chain (like `vswitches:`) and the
fleet union dedups by `name`; conflicting specs under the same name fail with exit 3.

### 3.15 Raw Open vSwitch (`ovs:` / fleet-scoped, lxm-owned)

`ovs:` declares Open vSwitch state that lxm owns outright — bridges, OpenFlow flows, L3 internal
ports, SPAN mirrors, per-port QoS and NetFlow/sFlow telemetry ([`OVS-SPEC.md`](OVS-SPEC.md)). It is
disjoint from `vswitches:` by design: **a bridge is Incus-managed or lxm-managed, never both**, and
`plan` refuses a bridge declared in both (exit 3).

| Field | Type | Default | Rules |
| :-- | :-- | :-- | :-- |
| `cookie_prefix` | hex string | `0x6c78` | Non-zero 16-bit tag. lxm owns flows whose cookie carries this prefix; foreign flows are never touched. |
| `hosts` | map name → target | — | `local` or `ssh://[user@]host[:port]`. Names are referenced by `bridges[].member`. The fleet-scoped top-level `hosts:` registry (§3.17) also supplies transports to OVS bridge resolution; the same key declared with two different targets is exit 3. |
| `bridges[].name` | string | — | 1–15 chars, OVS bridge name charset. Unique across the fleet. |
| `bridges[].member` | string | local | A key in `hosts`: the node that owns this bridge. Omitted means **the machine lxm runs on**; set it whenever the bridge lives on a declared remote node (the supported multi-node shape). |
| `bridges[].fail_mode` | `standalone` \| `secure` | — | Immutable after create. |
| `bridges[].datapath_id` | hex string | — | Optional pin (1–16 hex digits); immutable after create. |
| `bridges[].flows[]` | list | — | `id` (stable identity, hashed to the cookie), `priority` (0–65535), `table` (0–254, default 0), `match` (modelled allow-list), `actions` (ordered; symbolic or `{raw: …}`). |
| `bridges[].l3_ports[]` | list | — | Internal ports with `ipv4`/`ipv6` CIDRs and optional `routes[]` (`to`, `via`). |
| `bridges[].mirrors[]` | list | — | SPAN: `name`, one selector (`select_all`/`select_src_port`/`select_dst_port`), `output_port`. |
| `bridges[].qos[]` | list | — | `port`, `ingress_policing_rate` (kbps, > 0), `ingress_policing_burst` (kbits). |
| `bridges[].netflow` | object | — | `targets[]` (`ip:port`), optional `active_timeout`. |
| `bridges[].sflow` | object | — | `targets[]`, `sampling`, `polling`. |

```yaml
schema: lxm/config/v2
base: true
ovs:
  cookie_prefix: "0x6c78"
  hosts:
    lab: ssh://root@10.30.1.10
  bridges:
    - name: ovslab0
      member: lab
      fail_mode: secure
      flows:
        - id: deny-icmp
          priority: 100
          match: { icmp: true }
          actions: [ drop ]
        - id: default-normal
          priority: 10
          match: {}
          actions: [ normal ]
      l3_ports:
        - name: r1
          ipv4: 10.90.1.1/24
```

Reconciliation is by name for bridges/L3 ports/mirrors/QoS/telemetry and by flow `id` → cookie for
flows (an action change is an update, not a delete+add). lxm never deletes foreign objects; leaving
a declaration out stops managing it (bridge deletion is not automatic). Instance-NIC attachment to
an lxm-managed bridge is not implemented; the reserved instance markers are `user.lxm.ovs.bridge`
and `user.lxm.ovs.port`.

### 3.16 Recipes (`recipes:` / instance-scoped)

> This section is the canonical manifest-schema **and state contract** for `recipes:`. The
> user-facing walkthrough is [`docs/howto/provision-with-recipes.md`](docs/howto/provision-with-recipes.md);
> the output surface is [`SPEC_RESULT.md`](SPEC_RESULT.md) and the CLI surface is
> [`SPEC_CLI.md`](SPEC_CLI.md) §4.2/§4.3.

`recipes:` declares provisioning work that runs inside the instance during `apply`. It is
instance-scoped (declared on the leaf manifest, inherited/concatenated like other lists) and runs
**after** the instance exists and its readiness gates pass (§6).

#### 3.16.1 Authoring forms

The authoring schema (`#LXM_AUTHORING`) accepts these forms inside the list:

```yaml
recipes:
  - recipes/bootstrap.sh                  # 1. bare script path: run_as root, rerun on_change
  - root: [recipes/setup.sh]              # 2. root shorthand: one or more scripts, run_as root
  - run_as: dev                           # 3. object form
    scripts:
      - recipes/user-setup.sh
  - run_as: root                          # 4. object form with an explicit rerun policy
    rerun: always                         #    always | on_change (default on_change)
    scripts:
      - recipes/reconcile.sh
  - recipes/install-mise.yaml             # 5. recipe metadata file (lxm/recipe/v1)
```

Legacy v1 `scripts:`-only groups (`- scripts: [...]`) are accepted and normalized to the object
form; `lxm compile` emits the object form. A recipe path may be a plain script (`.sh` or any
executable file) or a YAML metadata file validated against `lxm/recipe/v1`:

```yaml
schema: lxm/recipe/v1
name: install-mise         # optional; becomes the recipe identity/hash key
run_as: dev                # optional; overrides the group run_as fallback
env: {MISE_INSTALL_DIR: /opt/mise}
sudo: true                 # passwordless sudo for this recipe (opt-in)
snapshot: true             # pre-recipe snapshot (default true)
retries: 2
scripts: [install-mise.sh] # resolved relative to the metadata file
```

The resolved schema (`#LXM_RESOLVED`) is a closed list of
`{run_as: string, scripts: [_, ...string], rerun?: "always"|"on_change"}` objects. Empty or
comment-only script entries are rejected loudly, matching the migrator's emptiness pruning.

**Deferred: inline `run:` bodies (issue #48 R4).** A short-lived, unnamed inline script form
(`- run: |`) is **not implemented**: it needs coordinated authoring/resolved schema changes, a hash
identity for unnamed bodies, and `remove:` semantics that are still settling. The schema does not
accept `run:` and the docs do not show it. Use a committed script file (or a metadata file) instead.

#### 3.16.2 State keys and digest contract

All recipe state lives in the lxm-owned `user.lxm.recipe.` namespace on the instance:

| Key | Value | Written by |
| :-- | :-- | :-- |
| `user.lxm.recipe.<id>.hash` | `v2:<64-hex>` digest of the resolved recipe | `apply`, after the recipe runs (or its legacy digest is upgraded) |
| `user.lxm.recipe.order` | comma-joined `<id>` keys in declared order | `apply`, only once the declared order is **settled** (every selected recipe completed or was already up to date); never after a stop-skip, interruption or failure |

`<id>` is the metadata `name` when present, otherwise the declared script path qualified by
`PathQualifiedHashKey`: cleaned, `./` trimmed, then `/`, `.` and `-` replaced with `_`
(`recipes/hello.sh` → `recipes_hello_sh`). Two declared recipes that map to the same `<id>` on one
instance are a **plan-time exit 3** (`recipe hash key collision`), because state could not be
attributed.

The **v2 digest** (`v2:` prefix) covers the resolved execution inputs:

* the script bytes referenced by the recipe (order preserved within a metadata recipe);
* the **effective run-as**: metadata `run_as` → group `run_as` → `root`. The loader materialises a
  group `run_as` for every group (default `root`), so the planner's manifest-`user` fallback is not
  part of the effective chain for parsed manifests; it exists only for programmatically built
  configs (or an explicit empty `run_as: ""`).
* `sudo`, `snapshot`, `retries`, and the sorted `env` map.

The digest deliberately does **not** include the declared group order; order is tracked separately
so a reorder does not invalidate every recipe's content digest.

**Legacy digest migration.** Instances provisioned by older versions store a bare, unprefixed
64-hex SHA-256. If the stored legacy digest still matches the legacy computation, the recipe is
treated as **unchanged** (no re-run), and `apply` upgrades the value to the v2 digest
opportunistically without executing anything. Upgrading lxm therefore never mass re-runs recipes.

**Order tracking.** `user.lxm.recipe.order` records the declared order. A **missing** order key
means "unknown baseline" (instances provisioned before order tracking): it never causes drift or a
re-run, and is back-filled on the next settled state write. When the key exists, only a change in
the **relative order of the keys present in both** the stored and the declared sequences is reorder
drift: the plan/report says `reorder_recipes` and **every declared recipe re-runs in the new
declared order** — a reorder cannot be expressed with per-recipe content digests. A pure membership
change is *not* reorder drift: adding a recipe runs only the new recipe (`reason: new`), removing
one only reports `forget_recipe` and deletes the stale key, and the surviving recipes stay `noop`
unless their own digest changed. The order key is written only when the reorder is settled, so a
skip/failure defers it and the next apply retries the reorder instead of silently losing it.

**Removal cleanup.** A key in the `user.lxm.recipe.*.hash` namespace that is no longer declared is a
stale recipe: `plan` reports `forget_recipe`/`removed`, and `apply` deletes the key without
executing anything or taking a snapshot. `lxm status`'s `Recipe Hash Trail:` converges after one
apply.

#### 3.16.3 Plan and apply surface

* **Plan.** Plan computes the desired digests from the manifest and the live instance config, then
  attaches a `RecipeStep` per declared (or stale) recipe to the owning instance step
  ([`SPEC_RESULT.md`](SPEC_RESULT.md) "Plan Step Additions for Recipes"). Recipe drift **never**
  changes the instance `Step.Action`: a converged instance with one changed recipe stays
  `action: "noop"`, `changed: false`, and the `Recipes:` section (plus
  `summary_details.recipes_to_run` in JSON) carries the drift. Actions are `run_recipe`,
  `noop_recipe`, `reorder_recipes`, `forget_recipe`; reasons are `new`, `changed`, `order`,
  `rerun_always`, `force`, `create`, `recreate`, `removed`.
* **Plan errors.** A declared recipe file that is missing/unreadable/malformed, or a hash-key
  collision, fails `plan` with exit 3 — plan must not predict a recipe set that apply cannot
  reconcile.
* **Apply is digest-authoritative.** Apply recomputes each recipe's digest from the same files and
  compares it to the live key; the plan's predicted actions are only a shortcut. Only
  new/changed/forced/`rerun: always` recipes execute — a per-recipe skip, so one changed recipe no
  longer re-runs every recipe of the instance, and adding/removing a recipe does not re-run the
  survivors.
* **Create/recreate.** A create runs every declared recipe (`reason: create`). A `recreate` (image
  rebuild or recreate fallback) runs every declared recipe regardless of stored digests
  (`reason: recreate`): the rebuild preserves `user.*` but replaces the root filesystem, so the old
  digests would otherwise lie.
* **`--force`.** Re-runs every declared recipe even when digests match (plan preview:
  `reason: force`), and is also the gate for destructive recreate/rebuild (see
  [`SPEC_CLI.md`](SPEC_CLI.md) §4.3).
* **`rerun: always`.** Group-level opt-out of digest idempotency for genuinely imperative scripts;
  re-runs on every apply (`reason: rerun_always`) and is visible as such in the plan. It follows
  the same snapshot policy as an on-change run.
* **Stopped instances.** If a recipe would run but the instance is not running, `apply` skips
  execution with a warning (`<container|virtual machine> "<name>" is not running; skipping N
  recipe(s)`) and leaves the unexecuted digests untouched so the next apply after start runs them.
  State bookkeeping is limited to deleting stale keys: the **order key is deliberately not
  reconciled** on a stop-skip (keeping the old value is what makes a pending reorder retry after
  start), and no digest is written. A step that itself stops the guest (`stop`, or `create` with
  `state: stopped`) uses the reason-aware wording `<type> "<name>" is not running after the planned
  stop; skipping N recipe(s)` and behaves the same way. A **stopped recreate** is the exception: the
  rebuild replaced the root filesystem, so the skipped recipes' digests are cleared and they run
  after a later start.
* **Snapshots.** At most one pre-recipe snapshot per instance step, taken before the first recipe
  that actually runs and only when at least one of those recipes has snapshots enabled (metadata
  `snapshot: true`, the default). Name: `user.lxm.snap.<instance>-<unix-nanos>`
  ([`VM-SPEC.md`](VM-SPEC.md) §7.1). No snapshot is taken when nothing executes (skip-only
  work); a reorder re-runs recipes and follows the normal snapshot rule.
* **Dry runs.** `apply --dry-run` predicts the per-recipe run/skip list and the stopped-guest
  warning without touching the guest or the FIB. The prediction combines the plan actions with the
  live power state — a planned stop, `state: stopped`, or `--no-start` on a non-running guest
  predicts the same skip warning as the real apply; an in-place rebuild keeps the live power state
  while the delete+create recreate fallback follows the start transition, so dry-run and real-apply
  recipe counts agree for the converged, stopped, stop, create-no-start and recreate cases.
* **Failure & retry.** A failed recipe exits `6` (`EXEC_FAILED`) after the usual post-mutation
  annotation ([`SPEC_RESULT.md`](SPEC_RESULT.md)). Completed recipes keep their v2 digests (and
  opportunistic legacy upgrades are persisted); every recipe that was **selected to run but did not
  complete** — failure, interruption, stop-skip of a recreate — has its digest **cleared** (or is
  never written), so the next plan sees `stored == ""` and retries it as `run_recipe/new` without
  needing `--force`. This includes the recreate case where the old digest would otherwise still
  match. The clearing on an interrupted apply is flushed with a short detached context so the
  interrupt cannot leave a matching digest behind.

`docs/reference/manifest.md#recipes` and `docs/howto/provision-with-recipes.md` mirror this contract
for users; keep them in sync.

### 3.17 Fleet Host Transports & Host Routes (`hosts:` / `host_routes:` / fleet-scoped)

> This section is the canonical manifest-schema reference for `hosts:` and `host_routes:` (it
> mirrors `internal/config/schemas/v2.cue`). The feature-level spec — transport resolution,
> ownership marker, drift/reconciliation table, override semantics, issue #45 derived routes,
> execution phase, exit codes and limitations — lives in
> [`ROUTES-SPEC.md`](ROUTES-SPEC.md). Keep the two schema tables in sync when either changes.

Both blocks are **fleet-scoped**: they are typically declared once in a `_base.yaml`, inherited
through `include` (whole-object presence-wins), and unioned across the loaded fleet so one
invocation reconciles the whole host-route plane.

#### 3.17.1 `hosts:` — fleet host transport registry

`hosts:` maps a logical fleet member name to the transport lxm uses to run privileged host commands
on it (shared by every host-executing feature; `ovs.hosts` remains the OVS-local form).

```yaml
hosts:
  lab: local
  node2: ssh://root@10.30.1.107
```

| Field | Type | Rules |
| :-- | :-- | :-- |
| key | map key | 1–64 chars from letters, digits, `.`, `_`, `-`, starting alphanumerically (`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`) — wide enough for a real Incus/LXD cluster member name (dots and digit starts included). |
| value | string | Exactly `local` or `ssh://[user@]host[:port]`. Password userinfo, an empty user, a path/query/fragment, and a port outside 1–65535 are rejected at config load (exit 3). |

* **Merge.** Whole-object presence-wins inside an include tree; the fleet union dedupes identical
  declarations and fails (exit 3, citing both files) when one key names two different targets. A
  key declared in both `hosts:` and `ovs.hosts` must carry the same target.

* **`local` is identity-checked.** `local` names the machine lxm runs on, so declaring
  `hosts: {lab: local}` is only accepted when the provider confirms this machine is cluster member
  `lab` (local Unix socket, untargeted, `LocalMemberName() == lab`). A remote provider endpoint, a
  `--target` invocation, an unreadable cluster identity, or a different local member is exit `3`
  with both identities in the message (issue #51). Offline plans warn that the identity is
  unverified; apply always verifies. Use `ssh://<address>` when lxm does not run on the member.
* **Resolution.** `hosts[member]` is the highest-priority transport; then the provider's local
  member identity (local Unix socket and no `--target` only), then `ovs.hosts`, then the
  hostname/cluster rules. A member that cannot be resolved fails (exit 3) — it is never skipped
  (ROUTES-SPEC §3.4).
* **Execution.** `ssh` runs with `BatchMode=yes -o ConnectTimeout=10` and never prompts; lxm never
  injects `sudo`. Privilege and iproute2 (with JSON output) are prerequisites on every member
  (ROUTES-SPEC §3.5, OVS-SPEC §8).

#### 3.17.2 `host_routes:` — static kernel routes owned by lxm

`host_routes:` declares main-table kernel FIB entries on declared members. Ownership is the kernel
RTPROT tag (`proto`), not `user.*` (kernel routes carry no such metadata):

```yaml
host_routes:
  proto: 88
  members: [lab, node2]
  entries:
    - member: lab
      destination: 10.99.13.0/24
      via: 10.30.1.107
      metric: 100
      device: eno1
      override: true
```

| Field | Type | Default | Rules |
| :-- | :-- | :-- | :-- |
| `proto` | int | `88` | Kernel RTPROT tag, 1–255; values with a fixed kernel/iproute2 meaning are rejected (exit 3). One fleet uses one tag; different tags across manifests are exit 3. |
| `members` | []string | — | Explicit route-plane ownership/observation scope (`#HostKey`). Present (including `members: []`) bounds observation and orphan cleanup to these members **plus the home member of every declared member-homed vswitch**; every entry member (explicit or derived) and every such home member must be listed (exit 3 — lxm must observe a home to detect a stale override/re-home and to clean derived routes). When omitted, the scope is the union of the declared/derived route members and every member-homed home member (never unrelated `hosts:`/`ovs.hosts:` keys or cluster members). |
| `entries` | list | — | May be empty/omitted: the **presence of the block enables the plane**, so removing the last route still cleans up orphaned managed routes on the scope (§4.5 of ROUTES-SPEC). |
| `entries[].member` | string | — required | `#HostKey`. Identity is `(member, destination)`; duplicates in one manifest are exit 3. |
| `entries[].destination` | string | — required | Canonical masked IPv4/IPv6 CIDR. Default routes (`/0`), multicast and the IPv4 broadcast address are rejected. |
| `entries[].via` | string | — required | IP literal of the same family (no hostnames, zones, unspecified or multicast addresses). |
| `entries[].metric` | int | — | Optional metric **pin**, 0–4294967295. Omitted = accept the kernel's family default (IPv4 0; IPv6 1024 static/256 connected) and never report metric drift. `metric: 0` on IPv6 is rejected (the kernel coerces it to 1024). |
| `entries[].device` | string | — | Optional device pin (1–15 chars). |
| `entries[].override` | bool | `false` | Explicit permission to replace a foreign/connected route on the destination; without it a conflicting foreign route is exit 3. |

* **Ownership & deletion.** lxm enumerates `ip -j [-6] route show proto <proto>` on every scope
  member (main table only) and deletes only managed routes that are no longer declared; foreign
  routes are observed but never touched without `override: true`, and multipath/gateway-less managed
  shapes are never deleted. The tag carries no fleet identity: exactly one lxm fleet may use a
  given `proto` on a given member (ROUTES-SPEC §4.4).
* **Unmanage by omission.** Removing the whole block (or the last member-homed vswitch when no
  `host_routes:` block remains) disables the plane and leaves managed routes in the FIB; retire
  them with a cleanup-only block (`members:` present, `entries: []`).
* **Derived routes.** `vswitches[].member` contributes derived entries with an internal `derived:
  "vswitch:<name>"` marker; they are not authoring keys and an explicit entry wins for the same
  `(member, destination)` (ROUTES-SPEC §8).
* **Compile.** `lxm compile` canonicalises destinations/gateways, sorts `members:`, validates the
  reserved proto and duplicate identities, and preserves an empty `entries:` / explicit `members:`.

---

### 3.18 Mount Volumes & Tenant Scope (`volumes:` / fleet-scoped, issue #60)

`volumes:` is a fleet-scoped registry of mount sources with attached policy and an optional tenant
scope. It is normally declared once in an included base manifest. Instances reference an entry by
name; an instance may only use a scoped volume when its `groups:` contains the volume's `scope`.

```yaml
volumes:
  acme-secrets:
    source: /srv/clients/acme/secrets    # absolute member path (required)
    readonly: true
    scope: acme                          # group name; empty/omitted = shared
  acme-work:
    source: /srv/clients/acme/work
    shift: true
    recursive: true
    scope: acme
```

```yaml
mounts:
  - {volume: acme-secrets, path: /etc/lxm/secrets}
  - {volume: acme-work,    path: /work}
```

| Field | Type | Default | Rules |
| :-- | :-- | :-- | :-- |
| *(map key)* | string | — required | `=~"^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$"` (1–31 chars, starts with a lowercase letter, ends alphanumeric); stable reference. Duplicate name across loaded manifest trees with a different definition ⇒ exit 3 (`ValidateFleetVolumes`); identical base-include duplicates are allowed. |
| `source` | string | — required | Absolute member path after tilde/template expansion; follows the #53 placement-aware validation rules. |
| `readonly` | bool | `false` | Attached to every mount that references the volume. Literal mounts inherit nothing. |
| `recursive` | bool | `false` | Same. |
| `shift` | bool | `true` | Same; explicit `false` disables idmapping. |
| `scope` | string | — (shared) | Group name. An instance referencing this volume must list `scope` in its `groups:` or configuration fails with exit 3. |

* **Resolution.** A volume mount object is `{volume, path}` only. The loader resolves
  source/readonly/recursive/shift from the registry; `volume` and `source` are mutually exclusive and
  a volume mount cannot override policy. The resolved plan/diff/apply surface is an ordinary mount
  (`mount<N>` disk device), so provider reconciliation is unchanged. `lxm compile` preserves the
  registry and references; the next load resolves them.
* **Scope enforcement.** Missing volume, scope mismatch, or a volume reference carrying
  source/policy fields is a config error (exit 3), e.g.
  `instance "acme-mobile" (groups: [acme]) mounts volume "beta-secrets" declared for scope "beta"`.
* **Literal-mount guard.** A literal `source:` equal to or under a registered **scoped** volume's
  source is checked against the instance's groups too, both in the manifest's own include tree and
  across the loaded fleet's scoped roots (`plan`/`apply`; `diff` sees one manifest). This closes a
  cross-tenant copy-paste even before every manifest adopts `volume:`. Literal mounts outside all
  registered scoped volume roots remain allowed. If the fleet declares **no** scoped volumes,
  lxm has no tenant-root information and literal mounts are unconstrained — that is the documented
  boundary-requires-registry rule, not a silent enforcement success; declare a scoped volume for
  each tenant root. `_`-prefixed bases are discovered by the directory loader only through
  `include:` (or a top-level base path) rather than as fleet instances, so the leaf must include the
  registry base for the local check to see it; the loaded-fleet union covers non-`_` manifests in
  the invocation. Ambiguous registrations (same source with different scopes) are exit 3.
* **Deletion / trust boundary.** `status: absent` manifests skip volume/scope resolution entirely, like #53's
  placement check, so a stale or currently-forbidden mount cannot block deletion. Volume definitions
  are trust anchors: a leaf can declare a differently named volume pointing at any absolute member
  path (fleet conflict detection is by name/source ambiguity, not an ownership proof). Review volume
  registries and do not let untrusted tenants author manifests; `scope` is an admission constraint,
  not a filesystem sandbox.
* **Shared-writable warning.** Across the selected instance manifests, two or more distinct
  instances mounting the same source read-write emit a deterministic plan/apply warning
  (`instances a, b mount "…" read-write; concurrent writes are not coordinated by the filesystem`).
  It is advisory only; read-only sharing is not warned. `status: absent` instances are ignored.
* **Inheritance.** `volumes:` merges key-wise within an include chain (overlay wins) and supports
  `remove.volumes`. Mounts keep their existing concat/`remove.mounts`/`replace.mounts` semantics
  (a volume mount is matched in `remove` by its container `path`). The registry is policy metadata:
  lxm never creates or deletes the host directory, and scope is an admission constraint, not
  filesystem isolation.

### 3.19 Device Passthrough (`devices:` / instance-scoped, issue #59)

`devices:` exposes the provider's `unix-char` and `unix-block` devices to a container so a host
device node can be passed through with the daemon's ownership shift (the case a bind-mounted
`/dev/kvm` cannot express). The provider key is `device-<name>`; that prefix is reserved for lxm.

```yaml
devices:
  - name: kvm
    type: unix-char
    path: /dev/kvm
    source: /dev/kvm        # optional; defaults to path
    mode: "0660"            # optional provider mode string
    uid: 0                  # optional
    gid: 0                  # optional
    required: true           # optional
```

| Field | Type | Default | Rules |
| :-- | :-- | :-- | :-- |
| `name` | string | — required | `=~"^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$"`; identity within the manifest. Provider device key is `device-<name>`. |
| `type` | string | — required | `unix-char` \| `unix-block`. Other provider device types are rejected by the closed schema (future additive types). |
| `path` | string | — required | Absolute container device path, not `/`. |
| `source` | string | `path` | Optional absolute host path; existence/type/permissions are **member state** and are validated by the provider, not locally (#53 rule). |
| `mode` | string | provider default | Optional provider mode string (e.g. `"0660"`); passed through. |
| `uid` / `gid` | int | provider default | Optional non-negative ids; passed through. |
| `required` | bool | `true` (Incus/LXD `IsTrueOrEmpty`) | Optional provider `required` flag; absent and `true` canonicalise identically, so a matching device plans `noop`. |

* **Lifecycle.** Devices are rebuilt from the manifest into every create and update payload.
  Adding/updating/removing a device is a normal in-place PUT, never a recreate; a retired
  `device-<name>` is omitted from the desired device map and therefore deleted by the daemon.
  Foreign devices (keys outside `device-*`) are preserved where their existing reconciler does
  (NICs, mounts and data disks are rebuilt by their own blocks; other foreign keys pass through).
* **Idempotence.** Plan compares the managed fields (type/path/source/mode/uid/gid/required) and
  ignores provider-computed keys (`major`, `minor`, …); a matching device plans `noop`. Removing
  the manifest entry plans `update` with `devices[<name>]` removed.
* **Inheritance.** Name-identity merge within an include chain (whole-entry replacement); supports
  `remove.devices` and `replace.devices`.
* **Validation split.** Local checks are structural only (name, type enum, absolute non-root paths,
  uid/gid range). The provider remains the authority for host-node existence/type and capability;
  no `os.Stat` happens on the lxm machine. Raw provider device types (`gpu`, `pci`, `usb`,
  `unix-hotplug`) are out of scope in this increment.

---

### 3.20 Provider Instance Config Passthrough (`config:` / issue #59 enabler)

`config:` is an explicit, closed map of provider instance-config keys lxm does not model with typed
fields. It exists because the #59 motivating workload also needs `security.nesting: "true"`, which
the v2 schema previously could not express. Values are provider vocabulary and are passed through
verbatim; lxm validates structure and ownership only.

```yaml
config:
  security.nesting: "true"     # quote booleans/numbers: the map is map[string]string
  raw.lxc: |
    lxc.cgroup2.devices.allow = c 10:232 rwm
```

* **Ownership.** lxm records the declared keys in the instance config marker
  `user.lxm.config.keys` (sorted, comma-separated). Plan/apply set declared keys and, when a key is
  removed from the manifest, delete only keys listed in that marker. Adopted/live keys not in the
  marker are never touched. The marker is internal state, not an authoring key.
* **Reserved keys (exit 3).** A manifest may not set keys lxm manages or the provider owns:
  `limits.cpu`, `limits.memory`, `limits.disk`, `limits.memory.hugepages`, `boot.mode`, `raw.qemu`,
  `user.user-data`, `user.network-config`, the `user.lxm.*` namespace (including the marker),
  `volatile.*`, `image.*`, and the VM boot keys `security.secureboot`/`security.csm` (use
  `vm.boot_mode`). Use the typed fields (`limits:`, `vm:`, `cloud-init:`, `network-config:`) for
  those. Empty values are rejected: remove the key instead. A declared key that already matches an
  adopted live value triggers an ownership-only update (`config[<key>].owned`) so a later removal
  can retire it.
* **Reconciliation.** `config[<key>]` diffs are plan-visible; a declared/removed/changed key plans an
  in-place `update`, never a recreate. Plan re-runs are idempotent; unknown provider keys are
  rejected by the daemon at create/update (the provider remains the authority, matching #53/#59).
* **Security.** This is an escape hatch: it can grant provider privileges (nesting, raw LXC snippets,
  device cgroups). Use it deliberately, prefer least privilege, and keep the fleet manifests under
  review; it is not a tenant boundary (see `volumes:` for mount-scope admission).

#### Restart-required keys (issue #69)

Provider config keys differ in *when* the provider applies them. On a **running container**, lxm
classifies every changed `config:` key (issue #69) instead of guessing:

| Class | Keys | Plan treatment |
| :-- | :-- | :-- |
| **Restart-required** (effect only at container start) | `raw.lxc`, `raw.idmap`, `raw.seccomp`, `security.privileged`, `security.nesting`, `security.seccomp`, `security.idmap.*`, `security.syscalls.*`, `environment.*`, `limits.kernel.*`, `linux.sysctl.*` | `step.power_transition = "restart"` + a deterministic warning naming the keys. |
| **Hot-applied / metadata** (no restart) | `raw.apparmor`, `limits.*` (cgroup limits; `limits.kernel.*` is restart-required and matched above), `boot.*`, `user.*`, `security.devlxd`, `security.guestapi`, `security.protection.*`, `security.tags` | normal in-place `update`; no restart, no advisory. |
| **Unclassified** other `raw.*` / `security.*` / `linux.*` keys | — | advisory warning only; lxm never guesses a restart. |

Evidence for the classification:

* `raw.idmap` / `security.privileged` / `security.idmap.*`: the idmap is regenerated at start. The
  daemon records the pending map in `volatile.idmap.next` while the running namespace keeps the old
  map (verified live on LXD 5.21.11: `/proc/self/uid_map` unchanged before restart, identity-mapped
  after).
* `security.syscalls.*` / `security.seccomp` / `raw.seccomp`: the seccomp policy is generated at
  start. `raw.lxc` is validated on update but only applied to the container config generated at
  start. `security.nesting` adds start-time mount entries (`dev/.lxc/{proc,sys}`); its AppArmor
  portion is reloaded live, but the runtime effect is not complete without a restart.
* `environment.*` is written into the container's LXC config at start; the exec API takes its
  environment from the caller, so running processes keep the old set.
  `limits.kernel.*` rlimits and `linux.sysctl.*` sysctls are applied at start.
* `raw.apparmor` is **hot-applied**: both providers reload the container AppArmor profile inside
  their live-update loop (verified live on LXD 5.21.11 — a new deny rule took effect immediately),
  so restarting for it would be a false positive. `limits.*` (cgroup), `boot.*`, `user.*` and
  `security.tags` are live-applied or pure metadata.

Mechanics:

* **Plan.** A running container whose diffs include a restart-required key gets
  `power_transition: "restart"` and the warning
  `instance "<x>": config <keys> requires a container restart to take effect; plan schedules a restart`.
  `plan`/`diff` text print a deterministic `Transitions:` block (`Transitions: N step(s)` followed by
  `  restart <instance>` / `  start|stop <instance>` lines); `--format json` carries the same
  `power_transition` on the step. `--quiet-warnings` hides only the text warning lines; JSON always
  carries both `power_transition` and `warnings[]`.
* **An unclassified** changed key in the `raw.` / `security.` / `linux.` families gets the advisory
  `instance "<x>": config <keys> is not classified as hot-applied or restart-required by lxm; if the
  provider applies it only at container start, restart the instance for it to take effect` — never
  an automatic restart.
* **Converged config with a pending idmap change.** If the desired config already matches but the
  daemon reports `volatile.idmap.next != volatile.idmap.current` (e.g. changed out of band), the
  instance is otherwise a noop, so plan warns instead of restarting: lxm cannot restart a
  config-converged instance in place.
* **Apply.** For `power_transition: "restart"` apply performs **stop → PUT → start** (fresh ETag
  after the stop); the result item carries `power_transition` so machine callers can see the
  restart. A start failure surfaces as `PROVIDER_ERROR` with the instance state; there is no
  rollback (documented).
* **Precedence.** Stopped containers get no restart — the config applies on the next normal start.
  An explicit `state: stopped` (or `apply --no-start`) wins over the restart trigger. VM restart
  triggers (VM hypervisor config keys and disk `path`/`pool`/`source`/`bus` changes) are unchanged.

---

## 4. Mount Authoring & Security Rules

`lxm` supports four **literal** mount authoring styles plus the volume-reference object; all normalize into the canonical resolved mount representation used by plan/apply:

### 4.1 Authoring Styles
```yaml
# Style 1: String shorthand (host:container[:ro|rw])
mounts:
  - "/tmp/host-data:/var/data:rw"

# Style 2: Map shorthand (container: host)
mounts:
  /var/log: /tmp/host-logs

# Style 3: LXD-native object
mounts:
  - source: /tmp/host-data
    path: /var/data
    readonly: true

# Style 4: Mixed list
mounts:
  - "/tmp/host-data:/var/data"
  - source: /tmp/host-config
    path: /etc/app
```

### 4.2 Security Constraints (`#CleanMountPath`)
* **Absolute Source Paths**: Mount `source` paths must be absolute (`source: =~"^/"`).
* **Placement-aware existence (issue #53)**: A mount source is a path on the **member that runs the
  instance**, which is not necessarily the machine running lxm. `plan`/`apply`/`diff` check
  existence locally only when placement is provably this machine: a host-local daemon that is
  standalone/untargeted, or a targeted invocation whose target equals the local daemon's own member
  identity (verified through an **untargeted identity probe**, never from a targeted connection's
  member name). For a remote provider endpoint, a target on another member, or a scheduler-placed
  instance (clustered provider without `target:`), they skip the local `stat` and emit an
  **unverified mount** warning naming the source and the placement reason; the provider remains the
  final authority and rejects a missing path at instance create, with lxm annotating the optimistic
  apply error with the member-relative mount paths. `status: absent` instances skip the check (their
  mounts are not used). Only the instance-lifecycle commands validate placement (`plan`, `apply`,
  `diff`); `lxm compile`, `verify` and `ovs` perform structural validation only and never stat host
  paths.
* **Tilde (`~`)**: `~/...` mount sources are expanded against the lxm process's home directory
  during load (authoring behavior, unchanged). When the placement is remote/unknown this expansion
  is reported in the unverified-mount warning; use a member-absolute path for remote deployments.
* **ID Mapping (`shift`)**: Host mounts default to `shift: true` (activating dynamic Linux Kernel VFS idmapped mounts for containers and VirtioFS for VMs). Can be explicitly opted out (`shift: false`) for raw NFS/FUSE/socket passthrough on containers.

### 4.3 Shadowed Mount Destinations (container-managed tmpfs, issue #63)

A bind mount installed before a **container's** init runs can be silently covered by a tmpfs that
init later mounts over its parent directory. This warning is container-only: VM host paths are
virtiofs-mounted by the guest `lxd-agent` after boot, so the pre-init shadowing mechanism does not
apply. The device remains configured, the container starts, and
`/proc/mounts` still lists the bind mount — but the path is unreachable inside the container. This is
especially dangerous for credential mounts (`/run/secrets` is a conventional path; systemd mounts a
fresh tmpfs on `/run`).

`plan`/`apply` (and text/JSON `diff`) emit an **advisory plan warning** when a mount `path` is equal
to or under a well-known container-managed tmpfs prefix:

```
/run/lock, /var/run, /var/lock, /dev/shm, /dev/pts, /run, /dev, /proc, /sys, /tmp
```

Example:

```text
Warning: mount path "/run/secrets" of instance "dev-tze-aiyor" (mount 0) is at or under "/run",
         which the container's init commonly mounts as tmpfs; the mount may be shadowed and unreachable;
         use a path outside container-managed tmpfs (for example /opt/secrets or /etc/lxm/secrets)
```

* **Heuristic, warning only.** `/tmp` (and several other prefixes) can be legitimate in some images;
  the warning never changes the exit code. `--quiet-warnings` suppresses it in text mode while the
  JSON `warnings` array keeps it.
* **Matching.** Exact prefix and descendants match after `path.Clean`; sibling names such as
  `/runny` do not. The most specific prefix is named (`/run/lock` over `/run`).
* **Advisory only; no escalation switch.** There is no per-project error mode in this increment; use
  `--quiet-warnings` only to hide the text, not to make the plan strict.
* **Scope.** Containers only (not VMs, whose shares are mounted after boot); `status: absent`
  instances do not warn (the mount is not used). `/dev`, `/proc`, `/sys`
  subpaths are already rejected by the v2 authoring schema (`#CleanMountPath`); the warning covers
  legacy/defense-in-depth paths that reach plan. `devices:` intentionally target `/dev/*` and are
  not subject to this warning.
* **Recommendation.** Use a path the init does not own, e.g. `/opt/<service>/secrets`,
  `/etc/lxm/secrets`, or `/secrets`; adjust any cloud-init/recipe that prepares the parent directory.

---

## 5. Instance Power State & Status Rules

Declarative instance status and power state are governed by `status` and `state`:

```yaml
schema: lxm/config/v2
name: dev-station
image: ubuntu:22.04
status: present    # present (default) | absent
state: running     # running (default) | stopped
```

* **Default Power State**: Instances with `status: present` default to power state `running` (`Step.Action: "start"`).
* **Explicit Stopped State**: Setting `state: stopped` renders a power state stop transition (`Step.Action: "stop"`).
* **Absent Status Invariant**: Declaring `status: absent` combined with an explicit `state` fails compilation (**exit code 3**). `image?` is optional under `status: absent`.

---

## 6. Wait & Readiness Configuration

Instance readiness gates are configured via `wait`. They run **after** a mutating step and **before**
recipe execution; a pure `noop` step with no recipe work performs no probes at all, so a converged
apply is quiet.

```yaml
wait:
  agent: 2m          # VMs only; guest lxd-agent boot-completion gate (default 2m)
  cloud_init: 10m    # default 10m
  network: 60s       # default 60s
  exec: 60s          # optional explicit exec-reachability gate (default: unset = no gate)
  poll: 5s           # default 5s
  required: true     # fail-closed (default: true)
```

### 6.1 Gate order

1. **VM agent / boot-completion gate** — only for `type: virtual-machine` instances that are running.
   Polls `systemctl is-system-running` with a short per-attempt timeout. Only a boot **completion**
   state counts as ready: exit 0, or stdout containing `running` or `degraded`. `starting` (exit 1)
   is *not* ready. `degraded` is accepted deliberately — failed units are common on fresh images and
   not necessarily fatal for provisioning. A non-transient exec error (the agent answered, e.g. the
   image has no `systemctl`) or an exit 127/`not found` accepts agent reachability rather than
   turning an unsupported probe into a timeout; transient agent errors keep polling until
   `wait.agent` expires.
2. **cloud-init gate** — when `wait.cloud_init` is set (default `10m`) and the instance is running.
   Runs `cloud-init status --wait`. A **missing cloud-init** (`executable file not found`, exit 127,
   or an equivalent exec error) does **not** return early and does **not** fail a successful create:
   it emits `cloud-init not installed on <container|virtual machine> "<name>"; falling back to exec
   readiness` and **falls through** to the exec gate and/or the network gate. It does **not** fall
   through to an *implicit* `wait.network`: after a missing cloud-init the network gate runs only
   when `wait.network` was explicitly declared (or `wait.exec` is declared); otherwise the step
   succeeds with the warning `no readiness gate available on <type> "<name>" (no cloud-init; declare
   wait.exec to fail closed)` and the default `wait.network: 60s` does not turn an image without
   cloud-init into a hard failure (issue #34). Any other non-zero cloud-init status or timeout is
   fail-closed only when `required: true`; a **non-missing-binary exec error** while running
   `cloud-init status` is `PROVIDER_ERROR`/exit 4 (retryable) regardless of `required`, because the
   daemon could not execute the probe at all (see §6.2).
3. **exec gate** — when `wait.exec` is set (and the instance is running). Polls
   `/bin/sh -c "exit 0"` every `wait.poll` until it succeeds or `wait.exec` expires. This is the
   explicit, opt-in fail-closed fallback for images without cloud-init: with `required: true` a
   timeout exits **7** (`exec readiness probe timed out after <d> on <type> "<name>"[ (no
   cloud-init)]`); with `required: false` it is a warning. The exec gate also runs when cloud-init
   *is* installed — it is an independent reachability check, not only a missing-cloud-init path.
4. **network gate** — when `wait.network` is set (default `60s`) and the instance is running, and
   either no cloud-init was missing or one of the fall-through gates above was declared. Polls
   `hostname -I` for a non-empty address. A missing `hostname` binary — exit 127, the daemon's
   `executable file not found` exec error, or an equivalent exec error — warns (`hostname not
   installed on <type> "<name>" (skipping network wait)`) and skips this gate instead of polling to
   the timeout.

Gates 1–4 only probe a **running** guest; a step that leaves the guest stopped (a planned stop, or
`--no-start` on an otherwise non-running instance) skips them silently, which is why the recipe
phase skips too (§3.16.3).

### 6.2 `required` semantics

* `required: true` (default) makes a **timeout** or a non-missing-binary status failure in an
  **enabled** gate a hard failure: **exit code 7** (`WAIT_TIMEOUT`) and recipes are skipped.
* `required: false` downgrades the same failures to `Warning:` lines and provisioning continues.
* **Exception (code-verified):** a non-missing-binary **exec error** while running
  `cloud-init status` (the daemon could not execute the probe) is `PROVIDER_ERROR`/**exit 4**
  (retryable) for both `required: true` and `required: false`; it is not a timeout. `required`
  governs gate outcomes, not provider exec failures.
* **Preserving issue #34:** a missing cloud-init alone is *not* a failure under `required: true` —
  an image without cloud-init must not fail an otherwise successful create. To fail closed on such
  an image, declare `wait.exec` (and keep `required: true`); the docs say exactly that.
* `--wait` forces `required: true`. `LXM_WAIT_REQUIRED` overrides `wait.required` for one run, and
  an explicit `--wait` still wins over the environment. Boolean shorthand `wait: true`/`wait: false`
  normalizes to `required: true`/`required: false`.

### 6.3 Exact failure messages

All messages use the **live** instance type where available (`container` / `virtual machine`) or the
neutral word `instance` when no live instance is available:

| Gate | Hard failure message (exit 7) |
| :-- | :-- |
| agent | `agent wait timed out after <dur> on <type> "<name>"` |
| cloud-init status | `cloud-init wait status exited <n> on <type> "<name>"` |
| cloud-init timeout | `cloud-init wait timed out after <dur> on <type> "<name>"` |
| exec | `exec readiness probe timed out after <dur> on <type> "<name>"` (+ ` (no cloud-init)` when cloud-init was detected missing) |
| network | `network wait timed out after <dur> on <type> "<name>"` |

Soft (`required: false`) variants append ` (soft wait)` and are warnings, not errors. A failure of a
post-mutation gate never rolls the mutation back: the error is annotated with the object state and
says re-running `apply` is safe (issue #34).

The one non-7 hard failure is the cloud-init **exec error** probe failure described in §6.2:
`PROVIDER_ERROR`/exit 4 (`cloud-init wait exec error on <type> "<name>": …`, retryable), because the
gate could not run at all rather than timing out.
