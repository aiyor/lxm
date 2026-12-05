# Manifest Reference

This page documents every field you can use in an `lxm/config/v2` manifest, what it does, and how the value is validated. It is the user-facing counterpart to the repository's `SPEC_MANIFEST.md` contract.

Every field shown below is verified against the shipped binary. Complete, compile-valid example manifests live in `docs/examples/` (at the repository root) and are re-checked by the docs CI gate on every pull request. Field snippets in this page are fragments for illustration; the complete examples are the copy-paste-correct files.

## What a manifest is

A manifest is a YAML file that declares the desired state of one container: *"a container named `X` should exist, be built from image `Y`, have these mounts, networks, users, and recipes."* lxm reads a manifest (or a directory of them), compares it against what is actually running in LXD, and reconciles the difference.

```yaml
schema: lxm/config/v2
name: dev-station
status: present
image: ubuntu:22.04
user: dev
groups: [dev]
```

## Schema surfaces

Manifest authoring is validated against two schema surfaces:

* **Authoring surface** — what you write. Accepts shorthands, file-local `vars:`, `~` and `{{ ... }}` templates, and the inheritance directives (`include`, `remove`, `replace`).
* **Resolved surface** — the strict, closed schema lxm compiles your manifest to before applying it. It rejects all shorthands, directives, and unknown keys, and enforces the security rules (absolute mount sources, clean mount destinations).

You almost never touch the resolved surface directly; `lxm compile` produces it from your authored manifest.

---

## Identity & lifecycle

### `schema`

The manifest schema version. Must be `lxm/config/v2` for the strict schema. If omitted, the file is treated as a legacy `lxm/config/v1` manifest: it still loads, but lxm prints a notice telling you to run `lxm compile` to migrate it. See [Migrating from lxm v1](../howto/migrate-v1.md).

```yaml
schema: lxm/config/v2
```

### `name`

The container name — the unique identity lxm manages. Required in a resolved manifest (a `base` manifest must **not** have one).

```yaml
name: dev-station
```

### `status`

Whether the container should exist. `present` (default) means "ensure it exists"; `absent` means "ensure it does not exist".

```yaml
status: present        # present (default) | absent
```

* `status: present` requires an `image`.
* `status: absent` combined with an explicit `state` fails compilation.
* An `absent` manifest does not need an `image`.

Complete example: [`absent-demo.yaml`](../examples/absent-demo.yaml).

```yaml
schema: lxm/config/v2
name: absent-demo
user: dev
status: absent
groups: [demo]
```

### `state`

The desired power state of a `present` container: `running` (default) or `stopped`.

```yaml
state: running         # running (default) | stopped
```

### `type`

The virtualization model: `container` (default) or `virtual-machine` (or authoring shorthand `vm`).

```yaml
type: virtual-machine  # container (default) | virtual-machine (shorthand: vm)
```

* Containers share the host Linux kernel via LXC namespaces and cgroups.
* Virtual machines are fully hardware-isolated instances running under QEMU/KVM.
* Changing `type` on an existing live instance triggers a recreate action (`delete` + `create`), protected by the `--force` flag.

### `limits`

Hardware resource allocations applicable to both containers and virtual machines:

```yaml
limits:
  cpu: 4               # Integer core count (VM vCPUs / container quota), or cpuset range "0-3"
  memory: 8GiB         # VM guest RAM size or container memory cgroup limit
  disk: 50GiB          # Root disk storage volume resize override
```

* `cpu`: Accepts an integer (e.g. `4`, `8`) or a cpuset string (e.g. `"0-3"`, `"0,2,4"`). Bare `"0"` is rejected.
* `memory`: Size with standard unit suffix (`512MiB`, `8GiB`).
* `disk`: Size with standard unit suffix. Reducing root disk size triggers a recreate action (guarded by `--force`).

### `vm`

Hypervisor and virtual firmware settings. These options are exclusive to virtual machines (`type: virtual-machine`):

```yaml
vm:
  boot_mode: uefi-secureboot  # "uefi-secureboot" | "uefi-nosecureboot" | "bios"
  secureboot: true            # Shorthand for boot_mode (mutually exclusive with boot_mode)
  hugepages: false            # Back VM memory with host HugeTLB pages (limits.memory.hugepages)
  raw_qemu: ""                # QEMU hypervisor CLI argument injection (raw.qemu)
```

* `boot_mode` / `secureboot`: Configures virtual UEFI/BIOS firmware. Defaults to `uefi-secureboot` for VMs.
* Modifying `vm` hypervisor settings on a running VM triggers a clean power restart transition (`stop` $\rightarrow$ `PUT` $\rightarrow$ `start`).

### `image`

The base image the instance is created from, as a LXD image reference: a hex fingerprint, a local
alias, a `remote:alias`, or an explicit provider-local `local:` reference.

* **Fingerprint / bare alias** (local): the image must already be present in your LXD host; lxm
  refers to it by that exact reference.
* **`local:<fingerprint|alias>`** (local): the same image, said out loud. Never resolved through
  `image_remotes` and never fetched — the supported form for airgapped clusters after
  `lxm image import` ([Running on an airgapped cluster](../howto/airgapped-images.md)).
* **`remote:alias`**: when the image is not already cached locally, lxm looks it up on the named
  remote (a simplestreams image server) and fetches it into the local store before creating or
  rebuilding the instance. The fetched image is tagged with a deterministic, **type-qualified**
  local alias (`<remote>/<alias>` for containers, `<remote>/<alias>/vm` for virtual machines),
  which is what create/rebuild payloads use. Once cached, the reference never re-fetches.

```yaml
image: ubuntu:24.04            # remote:alias — fetched on first use
image: local:lab-ubuntu        # provider-local alias — never fetched
image: local:afa7339f0b6f      # provider-local fingerprint — never fetched
```

