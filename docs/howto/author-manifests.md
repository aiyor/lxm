# Authoring Manifests

This guide shows you how to structure a fleet of lxm manifests: what goes in a container manifest, how to share defaults with a base manifest and inheritance, and how to shape inherited lists with `remove` and `replace`. If you only write one container, start with the [Quick Start](../getting-started/quickstart.md) instead; this page is for fleets of several containers.

## Prerequisites

* lxm installed ([Installation](../getting-started/installation.md))
* A working LXD host
* Familiarity with the [manifest fields](../reference/manifest.md)

## 1. Scaffold a fleet directory

`lxm init` creates the two files that make up a minimal fleet:

```text
$ lxm init
Initialized lxm fleet in .:
  - _base.yaml
  - config/dev.yaml
```

* **`_base.yaml`** holds the shared defaults every container inherits.
* **`config/dev.yaml`** declares your first container.

```yaml
# _base.yaml
schema: lxm/config/v2
base: true
user: ubuntu
wait:
  cloud_init: 10m
  network: 60s
```

```yaml
# config/dev.yaml
schema: lxm/config/v2
include:
  - ../_base.yaml
name: dev-station
status: present
image: ubuntu:22.04
groups: [dev]
```

Add more containers by adding more files under `config/`, one manifest per container. Each file is a complete declaration of that one container's desired state.

## 2. Share defaults with a base manifest

A file marked `base: true` is never a container itself — it is a bundle of inherited defaults. A base manifest must **not** set `name` or `image` (both are per-container facts):

```yaml
# config/_base.yaml
schema: lxm/config/v2
base: true
user: dev
wait:
  cloud_init: 10m
  network: 60s
inject_ssh_keys: true
```

Files whose names start with `_` (like `_base.yaml`) are treated as base files: lxm skips them during directory discovery and refuses to load one that does not declare `base: true`.

A container manifest pulls the base in with `include` and only declares what differs:

```yaml
# config/web.yaml
schema: lxm/config/v2
include:
  - _base.yaml
name: web-01
status: present
image: ubuntu:22.04
groups: [web]
```

Because `include` paths resolve relative to the including file, `config/web.yaml` includes `config/_base.yaml` as `_base.yaml` (same directory). From `config/dev.yaml` the base at the fleet root is `../_base.yaml`.

## 3. Understand how overrides merge

When a container manifest and its base both set the same scalar field, the **leaf wins — even when it sets an empty value**. An explicitly set field always overrides, which is why an explicit empty value is different from an omitted one:

```yaml
# base sets user: dev
# leaf sets user: ""   -> leaf wins, user is cleared
```

Omitted fields inherit; explicitly set fields (including explicit zeros) override. This is the single most important rule to remember when a container is not inheriting what you expect.

Lists behave differently: `mounts`, `networks`, and `recipes` **concatenate** by default (base first, then leaf), while `disks`, `ports` and `sockets` merge by **name** (a same-named leaf entry replaces the base entry wholesale). Use `remove` or `replace` (next step) to change either behaviour.

## 4. Shape inherited lists with `remove` and `replace`

Because lists concatenate, a leaf can end up with base mounts it does not want. Use the directives:

```yaml
# config/web.yaml
schema: lxm/config/v2
include:
  - _base.yaml
name: web-01
status: present
image: ubuntu:22.04
groups: [web]
remove:
  mounts:
    - /mnt/shared          # drop the base's /mnt/shared mount
  recipes:
    - recipes/common.sh    # drop one inherited recipe script
replace:
  networks:                # discard ALL inherited networks, use only these
    - name: eth0
      ipv4: 10.10.10.11
      parent: lxdbr0
```

* `remove.mounts` matches by normalized container path.
* `remove.networks` matches by interface name.
* `remove.recipes` matches by exact script path.
* `remove.disks`, `remove.ports` and `remove.sockets` match by name.
* A `remove` entry that matches nothing fails compilation with `exit 3` — it is a signal you are pruning something that is not there.

A complete, compile-valid example of this pattern (plus a presence-wins `wait` override) is `inheritance-demo.yaml`, which inherits `_inheritance-base.yaml`:

