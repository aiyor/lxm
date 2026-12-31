# Manifest Reference

This page documents every field you can use in an `lxm/config/v2` manifest, what it does, and how the value is validated. It is the user-facing counterpart to the repository's `SPEC_MANIFEST.md` contract.

Every field shown below is verified against the shipped binary. Complete, compile-valid example manifests live in `docs/examples/` (at the repository root) and are re-checked by the docs CI gate on every pull request. Field snippets in this page are fragments for illustration; the complete examples are the copy-paste-correct files.

## What a manifest is

A manifest is a YAML file that declares the desired state of one instance: *"an instance named `X`
should exist, be built from image `Y`, have these mounts, networks, users, and recipes."* lxm reads a
manifest (or a directory of them), compares it against what is actually running in LXD or Incus, and
reconciles the difference. A manifest may also carry **fleet-scoped** state — `vswitches:`,
`network_policy:`, `ovs:`, `hosts:`, `host_routes:`, `routing:`, `assertions:` — usually in a
`base: true` file that instance manifests `include:`.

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

### `provider`, `remote`, `target`, `project`

Fleet-resolution fields: they select the daemon connection an invocation uses. They are **not**
per-instance placement attributes.

```yaml
provider: incus          # incus | lxd | auto (default: auto-detect the local daemon)
remote: lab-cluster      # a name from remotes.yaml or this manifest's remotes:
target: node-02          # the cluster member the invocation resolves against
project: staging         # Incus/LXD project boundary (default: "default")
```

Rules:

* **All manifests in one invocation must agree.** Two manifests declaring different `target:` (or
  `remote:`/`provider:`/`project:`) values fail with exit `3` before any daemon mutation:
  `fleet contains conflicting cluster target nodes ("node1", "node2"); one lxm invocation resolves a
  single target — reconcile each target separately (one directory per target, or one manifest at a
  time), or pass --target to override every manifest for this run`. Split genuinely mixed fleets
  into one directory per target.
* **One value per plane per invocation.** `target:` selects one cluster member for the whole run;
  per-instance placement is not supported.
* **CLI flags override every manifest.** `--provider`/`--remote`/`--target`/`--project` are
  invocation-wide: when any is passed, all four planes resolve from the flags (unset ones fall back
  to `LXM_REMOTE`, the `remotes.yaml` default, and local auto-detection) and the manifests'
  targeting fields are ignored.