The named remote resolves to a URL from `image_remotes:` (below) or the built-in remotes
(`ubuntu`, `ubuntu-daily`, `images`). Referencing an undeclared remote is a plan-time error
(exit 3); set `LXM_IMAGE_FETCH=0` to disable fetching and turn an uncached remote reference into
the same error.

### `image_remotes`

Fleet-scoped mapping of remote **name** to simplestreams **URL**, for the `remote:alias` image
form. Usually declared in a `_base.yaml` and inherited via `include`. A declaration overrides a
same-named built-in; across the fleet, identical `(name, url)` duplicates dedup silently and a
name with conflicting URLs fails (exit 3).

```yaml
image_remotes:
  corp-images: https://images.corp.example.com
```

URLs must be `https://` (or `http://` for loopback hosts) with a non-empty host; they are
canonicalized (lowercase scheme+host, trailing `/` trimmed) before comparison.

### `remotes`

Fleet-scoped definitions of remote Incus/LXD daemon endpoints. Remotes declared in a manifest allow target instances to be deployed to remote hosts without requiring manual `lxm remote add` configuration.

```yaml
remotes:
  lab-node1:
    address: https://10.171.13.50:8443
    provider: incus
    project: staging
    insecure: false
    server_certificate: "-----BEGIN CERTIFICATE-----\n...\n-----END CERTIFICATE-----"
    server_fingerprint: "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
```

> [!NOTE]
> When both `server_certificate` and `server_fingerprint` are specified, the SHA-256 fingerprint computed from the certificate must match the declared `server_fingerprint`.
>
> If an existing remote in `remotes.yaml` was saved with `--insecure` under earlier versions and contains discovered pinning fields, remove `server_certificate` and `server_fingerprint` from `remotes.yaml` or re-add it using `lxm remote remove <name>` and `lxm remote add <name> <url> --insecure`.


* `address` (string, required): HTTPS or UNIX socket URL of the remote daemon.
* `provider` (string, optional): Provider type (`incus` or `lxd`).
* `project` (string, optional): Target project name (defaults to `default`).
* `insecure` (bool, optional): Skip TLS certificate verification (`false` by default). Cannot be combined with `server_certificate` or `server_fingerprint` (mutually exclusive with pinning).
* `server_certificate` (string, optional): Pinned server PEM certificate string for TLS validation. Cannot be used with UNIX socket endpoints or when `insecure: true`.
* `server_fingerprint` (string, optional): Pinned 64-character SHA-256 fingerprint hex string. When specified without `server_certificate`, lxm probes the remote HTTPS endpoint, verifies the SHA-256 fingerprint, and pins the resulting certificate into the SDK client connection. Requires an `https://` endpoint (or bare hostname without port) and cannot be used with UNIX socket endpoints or when `insecure: true`.

### `user`

The primary user lxm creates in the container. When the field is omitted, lxm creates the instance with the `ubuntu` user (injected via cloud-init, added to the `sudo` group, `LXM_USER` written into `/etc/profile.d/lxm-env.sh`).

The field is **presence-aware**, which matters for adopting existing containers: a manifest that *omits* `user:` leaves the live instance's user value alone, so an adopted container never shows a permanent `user` diff. Leaving it out of a manifest that creates a new instance still yields the `ubuntu` default. Declare it to manage the value.

```yaml
user: dev
```

### `groups`