```yaml
# _inheritance-base.yaml
schema: lxm/config/v2
base: true
user: dev
wait:
  cloud_init: 10m
  required: true
mounts:
  - source: /srv/shared
    path: /mnt/shared
networks:
  - name: eth0
    ipv4: 10.0.0.5
    parent: lxdbr0
recipes:
  - run_as: root
    scripts:
      - recipes/common.sh
```

```yaml
# inheritance-demo.yaml
schema: lxm/config/v2
include:
  - _inheritance-base.yaml
name: inheritance-demo
status: present
image: ubuntu:24.04
groups: [demo]
remove:
  mounts:
    - /mnt/shared
  recipes:
    - recipes/common.sh
replace:
  networks:
    - name: eth0
      ipv4: 10.0.0.50
      parent: lxdbr0
wait:
  cloud_init: 5m
  required: false
```

After resolution this container has: no mounts, one network at `10.0.0.50`, no recipes, and `wait: {cloud_init: 5m, required: false}` — the leaf's `wait` fields override the base's, and the base's `10m`/`required: true` are gone.

## 5. Authoring Virtual Machines (VMs)

To declare a hardware-isolated Virtual Machine instead of a container, set `type: virtual-machine` (or authoring shorthand `type: vm`):

```yaml
# config/node01.yaml
schema: lxm/config/v2
include:
  - _base_vm.yaml
name: k8s-node-01
status: present
image: ubuntu:24.04

limits:
  cpu: 8               # 8 dedicated vCPUs
  memory: 16GiB        # 16 GiB guest RAM
  disk: 100GiB         # 100 GiB root disk

vm:
  boot_mode: uefi-secureboot

wait:
  agent: 2m            # wait for guest lxd-agent handshake
```

* **Hardware Limits**: `limits.cpu`, `limits.memory`, and `limits.disk` allocate physical resources.
* **Firmware & QEMU**: The `vm:` block controls UEFI/BIOS firmware and QEMU arguments.
* **Agent Handshake**: `wait.agent` ensures `lxm` waits for the guest `lxd-agent` over virtio channel before running recipes or network gates.

## 6. Authoring Virtual Switches & Network Policy

To manage software-defined virtual switches (Linux bridges or multi-node OVN overlay switches) and traffic policies across your fleet, declare `vswitches:` and `network_policy:` (typically in `_base.yaml`):

```yaml
# _base.yaml
schema: lxm/config/v2
base: true

vswitches:
  # Linux bridge for local communication
  - name: vmbr0
    type: bridge
    ipv4: 10.30.0.1/24
    group: internal

  # Distributed OVN overlay virtual switch across cluster nodes
  - name: ovnbr0
    type: ovn
    parent: lxdbr0       # uplink parent bridge
    ipv4: 10.60.0.1/24
    group: services
    mtu: 1442

  # Default-deny lab bridge: keep host access, grant selected external clients
  - name: labbr0
    ipv4: 10.208.0.1/24
    group: lab1
    host_access: true

network_policy:
  allow:
    - from: internal
      to: services
      direction: both
  ingress_allow:
    - to: lab1
      source: 100.99.45.41/32   # tailnet client
      protocol: tcp
      ports: ["22", "3000-3999"]
```

* **`vswitches`**: Declares managed bridges or OVN overlay networks. `parent:` is required on `type: ovn` to specify the uplink network.
* **`network_policy`**: Groups communicate freely within their group; inter-group traffic is denied by default unless permitted by an `allow` rule.
* **`host_access`**: On a grouped bridge, emits an ingress allow from the bridge gateway so the LXD host can reach instances under the default-reject ACL (bridge-only).
* **`ingress_allow`**: Admits explicit external IPv4 CIDRs to a group on the selected protocol/ports; ingress-only and revocable at the next apply.
* **Fleet-scoped**: `vswitches` and `network_policy` are unioned across all manifests in your fleet.

## 7. Publish host ports

Containers and virtual machines can expose host ports with `ports:`; each entry compiles to a native LXD/Incus `proxy` device named `proxy-<name>`:

```yaml
ports:
  - name: web
    listen: 127.0.0.1:8080   # host side
    connect: 127.0.0.1:80    # instance side
  - name: dns
    listen: 127.0.0.1:5353
    connect: 127.0.0.1:53
    proto: udp
```

