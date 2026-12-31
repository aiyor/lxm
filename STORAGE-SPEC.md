# STORAGE-SPEC — Additional Data Disks (`disks:`)

**Feature**: `disks:` — declarative management of additional storage volumes attached to
**containers** (filesystem volumes only) and **virtual machines** (filesystem or block devices),
each either **lxm-managed** (lxm provisions the volume) or **external** (a pre-existing custom
volume referenced by name).

**Status**: IMPLEMENTED. The LXD constraints below were pinned against a live LXD 6.9 daemon (ZFS
driver) during the design review. Container filesystem volumes (issue #72) are additionally
live-verified on LXD 5.21.11 — create/attach, idempotent re-plan, online grow, detach-only removal,
readonly attach, and data preserved across an instance recreate (§12).

**Schema**: `lxm/config/v2`. The canonical manifest-schema reference (the field tables) lives in
[`SPEC_MANIFEST.md`](SPEC_MANIFEST.md); keep the two in sync when either changes.

---

## 1. Overview & Goals

`lxm` manages exactly one disk per instance — the root volume (`limits.disk` →
`devices.root.size`). Historically every non-root `type: disk` device was conflated with a host-path
mount. This feature adds a top-level `disks:` section that provisions **additional storage-pool
volumes**, without touching the existing `mounts:` semantics.

1. Attach one or more additional disks declaratively and idempotently.
2. Two attachment modes, orthogonal to volume ownership (§3):
   * **Filesystem mode** — a custom `filesystem` volume mounted at a guest path (same mechanism as
     the root disk). This is the **only mode available to containers** (a container can attach a
     filesystem custom volume at a path; LXD/Incus reject block volumes on containers, C4).
   * **Block mode** — a raw block device (e.g. `/dev/sdb`) exposed to the guest for custom
     partitioning (databases, Ceph OSDs, …). **VM-only.**
3. Attach **pre-existing external custom volumes** by name, in either mode (containers: filesystem
   only).
4. Preserve the plan-first contract: all disk mutations appear in `lxm plan` diffs with
   deterministic, non-destructive update semantics.

### Non-Goals (v1)

* Block-mode `disks:` on containers (compile-time rejection, §8).
* Shared filesystem volumes between instances via LXD `sharing` (future work).
* Volume snapshots / per-disk IOPS-throughput `limits` (future work).
* **Deleting** detached volumes from a reconcile path (§7.5) — reclamation is the explicit
  `lxm disk gc` command.

---

## 2. Verified LXD constraints (these drive the design)

All constraints below were verified empirically against a live LXD 6.9 daemon (ZFS pool) during the
design review; C4/C11/C13 are additionally verified on LXD 5.21.11 for the container cases (issue
#72), and C12 is source-verified against the LXD device code.

| # | Constraint (LXD behavior) | Consequence for this feature |
| :- | :-- | :-- |
| C1 | Non-root disk devices **require** a `source` — `Non root disk devices require the "source" property`. | Every emitted disk device carries `source`. No anonymous inline volumes; managed volumes are pre-created via the storage API. |
| C2 | `size` is forbidden on non-root device maps — `Only the root disk may have a size quota`. | `size` lives exclusively on `StorageVolume.Config["size"]`, never on the device map. Live size is read from storage-volume metadata. |
| C3 | Custom **filesystem** volumes require a `path` when attached to an instance — `Custom filesystem volumes require a path to be defined`. | Filesystem mode must declare `path`. On a container that makes `path` mandatory (C11). |
| C4 | Custom **block** volumes cannot be attached to containers — `Custom block volumes cannot be used on containers`. | Block mode is **VM-only** (§8). |
| C5 | Block volumes cannot be shrunk — `Block volumes cannot be shrunk: Cannot be shrunk`. | Managed-disk shrink is rejected at plan time (§7.4). |
| C6 | Filesystem volumes **can** be shrunk at the LXD layer (ZFS), but shrinking a live guest filesystem is destructive. | v1 rejects all managed-disk shrink (§7.4). |
| C7 | **No "in use" resize lock.** Growing (and filesystem-shrinking) volumes while attached to a *running* VM succeeds on ZFS/6.9. LXD's "still in use" guard applies to *delete/rename*, not resize. | Online grow is the primary grow path — no hot-unplug sequencing (§7.4, §10). Verified live for container filesystem volumes too (LXD 5.21.11). |
| C8 | `custom_block_volumes` API extension gates block-volume support. | Block-mode disks require the extension; missing ⇒ exit 4 (§9). |
| C9 | A container **can** attach a custom `filesystem` volume at a path. Verified live on LXD 5.21.11 (ZFS): create + attach, write/read through the guest path, online grow, readonly attach, detach, reattach, and data preserved across recreate. | Container `disks:` are filesystem custom volumes; device payload is `{type: disk, pool, source, path, readonly?}` with **no** `io.bus`. |
| C10 | The **tmpfs shadowing** behavior of issue #63 applies to any container device mounted at a path: the container init may mount a fresh tmpfs over a parent directory, hiding the volume even though plan/apply succeeded. | `disks[].path` participates in the container tmpfs-shadow advisory with the same prefix table as mounts (§7.7). |
| C11 | A container filesystem volume needs both `source` and `path`; a block-mode device (`path` absent) on a container is invalid. | Container disks require `path`; `bus` is forbidden (exit 3, exact messages in §8). |
| C12 | The mount-style `shift` device property is **not supported for custom volumes** — LXD rejects it with `The "shift" property cannot be used with custom storage volumes (set "security.shifted=true" on the volume instead)`; the provider idmaps a custom volume automatically for exclusive unprivileged attachment. | `disks:` has **no** `shift:` authoring field (the CUE disk object is closed); lxm does not manage volume idmapping. A shared volume needs the external pre-step `security.shifted=true` on the volume. |
| C13 | `status: absent` / device detach removes only the device; the custom volume (and its data) remains. Deleting a volume is an explicit storage-API operation. | Removal and `status: absent` **detach only**; lxm never deletes volumes in a reconcile path (§7.5). |

---

## 3. Manifest Schema & Mode × Ownership Matrix

> **Schema authority.** The canonical field tables live in [`SPEC_MANIFEST.md`](SPEC_MANIFEST.md)
> (§3.9), mirroring the CUE schemas in `internal/config/schemas/v2.cue`. The table below is a
> self-contained summary for this feature spec.

The two axes are **orthogonal**:

* **Mode** = filesystem vs block — selected by `path` presence/absence.
* **Ownership** = managed (lxm-created) vs external (pre-existing) — selected by `source`
  absence/presence.

Containers support the **filesystem** rows only; the block rows are VM-only.

```yaml
schema: lxm/config/v2
name: db-vm
type: vm
image: ubuntu:24.04

limits:
  disk: 30GiB          # root disk — unchanged

disks:
  - name: data                    # filesystem (managed): path present, source derived
    size: 100GiB
    path: /var/lib/postgresql

  - name: wal                     # block (managed): no path
    size: 20GiB
    bus: nvme

  - name: shared-fs               # filesystem (external): source + path
    source: web-root-vol
    pool: fast-pool
    path: /srv/www
    readonly: true

  - name: shared-block            # block (external): source, no path
    source: ceph-osd-vol
    pool: fast-pool
```

```yaml
schema: lxm/config/v2
name: archive-01
type: container
image: ubuntu:24.04

disks:
  - name: data                    # filesystem (managed) — the only container mode
    size: 50GiB
    path: /var/lib/archive        # required on a container

  - name: assets                  # filesystem (external, readonly)
    source: shared-assets
    path: /srv/assets
    readonly: true
```

| Mode | `source` | `path` | `size` | Volume content type | LXD device (key `disk-<name>`) | Container? |
| :-- | :-- | :-- | :-- | :-- | :-- | :-- |
| **FS (managed)** | derived `<inst>-<name>` | set | required | `filesystem` | `{type: disk, pool, source, path, readonly?}` | **yes** (path required) |
| **FS (external)** | set | set | forbidden | `filesystem` | `{type: disk, pool, source, path, readonly?}` | **yes** (path required) |
| **Block (managed)** | derived `<inst>-<name>` | — | required | `block` | `{type: disk, pool, source, io.bus?, readonly?}` | no (exit 3) |
| **Block (external)** | set | — | forbidden | `block` | `{type: disk, pool, source, io.bus?, readonly?}` | no (exit 3) |

Three hard invariants:

1. **Every emitted disk device has `source`** (C1) — derived `<instance>-<name>` for managed, the
   declared name for external.
2. **`size` never appears on a device map** (C2) — it is read/written via the storage-volume API
   only.
3. **`io.bus` is emitted only for non-default, block-mode VM buses.** `virtio-scsi` is LXD's own
   block-disk default, so it is omitted from the device map — keeping the device valid on servers
   without the `disk_io_bus` extension. Live reconstruction defaults a missing `io.bus` back to
   `virtio-scsi` for block disks (§5.1). Container filesystem devices carry no `io.bus` at all.

### 3.1 Field reference (summary)

| Field | Type | Default | Rules |
| :-- | :-- | :-- | :-- |
| `name` | string | — (required) | `=~"^[a-z][a-z0-9-]{0,30}$"`, not `root`. Device key `disk-<name>`. |
| `status` | string | `"present"` | `"present"` \| `"absent"`. `absent` declares removal of the device; on a container it also makes the disk a detach entry (the block-mode/`bus` guards are skipped for `absent`) — lxm never deletes the volume (§7.5). |
| `attach` | bool | `true` | `false` keeps the disk declared (and a managed volume provisioned) but does not attach the device. Forbidden when `status: absent`. |
| `size` | string | — | `#ByteSize`. **Required** when `source` unset (managed). **Forbidden** when `source` set (external — enforced by the CUE schema for manifests; a directly constructed `Config` is normalized by clearing it, matching the VM rule). Never written to the device map. |
| `pool` | string | `"default"` | Storage pool name. |
| `path` | string | — | Guest mount path (`#CleanMountPath`). Presence ⇒ filesystem mode; absence ⇒ block mode. **Required on a container** (exit 3 otherwise). |
| `source` | string | — | Pre-existing custom volume name in `pool`. Presence ⇒ external ownership. On a container the volume must be a filesystem custom volume (block is rejected by the provider, C4). |
| `readonly` | bool | `false` | → device `readonly: "true"`. Works for container filesystem volumes too. |
| `bus` | string | `"virtio-scsi"` | `"virtio-scsi" \| "virtio-blk" \| "nvme"` → `io.bus`. **Block mode only**; rejected with `path`, and rejected on containers. The default `virtio-scsi` is LXD's own bus default and is omitted from the device map. |

There is no `shift:` field. The CUE disk objects are closed, so `shift:` fails authoring; custom
volumes are idmapped by the provider automatically for exclusive unprivileged attachment (C12).

---

## 4. Go Config Model (`internal/config`)

```go
type DiskConfig struct {
    Name     string `yaml:"name"`
    Status   string `yaml:"status,omitempty"` // "present" | "absent"
    Attach   *bool  `yaml:"attach,omitempty"`
    Size     string `yaml:"size,omitempty"`
    Pool     string `yaml:"pool,omitempty"`
    Path     string `yaml:"path,omitempty"`
    Source   string `yaml:"source,omitempty"`
    Readonly bool   `yaml:"readonly,omitempty"`
    Bus      string `yaml:"bus,omitempty"`
    Managed  bool   `yaml:"-"`
}
```

* `Config.Disks []DiskConfig`; no custom `UnmarshalYAML` (plain closed-object list).
* `RemoveDirective.Disks []string` / `ReplaceDirective.Disks []DiskConfig` — `remove.disks` matches
  by `name`; non-matching ⇒ exit 3.
* **Normalization** (post-merge, in `LoadConfig`): materialize `status` → `"present"`, `pool` →
  `"default"`, `attach` → `true`, `bus` → `"virtio-scsi"` (block mode only), and derived `source` →
  `<instance>-<name>` for managed disks. `status: absent` clears `size`/`path`/`bus`, keeps the
  derived source (so the §7.5 orphan advisory can name the volume), and forbids `attach`. Managed
  disks keep their declared `size`; external disks clear `size` (which, together with the CUE rule,
  makes `size` + `source` a config error).
* **Container mode guard** (`status: present` entries only, exit 3):
  * `path` absent ⇒
    `disk "<name>" of instance "<inst>": block-mode disks require type: virtual-machine (a container can only attach a filesystem custom volume at a path)`.
  * `bus` set ⇒
    `disk "<name>" of instance "<inst>": bus is only supported for block-mode VM disks (containers attach filesystem volumes at a path)`.
  * `status: absent` entries skip both guards (they are a declaration to detach, not to attach a
    device).
* **`ValidatePostMerge`**: `name` required, `!= "root"`, unique; the union of `mounts[].path` and
  filesystem `disks[].path` (cleaned) contains no duplicates.

---

## 5. Reconciliation (`internal/plan`)

### 5.1 Live-state reconstruction

* `getLiveMounts` re-scoped by **key prefix**: only devices whose key starts with `mount`
  (`mount%d` and legacy `mount-<path>`) and `type == "disk"` are read as mounts. This stops foreign
  (operator hand-added) disk devices and `disk-*` data disks from being misread as mounts.
* New `getLiveDisks`: devices with key prefix `disk-` and `type == "disk"` reconstruct `DiskConfig`
  from the device map (`pool`, `path`, `source`, `readonly`, `io.bus`) — identically for containers
  and VMs; **`size` is read from storage-volume metadata**, never the device map (C2).
* `fetchLiveSnapshots` (`cmd/lxm/commands.go`) additionally queries custom volumes (via the
  `StorageService`) for every pool referenced by a loaded manifest and returns them **as a dedicated
  parameter** to `Reconciler.Compute` (pool → volume-name → `StorageVolume`). Volumes are not
  carried on `InstanceSnapshot`, so they survive an **empty instance list** — the create path probes
  external volumes on a fresh LXD with zero live instances — while keeping `Compute` a pure offline
  function.
* **Foreign devices**: non-root `type: disk` devices with no `mount*` / no `disk-*` prefix are
  ignored by both live readers and preserved verbatim by `buildInstancePut`.

### 5.2 Diff rules

Identity = `name`. Order-insensitive comparison (mirrors `areMountsEqual`).

| Change | FieldDiff | Action |
| :-- | :-- | :-- |
| disk added | `disks[<name>]` (old `∅`) | `update` (or `create`) + `VolumeOps{create}` for managed |
| disk removed from manifest | `disks[<name>]` (new `∅`) | `update` (detach only; volume NOT deleted, §7.5) |
| `status: absent` | `disks[<name>]` (new `∅`) | `update` (detach only; managed volume kept + orphan warning, §7.5) |
| `attach: false` (from `true`) | `disks[<name>].attach` | `update`; a managed volume is still provisioned if absent |
| `size` grow (managed) | `disks[<name>].size` | `update` + `VolumeOps{grow}` — online, no restart (C7). Compared by parsed bytes, so reworded-equal sizes (`10GiB` vs `10737418240`) never produce a perpetual diff. |
| `size` shrink (managed) | `disks[<name>].size` | **plan-time config error, exit 3** (§7.4) |
| `pool` change (external) | `disks[<name>].pool` | `update` + restart if running (device re-points to another pool; existence probed at plan time) |
| `pool` change (managed) | `disks[<name>].pool` | `VolumeOps{create}` in new pool + detach/attach (old volume orphaned) + restart if running |
| `path` change (fs→fs) | `disks[<name>].path` | `update` + restart if running (guest remount / device re-plug), containers included |
| `readonly` change | `disks[<name>].readonly` | `update` (device property) |
| `bus` change (block) | `disks[<name>].bus` | `update` + restart if running (QEMU re-plug) |
| `source` change (external) | `disks[<name>].source` | `update` + restart if running |
| filesystem ⇄ block switch | `disks[<name>].path` | **plan-time config error, exit 3** — volume name+content type are fixed per pool; re-provision manually |
| external `size` omitted | — | never diffed (unmanaged) |

Note: **instance `recreate` does not resize custom volumes** (they persist across rebuild), so
disk-level changes are never satisfied by an instance rebuild.

### 5.3 Payload construction

* `buildInstancesPost` / `buildInstancePut` emit `devices["disk-<name>"]` per §3, always carrying
  `source` and never `size`; after mounts and networks. Container devices carry `path` and no
  `io.bus`.
* Managed volumes are provisioned by `Step.VolumeOps` (§10) *before* instance create / device
  attach; `ContentType` is `filesystem` for container disks (and VM filesystem disks), `block` for
  VM block disks.

---

## 6. CUE Schema (`internal/config/schemas/v2.cue`)

```cue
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
	if S1 != _|_ && size != _|_ { _|_ }
	// bus is FORBIDDEN in filesystem mode (path set)
	if P1 != _|_ && B1 != _|_ { _|_ }
})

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
```

Notes:

* `bus` has **no default** in CUE; the Go normalizer materializes `"virtio-scsi"` for block-mode
  disks only. `path` and `source` are **not** mutually exclusive (external filesystem volumes carry
  both) — the draft's `path XOR source` rule is gone.
* There is **no `shift:` key**: the object is closed, so unknown keys fail authoring (C12).
* The container guards (`path` required, `bus` forbidden) are **Go-side** in `LoadConfig`: type
  normalization (`vm` → `virtual-machine`) happens before resolved validation, and a CUE cross-field
  guard on sibling top-level keys with defaults is brittle here.
* The "size required when managed" rule is also enforced **Go-side** in `LoadConfig` normalization
  (CUE cannot express `== _|_` in this schema; the codebase's CUE guards use the `!= _|_` pattern
  only).
* `#LXM_AUTHORING` gains `disks?: [...#DiskObjAuthoring]` and `remove.disks` / `replace.disks`;
  `#LXM_RESOLVED` gains `disks?: [...#DiskObjResolved]`.

---

## 7. Locked Behavioral Rules

### 7.1 Unmanaged root disk is unchanged
`limits.disk` keeps owning `devices.root`. `disks[].name` may not be `root`.

### 7.2 No interference with `mounts`
Mount keys stay `mount%d`; disk keys are `disk-<name>`; live reconstruction is prefix-partitioned
(§5.1). Duplicate cleaned paths across `mounts` + filesystem `disks` ⇒ exit 3.

### 7.3 Pool change & mode switch
External pool change re-points the device. Managed pool change provisions a new volume in the new
pool (old volume orphaned, never deleted). Filesystem ⇄ block switch is a config error (exit 3): the
volume name is fixed per pool, so re-provisioning with a different content type requires manual
volume disposal.

### 7.4 Grow online; shrink rejected
* **Grow** (managed): `VolumeOps{grow}` online, no restart (C7). Verified live for container
  filesystem volumes on LXD 5.21.11: the new size is visible inside the container immediately.
  Driver-specific resize rejection surfaces as a retryable LXD error (exit 4).
* **Shrink** (managed): plan-time config error (exit 3). Block volumes hard-reject shrink (C5);
  filesystem shrink is destructive (C6); and instance recreate does not resize custom volumes.

### 7.5 Removal semantics (locked)
Removing a disk from the manifest, or declaring `status: absent`, **detaches the device only**.
`lxm` never deletes storage volumes in a reconcile path, in any code path — the volume may hold
persistent data, which is the point of a container filesystem volume. The plan warns about the
orphan and points at the explicit reclamation command:

```
disk "<name>" of instance "<inst>": managed storage volume <pool>/<volume> is detached but not
deleted (lxm never deletes storage volumes); run 'lxm disk gc' to reclaim it
```

If a manifest-declared managed disk's live volume lacks the `user.lxm.managed` marker, the warning
instead says the volume lacks the marker and is detached without deleting. `lxm disk gc` is the
only deletion path: it scans custom volumes carrying `user.lxm.managed=true` that are not
referenced by any loaded manifest's disks (foreign volumes without the marker are never touched);
text mode asks for confirmation and `--force` (or `--dry-run`) is required for the
non-interactive/JSON path.

### 7.6 External volume existence check
`lxm plan` probes external volumes via the storage API; a missing volume is a plan-time error,
exit 4 (`PROVIDER_ERROR`):
`external volume "<pool>/<source>" referenced by disk "<name>" of instance "<name>" does not exist`.
A same-name volume with the **wrong content type** (e.g. a block volume adopted as filesystem, or a
block volume attached to a container) is not probed at plan time in v1: it is detected at apply time
by the provider's device validation (exit 4); managed volumes are additionally protected by the
`VolumeOps` create-or-adopt content-type check.

### 7.7 Container filesystem volumes (issue #72)
A container disk is a **filesystem custom volume attached at a path**:

* `path` is required (C3/C11) and `bus` is forbidden; both are Go-side config errors (§8).
* Managed volumes are named `<instance>-<name>`, created with `content_type=filesystem`, and carry
  `user.lxm.managed=true` (plus `user.lxm.instance` / `user.lxm.disk` tracking keys backfilled by
  apply). External volumes are referenced by name and must already be filesystem custom volumes.
* `readonly: true` maps to the device's `readonly` property.
* Growing a managed volume is online (C7); shrink and filesystem ⇄ block switches are rejected.
* Recreating the instance (e.g. an `image` change / in-place rebuild) keeps managed volumes: plan
  emits idempotent create/grow ops only, never a delete, so the data survives (§10).
* There is no `shift:` knob; the provider idmaps custom volumes automatically for exclusive
  unprivileged attachment (C12). A volume shared between instances needs
  `security.shifted=true` set out of band.
* **Tmpfs shadow advisory.** `disks[].path` is included in the issue-#63 container warning: when a
  container disk path is at or under a directory the container init may replace with tmpfs
  (notably `/run`, `/run/lock`, `/var/run`, `/var/lock` and `/tmp`; the advisory's full prefix table
  also carries `/dev`, `/dev/shm`, `/dev/pts`, `/proc` and `/sys`, which `#CleanMountPath` already
  rejects at authoring), plan/apply/diff warn that the volume may be shadowed and unreachable.
  Prefer `/opt/...`, `/var/lib/...` or `/etc/lxm/...`.

---

## 8. Mode guards (block mode is VM-only)

For a container manifest with `status: present` disks (exit 3, `CONFIG_ERROR`):

| Declaration | Error |
| :-- | :-- |
| container disk with no `path` (block mode) | `disk "<name>" of instance "<inst>": block-mode disks require type: virtual-machine (a container can only attach a filesystem custom volume at a path)` |
| container disk with `bus` | `disk "<name>" of instance "<inst>": bus is only supported for block-mode VM disks (containers attach filesystem volumes at a path)` |

Block mode additionally remains gated by LXD/Incus itself (C4). `status: absent` disks skip these
guards: a container may declare a detach entry whose live device was block-mode, and the declaration
never creates a device. VMs are unaffected.

---

## 9. Service Extensions (`internal/provider`)

The provider-agnostic `StorageService` (implemented by the LXD, Incus and fake drivers):

```go
type StorageService interface {
    GetStoragePoolNames(ctx context.Context) ([]string, error)
    GetStoragePoolVolume(ctx context.Context, pool, volType, name string) (*StorageVolume, string, error)
    GetStoragePoolVolumes(ctx context.Context, pool string) ([]StorageVolume, error)
    CreateStoragePoolVolume(ctx context.Context, pool string, vol StorageVolumeCreateRequest) error
    UpdateStoragePoolVolume(ctx context.Context, pool, volType, name string, vol StorageVolumeUpdateRequest, etag string) error
    DeleteStoragePoolVolume(ctx context.Context, pool, volType, name string) error // `lxm disk gc` only
}
```

* Volume writes are synchronous at the provider boundary: the drivers await the daemon operation
  internally (`waitOpContext`), so callers never see a raw operation handle.
* Managed volumes: `StorageVolumeCreateRequest{Name, Type: "custom", ContentType:
  "filesystem"|"block", Config: {"size": …, "user.lxm.managed": "true"}}`.
* Block mode is gated on `HasExtension("custom_block_volumes")`; a non-default `io.bus`
  (`nvme`/`virtio-blk`) additionally requires `disk_io_bus` / `disk_io_bus_virtio_blk`; missing ⇒
  exit 4.
* `internal/provider/fake` implements in-memory volume storage for tests.

---

## 10. Execution (`internal/apply`)

1. `Step.VolumeOps []VolumeOp{Op: create|grow, Pool, Name, ContentType, Size}`.
2. VolumeOps execute as **Phase 0** (before network steps, before instance steps), idempotently:
   `create` no-ops if a volume of the right content type exists (grow-if-smaller); a same-name
   volume with a *different* content type is an error. `grow` requires the volume to exist and
   grows only when desired > live. **Dry-run skips Phase 0 entirely** (no volume mutation).
3. Disk device add/remove/repoint rides `PUT /1.0/instances/{name}` with ETag re-verification —
   LXD hotplugs virtio disks on running VMs and disk devices on running containers; a change whose
   guest effect needs a remount/re-plug (`path`/`pool`/`source`/`bus`) schedules
   `PowerTransition: "restart"` on a running instance (§5.2).
4. Removal and `status: absent` never emit a delete `VolumeOp`; the device is detached in the
   instance PUT and the volume stays (with the §7.5 orphan warning). The executor's legacy Phase-3
   volume-deletion path has no producer in the disk reconciler; only `lxm disk gc` deletes managed
   volumes.
5. **Rebuild/recreate preserves data.** An in-place rebuild stops a running instance first (LXD
   requires `Instance must be stopped to be rebuilt`) and restarts it per the plan's
   `power_transition`; managed volumes are untouched (create/grow ops only), so data survives the
   rebuild. Dry-run makes no volume or instance mutation.

---

## 11. Result Envelope & Exit Codes

* Disk diffs appear as regular `FieldDiff` entries (`disks[data].size`, `disks[data].attach`, …);
  `VolumeOps` are part of the owning step (JSON `volume_ops`) — no envelope change. `VolumeOp`
  carries `content_type` (`filesystem` for container disks, `block` for VM block disks).
* Removal/`status: absent` surfaces only the detach diff plus the plan warning; there is no
  volume-deletion result.
* Exit codes: manifest/policy violations (container block mode, `bus`, missing `path`, duplicate
  path, shrink, mode switch) ⇒ 3 (`CONFIG_ERROR`); missing external volume / missing disk extensions
  (`custom_block_volumes`, `disk_io_bus`, `disk_io_bus_virtio_blk`) / API errors ⇒ 4
  (`PROVIDER_ERROR`). No new codes.

---

## 12. Test Plan

| Area | Cases |
| :-- | :-- |
| `config` | `disks` parsing; defaults materialization (`status`/`attach`/`pool`/`bus`); size guards; bus-with-path rejection; container `path`-required and `bus`-forbidden guards; `status: absent` normalization; duplicate name; mount-path collision; include/remove/replace directives; resolved round-trip. |
| `plan` | create payload device shape (4 modes × container/VM); add/remove/`status: absent`/`attach:false` diffs; grow → `VolumeOps{grow}`; shrink → exit 3; pool/mode-switch semantics; restart flags (`path`/`pool`/`source`/`bus`); reworded-equal size no-diff; external volume present on empty live map; `getLiveMounts` no longer sees `disk-*`; foreign device preserved; live size from volume metadata; container tmpfs-shadow warning for `disks[].path`; no delete volume op for removal/`status: absent`. |
| `apply` | VolumeOps Phase-0 ordering; idempotent create/grow; ETag conflict on concurrent change; dry-run no volume mutation; external volume missing ⇒ exit 4; disk extension missing ⇒ exit 4; managed-volume marker backfill; rebuild preserves volumes. |
| provider fake | volume CRUD (filesystem + block); grow no-op when live ≥ desired. |
| **Live LXD 5.21.11 (container filesystem volume, issue #72)** | **PASS** — managed filesystem volume created and attached at `path` (device has no `io.bus`); second plan is a noop; online grow visible inside the container immediately; `status: absent` detaches the device and keeps the volume (orphan warning); a further plan does not re-add it; recreate (image change) preserves the volume data; readonly external attach works. |