* `provider:` must be `incus`, `lxd`, or `auto`; `auto`/omitted means detect the local daemon.
  Remote endpoints come from `remotes:` (above) or `~/.config/lxm/remotes.yaml`
  ([Managing remotes](cli.md#lxm-remote)).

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

Removes specific items from an inherited list. Matching rules: `remove.mounts` matches by normalized container path, `remove.networks` by interface name, `remove.recipes` by exact declared script path (a recipe metadata `name` is not a match key), `remove.disks` by disk name, `remove.ports` by port name, `remove.sockets` by socket name, and `remove.devices`/`remove.volumes` by manifest name. A `remove` entry that matches nothing fails compilation.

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
  devices:
    - kvm
  volumes:
    - old-shared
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
  devices:
    - {name: kvm, type: unix-char, path: /dev/kvm}
```

Complete example for `include` + `remove` + `replace` + presence-wins `wait`: [`inheritance-demo.yaml`](../examples/inheritance-demo.yaml) inherits [`_inheritance-base.yaml`](../examples/_inheritance-base.yaml).

---

## Mounts

Host directories are made available inside the container as bind mounts. All styles normalize to the same object form. The resolved form is:

```yaml
mounts:
  - source: /tmp/projects     # absolute host path (required for a literal mount)
    path: /var/www/html       # absolute container path (required)
    readonly: false           # optional; default false
    recursive: true           # optional; default false

# or reference a fleet-scoped volume (issue #60):
mounts:
  - volume: acme-secrets      # registry entry; policy comes from volumes:
    path: /etc/lxm/secrets        # absolute container path (required)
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
* **Placement-aware existence (issue #53).** A mount source lives on the member that runs the
  instance. `plan`/`apply`/`diff` check it early only when placement is provably the machine running
  lxm: a standalone local untargeted daemon, or a targeted invocation whose target equals the local
  daemon's own member identity (verified through an untargeted identity probe). For a remote
  endpoint, a target on another member, or a scheduler-placed instance they plan with an
  **unverified mount** warning and let the provider reject a missing path (the apply error carries a
  member-relative hint). An early local failure is exit `3` (`mount N: source path ... does not
  exist on the placement host`). `status: absent` instances skip the check; `lxm compile`, `verify`,
  `ovs` and `script` are structural-only and never stat host paths.
* **Tilde sources.** `~/...` is expanded against the machine running lxm at load time; for a remote
  placement use a member-absolute path (the unverified-mount warning calls this out).
* **ID mapping (`shift`).** lxm defaults host mounts to `shift: true`. For containers, this activates dynamic Linux Kernel VFS idmapping. For virtual machines, sharing is handled via VirtioFS. To disable shifting on containers (e.g. for raw NFS/FUSE/socket mounts), explicitly set `shift: false`.
* **Duplicate destinations.** Two mounts with the same container path are rejected after merge.
* **Shadowed destinations (issue #63).** `plan`/`apply` (and text/JSON `diff`) warn for **containers**
  when a mount `path` is equal to or under a directory container init commonly mounts as tmpfs
  (`/run`, `/var/run`, `/run/lock`, `/var/lock`, `/dev`, `/dev/shm`, `/dev/pts`, `/proc`, `/sys`,
  `/tmp`). VM shares are mounted by the guest agent after boot and are not warned. The device is valid, but the later tmpfs mount
  can shadow the path and make credentials silently unreachable. The warning is advisory (exit 0;
  `--quiet-warnings` hides text only); prefer a path outside container-managed tmpfs, such as
  `/opt/<service>/secrets` or `/etc/lxm/secrets`. `/tmp` is included as a documented heuristic;
  `/dev`, `/proc` and `/sys` subpaths are already rejected by the v2 authoring gate; there is no
  per-project error escalation switch.

!!! warning

    Mounting a sensitive host directory (e.g. `/etc`, `/proc`, `/sys`, `/dev`, or `~/.ssh`) into a container you do not control gives that container's root access to the mounted data.

---

## Volumes (tenant-scoped mount sources)

`volumes:` is a fleet-scoped registry of host directories with attached mount policy and an optional
tenant `scope` (issue #60). Declare it once in an included base; instances reference entries by name.
An instance may use a scoped volume only when its `groups:` contains the volume's `scope`.

```yaml
# _base.yaml
volumes:
  acme-secrets:
    source: /srv/clients/acme/secrets    # required; absolute member path
    readonly: true
    scope: acme                          # optional group name; empty = shared
  acme-work:
    source: /srv/clients/acme/work
    shift: true
    scope: acme

# acme-mobile.yaml
groups: [acme]
mounts:
  - {volume: acme-secrets, path: /etc/lxm/secrets}
  - {volume: acme-work,    path: /work}
```

| Field | Type | Default | Rules |
| :-- | :-- | :-- | :-- |
| *(map key)* | string | — (required) | `^[a-z][a-z0-9-]{0,30}$`; stable reference. The same name with different definitions across manifest trees is exit 3. |
| `source` | string | — (required) | Absolute member path; #53 placement-aware validation applies. |
| `readonly` | bool | `false` | Applied to every mount referencing the volume. |
| `recursive` | bool | `false` | Same. |
| `shift` | bool | `true` | Same; `shift: false` disables idmapping. |
| `scope` | string | — (shared) | Group name the referencing instance must carry in `groups:`. |

* **Mount objects.** A volume mount object is `{volume, path}` only; `volume` and `source` are
  mutually exclusive and policy cannot be overridden per mount. The loader resolves the reference
  into an ordinary mount before `plan`/`apply`/`diff`, so the provider surface is unchanged.
* **Enforcement (`plan`/`apply`).** Unknown volume, scope mismatch, conflicting definitions,
  ambiguous same-source scopes, or `source`+`volume` is a config error (exit 3), e.g.
  `instance "acme-mobile" (groups: [acme]) mounts volume "beta-secrets" declared for scope "beta"`.
* **Literal-source guard.** A literal `source:` equal to or under a registered scoped volume's source
  is also checked against the instance's groups, both in the manifest's include tree and across the
  loaded fleet's scoped roots (`plan`/`apply`). This catches the cross-tenant copy-paste even before
  adopting `volume:`. Literal mounts outside all registered scoped volume roots remain allowed; a
  fleet that declares **no** scoped volumes has no tenant-root information, so declare a scoped
  volume for each tenant root. `_`-prefixed bases are only loaded via `include:`; the local check
  then sees the registry, while the loaded-fleet union covers non-`_` manifests in the invocation.
  Registering the same source with different scopes is exit 3 (ambiguous tenant boundary).
* **Deletion / trust boundary.** `status: absent` manifests skip volume/scope resolution (a stale or
  currently-forbidden mount cannot block deletion, matching #53). Volume definitions are trust
  anchors: a leaf can declare a differently named volume with any absolute member path; review the
  registry and keep manifest authorship trusted. `scope` is an admission constraint, not a
  filesystem sandbox.
* **Shared-writable warning.** Two or more selected instances mounting the same source read-write
  produce a deterministic plan/apply warning (`instances a, b mount "…" read-write; concurrent
  writes are not coordinated by the filesystem`). Read-only sharing is silent.
* **Inheritance.** `volumes:` merges key-wise within an include chain (overlay wins), supports
  `remove.volumes`, and is inherited through `include:` like other fleet-scoped registries. lxm
  never creates or deletes the source directory; scope is an admission constraint, not OS isolation.

Complete example: [`_volumes-base.yaml`](../examples/_volumes-base.yaml) + [`volumes-demo.yaml`](../examples/volumes-demo.yaml).

---

## Device passthrough (`devices`)

Pass a host device node through to a container using the provider's `unix-char`/`unix-block`
devices (issue #59). This is the manifest-only path for `/dev/kvm`, `/dev/fuse`, serial devices, and
similar nodes; a bind-mounted node would carry host-root ownership and be unusable in an
unprivileged container.

```yaml
devices:
  - name: kvm                 # provider device key: device-kvm
    type: unix-char           # unix-char | unix-block
    path: /dev/kvm            # container path (required)
    source: /dev/kvm          # optional host path; defaults to path
    mode: "0660"              # optional provider mode
    uid: 0                    # optional
    gid: 0                    # optional
    required: true            # optional provider flag
```

| Field | Type | Default | Rules |
| :-- | :-- | :-- | :-- |
| `name` | string | — (required) | `[a-z]([a-z0-9-]{0,29}[a-z0-9])?`; provider key `device-<name>`. |
| `type` | string | — (required) | `unix-char` or `unix-block`; other types are rejected by the schema. |
| `path` | string | — (required) | Absolute container device path, not `/`. |
| `source` | string | `path` | Optional absolute host path. **Existence/type/permissions are provider/member state**; lxm does not stat it locally (#53 rule). |
| `mode` | string | provider default | Provider mode string, passed through. |
| `uid` / `gid` | int | provider default | Non-negative ids, passed through. |
| `required` | bool | `true` (Incus/LXD `IsTrueOrEmpty`) | Provider `required` flag; absent and `true` are equivalent, so a matching device plans `noop`. |

* **Lifecycle.** Devices are rebuilt from the manifest on create and update; adding, changing, or
  removing one is an in-place PUT, never a recreate. Retiring a manifest entry removes the
  `device-<name>` key from the desired device map. Foreign device keys outside `device-*` pass
  through where their existing reconciler does (NICs/mounts/data disks are rebuilt by their own
  blocks).
* **Idempotence.** Plan compares type/path/source/mode/uid/gid/required and ignores provider-computed
  keys; a matching device plans `noop`. Removing it plans `update`.
* **Inheritance.** Name-identity merge within an include chain; supports `remove.devices` and
  `replace.devices`.
* **Not in scope.** `gpu`, `pci`, `usb`, `unix-hotplug`, and raw `proxy`/`disk` device types. Port
  publishing already has `ports:`; data disks have `disks:`.

Complete example: [`devices-demo.yaml`](../examples/devices-demo.yaml).

---

## Provider config passthrough (`config`)

An explicit map of provider instance-config keys lxm does not model with typed fields (issue #59
enabler). It is what makes `security.nesting: "true"` expressible alongside `devices:`; values are
provider vocabulary and are passed through verbatim. The map is `map[string]string`, so quote
booleans/numbers (`"true"`, not `true`).

```yaml
config:
  security.nesting: "true"
  raw.lxc: |
    lxc.cgroup2.devices.allow = c 10:232 rwm
```

* **Ownership.** lxm records declared keys in the internal marker
  `user.lxm.config.keys`. On update, keys removed from the manifest are deleted only when listed in
  that marker; adopted/live keys not in the marker are left alone. `plan` shows
  `config[<key>]` diffs and an addition/removal/change is an in-place update.
* **Reserved keys (exit 3).** lxm-managed and provider-owned keys cannot be set here:
  `limits.cpu`, `limits.memory`, `limits.disk`, `limits.memory.hugepages`, `boot.mode`, `raw.qemu`,
  `user.user-data`, `user.network-config`, anything under `user.lxm.*` (including the marker),
  `volatile.*`, `image.*`, and `security.secureboot`/`security.csm` (use `vm.boot_mode`). Use the
  typed fields (`limits:`, `vm:`, `cloud-init:`, `network-config:`). Empty values are rejected:
  remove the key instead. An already-matching adopted value is claimed with an ownership-only
  update (`config[<key>].owned`) so a later removal can retire it.
* **Security.** This is an escape hatch for provider privileges (nesting, raw LXC, device cgroups).
  Use least privilege and keep manifests reviewed; it is not a tenant boundary — use `volumes:` for
  mount-scope admission.

**Restart-required keys (issue #69).** Every key below is accepted by the provider on a running
container but only takes full live effect at the next start. Changing one on a running container
must not leave a "converged" `0 noop` plan that lies, so lxm classifies them and schedules the
restart as part of the plan:

| Key / family | Why the live effect waits for a restart |
| :-- | :-- |
| `raw.lxc` | Re-validated on update, but applied to the container config generated at start. |
| `raw.idmap`, `security.privileged`, `security.idmap.*` | The idmap is regenerated at start; the daemon records the pending map in `volatile.idmap.next` while the running namespace keeps the old map. |
| `raw.seccomp`, `security.seccomp`, `security.syscalls.*` | The seccomp policy is generated at start. |
| `security.nesting` | Adds start-time mount entries (`dev/.lxc/{proc,sys}`); the AppArmor-profile part is reloaded live, but the runtime effect is incomplete until restart. |
| `environment.*` | Written into the container's LXC config at init; running processes keep the previous environment. |
| `limits.kernel.*` | Rlimits are written at start (`lxc.prlimit.*`). |
| `linux.sysctl.*` | Sysctls are applied to the container namespace at start. |

**Hot-applied (deliberately *not* restart-required):** `raw.apparmor` (both providers reload the
container AppArmor profile in their live-update loop), `security.devlxd`, `security.guestapi`,
`security.protection.*`, `security.tags`, `limits.*`, `boot.*`, and `user.*`. Other
`raw.*`/`security.*`/`linux.*` keys that lxm has not classified add an advisory warning — lxm does
not guess a restart for them.

**Plan and apply behaviour.** A restart-required change on a **running container** produces an
`update` step with `power_transition: "restart"` plus the warning
`instance "x": config <keys> requires a container restart to take effect; plan schedules a restart`.
Text mode prints a `Transitions:` block (`restart <instance>`); `apply` stops the running instance,
PUTs the update with a fresh ETag, then starts it, and reports
`results[].power_transition: "restart"` in JSON. A provider-recorded pending idmap change
(`volatile.idmap.next` differs from
`volatile.idmap.current`) on an otherwise config-converged running container adds a warning that a
restart is pending but lxm cannot restart a config-converged instance in place. See the
[restart-required troubleshooting entry](../troubleshooting.md#config-change-needs-a-restart-issue-69).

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

## Host transports (`hosts`)

Fleet-scoped registry that maps a logical fleet **member name** to the transport lxm uses to run
privileged host commands on it. It is the general transport registry shared by host features; the
raw-OVS block keeps its own [`ovs.hosts`](#raw-open-vswitch-ovs) form, which is consulted as a
fallback so existing OVS fleets do not have to duplicate their transports. Usually declared once in
`_base.yaml`:

```yaml
hosts:
  lab: local                    # lxm runs on this machine/daemon
  node2: ssh://root@10.30.1.107 # key-based ssh, BatchMode=yes, no sudo injection
```

| Field | Type | Default | Rules |
| :-- | :-- | :-- | :-- |
| key | string | — (required) | Logical member name: 1–64 characters from letters, digits, `.`, `_`, `-`, starting with a letter or digit (the Incus API-name rule, so a real cluster member name needs no alias). |
| value | string | — (required) | Exactly `local` or `ssh://[user@]host[:port]`. |

* **`local`** — run the command on the machine where lxm runs (no shell wrapper, no `sudo`).
* **`ssh://[user@]host[:port]`** — run through the system `ssh` client with
  `-o BatchMode=yes -o ConnectTimeout=10` (plus `-p <port>`), passing the command as one quoted
  argument. There is **no password handling and no sudo injection**: key-based auth and a
  usable `known_hosts` entry are required, and the login user must be privileged enough for the
  feature (for example `CAP_NET_ADMIN` for host routes). A password in the URL, an empty user, a
  path/query/fragment, or a port outside 1–65535 is rejected at compile/validation time (exit `3`).
* **Union/merge.** `hosts:` is presence-wins inside an include tree and unioned across sibling
  manifests: identical declarations dedupe silently; the same key with two different targets is a
  `CONFIG_ERROR` (exit `3`) citing both files. A key that appears both in `hosts:` and `ovs.hosts:`
  must have exactly one target.
* **`local` is identity-checked.** A `local` transport means "the machine lxm runs on", not "the
  cluster member named by the key". lxm verifies the declaration against the provider (host-local
  Unix socket, no `--target`, `LocalMemberName() == <key>`); a mismatch fails with exit `3` naming
  both identities (issue #51). Declare `ssh://<address>` when lxm runs elsewhere. A provider-less
  offline plan warns that the identity cannot be verified.
* **Resolution.** For OVS, `hosts:` wins over `ovs.hosts:`. For host routes, a member is resolved in
  this order: explicit `hosts[member]` → the provider's local member name (only when the endpoint
  is a host-local socket and no `--target` is set) → `ovs.hosts[member]` → this machine's hostname
  (offline/standalone fallback) → implicit `ssh://<member>` for a known cluster member (the name
  must work as an ssh alias; BatchMode fails fast) → a `CONFIG_ERROR` naming the member. Two
  members resolving to the same transport are rejected. lxm never silently skips a member.

!!! note

    `hosts:` declares *how to reach* a member. It does not select which instances run where and does
    not change `target:` semantics — see
    [Fleet targeting](#provider-remote-target-project) and
    [Fleet targeting is one target per invocation](cli.md#fleet-targeting-is-one-target-per-invocation).

---

## Host routes (`host_routes`)

Fleet-scoped declaration of kernel FIB entries that lxm owns on declared members (main routing
table; IPv4 and IPv6). Kernel routes carry no metadata, so ownership is expressed with an unassigned
kernel route **protocol tag** (`proto`, default `88`), exactly like OVS ownership is expressed with
a cookie: `ip route show proto 88` enumerates the routes lxm owns.

```yaml
host_routes:
  proto: 88                    # optional; default 88; one value per fleet
  members: [lab, node2]        # optional explicit ownership/observation scope
  entries:
    - member: lab              # hosts: key or cluster member name
      destination: 10.99.13.0/24 # canonical masked CIDR, IPv4 or IPv6, never a default route
      via: 10.30.1.107         # gateway, same address family as destination
      metric: 100              # optional pin (see metric semantics)
      device: eno1             # optional device pin
      override: false          # explicit permission to replace a foreign/connected route
```

| Field | Type | Default | Rules |
| :-- | :-- | :-- | :-- |
| `proto` | int | `88` | 1–255. Reserved protocol values with a fixed kernel/iproute2 meaning are rejected (0–4, 8–18, 42, 84, 99, 186–189, 192); choose an unassigned value. One fleet must use one `proto` — conflicting values across loaded manifests are exit `3`. The tag is the only ownership marker: two lxm fleets (or a daemon) using the same tag on the same hosts will treat each other's routes as their own. |
| `members` | []string | omitted | Explicit route-plane ownership scope: exactly these members (both address families) are observed and can lose orphaned routes. A nil/omitted list means "scope = members named by explicit entries ∪ derived override-route targets ∪ the home member of every declared member-homed vswitch". An explicitly empty list (`members: []`) stays distinguishable and is valid. When the list is present it must contain every declared/derived route member **and** every member-homed segment home (exit `3` otherwise). |
| `entries` | []object | `[]` | Declared routes; an empty/omitted list with an enabled block is the **cleanup-only form** — it plans deletion of every managed route no longer declared on the observed members. |
| `entries[].member` | string | — (required) | Logical member name (`hosts:` key or cluster member). A member outside an explicit `members:` scope is exit `3`. |
| `entries[].destination` | string | — (required) | IPv4 or IPv6 CIDR. Canonicalised with `net/netip` (host bits masked). A default route (`/0`) is rejected; multicast, the IPv4 broadcast address and IPv4-mapped IPv6 forms are rejected. |
| `entries[].via` | string | — (required) | Gateway IP in the same address family as `destination`. Hostnames, interface names and IPv6 zones are rejected; the unspecified address is rejected. |
| `entries[].metric` | int | omitted = unpinned | Optional metric pin, 0–4294967295. **Omitted is not 0:** an unpinned route is compared by next hop/device only, because the kernel picks a family default (IPv4 static `0`, IPv6 static `1024`, connected `0`/`256`) that is not part of the declared intent; plan never reports metric drift for it. An explicit `metric: 0` on an **IPv6** destination is rejected because the kernel coerces it to 1024 and it could never be observed again. |
| `entries[].device` | string | omitted | Optional device pin: 1–15 characters from letters, digits, `_`, `.`, `-`, starting alphanumerically. |
| `entries[].override` | bool | `false` | Explicit permission to remove a foreign (unmanaged or connected) route on the destination and install the lxm route instead. Without it a conflicting foreign route is exit `3` ("refusing to hijack a foreign route"); a foreign route that already satisfies the declaration is only observed, never adopted. Where the declared route's FIB key does not collide, the override installs the managed route first (at a non-colliding metric, so a failed add leaves the working route in place) and removes the foreign routes afterwards; when the declared metric collides with a foreign route's key, the exact foreign route is deleted first with rollback commands. The plan prints a warning. |

**Identity and drift.** `(member, destination)` is the route identity. Duplicate declarations in
one file are exit `3`; identical duplicates across files dedupe; the same identity with different
attributes across files is exit `3` citing both files. The drift table:

| Live state | Plan |
| :-- | :-- |
| no route for the destination | `create_route` |
| one managed route with the declared attributes | no step (converged) |
| managed route with different `via`/`device`/pinned `metric` | `update_route` (diff; delete-and-add with rollback) |
| extra managed routes for the same destination | `update_route`/`delete_route` for the extras (converge on one) |
| managed route no longer declared on an observed member | `delete_route` (the protocol tag is the attribution) |
| foreign route that already satisfies the declaration | `check_route` observation + warning (never touched) |
| foreign route with different intent, `override: false` | exit `3` |
| foreign route with different intent, `override: true` | `update_route` + warning; the foreign route is removed |
| managed route with an unmodellable shape (multipath, no gateway) | `check_route` observation + warning (never deleted) |

**Execution.** The route phase runs after the pre-instance network phase and before any instance
mutation; a failure aborts the apply. Commands are exactly
`ip [-6] route add|del|replace <dst> via <gw> [dev D] [metric M] proto P`. Apply re-observes live
state before executing (stale plans do not fail or double-delete) and re-observes after executing
(a surviving foreign route or missing managed route is exit `4`, never silent success). The plane is
**not reboot-persistent**: re-run `lxm apply` after a reboot.

**Cleanup scope.** Deleting the whole `host_routes:` block disables the plane — lxm keeps no hidden
state and cannot know it once owned routes. Removing the last **explicit** entry for a member
therefore needs a cleanup-only block that keeps that member in scope
(`host_routes: {members: [<member>]}`). Removing a **member-homed vswitch** is cleaned up
automatically as long as the route plane stays enabled: the vswitch's home member is part of the
auto-computed scope whenever any member-homed segment remains declared, and its stale override
routes on the other observed members plan as `delete_route`. A home member is observed (but carries
no override route), which is also how re-home transitions are detected without an explicit
`members:` list. A block that enables the plane but produces an empty scope (for example only
`proto:` with no `members:` and no entries/segments) is valid but observes nothing; `plan` warns
that no member is observed and no orphaned route can be cleaned up — declare `members:` to own the
route plane.

**Compile canonicalisation.** `lxm compile` emits the normalised authoring form: destinations are
masked (`10.99.13.7/24` → `10.99.13.0/24`), `via` is the canonical IP string, duplicate/unsorted
`members:` entries are deduplicated and sorted, and the default `proto` (88) is omitted from the
compiled output. `hosts:` targets are preserved verbatim (they are not secrets, but they are the
place privileged access is declared).

**Known limits.** No policy-routing tables, no default routes, no dynamic protocols, and no sysctl
management; lxm warns when a member does not forward packets (`net.ipv4.ip_forward=0`) or when a
home member's forwarding state cannot be read. Routes in non-`main` tables and multipath routes are
not modelled.

See [Managing host routes](../howto/manage-host-routes.md) for the task guide and `ROUTES-SPEC.md`
for the feature contract.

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

  - name: l3-node2
    ipv4: 10.99.12.1/24
    member: node2          # home this segment on one cluster member
    via: 10.30.1.107       # underlay next hop used by the derived routes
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
| `member` | string | — | **Bridge-only segment home.** Declares which cluster member *homes* the segment. The Incus/LXD network object is still created cluster-wide (daemon contract — a member-local managed network is impossible), so lxm additionally derives a managed `override` route for the subnet on every **other** cluster member via the home member's underlay address, removing the connected-route black hole. Requires a clustered provider (standalone host is exit `3`); the member must be a known cluster member or declared under `hosts:`; the home member's address comes from `hosts[member]`'s ssh target or the cluster member's API URL unless `via:` overrides it. Rejected on `type: ovn` (routed by the OVN fabric, not host routes). Re-homing an existing segment is a hard error with remediation instructions because a previously destroyed connected route is not restored automatically. |
| `via` | string | — | Underlay IPv4 next hop for the override routes derived from `member:` (for example when the member is local or its API URL is not the routing underlay). Must resolve to an IPv4 address; it becomes the route gateway. |

Validation (Go-side, exit 3): `ipv4` must parse as a CIDR whose address is the first usable host
(`10.10.50.1/16` is rejected — it is not the first host of `10.10.0.0/16`); prefix length must be
`/8`–`/29`; `parent` is required for `type: ovn`; `driver` is bridge-only; names must be unique; subnets must not overlap; `internet: false` requires a `group`; `host_access: true` requires a `group` and is rejected on `type: ovn`.
`member:`/`via:` are only meaningful on `type: bridge` segments and are checked again at plan time
against the live cluster membership (see [Host routes](#host-routes-host_routes) for the derived
route mechanics).

An **ungrouped** vswitch is managed for addressing only — stock open routing, no ACLs. Removing
a `group` later detaches the ACL and leaves it unmanaged. Removing a vswitch from the manifests
stops managing it; lxm never deletes networks.

!!! note

    **Member-homed segments and workload placement.** The segment's subnet is routed to its home
    member, but every member still holds the bridge and its address (the Incus contract). Instances
    attached to a member-homed segment must therefore run on the home member: declare `target:` on
    that member. `plan` warns (advisory, never an error) when a manifest `target:` or a live
    instance's `location` disagrees with the segment's home and names the segment.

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
  egress_allow:              # scoped external egress from a group (issue #75)
    - from: isolated
      destination: 192.0.2.10/32
      protocol: tcp
      ports: ["443", "3128"]
```

* `allow` entries referencing a group with no vswitches fail with exit 3.
* Identical duplicate `allow` entries and `internal_cidrs` are deduplicated silently; the same
  `(from, to)` pair declared with differing `direction` fails with exit 3.
* An `allow` with `from == to` is a no-op (intra-group is already allowed) and is flagged by a plan
  warning.
* `internal_cidrs` adds operator-declared networks to the **internal set** that `internet: true`
  groups may not reach — this is the remedy for the [non-RFC1918 host-address caveat](../howto/configure-networking.md#internal_cidrs-declaring-more-internal-space).

`ingress_allow` is an optional fleet-scoped list of **ingress-only** grants:

| Field | Type | Default | Rules |
| :-- | :-- | :-- | :-- |
| `to` | string | — (required) | Target group with ≥1 present vswitch; unknown group ⇒ exit 3. Compiled into every vswitch of that group. |
| `source` | string | — (required) | Explicit IPv4 CIDR, canonicalized with `net/netip`; bare addresses/hostnames/zones/4-in-6/IPv6 ⇒ exit 3. A source overlapping the target vswitch subnet ⇒ exit 3 (intra-switch traffic is unfiltered); a source overlapping another managed vswitch subnet warns (use a group-to-group allow); `0.0.0.0/0` warns. |
| `protocol` | string | `"tcp"` | `"tcp"` or `"udp"`. |
| `ports` | []string | — | LXD ACL destination ports: single ports, `a-b` ranges, comma lists; canonicalized/sorted/deduped, 1–65535, range `start < end`; omitted/empty ⇒ all ports. |

`egress_allow` is the outbound counterpart of `ingress_allow` (issue #75): it lets a group's
instances reach specific **external** IPv4 destinations even though the group's ACL has a
default-reject egress action. It is meant for `internet: false` groups; on an `internet: true`
group the rule is accepted but reported as ineffective (all egress is already allowed).

| Field | Type | Default | Rules |
| :-- | :-- | :-- | :-- |
| `from` | string | — (required) | Source group with ≥1 present vswitch; unknown group ⇒ exit 3. The rule is compiled into every vswitch of that group. |
| `destination` | string | — (required) | Explicit IPv4 CIDR, canonicalized with `net/netip` to the masked prefix. A bare address ⇒ exit 3 (message suggests `/32`); hostnames/zones/IPv6/4-in-6 ⇒ exit 3; wildcard `0.0.0.0/0` or a prefix shorter than `/8` ⇒ exit 3 (use `internet: true` for unrestricted egress). A destination overlapping a managed vswitch subnet ⇒ exit 3 (use a group-to-group `allow`); one inside the internal CIDR set ⇒ plan warning. |
| `protocol` | string | `"tcp"` | `"tcp"` or `"udp"`. |
| `ports` | []string | — | Same canonicalization as `ingress_allow`: single ports, `a-b` ranges, comma lists; sorted/deduplicated; 1–65535; a range must have `start < end`; omitted/empty ⇒ all ports. |

* **Compilation.** One egress allow rule per vswitch of the `from` group (rule **G12**), with
  `source` = that vswitch's subnet. No ingress counterpart is generated: LXD bridge ACLs are
  stateful (`ct state established,related accept` precedes all rules) and OVN maps `allow` to
  allow-related, so reply traffic needs no separate rule.
* Duplicate rules (same `from`/`destination`/`protocol`/`ports` after normalization) are rejected
  with exit `3`; identical rules declared in several manifests are deduplicated.
* Removing or narrowing a rule produces an `update_acl` plan step; when no remaining rule covers
  the removed traffic the step is marked `tightened: true` and `apply` emits the conntrack warning.
  New connections are refused after apply; established flows persist until conntrack expiry. See
  [Conntrack lifecycle](conntrack-lifecycle.md).
* Link-local/cloud-metadata destinations (overlapping `169.254.0.0/16`) are rejected; rules aimed at an
  `internet: true` group add deterministic plan warnings.

* `network_policy` is a whole-object inheritance field: a leaf declaring any `network_policy`
  replaces the inherited base object, so keep `allow`/`ingress_allow`/`egress_allow` together in
  the same layer.
* `host_access: true` on a grouped **bridge** vswitch adds an ingress allow from its gateway
  (`<ipv4>/32`) to the vswitch subnet so the LXD host can reach instances under the default-reject
  ACL. It is bridge-only; OVN is rejected in v1.
* On **OVN virtual switches**:
  * Intra-switch overlay traffic is allowed via **G0** rules under default-reject.
  * When `internet: true`, **G8** resolver `/32` carveouts allow DNS queries to internal/RFC1918 upstream resolvers derived in order (explicit `DNSResolvers` → vswitch `dns.nameservers` → parent `dns.nameservers` → parent `ipv4.address` gateway), while public resolvers (like `1.1.1.1`) pass through the internet wildcard without needing carveouts.
  * When `internet: false`, explicit port 53 (UDP & TCP) reject rules are generated targeting derived upstream resolvers, while preserving in-subnet resolvers for intra-subnet DNS. If upstream resolvers cannot be derived, a plan warning is emitted prompting for `dns.nameservers`.

See [Configuring Networking → Managed virtual switches & network segmentation](../howto/configure-networking.md#managed-virtual-switches-network-segmentation) for the full model,
the `parent:` join pattern, and the caveats.

---

## Data disks (`disks`)

Additional storage-pool custom volumes attached to **virtual machines and containers** (issue #72).
Each disk is one of four combinations of two orthogonal axes:

* **Mode** — filesystem (guest-mounted) vs block (raw device) — selected by `path` presence.
  **Block mode is VM-only**: a container can only attach a filesystem custom volume at a path, so a
  container disk must declare `path` and must not declare `bus`.
* **Ownership** — lxm-managed (lxm provisions the volume) vs external (a pre-existing custom volume)
  — selected by `source` presence.

```yaml
disks:
  # Container filesystem volume (managed): attaches as <instance>-<name>
  - name: data
    size: 100GiB                  # required (managed); forbidden when source set
    path: /var/lib/postgresql     # required on a container; presence ⇒ filesystem mode

  # Container filesystem volume (external)
  - name: web-root
    source: web-root-vol          # pre-existing filesystem custom volume
    pool: fast-pool
    path: /srv/www
    readonly: true

  # VM block device (managed)
  - name: wal
    size: 20GiB                   # path omitted ⇒ block mode (VM only)
    bus: nvme                     # block-only; default "virtio-scsi"

  # VM block device (external)
  - name: shared-block
    source: ceph-osd-vol
    pool: fast-pool
```

| Field | Type | Default | Rules |
| :-- | :-- | :-- | :-- |
| `name` | string | — (required) | `^[a-z][a-z0-9-]{0,30}$`; not `root`. LXD device key `disk-<name>`. |
| `size` | string | — | `#ByteSize`. **Required** when `source` unset (managed). **Forbidden** when `source` set (external). |
| `pool` | string | `"default"` | Storage pool name. |
| `path` | string | — | Guest mount path. **Presence ⇒ filesystem mode**; absence ⇒ block mode. **Required on a container**; block mode on a container is exit `3`: `disk "data" of instance "x": block-mode disks require type: virtual-machine (a container can only attach a filesystem custom volume at a path)`. |
| `source` | string | — | Pre-existing custom volume name in `pool`. **Presence ⇒ external ownership**. |
| `readonly` | bool | `false` | Maps to device `readonly: "true"`. |
| `bus` | string | `"virtio-scsi"` | `"virtio-scsi" \| "virtio-blk" \| "nvme"` → `io.bus`. **Block mode only** (rejected with `path`, and on containers: `bus is only supported for block-mode VM disks (containers attach filesystem volumes at a path)`). The default `virtio-scsi` is LXD's own bus default and is omitted from the device map. |

Managed volumes are named `<instance>-<name>` and created with `content_type=filesystem` for a
container disk (`block` for a VM block disk), carrying `user.lxm.managed=true`. Their `size` is
managed via the storage-volume API (`size` never appears on the LXD device map). External volumes
are probed at plan time — a missing external volume fails with `exit 4`. Growing a managed volume is
an online update (no restart); shrinking is rejected at plan time (`exit 3`). A filesystem ⇄ block
mode switch cannot be reconciled in place (exit `3`): remove the disk and re-provision the volume.

**Lifecycle.** Removing a disk from the manifest, or declaring `status: absent`, detaches the device
only — lxm **never deletes storage volumes in a reconcile path**, because they hold persistent data
(the point of a container filesystem volume); a `status: absent` managed volume is reported as
`… is detached but not deleted (lxm never deletes storage volumes); run 'lxm disk gc' to reclaim
it`. `lxm disk gc` is the explicit reclamation command. Recreating an instance (for example an
`image` change) keeps its managed volumes: plan/apply only issue idempotent create/grow operations,
never deletes, so the data survives the rebuild. `attach: false` keeps a managed volume provisioned
without attaching it.

Container disk destinations are subject to the same container-managed tmpfs shadow warning as
mounts (issue #63/#72): `plan`/`apply`/`diff` warn when `disks[].path` is at or under `/run`,
`/var/run`, `/run/lock`, `/var/lock`, `/dev`, `/dev/shm`, `/dev/pts`, `/proc`, `/sys`, or `/tmp`,
because the container init may mount a fresh tmpfs over the parent and hide the volume.
Prefer `/opt/...`, `/var/lib/...`, or `/etc/lxm/...`.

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

!!! note

    `routing:` describes **dynamic** routing inside instances and is verification-only. To install
    **static kernel routes on the fleet members** (for example a cross-host L3 segment), use
    [`host_routes:`](#host-routes-host_routes) or a member-homed vswitch segment — lxm owns those
    routes and reconciles them.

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

`ovs.hosts:` is the OVS-local transport form; top-level [`hosts:`](#host-transports-hosts) is the
general fleet transport registry (OVS falls back to it). `l3_ports[]` creates OVS **interfaces**,
not kernel **routes** — use [`host_routes:`](#host-routes-host_routes) for static routes.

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

Recipes are provisioning scripts that run inside the instance during `apply`, after the instance
exists and its readiness gates pass. The supported v2 form is a list of groups, each with an
optional `run_as` user (default `root`), a non-empty `scripts` list, and an optional `rerun` policy:

```yaml
recipes:
  - recipes/bootstrap.sh            # bare path: run_as root, rerun on_change
  - root: [recipes/setup.sh]        # root shorthand
  - run_as: dev
    scripts:
      - recipes/user-setup.sh
  - run_as: root
    rerun: always                   # opt out of digest idempotency (imperative scripts)
    scripts:
      - recipes/reconcile.sh
```

* **Idempotency is per recipe.** After a recipe runs, lxm stores a digest in the instance's config
  (`user.lxm.recipe.<id>.hash`, current value `v2:<hex>`) and skips **only that recipe** on later
  applies unless its digest changed. `user.lxm.recipe.order` records the declared order.
* **What the digest covers.** The script bytes (in order within a metadata recipe), the
  **effective run-as** (metadata `run_as` → group `run_as` → `root`; the loader materialises
  `run_as: root` for every group, so there is no fallback to the manifest `user`), plus `sudo`,
  `snapshot`, `retries`, and `env`. Changing any of them re-runs that recipe.
* **Upgrading does not mass re-run.** A digest written by an older lxm (bare 64-hex SHA-256) is
  accepted when it still matches; the value is upgraded to `v2:<hex>` opportunistically without
  executing the recipe.
* **Reordering re-runs all; add/remove do not.** Only a change in the **relative order** of the
  recipe hash keys common to the stored and declared lists is reorder drift: `plan` shows one
  `reorder_recipes <recipe> on <instance> (order)` line per declared recipe, and the next apply
  re-runs every declared recipe in the new order. Adding a recipe runs only the added recipe
  (`reason: new`); removing one only produces `forget_recipe ... (removed)`. The order key is
  written **only when the reorder is settled** (all selected recipes completed) — a failed,
  interrupted, or stopped-deferred reorder keeps the old value so it is retried.
* **Failed/incomplete recipes are retried from scratch.** A recipe selected to run but not
  completed (failure, interrupt, deferred on a stopped/recreated guest) has its stored digest
  **cleared**, while completed recipes keep their new digests. The next plan therefore reports
  `run_recipe ... (new)` and retries; `reason: new` covers both a genuinely new recipe and this
  retry, because the plan has no baseline digest to compare.
* **Plan-visible drift.** `lxm plan`/`lxm diff` print a `Recipes:` header (`N to run, M unchanged[, K to
  forget]`) plus one line for every recipe that runs, reorders, or is forgotten
  (`run_recipe`/`reorder_recipes`/`forget_recipe`) with the reason (`new`, `changed
  <old8>→<new8>`, `order`, `rerun: always`, `force`, `create`, `recreate`, `removed`). The instance's own `action` stays `noop` for recipe-only drift; gate CI on
  `plan.summary_details.recipes_to_run`.
* **Recreate re-runs everything.** A rebuild keeps `user.*` (including the recipe digests) but
  replaces the root filesystem, so `recreate` re-runs every declared recipe regardless of stored
  digests. `--force` is not needed for that re-run.
* **`--force`** re-runs every declared recipe even when digests match (and is the separate gate for
  destructive snapshot-purging rebuilds).
* **Removal is cleaned up.** Removing a recipe from the manifest makes the next `plan` report
  `forget_recipe ... (removed)`; `apply` deletes the stale `user.lxm.recipe.*.hash` key without
  executing anything or taking a snapshot.
* **Snapshots.** Before the first recipe that actually runs, lxm takes at most one snapshot named
  `user.lxm.snap.<instance>-<timestamp>` (unless every running recipe disables snapshots).
  `lxm snapshot gc` cleans these up.
* **Stopped/deferred execution.** If recipes are selected while the guest is stopped, `apply` warns
  `<type> "<name>" is not running; skipping N recipe(s)`. A step that itself stops the guest
  (`stop`, `state: stopped`, `--no-start`) warns
  `<type> "<name>" is not running after the planned stop; skipping N recipe(s)`. In both cases the
  declared recipes are counted skipped, no digest or order key is written, and the next apply after
  starting the instance runs them. A stopped **recreate** clears the skipped digests because the
  rebuild already replaced the root filesystem.
* **Metadata.** A recipe can also be a YAML file (`lxm/recipe/v1`) declaring `name`, `run_as`,
  `env`, `sudo`, `snapshot`, `retries`, and a `scripts` list. See
  [`docs/examples/recipes/user-setup.sh`](../examples/recipes/user-setup.sh) for working examples.
* **Inline `run:` is not implemented yet.** The short-lived inline-body form is deliberately
  deferred; use a committed script file.
* **Shorthands.** A bare script path, the `root:` shorthand, and legacy `scripts:`-only groups
  (common in v1 configs) all normalize to the object form at load time, with `run_as` defaulting to
  `root`; `lxm compile` emits the object form.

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

Readiness gates delay recipe execution until the instance is actually bootstrapped. They run after
a mutating step and before recipes; a converged `noop` step with no recipe work probes nothing.

```yaml
wait:
  agent: 2m           # VMs only: guest lxd-agent boot-completion gate (default 2m)
  cloud_init: 10m     # default 10m
  exec: 60s           # optional explicit exec-reachability gate (unset = no gate)
  network: 60s        # default 60s
  poll: 5s            # default 5s
  required: true      # default true (fail-closed)
```

**Gate order:** VM agent/boot-completion → cloud-init → `wait.exec` → `wait.network`.

* `wait.agent` (VMs only, default `2m`): polls `systemctl is-system-running`. Only a **boot
  completion** state counts as ready — exit 0, or output containing `running`/`degraded`.
  `starting` (exit 1) is not ready. `degraded` is accepted deliberately (failed units are common on
  fresh images). If the probe is unsupported (no `systemctl` in the image), agent reachability is
  accepted.
* `wait.cloud_init` (default `10m`): runs `cloud-init status --wait`. A missing cloud-init (exec
  error/exit 127/"executable file not found") does **not** fail the apply: lxm warns `cloud-init not
  installed on <type> "<name>"; falling back to exec readiness` and continues to the remaining
  gates. A **non-missing** exec error is a `PROVIDER_ERROR` (exit `4`, retryable) regardless of
  `required`; a non-zero cloud-init status is a timeout (exit `7` when `required`, a soft warning
  otherwise).
* `wait.exec` (unset by default): polls `/bin/sh -c "exit 0"`. This is the explicit, opt-in
  fail-closed readiness check for images without usable cloud-init (and an independent
  reachability check when cloud-init is installed). With `required: true` a timeout exits 7
  (`exec readiness probe timed out after ...`).
* `wait.network` (default `60s`): polls `hostname -I` for an assigned address. A missing `hostname`
  binary warns `hostname not installed on <type> "<name>" (skipping network wait)` and skips the
  gate. After a **missing cloud-init** the implicit default network gate is suppressed (so an image
  without cloud-init does not fail a create — issue #34 contract); the network gate still runs when
  it was **explicitly declared** (`wait.network:` present) or when `wait.exec` is set. If
  cloud-init is missing and neither fallback was declared, lxm warns `no readiness gate available
  on <type> "<name>" (no cloud-init; declare wait.exec to fail closed)` and proceeds without a
  readiness check. Declare `wait.exec` to fail closed on such images.
* `wait: true` / `wait: false` is accepted as a shorthand for `required: true` / `required: false`
  (legacy v1 style).
* With `required: true` (the default), a timeout in an **enabled** gate is a hard failure: `exit 7`
  and recipes are skipped. With `required: false`, timeouts degrade to warnings and recipes still
  run.
* **A missing cloud-init alone is never a failure** (it must not fail an otherwise successful
  create — issue #34). Failing closed on such an image is opt-in via `wait.exec`.
* **Precedence for the final `required` value:** `--wait` (always forces `true`) → the
  `LXM_WAIT_REQUIRED` environment variable (`true`/`1` = required, anything else = soft) →
  `wait.required` from the manifest (merged; default `true`). `LXM_WAIT_REQUIRED` can override the
  manifest but **not** `--wait`. See [Environment Variables](environment-variables.md).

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
| Instance manifest with only fleet-scoped state (`vswitches`/`network_policy`/`ovs`/`hosts`/`host_routes`/`routing`/`assertions`/`volumes`) and no `name`/`image` | `exit 3` with a hint to mark it `base: true` and `include:` it |
| Mount source that is not absolute (resolved) | `exit 3` |
| Mount destination `/`, `/proc`, `/sys`, `/dev` | `exit 3` |
| Duplicate mount path or network name | `exit 3` |
| Volume `source` not absolute, invalid volume name, or duplicate volume name with a different definition across manifests | `exit 3` |
| Volume reference unknown, `source`+`volume` both set, volume mount carrying mount policy, or volume scope not in the instance's `groups:` | `exit 3` |
| Literal mount source equal to/under a registered scoped volume root whose scope the instance does not carry | `exit 3` |
| Mount destination under a container-managed tmpfs prefix (`/run`, `/tmp`, …) | plan/apply advisory warning (exit 0; not an error) |
| Same volume source registered with different scopes, or duplicate volume name with different definitions across loaded manifests | `exit 3` |
| Duplicate disk name / `disk` named `root` / mount–disk path collision | `exit 3` |
| Device name/type/path/source/uid/gid invalid, duplicate device name/path, device path colliding with a mount destination, devices on a VM, or unknown device field | `exit 3` |
| `config:` key is lxm-managed/reserved (`user.lxm.*`, `volatile.*`, `image.*`, limits/boot/cloud-init keys) or empty | `exit 3` |
| `remove.devices`/`remove.volumes` matching nothing | `exit 3` |
| Block-mode disk (no `path`) or `bus` on a `type: container` | `exit 3` |
| Managed disk (`disks`) without `size`, or external disk (`source`) with `size` | `exit 3` |
| Disk `bus` set in filesystem mode (`path`) | `exit 3` |
| Disk shrink, or a filesystem ⇄ block mode switch on an existing disk | `exit 3` |
| `network_policy.egress_allow` destination not an explicit IPv4 CIDR, wildcard/prefix shorter than `/8`, unknown `from` group, or destination overlapping a managed vswitch subnet | `exit 3` |
| Duplicate normalized `network_policy.egress_allow` rule | `exit 3` |
| Restart-required `config:` key changed on a running container | plan schedules a restart (`exit 0`, warning + `power_transition: "restart"`) |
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
| Invalid `hosts:` key/target (bad name grammar, non-`local`/`ssh://` target, password in the URL, empty user, path/query/fragment, port outside 1–65535) | `exit 3` |
| A transport key declared with two different targets (`hosts:` vs `hosts:`, `hosts:` vs `ovs.hosts:`, or across sibling manifests) | `exit 3` citing both files |
| `host_routes.proto` out of 1–255, reserved protocol value, or conflicting `proto` across loaded manifests | `exit 3` |
| `host_routes.entries` destination not a CIDR, a default route (`/0`), multicast/broadcast, or host bits set after canonicalisation | `exit 3` |
| `host_routes.entries` `via` not an IP, unspecified/multicast/zoned, or not the same family as `destination` | `exit 3` |
| `host_routes.entries` `metric` out of 0–4294967295, or `metric: 0` on an IPv6 destination (kernel coerces to 1024) | `exit 3` |
| `host_routes.entries` `device` grammar invalid, duplicate `(member, destination)` in one file, or conflicting attributes across files | `exit 3` |
| A route member outside an explicit `host_routes.members:` scope (including a derived #45 route) | `exit 3` |
| `vswitches[].member` on a standalone (non-clustered) provider, an unknown member name, `type: ovn`, or a segment without an IPv4 subnet | `exit 3` at plan time |
| `vswitches[].member` re-home transition (stale override on the new home) | `exit 3` at plan time with re-create instructions |
| Foreign/connected route on a declared destination without `override: true` | `exit 3` at plan time ("refusing to hijack a foreign route") |
| Host-route transport failure (permission/CAP_NET_ADMIN, missing `ip`, ssh BatchMode auth/known_hosts) or failed post-apply route verification | `exit 4` |
| Recipe file missing/unreadable/malformed at plan time | `exit 3` |
| Two recipes of one instance map to the same `user.lxm.recipe.<id>.hash` key | `exit 3` |
| `rerun:` value other than `always`/`on_change` | `exit 3` |
| Two loaded manifests disagree on `target:`/`remote:`/`provider:`/`project:` | `exit 3` |
| `image: local:` with an empty or malformed provider-local reference | `exit 3` |
| `image_remotes` declares the reserved name `local` | `exit 3` |
| Unbound `{{ .Vars.* }}` / `{{ .Env.* }}` | `exit 3` |
| Circular `include` chain | `exit 3` |

## Related

* [CLI Reference](cli.md) — how manifests are targeted (`plan`, `apply`, `diff`).
* [Results & Exit Codes](results-and-exit-codes.md) — what `exit 3` looks like in JSON.
* [Authoring Manifests](../howto/author-manifests.md) — the task-focused guide for writing fleets.