`listen` and `connect` must be explicit IP literals (bracket IPv6); `proto` defaults to `tcp`. A loopback `listen` is host-only; a non-loopback or wildcard listen emits an exposure warning and bypasses `network_policy`, so allow it in the host firewall deliberately. Virtual machines must use `nat: true` with the VM's static address as `connect`:

```yaml
name: web-vm
type: virtual-machine
image: ubuntu:24.04
networks:
  - {name: eth0, parent: lxdbr0, ipv4: 10.10.10.31}
ports:
  - {name: https, listen: 10.10.10.1:8443, connect: 10.10.10.31:443, nat: true}
```

Ports are reconciled like every other managed device: changing an entry updates the device in place, removing it deletes the device on the next apply, and an unmarked pre-existing `proxy-<name>` device is never adopted. Listener uniqueness is enforced fleet-wide. See [Publishing Ports](publish-ports.md) for NAT rules, conflicts, and troubleshooting.

## 8. Proxy Unix-domain sockets

Containers can bridge a Unix-domain socket to the host with `sockets:`; each entry compiles to a
native `proxy` device named `socket-<name>`. `bind: instance` creates the listening socket **inside**
the container and forwards to a host-owned socket; `bind: host` is the reverse:

```yaml
sockets:
  - name: broker                                  # device socket-broker
    listen: unix:/var/tmp/sshigit-broker.sock     # instance side (created by the daemon)
    connect: unix:/run/sshigit-broker/lab1.sock   # host side (service must be listening)
    bind: instance
    uid: 1000                                     # listening-socket owner
    gid: 1000
    mode: "0600"
  - name: agent
    listen: unix:/tmp/lxm/agent.sock              # host side (created by the daemon)
    connect: unix:/run/agent/agent.sock           # instance side (service must be listening)
    bind: host
```

* `listen`/`connect` are `unix:<absolute path>` endpoints; the daemon creates the listening socket
  but **not** its parent directory — create the container-side parent in the image/cloud-init and
  the host-side parent before apply.
* `uid`/`gid`/`mode` set the owner and permission bits of the listening socket (the daemon default
  is `root:root` `0644`); they are not `security.uid`/`security.gid`.
* The host-side path (the `connect` socket for `bind: instance`, the `listen` socket for
  `bind: host`) must be unique across the fleet; instance-side listen paths are per-instance.
* `sockets:` is container-only, and Unix-socket traffic bypasses `network_policy` — the socket's
  file permissions are the access control.
* Inheritance works like `ports`: `remove.sockets` drops by name and `replace.sockets` replaces the
  inherited list; same-named entries replace wholesale.

See [Proxying Unix Sockets](proxy-unix-sockets.md) for the full walkthrough and the security note.

## 9. Validate your manifests

Before applying anything, confirm every file compiles and preview what it would do:

```text
$ lxm compile docs/examples/
Successfully compiled 10 manifest(s):
  - docs/examples/.lxm/compiled/absent-demo.yaml
  - docs/examples/.lxm/compiled/cloud-init-demo.yaml
  - docs/examples/.lxm/compiled/dev-station.yaml
  - docs/examples/.lxm/compiled/inheritance-demo.yaml
  - docs/examples/.lxm/compiled/mounts-demo.yaml
  - docs/examples/.lxm/compiled/mounts-map.yaml
  - docs/examples/.lxm/compiled/ovn-network-demo.yaml
  - docs/examples/.lxm/compiled/ports-demo.yaml
  - docs/examples/.lxm/compiled/recipes-demo.yaml
  - docs/examples/.lxm/compiled/sockets-demo.yaml
```

`lxm compile` validates every manifest (resolving includes and directives) and writes the compiled copies to `.lxm/compiled/` without touching your source. Any schema error or unbound template variable fails the whole directory with `exit 3`.

Then preview the reconciliation plan:

```text
$ lxm plan docs/examples/
Plan: 13 to create, 0 to update, 0 to recreate, 0 to delete, 1 noop across 10 manifest(s)
Recipes: 2 to run, 0 unchanged
  run_recipe bootstrap on recipes-demo (create)
  run_recipe user-setup on recipes-demo (create)
Network: 4 step(s)
  create_acl lxm-ovnbr0
  create_acl lxm-vmbr0
  create_vswitch vmbr0
  create_vswitch ovnbr0
```

