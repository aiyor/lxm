# Attaching storage volumes

This guide shows you how to give containers and virtual machines extra storage-pool volumes with the
`disks:` block: lxm-managed filesystem volumes for containers, pre-existing (external) volumes, and
block devices for VMs. It also covers the lifecycle rules that keep your data safe across reconciles.

## Prerequisites

* lxm installed ([Installation](../getting-started/installation.md))
* A reachable LXD/Incus provider with a storage pool (the default pool is `default`)
* The [`disks`](../reference/manifest.md#data-disks-disks) reference section in mind

## Steps

### 1. Declare a managed filesystem volume on a container

A container can attach a **filesystem** custom volume at a `path`. With `source` omitted, lxm
provisions and owns the volume (`<instance>-<name>`):

```yaml
schema: lxm/config/v2
name: storage-demo
status: present
image: ubuntu:24.04
disks:
  - name: data
    size: 20GiB
    path: /var/lib/app
  - name: cache
    size: 5GiB
    path: /opt/app/cache

sudo: false
inject_ssh_keys: false
```

The complete manifest is [`storage-volumes-demo.yaml`](../examples/storage-volumes-demo.yaml).
Preview it without a daemon (the volume operations are in the plan; `--offline` is needed on a
runner with no provider socket):

```console
$ lxm plan --offline docs/examples/storage-volumes-demo.yaml
Offline plan: live provider state was not read; existing instances are treated as absent
Plan: 1 to create, 0 to update, 0 to recreate, 0 to delete, 0 noop across 1 manifest(s)
Transitions: 1 step(s)
  start storage-demo
Plan SHA-256: b3c04d7b85b939cd1f418fd38d83463beb40118c6a8b6fc17cf310b17c06fd5e
```

In JSON, the two managed volumes appear as idempotent `create` ops with `content_type=filesystem`
and the declared size:

```console
$ lxm plan --offline docs/examples/storage-volumes-demo.yaml --format json | jq -c '.plan.steps[0].volume_ops'
[{"op":"create","pool":"default","name":"storage-demo-data","content_type":"filesystem","size":"20GiB"},{"op":"create","pool":"default","name":"storage-demo-cache","content_type":"filesystem","size":"5GiB"}]
```

`lxm apply` creates both volumes in the storage pool (Phase 0) and then attaches them as
`disk-<name>` devices. `size` never appears on the device map — it is managed through the
storage-volume API — and growing a volume is an online update.

### 2. Choose managed or external ownership

| | Managed (`source` omitted) | External (`source` set) |
|---|---|---|
| Who creates the volume | lxm (`<instance>-<name>`, `user.lxm.managed=true`) | You, before apply |
| `size` | **Required**; grown online, shrinking rejected (exit `3`) | **Forbidden** (the volume's size is managed outside lxm) |
| Probed at plan time | No (created if missing) | Yes — a missing external volume is exit `4` |
| Deleted by `lxm apply` | Never (reconcile detaches only) | Never |

Attach an existing filesystem volume read-only:

```yaml
disks:
  - name: web-root
    source: web-root-vol        # pre-existing custom volume in the pool
    pool: fast-pool
    path: /srv/www
    readonly: true
```

### 3. Use block devices on virtual machines

Block mode is selected by **omitting `path`**, and it is **VM-only** (a container can only attach a
filesystem volume at a path). `bus` picks the device bus; the default `virtio-scsi` is LXD's own
default and is omitted from the device map:

```yaml
type: virtual-machine
disks:
  - name: wal
    size: 20GiB
    bus: nvme                    # virtio-scsi (default) | virtio-blk | nvme
```

### 4. Manage the lifecycle

* **Removing a disk (or `status: absent`) detaches it — lxm never deletes storage volumes in a
  reconcile path**, because they hold the data you attached them for. A `status: absent` managed
  volume is reported as `… is detached but not deleted (lxm never deletes storage volumes); run
  'lxm disk gc' to reclaim it`. Reclaim explicitly with [`lxm disk gc`](../reference/cli.md#lxm-disk).
* **Recreating an instance keeps its volumes.** An `image` change rebuilds the guest but plan/apply
  only issue idempotent create/grow operations, so the data survives.
* **`attach: false`** keeps a managed volume provisioned without attaching it (useful while
  detaching for maintenance).
* **Filesystem ⇄ block mode switches cannot be reconciled in place** (exit `3`): remove the disk,
  re-provision the volume manually, and re-add it with the new mode.

!!! warning

    A container volume mounted at or under a directory the container init replaces with tmpfs
    (`/run`, `/var/run`, `/run/lock`, `/var/lock`, `/dev`, `/dev/shm`, `/dev/pts`, `/proc`, `/sys`,
    `/tmp`) can be **shadowed and unreachable** even though the device exists. `plan`/`apply`/`diff`
    warn for container disks; prefer `/opt/...`, `/var/lib/...`, or `/etc/lxm/...`. See
    [Troubleshooting](../troubleshooting.md#mount-is-configured-but-the-path-is-missing-inside-the-container-issue-63).

## Verify

Apply, then re-plan: a converged fleet plans no volume or device changes and reports
`0 to create, 0 to update, … <n> noop`. Inside the guest the volume is a normal mount
(`df -h /var/lib/app` reports the volume size). In JSON, the applied result is an ordinary instance
step; the volumes themselves are visible to `lxm disk gc` and the provider's storage-volume API.

## When things go wrong

| Symptom | Cause | Fix |
|---|---|---|
| `disk "data" of instance "x": block-mode disks require type: virtual-machine (a container can only attach a filesystem custom volume at a path)` (exit `3`) | A container disk without `path` | Add `path:`, or use `type: virtual-machine` for block mode. |
| `schema validation … explicit error (_\|_ literal)` for a disk with `bus` and `path` | `bus` is block-mode only | Remove `bus` from a filesystem disk, or remove `path` (VM only). |
| `schema validation … explicit error (_\|_ literal)` for a disk with `source` and `size` | External volumes own their size | Drop `size`; resize the volume outside lxm. |
| `disk "data" of instance "x": size is required when source is unset (managed disk)` (exit `3`) | Managed disk without `size` | Declare `size:`, or set `source:` for an external volume. |
| `disk "data" of instance "x" cannot be shrunk (… → …)` (exit `3`) | Storage volumes cannot shrink in place | Delete and recreate the volume to provision a smaller one. |
| `disk "data" … mode switch (filesystem ⇄ block) cannot be reconciled automatically` (exit `3`) | `path` added/removed on an existing disk | Remove the disk, re-provision the volume manually, re-add it. |
| Missing external volume (exit `4`) | `source:` names a volume that does not exist in `pool` | Create the custom volume first, or let lxm manage it (drop `source`, add `size`). |
| Plan warns the disk may be shadowed | Container `path` under a tmpfs prefix | Move the path outside `/run`, `/tmp`, … (see the warning above). |

## Next steps

* [Manifest reference — Data disks](../reference/manifest.md#data-disks-disks) — every field and rule.
* [Mounting Host Directories](mount-host-dirs.md) — bind-mount host paths instead of pool volumes.
* [`lxm disk`](../reference/cli.md#lxm-disk) — garbage-collect unreferenced managed volumes.
