# CLI Reference

This page is the authoritative, user-facing reference for the `lxm` command line. It covers all 16 subcommands, their exact signatures, flags, arguments, and exit codes.

Every signature block below is a verbatim copy of `lxm <command> --help` output from the shipped binary. The docs CI workflow re-checks this page against the binary on every pull request, so it cannot drift.

If a command is not listed here, it does not exist — run `lxm --help` to see the command list of the binary you are using.

## Command list

```
lxm
├── apply       Reconcile desired state (manifests) against live LXD/Incus containers and VMs
├── compile     Emit resolved v2 manifests and migrate legacy v1 configs
├── completion  Generate shell completion scripts (bash, zsh, fish, powershell)
├── diff        Show Plan scoped to a single container
├── disk        Manage storage disks and custom volumes (gc)
├── doctor      Run fleet and host diagnostic checks (socket, extensions, OVN probes)
├── image       Inspect and seed the provider's local image store (list, import)
├── include     Add an include directive to all configs in a directory
├── init        Scaffold a new fleet directory with base config and template manifests
├── list        List fleet inventory (managed containers and live state)
├── ovs         Inspect raw Open vSwitch state owned by lxm (plan, status)
├── plan        Compute and print the reconciliation Plan without mutating live state
├── remote      Manage Incus and LXD remote endpoints and trust authentication (add, list, remove, ...)
├── rollback    Restore an instance to a previous snapshot
├── run         Run a script across targeted fleet containers
├── script      Run a single script on a container
├── shell       Open an interactive shell in a container
├── snapshot    Manage instance snapshots (create, list, delete, gc)
├── ssh         Open an SSH session to a container (hardened host-key verification)
├── status      Show cloud-init, network, recipe, and snapshot status for a container
├── verify      Run declared data-plane assertions against the live fleet
└── vswitch     Manage virtual switches and network ACLs (gc)
```

## Global persistent flags

These flags are defined on the `lxm` root command and are available on every subcommand:

```
Flags:
      --debug                   Show verbose output
      --dry-run                 Show what would change without applying
      --exclude-group strings   Exclude containers matching ANY tag (OR)
      --force                   Re-run recipes even if hashes match
      --format string           Output format (text, json) (default "text")
  -g, --group strings           Filter to containers matching ANY tag (OR)
      --include-hidden          Include _-prefixed base config files
      --project string          Target project name
      --provider string         Target provider type (incus, lxd, auto)
      --remote string           Target remote name from remotes.yaml
      --target string           Cluster member target node
  -v, --version                 version for lxm
      --wait                    Wait for cloud-init to finish
```

| Flag | Description |
|---|---|
| `--debug` | Enable verbose debug logging. |
| `--dry-run` | Show what would change without applying any mutation. No container, snapshot, or recipe state changes. |
| `--exclude-group` | Exclude containers matching **any** of the given group tags (OR). |
| `--force` | Re-run recipes even if their idempotency hashes match. |
| `--format` | Output format: `text` (default) or `json` (`lxm/result/v1` envelope, see [Results & Exit Codes](results-and-exit-codes.md)). Rejected with exit code 2 on the interactive `shell` and `ssh` commands. |
| `-g, --group` | Filter to containers matching **any** of the given group tags (OR union). Repeatable, and comma-separated values are accepted. |
| `--include-hidden` | Include `_`-prefixed base config files during directory discovery. |
| `--project` | Target specific multi-tenant project name on the provider. |
| `--provider` | Target provider driver type (`incus`, `lxd`, or `auto`). |
| `--remote` | Target remote endpoint name configured in `~/.config/lxm/remotes.yaml`. |
| `--target` | Target specific cluster member node in a cluster environment. |
| `--wait` | Wait for cloud-init readiness before executing recipes. Overrides `wait.required`. |
| `-v, --version` | Print the version and exit. |

