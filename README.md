# lxm — Declarative LXD & Incus Fleet Manager

`lxm` is a Go CLI tool for declarative, reproducible fleet management of **LXD** and **Incus** containers and hardware-virtualized Virtual Machines (VMs) — across local sockets, remote HTTPS endpoints (mTLS), clusters, and projects. Define your fleet's desired state in YAML manifests, preview pure deterministic diffs with `lxm plan`, and apply mutations safely with `lxm apply`.

**[User Guide](docs/index.md)** | **[Quick Installation](docs/getting-started/installation.md)** | **[Quick Start](docs/getting-started/quickstart.md)**

---

## Key Features

* **Plan-First Architecture**: Every infrastructure mutation is preceded by a pure, deterministic diff preview (`lxm plan`).
* **Dual-Provider Engine (LXD + Incus)**: One declarative interface drives both Canonical LXD (5.x/6.x) and Incus (6.x/7.x) through a unified `provider.Driver` abstraction — the core is provider-agnostic and carries no LXD/Incus SDK types.
* **Remote & Cluster Management**: Manage fleets over local UNIX sockets or remote HTTPS endpoints with mTLS client certificates and trust-token enrollment, with explicit cluster member targeting (`--target <node>`), project scoping (`--project <name>`), and named remotes (`~/.config/lxm/remotes.yaml`, `lxm remote`).
* **Containers & Virtual Machines**: Unified management for lightweight LXC system containers and hardware-virtualized QEMU/KVM virtual machines (`type: container` / `type: vm`).
* **Managed Virtual Switches & Network Segmentation**: Declare `vswitches:` (Linux bridges or multi-node OVN overlay switches) and a group-based `network_policy:` — compiled deterministically into network ACLs with automated CIDR prefix decomposition for isolated, mutually-communicating, and stateful one-way networks.
* **Cluster-Aware Network Staging**: On an Incus/LXD cluster, networks are created in the daemon's real two-phase shape (pending on every member, then one targetless cluster-wide commit), and `plan` shows the staging/commit phases up front.
* **Raw Open vSwitch Provider**: Declare `ovs:` bridges, OpenFlow flows (stable `id` → lxm-owned cookie), L3 internal ports, SPAN mirrors, per-port QoS and NetFlow/sFlow — the OVS surface Incus does not expose. A bridge is Incus-managed or lxm-managed, never both; foreign flows are reported and never touched.
* **Provider-Local Images & Airgapped Clusters**: Reference images that already exist in the provider's store with `image: local:<fingerprint|alias>` (never fetched), and seed a disconnected cluster with `lxm image list` / `lxm image import`.
* **Data-Plane Assertions**: Declare `routing:` intent and `assertions:` checks; `plan` reports topology-shaped risks (single-reflector SPOF, prefix overlap, next-hop and MTU traps) and `lxm verify` / post-apply probes check the live data plane (FRR BGP state, origination, RIB failure, path diversity, reachability, path MTU) with skips that explain themselves.
* **Adoption Ergonomics**: Adopt hand-created containers with a clean `0 noop` — derived image identity is reported by `lxm list`, omitted `user:` keeps the live value, and bridges with unmanaged addressing can be adopted instead of rebuilt.
* **Host Access & External Ingress Grants**: Keep the LXD host reachable under default-deny ACLs (`host_access: true`) and admit selected external IPv4 clients to specific protocols/ports (`network_policy.ingress_allow`), declaratively and revocably.
* **Declarative Port Publishing**: Declare `ports:` host → instance mappings; lxm compiles them to native LXD/Incus `proxy` devices (marker-managed, idempotent, fleet-wide listener-conflict validation) and supports DNAT `nat: true` (required for virtual machines).
* **Declarative Unix-Socket Proxying**: Declare `sockets:` Unix-domain socket bridges between the host and containers — including the reverse direction (`bind: instance`) with listening-socket `uid`/`gid`/`mode` ownership — compiled to native `proxy` devices (marker-managed, hotpluggable, per-instance isolation, container-only).
* **Declarative & Idempotent**: State reconciliation automatically handles instance creation, hardware limits (CPU, memory, disk), VM hypervisor settings, device mounting, network configuration, and image rebuilds.
* **Structured Machine Interface**: Every command (excluding TTY shells) supports `--format json` with standardized `lxm/result/v1` result envelopes and categorized exit codes (0–8; `8` = `ASSERTION_FAILED`).
* **CUE Schema Validation**: Manifest authoring is checked against CUE schemas (`#LXM_AUTHORING` and `#LXM_RESOLVED`) for strict path and security compliance.
* **Security by Default**: Enforces tool-managed host key verification via `~/.config/lxm/known_hosts` with advisory file locking (`syscall.Flock`). Sudo elevation and key injection are strictly opt-in.
* **Fleet Selectors & Parallel Execution**: Flexible group union and name targeting (`-g`, `--name`) with parallel execution pools.
* **Snapshot Safety & Rollback**: Automatic pre-recipe instance snapshots with age/prefix retention garbage collection (`lxm snapshot gc`).