Group tags for fleet targeting. Containers can be selected with `--group` / `--exclude-group`. See [Selector algebra](cli.md#selector-algebra).

```yaml
groups: [dev, backend]
```

---

## Inheritance

Fleets usually share defaults. lxm merges manifests through a base file and the `include` directive, using *presence-wins* rules: an explicitly set field overrides the base value (even when set to an empty/zero value), while an omitted field inherits.

### `base`

Marks a file as a base manifest (shared defaults). A base file must **not** have `name` or `image`. Files whose names start with `_` must declare `base: true` or lxm refuses to load them.

```yaml
schema: lxm/config/v2
base: true
user: ubuntu
wait:
  cloud_init: 10m
  network: 60s
```

Complete example: [`_base.yaml`](../examples/_base.yaml).

### `include`

List of manifest files to merge as the base for this manifest. Paths are relative to the including file. Inheritance is depth-first; later files override earlier ones, and the leaf file's own fields override everything.

```yaml
schema: lxm/config/v2
include:
  - _base.yaml
name: dev-station
```

### Base manifests

A base manifest is a reusable bundle of inherited defaults. Three requirements must all hold — getting any one wrong changes how the file is treated:

| Requirement | If it is missing |
|---|---|
| The filename starts with `_` (for example `_base.yaml`) | The file is loaded as an instance manifest: it needs `name` and `image` like any other instance. |
| The file declares `base: true` | lxm refuses to load it with `file "..." has '_' prefix but base is not true; add 'base: true' to the file` (exit `3`). |
| At least one leaf manifest `include:`s it | The file is skipped during directory discovery and never loaded, so the fleet-scoped state it declares is not applied. |

Fleet-scoped state — `vswitches:`, `network_policy:`, `ovs:`, and `assertions:` — belongs in an included base manifest, not in a standalone leaf. Directory discovery skips an un-included `_`-prefixed base silently; run with `--debug` to see the note `Skipping valid base config file (not included by any manifest)` for it. A `_`-prefixed file that is **not** marked `base: true` gets an actionable warning instead.

A file without the `_` prefix that declares only fleet-scoped state fails as an instance: it has no `name`/`image`, and the error hints that you probably meant to mark it `base: true` and include it.

```yaml
# _fleet-base.yaml — a base carrying fleet-scoped network state
schema: lxm/config/v2
base: true
vswitches:
  - name: vmbr0
    type: bridge
    ipv4: 10.30.0.1/24
    group: clients
```

```yaml
# app.yaml — the leaf that pulls the base in
schema: lxm/config/v2
include:
  - _fleet-base.yaml
name: app-01
image: ubuntu:24.04
sudo: false
inject_ssh_keys: false
```

### `remove`

Removes specific items from an inherited list. Matching rules: `remove.mounts` matches by normalized container path, `remove.networks` by interface name, `remove.recipes` by exact script path, `remove.disks` by disk name, `remove.ports` by port name, `remove.sockets` by socket name. A `remove` entry that matches nothing fails compilation.

```yaml
remove:
  mounts:
    - /mnt/shared
  recipes:
    - recipes/common.sh
  ports:
    - dns
  sockets:
    - agent
```

### `replace`

Replaces an inherited list wholesale instead of concatenating it.

```yaml
replace:
  networks:
    - name: eth0
      ipv4: 10.0.0.50
      parent: lxdbr0
  ports:
    - {name: web, listen: 127.0.0.1:8080, connect: 127.0.0.1:80}
  sockets:
    - {name: broker, listen: "unix:/run/broker.sock", connect: "unix:/run/host-broker.sock", bind: instance}
```

Complete example for `include` + `remove` + `replace` + presence-wins `wait`: [`inheritance-demo.yaml`](../examples/inheritance-demo.yaml) inherits [`_inheritance-base.yaml`](../examples/_inheritance-base.yaml).

---

## Mounts

Host directories are made available inside the container as bind mounts. All styles normalize to the same object form. The resolved form is:

```yaml
mounts:
  - source: /tmp/projects     # absolute host path (required)
    path: /var/www/html       # absolute container path (required)
    readonly: false           # optional; default false
    recursive: true           # optional; default false
```

### Authoring styles

**Style 1 — string shorthand** (`host:container[:ro|:rw|:recursive]`):

```yaml
mounts:
  - "/tmp/host-data:/var/data:rw"
  - "/tmp/host-config:/etc/app:ro"
```

**Style 2 — map form** (`container: host`):

```yaml
mounts:
  /var/log: /tmp/host-logs
```

The map form is loadable and normalizes to the object form at load time. A map value may also be an object (with `source` and `path`); an explicit `path` inside the object overrides the map key.

Complete example: [`mounts-map.yaml`](../examples/mounts-map.yaml).

**Style 3 — object form:**

```yaml
mounts:
  - source: /tmp/projects
    path: /var/www/html
    readonly: true
    recursive: true
```

**Style 4 — mixed list:**

```yaml
mounts:
  - "/tmp/host-data:/var/data"
  - source: /tmp/projects
    path: /var/www/html
```

Complete example: [`mounts-demo.yaml`](../examples/mounts-demo.yaml).

### Security rules

* **Absolute sources.** In the resolved schema, mount `source` must start with `/`. Tilde (`~/...`) and `{{ .Vars.* }}` templates are expanded during authoring.
* **Clean destinations.** `path` values of `/`, `/proc`, `/sys`, and `/dev` are rejected during compilation (`exit 3`).
* **Host-side existence.** At `plan`/`apply` time the source directory must exist on the host, or lxm exits `3` (`config validation ... source path ... does not exist on host`).
* **ID mapping (`shift`).** lxm defaults host mounts to `shift: true`. For containers, this activates dynamic Linux Kernel VFS idmapping. For virtual machines, sharing is handled via VirtioFS. To disable shifting on containers (e.g. for raw NFS/FUSE/socket mounts), explicitly set `shift: false`.
* **Duplicate destinations.** Two mounts with the same container path are rejected after merge.

!!! warning

    Mounting a sensitive host directory (e.g. `/etc`, `/proc`, `/sys`, `/dev`, or `~/.ssh`) into a container you do not control gives that container's root access to the mounted data.

---

## Networks

Network interfaces are declared as a list. `name` defaults to `eth0`, `parent` to `lxdbr0`.

```yaml
networks:
  - name: eth0
    ipv4: 10.10.10.50
    parent: lxdbr0
```

Duplicate interface names are rejected after merge, and `ipv4` must parse as an IPv4 address.

---

## Virtual switches (`vswitches`)

Fleet-scoped declaration of provider-managed virtual switches (Linux bridges or multi-node OVN overlay switches) that lxm creates, owns, and reconciles. Usually
declared in `_base.yaml` and inherited by every leaf via `include`; identical declarations across
loaded manifests are deduplicated, and conflicting ones fail with both file paths cited.

```yaml
vswitches:
  - name: vmbr0
    type: bridge           # "bridge" (default) | "ovn" (immutable after create)
    ipv4: 10.30.0.1/24     # required; gateway must be the first usable host (network .1)
    group: vms             # optional; network group for network_policy
    driver: native         # optional; bridge only: "native" | "openvswitch" (immutable)
    nat: true              # optional; default true
    internet: true         # optional; only meaningful with a group; default true
    ipv6: none             # optional; v1 only "none"

  - name: ovnbr0
    type: ovn
    parent: lxdbr0         # required for type: ovn (uplink parent bridge/network)
    ipv4: 10.60.0.1/24
    group: ovnservices
    mtu: 1442              # optional MTU override (maps to bridge.mtu)

  - name: labbr0
    ipv4: 10.70.0.1/24
    group: lab
    host_access: true      # bridge-only: allow ingress from this bridge's gateway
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

Validation (Go-side, exit 3): `ipv4` must parse as a CIDR whose address is the first usable host
(`10.10.50.1/16` is rejected — it is not the first host of `10.10.0.0/16`); prefix length must be
`/8`–`/29`; `parent` is required for `type: ovn`; `driver` is bridge-only; names must be unique; subnets must not overlap; `internet: false` requires a `group`; `host_access: true` requires a `group` and is rejected on `type: ovn`.

An **ungrouped** vswitch is managed for addressing only — stock open routing, no ACLs. Removing
a `group` later detaches the ACL and leaves it unmanaged. Removing a vswitch from the manifests
stops managing it; lxm never deletes networks.

---

## Network policy (`network_policy`)

Fleet-scoped, group-based traffic policy compiled deterministically into network ACLs (`lxm-
<vswitch>` per grouped vswitch) with a `reject` default. Like `vswitches`, it is typically declared
in `_base.yaml`, unioned (and deduplicated) across all loaded manifests.

```yaml
network_policy:
  internal_cidrs:            # optional; ADDITIVE to the locked default internal set
    - 192.168.77.0/24
  allow:
    - from: vms              # required; a group with ≥1 vswitch
      to: services           # required; a group with ≥1 vswitch
      direction: both        # "both" (default, mutual) | "egress" (one-way initiation)
  ingress_allow:             # external clients -> target group ports (ingress-only)
    - to: lab
      source: 100.99.45.41/32
      protocol: tcp
      ports: ["22", "3000-3999"]
```

* `allow` entries referencing a group with no vswitches fail with exit 3.
* Identical duplicate `allow` entries and `internal_cidrs` are deduplicated silently; the same
  `(from, to)` pair declared with differing `direction` fails with exit 3.
* An `allow` with `from == to` is a no-op (intra-group is already allowed) and is flagged by a plan
  warning.
* `internal_cidrs` adds operator-declared networks to the **internal set** that `internet: true`
  groups may not reach — this is the remedy for the [non-RFC1918 host-address caveat](../howto/configure-networking.md#internal_cidrs--declaring-more-internal-space).

`ingress_allow` is an optional fleet-scoped list of **ingress-only** grants:

| Field | Type | Default | Rules |
| :-- | :-- | :-- | :-- |
| `to` | string | — (required) | Target group with ≥1 present vswitch; unknown group ⇒ exit 3. Compiled into every vswitch of that group. |
| `source` | string | — (required) | Explicit IPv4 CIDR, canonicalized with `net/netip`; bare addresses/hostnames/zones/4-in-6/IPv6 ⇒ exit 3. A source overlapping the target vswitch subnet ⇒ exit 3 (intra-switch traffic is unfiltered); a source overlapping another managed vswitch subnet warns (use a group-to-group allow); `0.0.0.0/0` warns. |
| `protocol` | string | `"tcp"` | `"tcp"` or `"udp"`. |
| `ports` | []string | — | LXD ACL destination ports: single ports, `a-b` ranges, comma lists; canonicalized/sorted/deduped, 1–65535, range `start < end`; omitted/empty ⇒ all ports. |

* `network_policy` is a whole-object inheritance field: a leaf declaring any `network_policy`
  replaces the inherited base object, so keep `allow`/`ingress_allow` together in the same layer.
* `host_access: true` on a grouped **bridge** vswitch adds an ingress allow from its gateway
  (`<ipv4>/32`) to the vswitch subnet so the LXD host can reach instances under the default-reject
  ACL. It is bridge-only; OVN is rejected in v1.
* On **OVN virtual switches**:
  * Intra-switch overlay traffic is allowed via **G0** rules under default-reject.
  * When `internet: true`, **G8** resolver `/32` carveouts allow DNS queries to internal/RFC1918 upstream resolvers derived in order (explicit `DNSResolvers` → vswitch `dns.nameservers` → parent `dns.nameservers` → parent `ipv4.address` gateway), while public resolvers (like `1.1.1.1`) pass through the internet wildcard without needing carveouts.
  * When `internet: false`, explicit port 53 (UDP & TCP) reject rules are generated targeting derived upstream resolvers, while preserving in-subnet resolvers for intra-subnet DNS. If upstream resolvers cannot be derived, a plan warning is emitted prompting for `dns.nameservers`.

See [Configuring Networking → Managed virtual switches & network segmentation](../howto/configure-networking.md#managed-virtual-switches--network-segmentation) for the full model,
the `parent:` join pattern, and the caveats.

---

## Data disks (`disks`)

Additional storage-pool volumes attached to **virtual machines** (VM-only in v1 — declaring `disks:`
on a `type: container` fails with `exit 3`). Each disk is one of four combinations of two
orthogonal axes:

* **Mode** — filesystem (guest-mounted) vs block (raw device) — selected by `path` presence.
* **Ownership** — lxm-managed (lxm provisions the volume) vs external (a pre-existing custom volume)
  — selected by `source` presence.

```yaml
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
| `name` | string | — (required) | `^[a-z][a-z0-9-]{0,30}$`; not `root`. LXD device key `disk-<name>`. |
| `size` | string | — | `#ByteSize`. **Required** when `source` unset (managed). **Forbidden** when `source` set (external). |
| `pool` | string | `"default"` | Storage pool name. |
| `path` | string | — | Guest mount path. **Presence ⇒ filesystem mode**; absence ⇒ block mode. |
| `source` | string | — | Pre-existing custom volume name in `pool`. **Presence ⇒ external ownership**. |
| `readonly` | bool | `false` | Maps to device `readonly: "true"`. |
| `bus` | string | `"virtio-scsi"` | `"virtio-scsi" \| "virtio-blk" \| "nvme"` → `io.bus`. **Block mode only**; rejected with `path`. The default `virtio-scsi` is LXD's own bus default and is omitted from the device map. |

Managed volumes are named `<instance>-<name>`; their `size` is managed via the storage-volume API
(`size` never appears on the LXD device map). External volumes are probed at plan time — a missing
external volume fails with `exit 4`. Growing a managed volume is an online update (no restart);
shrinking is rejected at plan time (`exit 3`). Removing a disk from the manifest detaches the device
only — lxm never deletes storage volumes.

See `STORAGE-SPEC.md` (repository root) for the authoritative feature specification.

## Published ports (`ports`)

Each entry publishes a host port to a service inside the instance by compiling to one native
LXD/Incus `proxy` device named `proxy-<name>`:

```yaml
ports:
  - name: web                 # device proxy-web
    listen: 127.0.0.1:8080    # host side
    connect: 127.0.0.1:80     # instance side (for containers; wildcard forbidden)
  - name: dns
    listen: 127.0.0.1:5353
    connect: 127.0.0.1:53
    proto: udp                # default tcp
```

| Field | Type | Default | Rules |
| :-- | :-- | :-- | :-- |
| `name` | string | — (required) | `^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$` — starts **and ends** alphanumeric (Incus device-name rule), unique per instance. |
| `listen` | string | — (required) | Explicit `IP:port` (IPv6 bracketed, 1–65535). Hostnames, zones, 4-in-6 literals, and protocol prefixes are rejected. |
| `connect` | string | — (required) | Explicit `IP:port`; a wildcard is rejected. |
| `proto` | string | `"tcp"` | `tcp` or `udp`. |
| `nat` | bool | `false` | DNAT mode. Required for `type: virtual-machine`; IPv4 only; explicit non-loopback `listen`; explicit `connect` equal to a declared static `networks[].ipv4`. Loopback + NAT is rejected (unusable on both daemons). |

Removal from the manifest retires the device on the next apply. `remove.ports: [name]` drops
inherited entries and `replace.ports` replaces the inherited list; same-named entries replace
wholesale (omitted fields reset to defaults, so an inherited `nat: true` does not leak into an
override). An empty `replace.ports: []` is a no-op (list-directive convention); use `remove.ports`
to clear inherited entries. A non-empty `replace.ports` takes precedence over the same manifest's
local `ports:` list (matching the other list fields). Listener uniqueness is enforced across the whole loaded fleet — the same protocol,
address and port may be declared by only one instance (wildcard binds are dual-stack and therefore
conflict with both families). `nat: true` is rejected when the connect address's NIC is not bridged/routed (declared OVN vswitch or live `ovn`/`macvlan`/`physical`/`sriov` network).

Foreign `proxy-*` devices without `user.lxm.managed: "true"` are preserved and never adopted; a
declared port whose device name collides with an unmarked device is a plan-time error.

See [`PORTS-SPEC.md`](https://github.com/aiyor/lxm/blob/main/PORTS-SPEC.md) for the authoritative
feature specification and the LXD/Incus version matrix.

## Unix-socket proxies (`sockets`)

Each entry bridges a Unix-domain socket between the host and the instance by compiling to one native
LXD/Incus `proxy` device named `socket-<name>`. The block is **container-only** (VM proxy devices
require `nat: true`, and NAT cannot proxy Unix endpoints):

```yaml
sockets:
  - name: broker                                    # device socket-broker
    listen: unix:/var/tmp/sshigit-broker.sock       # instance side (bind: instance creates it)
    connect: unix:/run/sshigit-broker/lab1.sock     # host side (service must be listening)
    bind: instance
    uid: 1000                                       # listening-socket owner
    gid: 1000
    mode: "0660"                                    # daemon default is 0644
  - name: agent
    listen: unix:/tmp/lxm/agent.sock                # host side (bind: host creates it)
    connect: unix:/run/agent/agent.sock             # instance side (service must be listening)
    bind: host
```

| Field | Type | Default | Rules |
| :-- | :-- | :-- | :-- |
| `name` | string | — (required) | `^[a-z]([a-z0-9-]{0,29}[a-z0-9])?$` — starts **and ends** alphanumeric (Incus device-name rule), unique per instance and layer. Device key `socket-<name>`. |
| `listen` | string | — (required) | `unix:<absolute clean path>` within the Linux `sun_path` limit (107 bytes). The instance side when `bind: instance`, the host side when `bind: host`. Abstract `@` sockets, relative/non-clean paths and `tcp:`/`udp:` endpoints are rejected. |
| `connect` | string | — (required) | `unix:<absolute clean path>`. The host side when `bind: instance`, the instance side when `bind: host`. |
| `bind` | string | `"host"` | `host` or `instance`. `host` listens on the host and forwards into the instance; `instance` listens inside the instance and forwards to the host. |
| `uid` | int | daemon `0` | Optional owner of the **listening** socket (not `security.uid`, which is a forkproxy privilege-drop option and not supported). |
| `gid` | int | daemon `0` | Optional group of the listening socket. |
| `mode` | string | daemon `"0644"` | Optional quoted octal permission bits, `"0000"`–`"0777"` (unquoted YAML integers are accepted and canonicalized). Only permission bits are meaningful — the daemons drop setuid/sticky. |

Removal from the manifest retires the device on the next apply. `remove.sockets: [name]` drops
inherited entries and `replace.sockets` replaces the inherited list; same-named entries replace
wholesale (omitted fields reset to defaults — in particular an omitted `bind` resets to `host` and
omitted `uid`/`gid`/`mode` reset to the daemon defaults). An empty `replace.sockets: []` is a no-op
(list-directive convention); use `remove.sockets` to clear inherited entries. A non-empty
`replace.sockets` takes precedence over the same manifest's local `sockets:` list (matching the
other list fields).

The **host-side** path (`connect` for `bind: instance`, `listen` for `bind: host`) is a host-global
resource and must be unique across the whole loaded fleet; the instance-side `listen` path with
`bind: instance` must be unique within the instance (identical paths on different instances are
fine — that is the per-instance isolation model). The daemon creates the listening socket but not
its parent directory: create the container-side parent in the image/cloud-init/recipe and the
host-side parent before apply. A NIC named `socket-<name>` collides with the device. The daemon
default mode is `0644`, so declare `uid`/`gid`/`mode` deliberately; note that root inside the
container (or root on the host for `bind: host`) bypasses file permissions, and proxy traffic never
traverses `network_policy` ACLs.

`ports:` and `sockets:` share one ownership scheme: managed proxy devices carry
`user.lxm.managed: "true"`, and socket devices additionally carry `user.lxm.kind: "socket"` (absent
on port devices, keeping pre-existing ports in their namespace). Foreign `socket-*` devices without
the marker are preserved and never adopted; a declared socket whose device name collides with an
unmarked device is a plan-time error. The daemon must expose the `proxy_unix` extension (and
`proxy_unix_dac_properties` when `uid`/`gid`/`mode` is used); otherwise plan/apply fail with
`exit 4`. Missing parent directories surface as a daemon error at apply (`exit 4`).

See [`SOCKETS-SPEC.md`](https://github.com/aiyor/lxm/blob/main/SOCKETS-SPEC.md) for the authoritative
feature specification, daemon-verified socket semantics, security posture and version matrix, and
[Proxying Unix Sockets](../howto/proxy-unix-sockets.md) for the walkthrough.

## Routing intent (`routing`)

A per-instance declaration of how the instance participates in a routing fabric. It is an
**observation model**: lxm uses it to check topology invariants and to run live probes, but never
generates FRR configuration and never manages the routing daemon.

```yaml
routing:
  daemon: frr
  role: reflector            # speaker (default) or reflector
  local_as: 65000
  router_id: 10.30.4.1
  peers:
    - address: 10.30.4.11
      remote_as: 65000
      role: client         # reflector | client | peer
      next_hop_self: true
  originate: [10.30.16.0/20]
```

| Field | Type | Default | Meaning |
| :-- | :-- | :-- | :-- |
| `daemon` | string | `frr` | Only FRR is modelled. |
| `role` | string | `speaker` | `reflector` marks a route reflector (feeds the SPOF check). |
| `local_as` | int | — (required with peers/originate) | 1–4294967295. |
| `router_id` | string | — | IPv4 address (FRR identity). |
| `address` | string | — | This instance's own peer-visible IPv4, used only by the static topology checks to resolve peers (never configured). Set it when BGP session addresses differ from `router_id`/`networks[].ipv4`. |
| `peers[].address` | string | — (required) | Neighbour IP; duplicates rejected. |
| `peers[].remote_as` | int | — (required) | 1–4294967295. |
| `peers[].role` | string | — | `reflector`, `client` or `peer` annotation for the topology checks. |
| `peers[].next_hop_self` | bool | `false` | Set when this router applies next-hop-self on the session (feeds the next-hop check). |
| `originate[]` | CIDR list | — | Prefixes the instance is expected to advertise. |

The block merges presence-wins: a leaf's `routing:` replaces an inherited block whole. `lxm plan`
reports topology warnings derived from it (single reflector, partial reflector redundancy, prefix
overlap, degenerate path-selection topology, next-hop traps, mixed-MTU paths), and `lxm verify` runs
the live probes declared in `assertions:`.

Peer addresses are resolved to fleet instances through `routing.address`, `networks[].ipv4` and
`routing.router_id`. An **iBGP** peer (`remote_as` equal to the local AS) that resolves to no
declared instance produces a `routing/unresolved-peer` warning — name the owning instance's address
so the topology checks can analyse the fabric (off-fleet eBGP peers are ignored by design).

## Data-plane assertions (`assertions`)

A fleet-scoped list of checks evaluated statically by `lxm plan` and live by `lxm apply` (after
convergence) and `lxm verify`. Declare it in a `_base.yaml` and inherit it from the leaves.

```yaml
assertions:
  - name: pod-b-reachable                # type inferred: reachability
    from: r1
    to: 10.30.32.1
  - name: rr-prefixes
    type: bgp-peer
    from: r1
    peer: 10.30.4.1
    min_prefixes: 1
  - name: path-mtu-1450
    type: path-mtu
    from: r1
    to: r2
    mtu: 1450
  - name: no-rib-failure
    type: bgp-rib-failure
    from: r1
    prefix: 10.30.32.0/20
    severity: warn
```

| Field | Type | Default | Meaning |
| :-- | :-- | :-- | :-- |
| `name` | string | — (required) | Unique check name. Conflicting duplicates ⇒ exit 3. |
| `type` | string | inferred | `reachability`, `path-mtu`, `bgp-peer`, `bgp-originate`, `bgp-rib-failure`, `path-diversity`. |
| `from` | string | — | Instance the probe runs inside. |
| `to` | string | — | Target instance name or IP. |
| `protocol` / `port` | string / int | `icmp` | `reachability` transport; `tcp` requires a port. |
| `mtu` / `size` | int | — | Declared Link MTU (payload = MTU − 28) or explicit payload bytes, for `path-mtu`. |
| `peer` / `remote_as` / `min_prefixes` | string / int / int | — | `bgp-peer` neighbour, optional AS check, minimum received-prefix count. |
| `prefix` / `min_paths` | CIDR / int | — | `bgp-originate`, `bgp-rib-failure`, `path-diversity` (minimum paths, default 2). |
| `severity` | string | `error` | `warn` reports without failing the command. |
| `timeout` | duration | `10s` | Per-probe timeout. |

Check results appear in `lxm plan` (`Checks:` block, `plan.checks[]` in JSON) and in `lxm verify`
output. A check that cannot run — no `vtysh`, no `ping`, routing daemon not reachable — is reported
as a **skip with the reason**, never as a pass. A failed `severity: error` check makes `lxm verify`
and post-apply `lxm apply` exit `8` (`ASSERTION_FAILED`); the applied state is not rolled back.

## Raw Open vSwitch (`ovs`)

A fleet-scoped block declaring Open vSwitch state that lxm owns outright — the OVS surface Incus
does not expose. **A bridge is Incus-managed (`vswitches:` with `driver: openvswitch`) or
lxm-managed (`ovs.bridges[]`), never both**; declaring both is a plan error (exit 3).

```yaml
ovs:
  cookie_prefix: "0x6c78"          # 16-bit tag identifying lxm-owned flows
  hosts:
    lab: ssh://root@10.30.1.10     # local is implicit
  bridges:
    - name: ovslab0
      member: lab
      fail_mode: secure
      flows:
        - id: deny-icmp            # stable identity -> cookie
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
      mirrors:
        - name: span0
          select_all: true
          output_port: span1
      qos:
        - port: p1
          ingress_policing_rate: 1000
      netflow:
        targets: ["10.0.0.5:2055"]
```

| Field | Type | Default | Meaning |
| :-- | :-- | :-- | :-- |
| `cookie_prefix` | hex string | `0x6c78` | Non-zero 16-bit tag; lxm only ever deletes flows in its cookie range. |
| `hosts` | map | — | OVS host targets: `local` (implicit) or `ssh://[user@]host[:port]`. |
| `bridges[].name` | string | — (required) | OVS bridge name (1–15 chars), unique. |
| `bridges[].member` | string | local | A key in `hosts`: the node that owns this bridge. Omitted means the machine lxm runs on; set it whenever OVS runs on a declared remote node. |
| `bridges[].fail_mode` / `datapath_id` | string | — | Immutable after creation. |
| `bridges[].flows[]` | list | — | `id` (stable identity), `priority`, `table`, `match`, ordered `actions` (symbolic, or `{raw: …}` escape hatch). |
| `bridges[].l3_ports[]` | list | — | `name`, `ipv4`/`ipv6`, optional `routes`. |
| `bridges[].mirrors[]` | list | — | `name`, one selector (`select_all`/`select_src_port`/`select_dst_port`), `output_port`. |
| `bridges[].qos[]` | list | — | `port`, `ingress_policing_rate` (kbps), `ingress_policing_burst` (kbits). |
| `bridges[].netflow` / `sflow` | object | — | `targets[]`, plus `active_timeout` / `sampling`/`polling`. |

`lxm never touches foreign flows` (cookies outside its range), reports them as warnings, and never
auto-deletes a bridge/port/mirror you remove from the manifest — leaving a declaration out stops
managing it. `lxm ovs plan|status` inspect the state; `lxm apply` executes it. Instance-NIC
attachment to an lxm-managed bridge is not implemented yet (the reserved instance markers are
`user.lxm.ovs.bridge` / `user.lxm.ovs.port`).

See [`OVS-SPEC.md`](https://github.com/aiyor/lxm/blob/main/OVS-SPEC.md) for the full contract and
[Managing Raw OVS](../howto/manage-raw-ovs.md) for the walkthrough.

## Recipes

Recipes are provisioning scripts that run inside the container during `apply`. The supported v2 form is a list of groups, each with an optional `run_as` user (default `root`) and a non-empty `scripts` list:

```yaml
recipes:
  - run_as: root
    scripts:
      - recipes/bootstrap.sh
  - run_as: dev
    scripts:
      - recipes/user-setup.sh
```

* **Idempotency.** After a script runs, lxm stores a SHA-256 hash of its content in the container's config (`user.lxm.recipe.*.hash`) and skips it on later applies unless the file changed or `--force` is passed.
* **Snapshots.** Before the first recipe runs, lxm takes a snapshot named `user.lxm.snap.<container>-<timestamp>` (unless the recipe metadata disables it). `lxm snapshot gc` cleans these up.
* **Metadata.** A recipe can also be a YAML file (`lxm/recipe/v1`) declaring `run_as`, `env`, `sudo`, `snapshot`, `retries`, and a `scripts` list. See the `config/recipes/` examples in the repository.
* **Shorthands.** The authoring schema also accepts a bare script-path string (`- recipes/bootstrap.sh`), a `root:` shorthand (`- root: [recipes/setup.sh]`), and legacy `scripts:`-only groups (common in v1 configs). All normalize to the object form at load time, with `run_as` defaulting to `root`; `lxm compile` emits the object form.

Complete example: [`recipes-demo.yaml`](../examples/recipes-demo.yaml).

---

## Cloud-init

lxm composes the container's `user.user-data` from three sources, in this order: `cloud-init-include` files, then either an inline `cloud-init` string or a `cloud-init-file` path (never both), then lxm's automatic user configuration.

### `cloud-init-include`

List of cloud-init fragment files (relative to the manifest) to merge in.

```yaml
cloud-init-include:
  - cloud-init/base-cloud-config.yaml
```

### `cloud-init`

An inline `#cloud-config` body as a YAML block.

```yaml
cloud-init: |
  packages:
    - ripgrep
    - jq
```

### `cloud-init-file`

A path to a `#cloud-config` file, as an alternative to the inline form.

```yaml
cloud-init-file: cloud-init/local.yaml
```

`cloud-init` and `cloud-init-file` are mutually exclusive; setting both fails compilation (`exit 3`).

### `network-config`

An inline network configuration for cloud-init.

```yaml
network-config: |
  version: 2
  ethernets:
    eth0:
      dhcp4: true
```

!!! note

    lxm passes the field through to LXD as `user.network-config` on create and on config update, where cloud-init applies it as the instance's network configuration (cloud-init network config v2, no `#cloud-config` header). The `networks:` list creates the NIC devices; `network-config` configures them inside the container.

Complete example: [`cloud-init-demo.yaml`](../examples/cloud-init-demo.yaml) includes [`cloud-init/base-cloud-config.yaml`](../examples/cloud-init/base-cloud-config.yaml).

---

## Wait & readiness

Readiness gates delay recipe execution until cloud-init finishes or the container has a network address.

```yaml
wait:
  agent: 2m           # default 2m for VMs (waits for guest lxd-agent handshake)
  cloud_init: 10m     # default 10m
  network: 60s        # default 60s
  poll: 5s            # default 5s
  required: true      # default true (fail-closed)
```

* `wait.agent`: Polling deadline for guest `lxd-agent` over virtio channel in virtual machines (default: `2m`).
* `wait: true` / `wait: false` is accepted as a shorthand for `required: true` / `required: false` (legacy v1 style).
* With `required: true` (the default), a readiness timeout is a hard failure: `exit 7` and recipes are skipped.
* With `required: false`, timeouts degrade to warnings and recipes still run.
* The `--wait` flag forces `required: true`; `LXM_WAIT_REQUIRED` can override it. See [Environment Variables](environment-variables.md).

---

## Variables & templates

Manifest values can be parameterized. Templates are expanded with anchored replacement during compilation; unbound variables are a hard error (`exit 3`).

### `vars`

File-local variables, reusable across the file:

```yaml
vars:
  workspace: /tmp/projects

mounts:
  - source: "{{ .Vars.workspace }}"
    path: /workspace
```

### Environment and identity templates

| Template | Expands to |
|---|---|
| `{{ .Vars.KEY }}` | A file-local `vars:` value |
| `{{ .Env.NAME }}` | The host environment variable `NAME` at compile time (unbound → `exit 3`) |
| `{{ .Name }}` | The container name |
| `{{ .Group }}` | The container's first group |

To emit a literal `{{` or `}}`, escape it as `\{{` / `\}}`.

---

## Security posture

These fields control the container's user and SSH surface (all opt-in, all default `false`):

### `sudo`

Passwordless sudo for the manifest `user`.

```yaml
sudo: true
```

### `inject_ssh_keys`

Automatically inject your host's public keys (`~/.ssh/*.pub`) into the container user's `authorized_keys`.

```yaml
inject_ssh_keys: true
```

### `ssh_keys`

Explicit list of public keys to install, instead of discovering them from the host.

```yaml
ssh_keys:
  - "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAEXAMPLE... user@host"
```

!!! warning

    `inject_ssh_keys` and `ssh_keys` give the container passwordless access from the listed keys. Only enable them for fleets you trust. The v2 defaults for `sudo` and `inject_ssh_keys` are `false`; legacy v1 configs that relied on the old implicit behavior are flagged during `lxm compile`.

---

## Validation summary

| Rule | Consequence |
|---|---|
| Unknown top-level key in a v2 manifest | `exit 3` |
| `status: present` without `image` | `exit 3` |
| `status: absent` with `state` | `exit 3` |
| `vm.secureboot` and `vm.boot_mode` both set | `exit 3` |
| Bare `"0"` CPU count | `exit 3` |
| Floating point byte size (e.g. `1.5GB`) | `exit 3` |
| Base manifest with `name` or `image` | `exit 3` |
| `_`-prefixed file without `base: true` | `exit 3` |
| `_`-prefixed base not `include:`d by any leaf | skipped: not loaded, fleet-scoped state not applied (no error) |
| Instance manifest with only fleet-scoped state (`vswitches`/`network_policy`/`ovs`/`assertions`) and no `name`/`image` | `exit 3` with a hint to mark it `base: true` and `include:` it |
| Mount source that is not absolute (resolved) | `exit 3` |
| Mount destination `/`, `/proc`, `/sys`, `/dev` | `exit 3` |
| Duplicate mount path or network name | `exit 3` |
| Duplicate disk name / `disk` named `root` / mount–disk path collision | `exit 3` |
| `disks:` on a `type: container` | `exit 3` |
| Managed disk (`disks`) without `size`, or external disk (`source`) with `size` | `exit 3` |
| Disk `bus` set in filesystem mode (`path`) | `exit 3` |
| Invalid Unix-socket endpoint (relative, non-clean, abstract `@`, >107 bytes, non-`unix:` scheme) | `exit 3` |
| Duplicate socket name, duplicate host-side socket path, or duplicate instance-side listen path | `exit 3` |
| Socket `uid`/`gid` out of range, or `mode` outside `0000`–`0777` | `exit 3` |
| `sockets:` on a `type: virtual-machine` | `exit 3` |
| NIC name collides with `socket-<name>`, or unmarked `socket-<name>` device already exists | `exit 3` |
| Daemon lacks the `proxy_unix` / `proxy_unix_dac_properties` extension | `exit 4` |
| `remove` matching nothing | `exit 3` |
| `cloud-init` and `cloud-init-file` both set | `exit 3` |
| Invalid `routing:` (bad peer IP/AS, duplicate peer, non-CIDR `originate`) | `exit 3` |
| Invalid `assertions:` (unknown/inferrable-less type, missing required fields, bad prefix/MTU) | `exit 3` |
| Assertion name declared twice with different specs | `exit 3` |
| Invalid `ovs:` (bridge/flow/port names, duplicate ids, bad match/actions, unresolvable `member`) | `exit 3` |
| Bridge declared in both `vswitches:` (`driver: openvswitch`) and `ovs.bridges[]` | `exit 3` (exactly one owner) |
| `image: local:` with an empty or malformed provider-local reference | `exit 3` |
| `image_remotes` declares the reserved name `local` | `exit 3` |
| Unbound `{{ .Vars.* }}` / `{{ .Env.* }}` | `exit 3` |
| Circular `include` chain | `exit 3` |

## Related

* [CLI Reference](cli.md) — how manifests are targeted (`plan`, `apply`, `diff`).
* [Results & Exit Codes](results-and-exit-codes.md) — what `exit 3` looks like in JSON.
* [Authoring Manifests](../howto/author-manifests.md) — the task-focused guide for writing fleets.