Targeting (`--group` × `--name`) is described in [Selector algebra](#selector-algebra) below.

## Exit codes

Every command returns one of the categorized exit codes in [Results & Exit Codes](results-and-exit-codes.md#exit-code-catalog). The table there is the single source of truth; each command section below lists the exit codes that command can actually produce.

---

## `lxm apply`

Reconcile desired state (manifests) against live LXD containers.

```
Usage:
  lxm apply <file|dir> [flags]
```

| Flag | Description |
|---|---|
| `--name string` | Filter container name by pattern |
| `--no-start` | Do not start stopped containers after apply |
| `--prune` | Garbage-collect orphaned managed containers (deletes containers with `user.lxm.managed=true` missing from target dir) |
| `--rename-to string` | Rename container (single-file target only) |
| `-y, --yes` | Approve the plan without the interactive confirmation gate (destructive plans only) |
| `--auto-approve` | Approve the plan without the interactive confirmation gate (alias of `--yes`) |

**Arguments:** exactly one — a manifest file or a directory of manifests.

**Exit codes:** `0` success · `1` internal or a cancelled confirmation prompt · `2` `--prune` on a single file, `--rename-to` on a directory · `3` config load/validation error · `4` LXD error (including ETag conflicts) or raw-OVS transport failure · `5` target not found or selector matches nothing · `6` recipe execution failed · `7` wait timeout · `8` a declared data-plane assertion failed after the mutation succeeded.

**Notes:**

* `--prune` is only allowed on directory targets; on a single file it exits `2`. See [Prune scope](#prune-scope-rules).
* `--rename-to` is only allowed on single-file targets; on a directory it exits `2`.
* `apply` prints the same plan summary shape as `plan` while it works, then applies the plan. Raw-OVS steps (`ovs:`) execute before the network/instance phases; network staging runs inside the daemon phase; recipes/targeted waits run per instance as before.
* If the manifests declare `assertions:`, the live data-plane probes run after the fleet converges and are printed as `Data-plane checks:`. A failed `severity: error` check exits `8` (`ASSERTION_FAILED`) but does **not** roll back the applied changes — re-run `lxm verify` after fixing the topology/config.
* Before executing a plan that deletes or recreates objects, `apply` asks for confirmation on stderr: `Plan will delete 2 object(s). Apply this plan? [y/N]: `. Only `y`/`yes` (case-insensitive) proceeds; anything else — including just Enter or EOF — cancels with exit `1` before any object is touched. The prompt only appears when stdin is an interactive terminal, so pipelines never block. It is also skipped when `--dry-run` or `--format json` is in effect, and pre-approved with `--yes`/`-y`, `--auto-approve`, or `LXM_AUTO_APPROVE=1`.

Example (text):

```text
$ lxm apply config/dev.yaml
Applied 1 step(s) across 1 container(s)
$ echo $?
0
```

---

## `lxm plan`

Compute and print the reconciliation Plan without mutating live state.

```
Usage:
  lxm plan <file|dir> [flags]
```

| Flag | Description |
|---|---|
| `--format string` | Output format (text\|json) (default "text") |
| `--name string` | Filter container name |
| `--prune` | Garbage-collect orphaned managed containers (deletes containers with `user.lxm.managed=true` missing from target dir) |

**Arguments:** exactly one — a manifest file or a directory of manifests.

**Exit codes:** `0` success · `2` `--prune` on a single file or invalid `--format` · `3` config error · `5` target not found or selector matches nothing.

**Notes:**

* `plan` never mutates state. If LXD is unreachable it plans against an empty live state rather than failing, so you can preview what a fresh host would create.
* With `--format json` the full step list is emitted in the envelope's `plan` field.
* Published ports appear as `ports[<name>]` diffs (an anomalous marker-carrying device under a non-`proxy-<name>` name is retired with `devices[<device>]`); non-loopback listens, profile-shadowed proxy devices and listener handoffs add warnings.
* Unix-socket proxies appear as `sockets[<name>]` diffs (and `sockets[<name>].listen|connect|bind|uid|gid|mode` field changes); `bind: host` host-local exposure, non-canonical managed devices, profile-shadowed socket devices and host-side listener handoffs add warnings.
* A duplicate published listener across manifests, an unmarked `proxy-<name>` collision, or an invalid NAT/endpoint configuration exits `3` before any daemon mutation. Sockets add their own exit-3 validation (duplicate host-side socket path, duplicate instance-side listen path, `sockets:` on a VM, invalid Unix endpoint, `uid`/`gid`/`mode`) and exit `4` when the daemon lacks the `proxy_unix` capability.

Example (text):

```text
$ lxm plan config/dev.yaml
Plan: 1 to create, 0 to update, 0 to recreate, 0 to delete, 0 noop across 1 manifest(s)
$ echo $?
0
```

---

## `lxm diff`

Show Plan scoped to a single container.

```
Usage:
  lxm diff <config-file> <container> [flags]
```

| Flag | Description |
|---|---|
| `--format string` | Output format (text\|json) (default "text") |

**Arguments:** exactly two — a manifest file path and the container name.

**Exit codes:** `0` success · `2` invalid `--format` · `3` config error.

**Notes:** `diff` loads one manifest, applies it to the named container, and prints the field-level differences for that container's first step. Port diffs use `ports[<name>]` and `ports[<name>].listen|connect|proto|nat` field names; socket diffs use `sockets[<name>]` and `sockets[<name>].listen|connect|bind|uid|gid|mode`.

Example (text):

```text
$ lxm diff docs/examples/dev-station.yaml dev-station
Diff for container dev-station (action: create, changed: true):
  - status: old=absent -> new=present
  - image: old=<nil> -> new=ubuntu:22.04
```

A socket field change reports just that field (produced against LXD 6.10.1):

```text
$ lxm diff --provider lxd sockets-demo-changed.yaml sockets-demo
Diff for container sockets-demo (action: update, changed: true):
  - sockets[broker].mode: old=0600 -> new=0660
```

---

## `lxm list`

List fleet inventory (managed containers and live state).

```
Usage:
  lxm list [flags]
```

| Flag | Description |
|---|---|
| `--format string` | Output format (text\|json) (default "text") |
| `--name string` | Filter container name by pattern |

**Arguments:** none.

**Exit codes:** `0` success · `2` invalid `--format` · `4` LXD error · `5` no containers match the filter criteria.

**Notes:** `--name` is a regex pattern. `--group` and `--exclude-group` also apply.

Example (text):

```text
$ lxm list --name dev-station
NAME         TYPE               STATUS   MANAGED  GROUPS  IMAGE   IP              PORTS                          SOCKETS
dev-station  virtual-machine    Running  true     dev     ubuntu  10.171.13.47   127.0.0.1:8080->127.0.0.1:80  -
```

The `PORTS` column lists lxm-managed published ports only (`udp:`-prefixed for UDP, ` (nat)` for
DNAT); `--format json` adds an additive `published_ports` array covering the effective proxy set
(local + profile-provided devices).

The `SOCKETS` column lists lxm-managed Unix-socket proxies only, as `<listen>-><connect>` entries
(` (instance)` appended for `bind: instance`; comma-separated; `-` when none). A fleet that declares
`sockets:` looks like this (abridged — only the socket instance's row is shown; produced against
LXD 6.10.1):

```text
$ lxm list --provider lxd
NAME            TYPE             STATUS   MANAGED  GROUPS  IMAGE    IP             PORTS  SOCKETS
sockets-demo    container        Running  true     -       ubuntu   10.171.13.109  -      unix:/tmp/lxm-docs-demo/agent.sock->unix:/run/sshigit/agent.sock,unix:/var/tmp/sshigit-broker.sock->unix:/run/sshigit-broker/sockets-demo.sock (instance)
```

`--format json` adds the additive `published_sockets` array to each result, carrying
`{device, name, listen, connect, bind, uid, gid, mode, managed}` per socket (see
[Results & Exit Codes](results-and-exit-codes.md#unix-socket-proxy-fields)).

---

## `lxm status`

Show cloud-init, network, recipe, and snapshot status for a container.

```
Usage:
  lxm status <name> [flags]
```

| Flag | Description |
|---|---|
| `--format string` | Output format (text\|json) (default "text") |

**Arguments:** exactly one — the target container name.

**Exit codes:** `0` success · `2` invalid `--format` · `4` LXD error · `5` container not found.

**Notes:** the recipe hash trail lists the stored idempotency hashes lxm uses to decide whether a recipe needs to run again. The `Published Ports:` block lists the effective local + profile proxy devices with ownership and NAT markers; the `Unix Sockets:` block lists the effective Unix-socket proxies with `bind=` and any declared `uid`/`gid`/`mode` plus ownership (or `(none)` when there are none). `--format json` carries the same data as `results[0].published_ports` and `results[0].published_sockets`.

Example (text):

```text
$ lxm status dev-station
Container:     dev-station
Status:        Running (Code 103)
Architecture:  x86_64
IP Address:    10.171.13.47
Managed:       true
Groups:        dev

Published Ports:
  - web: tcp 127.0.0.1:8080 -> 127.0.0.1:80 (managed)

Unix Sockets:
  (none)

Recipe Hash Trail:
  (none)
```

A container with both socket directions declared (produced against LXD 6.10.1):

```text
$ lxm status --provider lxd sockets-demo
Container:     sockets-demo
Status:        Running (Code 103)
Architecture:  x86_64
IP Address:    10.171.13.109
Managed:       true
Groups:

Published Ports:
  (none)

Unix Sockets:
  - agent: unix:/tmp/lxm-docs-demo/agent.sock -> unix:/run/sshigit/agent.sock (bind=host, uid=1000, gid=1000, mode=0600, managed)
  - broker: unix:/var/tmp/sshigit-broker.sock -> unix:/run/sshigit-broker/sockets-demo.sock (bind=instance, uid=1000, gid=1000, mode=0600, managed)

Recipe Hash Trail:
  (none)
```

---

## `lxm init`

Scaffold a new fleet directory with base config and template manifests.

```
Usage:
  lxm init [target_dir] [flags]
```

| Flag | Description |
|---|---|
| `--format string` | Output format (text\|json) (default "text") |

**Arguments:** at most one — the target directory (default `.`).

**Exit codes:** `0` success · `2` target files already exist without `--force`, or directory creation failed.

**Notes:** writes `_base.yaml` and `config/dev.yaml`. Refuse to overwrite existing files unless `--force` is given.

Example (text):

```text
$ lxm init
Initialized lxm fleet in .:
  - _base.yaml
  - config/dev.yaml
$ echo $?
0
```

---

## `lxm run`

Run a script across targeted fleet containers.

```
Usage:
  lxm run <target> <script> [flags]
```

| Flag | Description |
|---|---|
| `--dry-run` | Preview execution without modifying containers |
| `--env strings` | Environment variables |
| `--format string` | Output format (text\|json) (default "text") |
| `--run-as string` | User to run script as (default "root") |

**Arguments:** exactly two — the target (a container name, or a manifest file/directory), and the local script path.

**Exit codes:** `0` success · `2` invalid `--format` or selector error · `3` config error or invalid `--env` key · `4` LXD error · `5` target not found or selector matches nothing · `6` a script failed on one or more containers.

**Notes:** `--env` takes repeatable `KEY=VAL` entries. Keys must match the POSIX identifier regex `^[a-zA-Z_][a-zA-Z0-9_]*$`.

---

## `lxm script`

Run a single script on a container.

```
Usage:
  lxm script <name> <path> [user] [flags]
```

| Flag | Description |
|---|---|
| `--dry-run` | Preview execution without modifying container |
| `--env strings` | Environment variables |
| `--format string` | Output format (text\|json) (default "text") |
| `--run-as string` | User to run script as (default "root") |

**Arguments:** two or three — container name, script path, and an optional positional `user`.

**Exit codes:** `0` success · `2` invalid `--format` · `3` config error or invalid `--env` key · `4` LXD error · `5` container not found · `6` script execution failed.

---

## `lxm snapshot`

Manage instance snapshots.

```
Usage:
  lxm snapshot [name] [snapshot_name] [flags]
```

| Flag | Description |
|---|---|
| `--delete string` | Delete specified snapshot name |
| `--dry-run` | Preview snapshot operations without modifying LXD state |
| `--format string` | Output format (text\|json) (default "text") |
| `--gc` | Prune aged/recipe snapshots |
| `--older-than string` | Age threshold for snapshot GC (e.g. 7d, 24h) |
| `--prefix string` | Snapshot prefix for GC (default "user.lxm.snap.") |

**Arguments:** the operation is chosen by the first positional word, followed by the container (and snapshot) names:

```text
lxm snapshot create <container> <snapshot>
lxm snapshot delete <container> <snapshot>
lxm snapshot list <container>
lxm snapshot gc [container] [--older-than DURATION] [--prefix PREFIX]
```

With no subcommand word, `lxm snapshot <container>` lists that container's snapshots.

**Exit codes:** `0` success · `2` missing required arguments or subcommand misuse · `4` LXD error · `5` container not found.

**Notes:**

* Snapshot names created by recipe execution use the `user.lxm.snap.` prefix, so `gc` targets them by default.
* `--older-than` accepts Go duration strings (`24h`, `7d` also works for days).

Example (text):

```text
$ lxm snapshot create glm pre-upgrade --dry-run
time=2026-08-09T08:55:19.004+10:00 level=INFO msg="Dry-run mode enabled. No changes will be made."
[DRY-RUN] Would create snapshot "pre-upgrade" for instance "glm"
$ lxm snapshot gc glm --older-than 7d --dry-run
time=2026-08-09T08:55:19.015+10:00 level=INFO msg="Dry-run mode enabled. No changes will be made."
[DRY-RUN] Would prune 0 snapshot(s) matching prefix "user.lxm.snap."
```

---

## `lxm rollback`

Restore an instance to a previous snapshot.

```
Usage:
  lxm rollback <name> <snapshot> [flags]
```

| Flag | Description |
|---|---|
| `--dry-run` | Preview rollback operation |
| `--format string` | Output format (text\|json) (default "text") |

**Arguments:** exactly two — container name and snapshot name.

**Exit codes:** `0` success · `2` invalid `--format` · `4` LXD error · `5` container not found.

!!! warning

    `rollback` restores the container filesystem and state to the snapshot, discarding changes made since. It does not consult the manifest first — reconcile with `lxm apply` afterwards to bring the container back to your declared state.

---

## `lxm ssh`

Open an SSH session to a container (hardened host-key verification).

```
Usage:
  lxm ssh <name> [ssh_args...]
```

`ssh` disables normal flag parsing and interprets its arguments itself, so the signature above is not printed by `--help`. The container name is the first non-flag argument; everything after it is passed through to the local `ssh` client.

| Flag / option | Description |
|---|---|
| `--user <user>` / `-u <user>` / `--run-as <user>` | SSH user. Defaults to the manifest `user` (via `user.lxm.user`), then `root`. |
| `-i <identity>` / `--identity <identity>` | Identity file, passed as `-o IdentitiesOnly=yes -i <identity>`. |
| `--insecure` | Disable host-key verification (`StrictHostKeyChecking=no`, `UserKnownHostsFile=/dev/null`) with a warning. |
| `--dry-run` | Print the `ssh` invocation without running it. |
| `-o Option=Value` | Any other `-o` option is passed to `ssh`. |
| `--` | Everything after is passed to `ssh` verbatim. |

**Exit codes:** `0` success · `2` no arguments, or `--format json` (the interactive carve-out) · `4` LXD error · `5` container not found · `6` host-key registration failed, container has no IPv4/is not running, or the `ssh` session failed.

**Notes:**

* On first connect, lxm registers the container's host key into `~/.config/lxm/known_hosts` (overridable with `LXM_KNOWN_HOSTS_FILE`) under an advisory lock, then runs `ssh` with `StrictHostKeyChecking=yes`.
* Passing `--format json` is rejected with exit code 2 — `ssh` is interactive.

!!! warning

    `--insecure` and `-o StrictHostKeyChecking=no` / `-o UserKnownHostsFile=/dev/null` disable host-key verification and are printed as warnings. Never use them against containers you do not fully trust.

---

## `lxm shell`

Open an interactive shell in a container.

```
Usage:
  lxm shell <name> [flags]
```

| Flag | Description |
|---|---|
| `--run-as string` | User to run shell as |

**Arguments:** exactly one — the target container name.

**Exit codes:** `0` success · `2` `--format json` (the interactive carve-out) · `4` LXD error · `5` container not found · `6` user resolution or interactive exec failed.

**Notes:** opens `/bin/bash -l` inside the container over the LXD websocket. The default user is `root` unless `--run-as` is given. Passing `--format json` is rejected with exit code 2.

---

## `lxm include`

Add an include directive to all configs in a directory.

```
Usage:
  lxm include <config_dir> <include_file> [flags]
```

**Arguments:** exactly two — a config directory and the include file to add.

**Exit codes:**
* `0`: Success (include added or already present across target manifests).
* `3`: Configuration / argument error.
* `4`: File read / write error.

---

## `lxm compile`

Emit resolved v2 manifests and migrate legacy v1 configs.

```
Usage:
  lxm compile <target> [flags]
```

| Flag | Description |
|---|---|
| `--format string` | Output format (text\|json) (default "text") |
| `--in-place` | Overwrite source YAML files in place |

**Arguments:** exactly one — a manifest file or directory.

**Exit codes:** `0` success · `2` invalid `--format` · `3` config/schema error, or a migration conflict (e.g. both `cloud-init` and `cloud-init-file` set) · `5` target not found.

**Notes:**

* Non-destructive by default: migrated manifests are written under `.lxm/compiled/` next to the source. `--in-place` rewrites the source files atomically instead.
* Compilation is the migration tool for legacy `lxm/config/v1` files (those without `schema: lxm/config/v2`). See [Migrating from lxm v1](../howto/migrate-v1.md).
* Warnings about v2 semantic default flips (`sudo`, `inject_ssh_keys`) and pruned empty recipe groups are printed to stderr; they do not change the exit code.

Example (text):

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

---

## `lxm disk`

Manage storage disks and custom volumes.

```
Usage:
  lxm disk [command]

Available Commands:
  gc          Garbage collect orphaned managed storage volumes
```

**Subcommands:**
* **`gc [file|dir]`** — Garbage-collect unreferenced managed storage volumes (`user.lxm.managed=true`).

---

## `lxm doctor`

Run fleet and host diagnostic checks.

```
Usage:
  lxm doctor [target_dir] [flags]
```

| Flag | Description |
|---|---|
| `--format string` | Output format (text\|json) (default "text") |
| `--skip-remote` | Skip remote checks |

**Arguments:** at most one — a directory to scan for manifests (default `.`).

**Exit codes:** `0` success (warnings do not change the exit code) · `2` invalid `--format` · `4` Provider socket unreachable when `--skip-remote` is not set.

**Notes:** checks provider socket reachability, the `network_acl` and `network_ovn` extensions (plus live, non-destructive throwaway probes for bridge ACL support and, only when a chassis is detected, OVN health), group membership (`lxd`/`incus-admin`), kernel idmapped-mount support, KVM hardware virtualization (`/dev/kvm`), and flags un-migrated manifests.

OVN support is reported as `[INFO] provider reports OVN support (compiled in; does not mean OVN is running)` — the extension proves the daemon was built with OVN, not that a chassis exists. The functional OVN probe only runs when there is positive chassis evidence (a live network of type `ovn`, or an active local `ovn-controller` when the provider is local) and an IPv4-bearing uplink bridge; otherwise doctor prints `[SKIP] provider OVN chassis capability (OVN not installed or no chassis detected)` and creates nothing.

KVM access is classified three ways: `[OK] KVM hardware virtualization (/dev/kvm accessible)`, `[WARN] KVM hardware virtualization (/dev/kvm missing)` (the module is not loaded or VT-x/AMD-V is disabled), or `[WARN] KVM hardware virtualization (permission denied)` (the device exists but your user cannot open it — add yourself to the `kvm` group).

See [Diagnosing with doctor](../howto/diagnose-with-doctor.md).

Example (text):

```text
$ lxm doctor
Running lxm doctor diagnostic checks...
[OK] LXD socket reachable
[OK] provider network_acl extension
[OK] bridge network ACL capability (probe create/delete)
[INFO] provider reports OVN support (compiled in; does not mean OVN is running)
[SKIP] provider OVN chassis capability (OVN not installed or no chassis detected)
[OK] lxd group membership
[OK] Kernel idmapped mounts support
[WARN] KVM hardware virtualization (permission denied)
Warning: /dev/kvm is present but not accessible — add your user to the kvm group: sudo usermod -aG kvm $USER (then log in again)
```

---

## `lxm remote`

Manage Incus and LXD remote endpoints and trust authentication in `~/.config/lxm/remotes.yaml`.

```
Usage:
  lxm remote [command]

Available Commands:
  add         Add a new remote server and enroll client trust certificate
  list        List configured remote endpoints
  remove      Remove a remote endpoint from config
  set-default Set the default remote for CLI operations
  set-project Set the default project for a remote endpoint
```

---

## `lxm vswitch`

Manage virtual switches and network ACLs.

```
Usage:
  lxm vswitch [command]

Available Commands:
  gc          Garbage collect orphaned managed network ACLs
```

**Subcommands:**
* **`gc [file|dir]`** — Garbage-collect orphaned managed network ACLs (`lxm-<name>`) no longer referenced by active vswitch declarations.

---

## `lxm completion`

Generate the autocompletion script for lxm for the specified shell.

```
Usage:
  lxm completion [command]
```

| Subcommand | Description |
|---|---|
| `bash` | Generate the autocompletion script for bash |
| `fish` | Generate the autocompletion script for fish |
| `powershell` | Generate the autocompletion script for powershell |
| `zsh` | Generate the autocompletion script for zsh |

**Exit codes:** `0` success · `2` invalid shell.

Example (bash):

```bash
source <(lxm completion bash)
```

---

## `lxm image`

Inspect the managed provider's own image store and seed it from a simplestreams remote. Images listed here are usable offline as `image: local:<fingerprint-or-alias>` ([Image references](manifest.md#image)).

```
Usage:
  lxm image [flags]
  lxm image [command]

Available Commands:
  import      Pull an image from a simplestreams remote into the provider's local store
  list        List images present in the provider's local store
```

### `lxm image list`

```
Usage:
  lxm image list [flags]
```

Lists fingerprint, type, architecture, OS/release and aliases of every image already in the provider's store. Supports `--format json` (`images` array in the envelope).

### `lxm image import`

```
Usage:
  lxm image import <remote:alias> [flags]
```

| Flag | Description |
|---|---|
| `--alias <name>` | Local alias to assign (default `<remote>/<alias>`, plus `/vm` for `--type virtual-machine` — the same canonical name a `remote:alias` fetch would use). |
| `--type container\|virtual-machine` | Image type to import (default `container`). |
| `--remote-url <url>` | Override the simplestreams remote URL (default: the built-in remote named by `<remote>`). |

The image is pulled once by the daemon into the provider's local store; after that the cluster needs no route to the image server. `--dry-run` prints the import that would happen without pulling. Exit codes: `0` success · `3` non-remote/unknown remote · `4` pull failure.

---

## `lxm verify`

Run the declared routing/topology checks and live data-plane assertions without mutating anything ([Verifying the Data Plane](../howto/verify-data-plane.md), [`ROUTING-SPEC.md`](https://github.com/aiyor/lxm/blob/main/ROUTING-SPEC.md)).

```
Usage:
  lxm verify <file|dir> [flags]
```

| Flag | Description |
|---|---|
| `--static-only` | Evaluate only the manifest-analysable topology checks (no daemon probes). |
| `--skip-static` | Run only the declared live assertions. |

Static checks run first and are advisory (`WARN`). Live probes execute inside the declared instances through the provider exec API: ICMP/TCP reachability, DF payload probes for path MTU, and FRR `vtysh` inspection (peer state and prefix counts, origination, RIB failure, path diversity). A probe that cannot run (missing `vtysh`/`ping`) reports `SKIP` with the reason — never a pass.

**Exit codes:** `0` all error-severity checks pass (warnings/skips allowed) · `8` (`ASSERTION_FAILED`) at least one `severity: error` assertion drifts · `3` config error · `4` provider error.

---

## `lxm ovs`

Inspect raw Open vSwitch state declared under the fleet-scoped `ovs:` block ([Managing Raw OVS](../howto/manage-raw-ovs.md), [`OVS-SPEC.md`](https://github.com/aiyor/lxm/blob/main/OVS-SPEC.md)). Apply happens through `lxm apply`; these subcommands are read-only.

```
Usage:
  lxm ovs [flags]
  lxm ovs [command]

Available Commands:
  plan        Compute the raw-OVS reconciliation plan without applying it
  status      Report OVS version, datapath capabilities and bridge ownership
```

### `lxm ovs plan`

```
Usage:
  lxm ovs plan <file|dir> [flags]
```

Unions the manifests' `ovs:` blocks, observes live OVS state over the declared transport (`local` or `ssh://…` per `ovs.hosts`) and prints bridges, flows, L3 ports, mirrors, QoS and telemetry steps. Flow steps reconcile by declared `id` → lxm-owned cookie; foreign flows are reported and never touched. Supports `--format json` (`plan.ovs_steps`).

**Flags:** `--hosts NAME=TARGET` (repeatable) overrides the target of a host declared in `ovs.hosts` for this run — the same logical NAME key used by `lxm ovs status`. A bridge whose `member` is omitted targets the machine lxm runs on, so set `member` for every bridge that lives on a remote node.

### `lxm ovs status`

```
Usage:
  lxm ovs status [flags]
```

Probes each OVS host and reports daemon/datapath version, conntrack support and per-bridge ownership (`lxm-managed` when the lxm marker is present, `unmanaged` otherwise — OVS alone cannot tell whether Incus owns a bridge). **Flags:** `--hosts NAME=TARGET` (repeatable; `TARGET` is `local` or `ssh://[user@]host[:port]`).

---

## Selector algebra

Fleet selection combines group membership and container names when you pass `--group`, `--exclude-group`, and `--name`:

1. **Group union (OR):** multiple `--group` values — repeated flags or comma-separated lists — match a container that has **any** of the groups (`-g dev,staging` or `-g dev -g staging`).
2. **Name intersection (AND):** combining `--group` and `--name` matches only containers that satisfy **both**.
3. **Empty match:** if a selector matches zero containers, the command exits `5` (`TARGET_NOT_FOUND`).
4. **Exclusion:** `--exclude-group` removes containers matching any listed group, and is applied before the other criteria.

`--name` is interpreted as a regular expression; a bare value like `dev-station` is anchored (`^dev-station$`).

## Prune scope rules

`--prune` garbage-collects orphaned managed containers and is strictly scoped:

* **Directory targets only.** `apply` or `plan` on a single file with `--prune` exits `2`.
* **Orphan definition.** An instance is an orphan if it is managed (`user.lxm.managed=true`), matches the active selector set, and is not declared in any manifest under the target directory.
* **Effective scope.** Orphans are only considered inside `Target Directory ∩ Active Selectors` — pruning never reaches outside the directory you targeted or the containers your selectors match.

!!! warning

    `--prune` deletes containers permanently. It only touches containers lxm itself marked as managed and missing from the targeted directory, but any data in them is gone.

## Related

* [Results & Exit Codes](results-and-exit-codes.md) — the `lxm/result/v1` JSON envelope and the full exit-code catalog.
* [Manifest Reference](manifest.md) — every manifest field.
* [Environment Variables](environment-variables.md) — `LXM_*` variables and precedence.