`plan` reads every manifest in the directory, compares it against live provider state, and prints
the summary — without changing anything. The headline folds instance **and** network/OVS/host-route
steps (9 instance creates + 4 network creates above), the `Recipes:` lines show provisioning work
that will run, and `to start`/`to stop` clauses appear only when a power transition is pending.

## 10. Adopt existing containers

You can bring hand-created (for example `incus launch`) containers under lxm management by writing a manifest that matches them. `lxm plan` discovers instances it did not create and reports `MANAGED=false` in `lxm list`; a manifest with a matching name adopts the instance instead of creating a second one.

Three rules make adoption reach a clean `0 noop` instead of a permanent diff:

1. **Use the image identity `lxm list` reports.** A container created outside lxm has no recorded manifest reference, so lxm derives its identity from the image properties the daemon stored (`image.os` + `image.release`, falling back to the base-image fingerprint). Put that exact string in the manifest:

   ```console
   $ lxm list
   NAME    TYPE       STATUS   MANAGED  GROUPS  IMAGE          IP            PORTS  SOCKETS
   frr-r1  container  Running  false    -       Ubuntu:noble   10.30.16.1    -      -
   ```

   ```yaml
   image: Ubuntu:noble
   ```

   Using the reference you originally launched with (for example `images:ubuntu/24.04`) plans a spurious `recreate` when the cluster image has no such alias.

2. **Omit `user:` if you do not want to manage it.** A manifest without `user:` keeps whatever the live instance has. The `ubuntu` default applies only when lxm *creates* a new instance. This is what lets an adopted container whose user was never set reach a no-op.

3. **Declare network state you actually want to manage.** lxm can adopt an existing bridge, including one whose addressing was unmanaged (`ipv4.address: none`): declaring `ipv4:` on a bridge that has no subnet updates it in place. Renumbering an already-addressed bridge (`10.30.4.1/24` to `10.30.5.1/24`) is still refused — that is a real renumbering under running instances and belongs in a new vswitch name.

After adopting, `lxm diff` shows the exact remaining differences; when it is empty, `lxm plan` reports `0 noop` and the instance is fully managed.

## When things go wrong

| Error | Cause | Fix |
|---|---|---|
| `file "x.yaml" has '_' prefix but base is not true` | A `_`-prefixed file without `base: true` | Add `base: true`, or rename the file. |
| `base config must not have a name` / `... an image` | A base manifest set a per-container field | Remove `name`/`image` from the base file. |
| `circular include detected` | Two manifests include each other | Break the cycle. |
| `unknown top-level key` | A typo or a v1-era field in a v2 manifest | Fix or migrate the field; see [Migrating from lxm v1](migrate-v1.md). |
| `remove.recipes: "x" matched no recipe` | A `remove` target that does not exist in the merged manifest | Remove the directive or fix the path. |
| `duplicate mount path` / `duplicate network name` / `published by both instance` | Two mounts/networks share a key, or two manifests publish the same listener | Deduplicate; for ports, change one `listen` or remove the duplicate. |
| `... image must be specified when status is 'present': this manifest declares fleet-scoped state ...` | Fleet-scoped state (`vswitches:`, `network_policy:`, `ovs:`, `assertions:`) was put in a normal container file | Mark the file `base: true` and `include:` it from container manifests. |
| A permanent `user` diff on an adopted container | The manifest sets `user:` but the live instance has none (or another user). | Remove `user:` from the manifest to keep the live value, or set it to the value you want. |
| `vswitch "x": subnet change "10.30.4.1/24" -> "10.30.5.1/24" requires migrating ...` | A real renumbering of an already-addressed bridge. | Declare the new subnet on a new vswitch name and migrate instances. |

## Next steps

* [Mounting Host Directories](mount-host-dirs.md) — add bind mounts to a container.
* [Publishing Ports](publish-ports.md) — expose container and VM services on host ports.
* [Targeting with Selectors](fleet-selectors.md) — operate on a subset of the fleet.
* [Manifest Reference](../reference/manifest.md) — every field, with examples.
