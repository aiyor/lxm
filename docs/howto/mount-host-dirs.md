# Mounting Host Directories

This guide shows you how to share host directories with instances using the four mount authoring styles, and what lxm validates before it lets a mount through.

## Prerequisites

* lxm installed ([Installation](../getting-started/installation.md))
* A working LXD host
* [Authoring Manifests](author-manifests.md) and the [Manifest Reference](../reference/manifest.md) mounts section

## 1. Choose an authoring style

All four styles are equivalent and normalize to the same object form at load time. Pick whichever reads best.

**Style 1 — string shorthand** (`host:container[:ro|:rw|:recursive]`):

```yaml
mounts:
  - "/tmp/projects:/var/www/html:rw"
  - "/tmp/config:/etc/app:ro"
```

**Style 2 — map form** (`container: host`):

```yaml
mounts:
  /var/www/html: /tmp/projects
```

A map value may also be an object (with `source` and `path`); an explicit `path` inside the object overrides the map key. Complete example: [`mounts-map.yaml`](../examples/mounts-map.yaml).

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
  - "/tmp/projects:/var/www/html"
  - source: /tmp/readonly
    path: /var/readonly
    readonly: true
```

A complete example using styles 1, 3, and 4 is [`mounts-demo.yaml`](../examples/mounts-demo.yaml):

```yaml
schema: lxm/config/v2
name: mounts-demo
status: present
image: ubuntu:24.04
user: dev
mounts:
  - "/tmp/data:/var/data:rw"
  - source: /tmp/readonly
    path: /var/readonly
    readonly: true
  - source: /tmp/recursive
    path: /var/recursive
    recursive: true
  - "/tmp/mixed:/var/mixed"
```

## 2. Understand how a mount becomes an LXD device

When lxm plans a container, each mount becomes an LXD `disk` device. You can see exactly what would be created with `plan --format json`:

```text
$ lxm plan docs/examples/mounts-demo.yaml --format json
...
    "instances_post": {
      ...
      "devices": {
        "mount0": { "path": "/var/data", "shift": "true", "source": "/tmp/data", "type": "disk" },
        "mount1": { "path": "/var/readonly", "readonly": "true", "shift": "true", "source": "/tmp/readonly", "type": "disk" },
        "mount2": { "path": "/var/recursive", "recursive": "true", "shift": "true", "source": "/tmp/recursive", "type": "disk" },
        "mount3": { "path": "/var/mixed", "shift": "true", "source": "/tmp/mixed", "type": "disk" }
      }
    }
```

`readonly`, `recursive`, and `shift` from the manifest map straight onto the device. This is the file that `apply` sends to LXD, so what you plan is what you get.

!!! note

    lxm creates every host mount with LXD's `shift: true` device option, so host UIDs are idmapped into the container and container root does not see host file ownership directly. If you need to disable idmapping for a mount, set the device option after apply (for example `lxc config device set <container> <device> shift false`).

## 3. Add the mount to a container manifest

Add a `mounts` list to your manifest. Host paths must be **absolute**; `~` and `{{ .Vars.* }}` templates are expanded during authoring:

```yaml
schema: lxm/config/v2
include:
  - _base.yaml
name: web-01
status: present
image: ubuntu:22.04
groups: [web]
mounts:
  - source: /home/me/projects
    path: /workspace
```

## 4. Validate and apply

The mount source is a path on the **member that runs the instance**. When that member is the
machine running lxm (a local, untargeted daemon), lxm checks it before planning and refuses with
`exit 3`:

```text
$ lxm plan config/dev.yaml
Error: config validation "config/dev.yaml": mount 0: source path "/tmp/opencode/mntdemo/nonexistent" does not exist on the placement host: stat /tmp/opencode/mntdemo/nonexistent: no such file or directory
$ echo $?
3
```

When lxm drives a remote daemon or a cluster member (`target:`, `--target`, or a scheduler-placed
instance), the controller's filesystem says nothing about the source. In that case `plan`/`apply`
continue and print an **unverified mount** warning such as:

```text
Warning: mount source "/srv/lab-harness/workspace" of instance "agent-a" was not validated: lxm is connected to a remote provider endpoint, so the placement host is not this machine; ensure the path exists on the host that runs the instance
```

A targeted invocation is validated when the target is this machine (lxm asks the local daemon for
its own member identity through an untargeted probe); a target on another member is treated as
remote and warns. Create the directory **on the member** (or fix the path), then plan and apply.
`status: absent` instances are skipped, and only the instance-lifecycle commands (`plan`, `apply`,
`diff`) validate placement — `lxm compile`, `verify`, `ovs` and `script` never stat host paths.
Tilde sources are expanded against the lxm machine's home; use absolute member paths for remote
placements.

```text
$ lxm plan config/dev.yaml
Plan: 1 to create, 0 to update, 0 to recreate, 0 to delete, 0 noop across 1 manifest(s)
$ lxm apply config/dev.yaml
Applied 1 change(s) across 1 instance(s); 0 unchanged
```

Confirm the device landed on the container:

```text
$ lxc config show mount-demo
...
  mount0:
    path: /workspace
    source: /tmp/opencode/mntdemo/projects
    type: disk
