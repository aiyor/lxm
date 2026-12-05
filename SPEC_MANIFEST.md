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

### 3.5 Provider & Remote Targeting (`provider`, `remote`, `target`, `project`, `remotes`)
`lxm` supports multi-provider execution (Incus 7.x and LXD), cluster node placement, and remote mTLS management:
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


### 3.5 Network Schema (`#NetworkObj`)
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

An ungrouped vswitch gets no ACLs (stock routing). Removing `group` detaches the ACL; removing
the vswitch stops managing it (lxm never deletes networks).

**Clusters.** On a clustered Incus/LXD provider a vswitch bridge is created in two phases: lxm
stages a pending network on every member with only member-specific config (empty for today's field
set), then commits the full config in one targetless create. Every field above maps to a
cluster-wide key (`bridge.*`, `ipv4.*`, `ipv6.*`, `dns.*`, `security.*`, `user.*`); `user.*` keys
are illegal in a member-targeted request. **Per-member overrides are not yet expressible** in the
manifest. The verified cluster sequence, key table, and plan/apply surface are specified in
[`NETWORK-SPEC.md`](NETWORK-SPEC.md) §8.6 (issues #20/#23).

### 3.7 Network Policy (`network_policy` / fleet-scoped)

`network_policy:` is a group-based traffic policy compiled deterministically into LXD network ACLs
(`lxm-<vswitch>`, `reject` default). Fleet-scoped; `allow` entries, `ingress_allow` grants, and
`internal_cidrs` are unioned and deduplicated across manifests (identical dedup; conflicting
`(from,to)` with differing `direction` ⇒ exit 3).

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

Rules: `from == to` is a no-op (intra-group is already allowed; plan warning); `internal_cidrs`
entries must be valid CIDRs, are additive to the locked default internal set (RFC1918 supernets,
`100.64/10`, loopback, link-local) that `internet: true` groups may not reach, and duplicates dedup
silently. `ingress_allow` compiles to ingress-only allows on every vswitch of `to` (G11); duplicate
normalized rules within one manifest ⇒ exit 3, identical rules across fleet manifests dedup.
`network_policy` is a whole-object inheritance field: a leaf that declares any `network_policy`
replaces the base object, so keep `allow`/`ingress_allow` together in the same layer.

### 3.8 List Directives (`remove` and `replace`)
List fields (`mounts`, `networks`, `recipes`, `disks`, `ports`, `sockets`) concatenate by default;
`ports`, `sockets` and `disks` use name-identity merging (a same-named overlay entry replaces the
base entry wholesale), while the other lists concatenate. Inheritance behavior can be modified
using directives:

```yaml
remove:
  mounts: ["/var/data"]
  recipes: ["recipes/db/install.sh"]
  disks: ["data"]
  ports: ["dns"]
  sockets: ["agent"]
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
```

* **`remove` Matching**: `remove.mounts` matches by normalized destination path (`filepath.Clean`),
  `remove.networks` matches by network interface `name`, `remove.recipes` matches by exact resolved
  script path or recipe metadata `name`, `remove.disks` matches by disk `name`, `remove.ports`
  matches by port `name`, and `remove.sockets` matches by socket `name`. Non-matching `remove`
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

### 3.9 Data Disks (`disks` / VM-only)

> This section is the **canonical manifest-schema reference** for `disks:` (it mirrors the CUE
> schemas in `internal/config/schemas/v2.cue`). The feature-level spec — the mode × ownership
> matrix, verified LXD constraints, reconciliation/execution model, and locked behavioral rules —
> lives in [`STORAGE-SPEC.md`](STORAGE-SPEC.md). Keep the two schema tables in sync when either
> changes.

`disks:` attaches **additional storage-pool volumes** to virtual machines. It is **instance-scoped**
(declared on the leaf manifest, inherited like other lists) and **VM-only in v1** (declaring it on a
`type: container` is a compile error, exit 3). Each disk is one of four combinations of two
orthogonal axes:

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
    path: /var/lib/postgresql     # presence ⇒ filesystem mode

  - name: wal                     # block (managed)
    size: 20GiB
    bus: nvme                     # block-only; default "virtio-scsi"

  - name: shared-fs               # filesystem (external)
    source: web-root-vol          # pre-existing custom volume
    pool: fast-pool
    path: /srv/www
    readonly: true

  - name: shared-block            # block (external)
    source: ceph-osd-vol
    pool: fast-pool
```

| Field | Type | Default | Rules |
| :-- | :-- | :-- | :-- |
| `name` | string | — (required) | `=~"^[a-z][a-z0-9-]{0,30}$"`, must not be `root`. Primary identity; LXD device key `disk-<name>`. |
| `size` | string | — | `#ByteSize` (same grammar as `limits.disk`). **Required** when `source` is unset (managed). **Forbidden** when `source` is set (external). Never written to the device map. |
| `pool` | string | `"default"` | Storage pool name. |
| `path` | string | — | Guest mount path (`#CleanMountPath`). **Presence selects filesystem mode**; absence selects block mode. Allowed with or without `source`. |
| `source` | string | — | Name of a pre-existing custom storage volume in `pool`. **Presence selects external ownership**; absence selects lxm-managed (volume `<instance>-<name>`). Mutually exclusive with `size`. |
| `readonly` | bool | `false` | Maps to device `readonly: "true"`. |
| `bus` | string | `"virtio-scsi"` | `"virtio-scsi" \| "virtio-blk" \| "nvme"` → device `io.bus`. **Block mode only**; rejected when `path` is set. The default `virtio-scsi` is LXD's own bus default and is omitted from the device map (`io.bus` is emitted only for non-default buses). |

Mode × ownership matrix (see [`STORAGE-SPEC.md`](STORAGE-SPEC.md) §3 for the full device shape):

| Mode | `source` | `path` | `size` | Volume content type |
| :-- | :-- | :-- | :-- | :-- |
| FS (managed) | derived `<inst>-<name>` | set | required | `filesystem` |
| FS (external) | set | set | forbidden | `filesystem` |
| Block (managed) | derived `<inst>-<name>` | — | required | `block` |
| Block (external) | set | — | forbidden | `block` |

Post-merge validation (`ValidatePostMerge`): `name` required, `!= "root"`, unique within `disks`;
the union of `mounts[].path` and filesystem `disks[].path` (cleaned) has no duplicate mount paths
(exit 3). Size rules: `size` with `source` is forbidden by CUE; `size` required for managed disks
(`source` unset) is enforced Go-side in `LoadConfig` normalization.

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
| `hosts` | map name → target | — | `local` or `ssh://[user@]host[:port]`. Names are referenced by `bridges[].member`. |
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

---

## 4. Mount Authoring & Security Rules

`lxm` supports four mount authoring styles, all of which normalize into canonical `#MountObjResolved` representations:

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
* **ID Mapping (`shift`)**: Host mounts default to `shift: true` (activating dynamic Linux Kernel VFS idmapped mounts for containers and VirtioFS for VMs). Can be explicitly opted out (`shift: false`) for raw NFS/FUSE/socket passthrough on containers.

---

## 5. Container Power State & Status Rules

Declarative container status and power state are governed by `status` and `state`:

```yaml
schema: lxm/config/v2
name: dev-station
image: ubuntu:22.04
status: present    # present (default) | absent
state: running     # running (default) | stopped
```

* **Default Power State**: Containers with `status: present` default to power state `running` (`Step.Action: "start"`).
* **Explicit Stopped State**: Setting `state: stopped` renders a power state stop transition (`Step.Action: "stop"`).
* **Absent Status Invariant**: Declaring `status: absent` combined with an explicit `state` fails compilation (**exit code 3**). `image?` is optional under `status: absent`.

---

## 6. Wait & Readiness Configuration

Container readiness gates are configured via `wait`:

```yaml
wait:
  cloud_init: 10m
  network: 60s
  poll: 5s
  required: true    # fail-closed (default: true)
```

* **Boolean Shorthand**: Setting `wait: false` normalizes to `{required: false}`, converting readiness timeouts into soft warnings.
* **Fail-Closed Default**: `wait.required: true` (default) causes readiness timeouts to fail execution with **exit code 7** and skip recipe execution.