---

## Specifications

* **[PORTS-SPEC.md](PORTS-SPEC.md)** — the authoritative spec for the `ports:` **feature**: endpoint grammar/canonicalization, proxy-device encoding, NAT/VM policy, listener-conflict semantics, ownership and reconciliation, output surfaces, and the verified LXD/Incus version matrix.
* **[SOCKETS-SPEC.md](SOCKETS-SPEC.md)** — the authoritative spec for the `sockets:` **feature**: Unix-domain endpoint grammar, `bind: host|instance` direction semantics, listening-socket `uid`/`gid`/`mode` ownership, the shared proxy-device namespace, path-uniqueness/validation rules, daemon-verified socket lifecycle and relay behavior, output surfaces, and the live verification matrix.
* **[NETWORK-SPEC.md](NETWORK-SPEC.md)** — the authoritative spec for the `vswitches:` / `network_policy:` **feature**: group-based traffic policy compiled into LXD network ACLs, the generator matrix, CIDR decomposition, reconciliation/execution model, and verified integration results.
* **[STORAGE-SPEC.md](STORAGE-SPEC.md)** — the authoritative spec for the `disks:` **feature**: additional VM data disks in filesystem or block mode, the mode × ownership matrix, verified LXD constraints, and the reconciliation/execution model.
* **[IMAGE-SPEC.md](IMAGE-SPEC.md)** — the authoritative spec for the `image:` `remote:alias` **feature**: cloud image lookup & fetch, provider-local `local:` references, `lxm image list|import`, the canonical type-qualified local alias, the cache probe, derived adoption identity, and the Phase −1 execution model.
* **[ROUTING-SPEC.md](ROUTING-SPEC.md)** — the authoritative spec for the `routing:` / `assertions:` **feature area** (issues #27–#32): the observation-only model, static topology checks, live FRR/payload probes, skip semantics, severity and exit codes.
* **[OVS-SPEC.md](OVS-SPEC.md)** — the authoritative spec for the raw Open vSwitch **provider** (issue #26): the `ovs:` schema, flow identity via declared `id` → cookie, canonicalisation rules, the ownership invariant, transport, reconciliation matrix and what lxm never deletes.
* **[VM-SPEC.md](VM-SPEC.md)** — the authoritative spec for virtual-machine fleet management: VM manifest fields, hardware limits, hypervisor settings, and the VM apply/verify lifecycle.
* **[SPEC_MANIFEST.md](SPEC_MANIFEST.md)** — the canonical **manifest schema** contract (all fields, CUE validation, inheritance) — including the authoritative `vswitches:`/`network_policy:` (§3.6/§3.7), `disks:` (§3.9), `image:`/`image_remotes:` (§3.10), `ports:` (§3.11), and `sockets:` (§3.12) field tables that the feature specs reference.

---

## Requirements

* Linux (Ubuntu 22.04+ recommended; Linux kernel 5.12+ for idmapped mounts)
* LXD 5.0+ LTS and/or Incus 6.x/7.x (either is sufficient; `lxm` auto-detects the local daemon)
* Host user in the `lxd` (LXD) or `incus-admin` (Incus) system group
* Go 1.27+ to build from source

---

## Providers & Remotes

`lxm` resolves the target backend through `remote.ResolveDriver` in `internal/provider/remote`:

* **Provider auto-detection**: For the local daemon, `lxm` probes the Incus socket (`$INCUS_SOCKET` → `/run/incus/unix.socket` → `/var/lib/incus/unix.socket`) and then the LXD socket (`$LXD_SOCKET` → snap → `/var/lib/lxd/unix.socket`). Override with the `LXM_PROVIDER` environment variable or `--provider incus|lxd|auto`.
* **Named remotes** (`~/.config/lxm/remotes.yaml`): `local` (default) plus any endpoints added via `lxm remote add <name> <address> --token <token>`. Remote HTTPS endpoints use a client mTLS certificate pair (`~/.config/lxm/client.crt`/`client.key`) pinned against a discovered server certificate (TOFU), stored per-remote in the config.
* **Global targeting flags**: `--provider`, `--remote <name>`, `--target <node>` (cluster member), and `--project <name>` (multi-tenant). Manifests may also declare `provider:`, `remote:`, `target:`, and `project:` fields.

```bash
# Add and enroll a remote Incus/LXD cluster endpoint over mTLS with a trust token
lxm remote add lab-cluster https://10.171.13.50:8443 --token <trust-token> --provider incus

# Target it for all subsequent operations
lxm --remote lab-cluster list
lxm --remote lab-cluster --project staging --target node-02 apply config/dev.yaml
```

---

## Installation & Build

For complete installation details and options (including [mise](https://mise.jdx.dev/), prebuilt release binaries, and building from source), see the **[Quick Installation Guide](docs/getting-started/installation.md)**.

### One-Line Installer

Install the latest release binary with the one-line installer:

```bash
curl -fsSL https://raw.githubusercontent.com/aiyor/lxm/main/install.sh | sh
```

Or install and pin a version with [mise](https://mise.jdx.dev/):

```bash
mise use -g github:aiyor/lxm
```

### Building from Source

Build the `lxm` binary directly from source:

```bash
go build -o lxm ./cmd/lxm
```

The compiled binary is self-contained with zero CGO runtime dependencies.

### Development

The repository uses [Task](https://taskfile.dev/) for local automation:

```bash
task fmt    # Format Go source files (gofmt -s -w .)
task lint   # Run golangci-lint across all packages
task test   # Run full test suite with race detector
task build  # Format and build ./bin/lxm binary
```

Releases are automated with release-please; see **[RELEASING.md](RELEASING.md)** for the
maintainer workflow and versioning policy.

---

## Quick Start

For a detailed walkthrough, refer to the **[Quick Start Guide](docs/getting-started/quickstart.md)** or browse the full **[User Guide](docs/index.md)**.

### 1. Initialize a Fleet Structure
Create a starter `_base.yaml` and `config/dev.yaml` manifest structure in your working directory:

```bash
lxm init
```

### 2. Configure Your Manifest & Host Directories (`config/dev.yaml`)
Create the host mount source directory:
```bash
mkdir -p /tmp/projects
```

Edit `config/dev.yaml`:
```yaml
schema: lxm/config/v2
include:
  - ../_base.yaml
name: dev-station
image: ubuntu:22.04
status: present
state: running

user: ubuntu
sudo: false           # opt-in to passwordless sudo if needed
inject_ssh_keys: true # inject host SSH public keys

mounts:
  - source: /tmp/projects
    path: /var/www/html

vswitches:
  - name: vmbr0
    type: bridge
    ipv4: 10.30.0.1/24
    group: clients

  - name: ovnbr0
    type: ovn
    parent: lxdbr0       # uplink parent bridge (e.g. lxdbr0 or incusbr0)
    ipv4: 10.60.0.1/24
    group: services
    mtu: 1442

network_policy:
  allow:
    - from: clients
      to: services
      direction: both

networks:
  - name: eth0
    ipv4: 10.60.0.50
    parent: ovnbr0

ports:
  - name: web
    listen: 127.0.0.1:8080
    connect: 127.0.0.1:80
  - name: dns
    listen: 127.0.0.1:5353
    connect: 127.0.0.1:53
    proto: udp

wait:
  cloud_init: 5m
  required: true
```

### 3. Preview Plan & Apply Changes
```bash
# Preview the deterministic reconciliation plan for a manifest
lxm plan config/dev.yaml

# Apply mutations to the provider daemon (LXD/Incus)
lxm apply config/dev.yaml

# Verify live fleet inventory
lxm list

# Check detailed container status and IP addresses
lxm status dev-station

# Open an interactive shell
lxm shell dev-station
```

---

## Security Posture & SSH Operations

`lxm` implements a hardened security posture:

1. **Tool-Managed `known_hosts`**: All SSH connections use `~/.config/lxm/known_hosts` managed under advisory file lock (`syscall.Flock` on `~/.config/lxm/known_hosts.lock`).
2. **First-Connect Registration**: On first connection to a container, `lxm` non-interactively registers its SSH host key via `ssh-keyscan` before executing `ssh` with `StrictHostKeyChecking=yes`.
3. **Key Purging on Recreate/Delete**: When containers are recreated or deleted, stale host keys (including hashed OpenSSH entries) are automatically purged via `ssh-keygen -R <container-name>`.
4. **Least Privilege Defaults**: Cloud-init user creation omits passwordless `sudo` (`NOPASSWD:ALL`) and host SSH key injection unless explicitly set via `sudo: true` and `inject_ssh_keys: true`.

---

## Commands Reference

The `lxm` CLI binary registers the following subcommands:

| Command | Usage | Description |
| :--- | :--- | :--- |
| `apply` | `lxm apply <file\|dir> [flags]` | Apply reconciliation plan to live infrastructure. |
| `compile` | `lxm compile <target> [--in-place]` | Compile and migrate v1 manifests to `v2` schema. |
| `completion`| `lxm completion <bash\|zsh\|fish\|powershell>` | Generate shell completion scripts. |
| `diff` | `lxm diff <config-file> <container>` | Preview plan for a single container against a config file. |
| `disk` | `lxm disk gc [file\|dir]` | Garbage-collect managed storage volumes. |
| `doctor` | `lxm doctor [dir] [--skip-remote]` | Audit host environment, provider (LXD/Incus) daemon, and fleet health. |
| `include` | `lxm include <config_dir> <include_file>` | Add an include directive to all configs in directory. |
| `init` | `lxm init [path] [--force]` | Initialize `_base.yaml` and `config/dev.yaml` structure. |
| `list` | `lxm list [--name N] [--format]` | List fleet containers, IPs, groups, and status. |
| `plan` | `lxm plan <file\|dir> [flags]` | Preview deterministic reconciliation plan. |
| `remote` | `lxm remote <add\|list\|remove\|set-default\|set-project>` | Manage remote endpoints, mTLS trust, and project targeting. |
| `rollback`| `lxm rollback <container> <snap>` | Roll back a container to a named snapshot. |
| `run` | `lxm run <target> <script-path>` | Run a local script across a container or fleet directory. |
| `script` | `lxm script <container> <path> [user]`| Execute a local script inside a container. |
| `shell` | `lxm shell <container> [--run-as U]` | Open interactive TTY shell via websocket (`root` default). |
| `snapshot`| `lxm snapshot <action> <container>` | Manage snapshots (create, delete, list, gc). |
| `ssh` | `lxm ssh <container> [cmd]` | Connect via OpenSSH with managed host keys. |
| `status` | `lxm status <container>` | Display detailed container status and recipe history. |
| `vswitch`| `lxm vswitch gc [file\|dir]` | Garbage-collect managed virtual switches. |

---

## Exit Code Catalog

`lxm` returns categorized exit codes for reliable script automation:

* **`0` (`OK`)**: Success.
* **`1` (`INTERNAL_ERROR`)**: Runtime panic or unhandled error.
* **`2` (`USAGE_ERROR`)**: CLI flag parse error or TTY carve-out violation.
* **`3` (`CONFIG_ERROR`)**: Manifest syntax, CUE validation, or unbound variable error.
* **`4` (`PROVIDER_ERROR`)**: Provider (LXD/Incus) daemon connection failure, API error, TLS handshake failure, or ETag concurrency conflict.
* **`5` (`TARGET_NOT_FOUND`)**: Target container, snapshot, or selector match not found.
* **`6` (`EXEC_FAILED`)**: Recipe execution error.
* **`7` (`WAIT_TIMEOUT`)**: Cloud-init or network wait deadline exceeded.
* **`8` (`ASSERTION_FAILED`)**: A declared data-plane assertion failed — the mutation succeeded but a post-apply `lxm verify`-class check reported drift.

---

## License

Copyright 2026 Tze

Licensed under the Apache License, Version 2.0. See [LICENSE](LICENSE).