```

## Avoiding container-managed tmpfs paths (issue #63)

A mount destination under `/run`, `/var/run`, `/run/lock`, `/var/lock`, `/dev`, `/dev/shm`,
`/dev/pts`, `/proc`, `/sys`, or `/tmp` may be shadowed when a container init mounts a fresh tmpfs
over the parent directory: the device is valid, the container runs, but the path (and anything mounted there, such as
a credential file) is unreachable. lxm warns for containers at `plan`/`apply`/`diff` time; it does
not fail the apply because those prefixes can be legitimate (especially `/tmp`). VM shares are
mounted by the guest agent after boot and are not subject to this warning.

Prefer paths the init does not own, for example `/opt/<service>/secrets`,
`/etc/lxm/secrets`, or `/secrets`. If you intentionally need one of the warned prefixes, verify the
path inside the running container and remember the warning is advisory
(`--quiet-warnings` hides it in text mode).

## Tenant-scoped volumes (issue #60)

For multi-client fleets, declare host directories once in a fleet-scoped `volumes:` registry and
reference them by name. A scoped volume may only be referenced by instances whose `groups:`
contains its `scope`, and a literal mount under another tenant's registered scoped root is rejected
at `plan`/`apply` time (exit 3):

```yaml
# _base.yaml
volumes:
  acme-secrets:
    source: /srv/clients/acme/secrets
    readonly: true
    scope: acme

# acme-mobile.yaml
groups: [acme]
mounts:
  - {volume: acme-secrets, path: /etc/lxm/secrets}
```

Two selected instances mounting the same source read-write produce an advisory plan/apply warning
(shared writes are valid but uncoordinated). The registry is the enforcement mechanism: a fleet that
declares no scoped volumes has no tenant-root information, so declare one scoped volume per tenant
root. See [Manifest reference — Volumes](../reference/manifest.md#volumes-tenant-scoped-mount-sources)
and the [volumes example](../examples/volumes-demo.yaml).

## When things go wrong

| Error | Cause | Fix |
|---|---|---|
| `mount N: source and path are required` | A mount object missing `source` or `path` | Fill in both fields. |
| `invalid container destination path "/proc"` | A mount destination in `/`, `/proc`, `/sys`, or `/dev` | Use a different container path. |
| `mount N: source path "..." does not exist on the placement host` | Local placement: the directory is missing on this machine | Create the directory or fix the path. |
| Warning: `mount source "..." ... was not validated` | Remote/cluster placement: lxm cannot stat the member's filesystem | Create the path on the member; the provider rejects a missing source at create. |
| `mount N: source path "..." must be absolute` | Relative host path in resolved form | Use an absolute path or a `~`/`{{ .Vars }}` template. |
| `duplicate mount path "/x"` | Two mounts with the same container path after merge | Deduplicate in the base or the leaf. |
| `cannot unmarshal !!map into []config.Mount` | Should not happen on current builds; the map form is supported | Upgrade the binary. |

!!! warning

    Mounting a sensitive host directory (e.g. `/etc`, `/proc`, `/sys`, `/dev`, or `~/.ssh`) gives the container's root access to that data. Only mount directories you intend the container to modify.

## Next steps

* [Provisioning with Recipes](provision-with-recipes.md) — run setup scripts inside the mounted container.
* [Configuring Networking](configure-networking.md) — give the container a static IP alongside the mounts.
* [Manifest Reference](../reference/manifest.md#mounts) — the full mounts field reference.
