# CLI Reference

This page is the authoritative, user-facing reference for the `lxm` command line. It covers all 23 subcommands (plus the generated `help` command), their exact signatures, flags, arguments, and exit codes.

Every signature block below is a verbatim copy of `lxm <command> --help` output from the shipped binary. The docs CI workflow re-checks this page against the binary on every pull request, so it cannot drift.

If a command is not listed here, it does not exist — run `lxm --help` to see the command list of the binary you are using.

## Command list

```
lxm
├── apply       Reconcile desired state (manifests) against live instances
├── compile     Emit resolved v2 manifests and migrate legacy v1 configs
├── completion  Generate the autocompletion script for the specified shell
├── diff        Show Plan scoped to a single instance
├── disk        Manage storage disks and custom volumes
├── doctor      Run fleet and host diagnostic checks
├── file        Push and pull files to and from instances
├── help        Help about any command
├── image       Inspect, seed, publish and delete provider-local images
├── include     Add an include directive to all configs in a directory
├── init        Scaffold a new fleet directory with base config and template manifests
├── list        List fleet inventory (managed instances and live state)
├── ovs         Inspect raw Open vSwitch state that lxm owns (bridges, flows, L3, SPAN)
├── plan        Compute and print the reconciliation Plan without mutating live state
├── remote      Manage Incus and LXD remote endpoints and trust authentication
├── rollback    Restore an instance to a previous snapshot
├── run         Run a script across targeted fleet instances
├── script      Run a single script on an instance
├── shell       Open an interactive shell in an instance
├── snapshot    Manage instance snapshots
├── ssh         Open an SSH session to an instance (hardened host-key verification)
├── status      Show cloud-init, network, recipe, and snapshot status for an instance
├── verify      Run declared data-plane assertions against the live fleet
└── vswitch     Manage virtual switches and network ACLs
```

## Global persistent flags

These flags are defined on the `lxm` root command and are available on every subcommand:

```
Flags:
      --debug                   Show verbose output
      --dry-run                 Show what would change without applying
      --exclude-group strings   Exclude instances matching ANY tag (OR)
      --force                   Re-run recipes even if hashes match, and allow destructive recreate/rebuild gates
      --format string           Output format (text, json) (default "text")
  -g, --group strings           Filter to instances matching ANY tag (OR)
  -h, --help                    help for lxm
      --include-hidden          Include _-prefixed base config files
      --project string          Project for this invocation; overrides every manifest
      --provider string         Provider type for this invocation (incus, lxd, auto); overrides every manifest
      --quiet-warnings          Suppress warning lines in text output (warnings stay in --format json)
      --remote string           Remote for this invocation, from remotes.yaml; overrides every manifest
      --target string           Cluster member node for this invocation; overrides every manifest's target:
  -v, --version                 version for lxm
      --wait                    Wait for cloud-init to finish
```

| Flag | Description |
|---|---|
| `--debug` | Enable verbose debug logging. |
| `--dry-run` | Show what would change without applying any mutation. No instance, snapshot, or recipe state changes; the summary is prefixed `Dry-run:`. |
| `--exclude-group` | Exclude instances matching **any** of the given group tags (OR). |
| `--force` | Two meanings: re-run every declared recipe even when its stored digest matches, **and** allow the destructive recreate/rebuild gates (snapshot-purging rebuild / recreate fallback). Preview the recipe half with `lxm plan --force`. |
| `--format` | Output format: `text` (default) or `json` (`lxm/result/v1` envelope, see [Results & Exit Codes](results-and-exit-codes.md)). Rejected with exit code 2 on the interactive `shell` and `ssh` commands. |
| `-g, --group` | Filter to instances matching **any** of the given group tags (OR union). Repeatable, and comma-separated values are accepted. |
| `--include-hidden` | Include `_`-prefixed base config files during directory discovery. |
| `--project` | Project for this invocation; overrides every manifest. |
| `--provider` | Provider driver type for this invocation (`incus`, `lxd`, or `auto`); overrides every manifest. |
| `--quiet-warnings` | Suppress `Warning:` lines in **text** output only. The JSON `warnings` array and all exit codes are unchanged. |
| `--remote` | Remote endpoint name for this invocation (from `~/.config/lxm/remotes.yaml`); overrides every manifest. |
| `--target` | Cluster member node for this invocation; overrides every manifest's `target:`. It is not a per-instance placement control — see [Fleet targeting](#fleet-targeting-is-one-target-per-invocation). |
| `--wait` | Wait for cloud-init readiness before executing recipes; forces `wait.required: true`. |
| `-v, --version` | Print the version and exit. |

Targeting (`--group` × `--name`) is described in [Selector algebra](#selector-algebra) below.
`--provider`/`--remote`/`--target`/`--project` are **invocation-wide overrides**: when any is set,
all four targeting planes resolve from the flags (with `LXM_REMOTE`/remotes.yaml defaults for the
ones not passed) and the manifests' targeting fields are ignored. See
[Fleet targeting](#fleet-targeting-is-one-target-per-invocation).

## Exit codes

Every command returns one of the categorized exit codes in [Results & Exit Codes](results-and-exit-codes.md#exit-code-catalog). The table there is the single source of truth; each command section below lists the exit codes that command can actually produce.

---

## `lxm apply`

Reconcile desired state (manifests) against live instances.

```
Usage:
  lxm apply <file|dir> [flags]
```

| Flag | Description |
|---|---|
| `--auto-approve` | Approve the plan without the interactive confirmation gate (alias of `--yes`) |
| `--expect-plan-sha256 string` | Abort before mutating unless the fresh plan's SHA-256 matches this reviewed digest |
| `-j, --jobs int` | Number of concurrent instance operations (default 5) |
| `--name string` | Filter instance name by pattern |
| `--no-start` | Do not start stopped instances after apply; does not suppress a restart-required restart on a running container |
| `--prune` | Garbage-collect orphaned managed instances (deletes instances with `user.lxm.managed=true` missing from target dir) |
| `--rename-to string` | Rename instance (single-file target only) |
| `-y, --yes` | Approve the plan without the interactive confirmation gate (destructive plans only) |

**Arguments:** exactly one — a manifest file or a directory of manifests.

**Exit codes:** `0` success · `1` internal or a cancelled confirmation prompt · `2` `--prune` on a single file, `--rename-to` on a directory, or a malformed `--expect-plan-sha256` · `3` config load/validation error, conflicting fleet targeting, a recipe plan error, or a host-route declaration/foreign-route conflict · `4` LXD/Incus error (including ETag conflicts), a plan-digest mismatch, raw-OVS transport failure, or host-route transport/verification failure · `5` target not found or selector matches nothing · `6` recipe execution failed · `7` wait timeout · `8` a declared data-plane assertion failed after the mutation succeeded.

**Notes:**

* `--prune` is only allowed on directory targets; on a single file it exits `2`. See [Prune scope](#prune-scope-rules).
* `--rename-to` is only allowed on single-file targets; on a directory it exits `2`.
* **Mount sources (issue #53).** Like `plan`, `apply` validates mount sources locally only when
  placement is provably this machine; otherwise it warns that the path was not checked and the
  provider enforces it at create. Failed applies print the deferred warnings before the error, and a
  create/update/recreate failure on a step carrying host mounts adds the member-relative source
  paths and a hint to the error. A local missing source is exit `3`.
* **Volumes, devices, provider config, and shadowed mounts (issues #60, #59, #63).** Scope
  violations are config errors (exit `3`) before any mutation; mounted paths under a
  container-managed tmpfs prefix produce the advisory shadow warning described under `plan`. Device add/change/remove is an in-place update; a provider
  rejection of the host device is surfaced in the apply error/result. Explicit `config:` keys are
  reconciled in place through the `user.lxm.config.keys` marker (reserved keys exit `3`). Shared
  read-write sources print the same warning as `plan`.
* `apply` does **not** print the plan headline; it prints a single applied-changes line when it
  finishes (see below). Run `lxm plan` first when you want the full summary. Raw-OVS steps (`ovs:`)
  execute before the network/instance phases; network staging runs inside the daemon phase; host
  routes execute after networks and before any instance mutation; recipes/targeted waits run per
  instance.
* **Headline semantics.** `Applied <C> change(s) across <M> instance(s); <K> unchanged` counts
  instance-step outcomes: `<C>` results that really changed, `<K>` converged steps, `<M>` distinct
  instances (never the manifest count). A recipe-only run on a converged instance counts as a
  change, and changed host-route results are folded in as well. `; <N> network step(s)`,
  `; <H> host-route step(s)` and `; <R> recipe(s) run` are appended only when non-zero; a dry run is
  prefixed `Dry-run:` and says `recipe(s) would run` instead. In a dry run, pending **changed**
  host-route steps count as changes (observations do not) even though no route is executed.
  `; <H> host-route step(s)` reports the number of planned route steps (changed and observations),
  matching the `Host routes:` section of `lxm plan`.
* **Plan-digest binding (issue #71).** Text output ends with `Plan SHA-256: <hex>` (also in a
  `--dry-run`); `--format json` exposes it as `plan.sha256`. `--expect-plan-sha256 <hex>` computes
  the digest of the **fresh** plan for this invocation and compares it before the confirmation gate
  and before any mutation: a mismatch exits `4` with both digests and the advice
  `the fleet or manifests drifted since review — re-run 'lxm plan' and re-approve before applying`,
  leaving the fleet untouched. The comparison is case-insensitive; malformed hex is exit `2`. The
  digest binds the mutations the plan would perform plus the targeting plane
  (`provider`/`remote`/`project`/`target`) and deliberately excludes volatile content — live ETags,
  absolute manifest/base paths, warnings, static checks, the `--wait` policy, recipe preview
  annotations, `plan.offline`, and the digest itself — so a re-plan that still performs the same
  work compares equal. `apply` never runs offline; use `plan --offline` for a daemon-less preview.
* If the manifests declare `assertions:`, the live data-plane probes run after the fleet converges and are printed as `Data-plane checks:`. A failed `severity: error` check exits `8` (`ASSERTION_FAILED`) but does **not** roll back the applied changes — re-run `lxm verify` after fixing the topology/config.
* Before executing a plan that deletes or recreates objects, `apply` asks for confirmation on stderr. The prompt names each destructive kind it found — instance `delete`/`recreate` outcomes, network `delete_vswitch` steps, raw-OVS `delete_bridge` steps, and host-route `delete_route` steps — e.g. `Plan will delete 2 object(s). Apply this plan? [y/N]: ` or `Plan will delete 1 object(s) and delete 2 host route(s). Apply this plan? [y/N]: `. Only `y`/`yes` (case-insensitive) proceeds; anything else — including just Enter or EOF — cancels with exit `1` before any object is touched. The prompt only appears when stdin is an interactive terminal, so pipelines never block. It is also skipped when `--dry-run` or `--format json` is in effect, and pre-approved with `--yes`/`-y`, `--auto-approve`, or `LXM_AUTO_APPROVE=1`.

Example (text):

```text
$ lxm apply config/dev.yaml
Applied 1 change(s) across 1 instance(s); 0 unchanged
$ echo $?
0
```

A converged re-run reports the unchanged work and omits the suffixes:

```text
$ lxm apply config/dev.yaml
Applied 0 change(s) across 1 instance(s); 1 unchanged
```

`--force` re-runs every declared recipe even when digests match, and is also required to accept a
recreate/rebuild that permanently destroys snapshots:

```text
$ lxm apply --force config/recipes-demo.yaml
Applied 1 change(s) across 1 instance(s); 0 unchanged; 2 recipe(s) run
```

A host-route-only fleet reports the route plane on the same headline (real output, route installed
inside a throwaway network namespace so the host FIB is untouched):

```text
$ lxm apply config/route-fleet.yaml
Applied 1 change(s) across 1 instance(s); 1 unchanged; 1 host-route step(s)
$ lxm apply config/route-fleet.yaml --dry-run
Dry-run: 1 change(s) would apply across 1 instance(s); 1 unchanged; 1 host-route step(s)
```

**Readiness gates before recipes.** `apply` (and the per-instance wait) runs, in order: the VM
agent/boot-completion gate (VMs), cloud-init, an explicit `wait.exec`, then the network gate. A
missing cloud-init is never a failure: lxm warns `cloud-init not installed on <type> "<name>";
falling back to exec readiness` and — when nothing else was declared — also
`no readiness gate available on <type> "<name>" (no cloud-init; declare wait.exec to fail closed)`.
The implicit default `wait.network` gate is only used after a missing cloud-init when it was
explicitly declared or `wait.exec` is set; declare `wait.exec` to fail closed on images without
cloud-init. A required gate timeout is exit `7`. See
[Wait & readiness](manifest.md#wait-readiness).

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
| `--name string` | Filter instance name |
| `--offline` | Compute a daemon-less preview from manifests only (marks the plan offline) |
| `--prune` | Garbage-collect orphaned managed instances (deletes instances with `user.lxm.managed=true` missing from target dir) |

**Arguments:** exactly one — a manifest file or a directory of manifests.

**Exit codes:** `0` success · `2` `--prune` on a single file, invalid `--format`, or a declared
remote/target that cannot be resolved · `3` config error (including conflicting fleet targeting,
a missing/unreadable recipe file, a recipe-key collision, or a host-route declaration/foreign-route
conflict) · `4` provider extension gate, a failed read of live provider state, or a host-route
transport failure · `5` target not found or selector matches nothing.

**Notes:**

* `plan` never mutates state. It reads live state by default and **fails closed** (issue #71): when
  a provider connection was established but its inventory cannot be read, the command exits `4` and
  prints no plan — a half-read inventory is never planned as "everything is create". When no
  provider is reachable and no targeting was declared it also exits `4`, telling you to pass
  `--offline`. `--offline` skips provider resolution entirely and computes the preview from
  manifests only: JSON gets `plan.offline: true`, the `warnings[]` array and text mode get the
  deterministic `offline plan: live provider state was not read …` notice, and the exit code stays
  `0`. A declared `--remote/--provider/--project/--target` that cannot be resolved is still exit
  `2` (never a silent offline fallback).
* **Plan digest (issue #71).** Text output prints `Plan SHA-256: <hex>` as its final line; JSON
  exposes `plan.sha256` (and `plan.offline` for an offline preview). Hand it to
  `lxm apply --expect-plan-sha256` to bind a reviewed plan to the apply (see
  [`lxm apply`](#lxm-apply)). The resolved provider plane (`provider`/`remote`/`project`/`target`)
  is part of the digest, so a digest reviewed against one remote cannot authorize an apply against
  another.
* **Power transitions (issue #69).** When a planned `update` needs the instance to restart (a
  restart-required container `config:` key, a VM hypervisor-config change, or a block-disk
  re-attach), the step carries `power_transition: "restart"` and text mode prints a `Transitions:`
  block, e.g. `Transitions: 1 step(s)` / `  restart web-01`. `start`/`stop` transitions (an
  explicit `state:` change, or a create with `state: stopped`) are reported the same way. A
  restart-required config change also adds a warning naming the keys. See
  [Manifest reference — Provider config](manifest.md#provider-config-passthrough-config).
* **Mount sources are member-relative (issue #53).** lxm checks a mount source on the lxm machine only
  when placement is provably local — a standalone local untargeted daemon, or a targeted invocation
  whose target the local daemon confirms is its own member (via an untargeted identity probe). For a
  remote endpoint, a target on another member, or a scheduler-placed instance it prints an
  **unverified mount** warning and leaves enforcement to the provider. A local missing source is
  exit `3`. See [Mounting host directories](../howto/mount-host-dirs.md).
* **Shadowed mount destinations (issue #63, containers only).** A mount path equal to or under a
  container-managed tmpfs prefix (`/run`, `/var/run`, `/run/lock`, `/var/lock`, `/dev`, `/dev/shm`, `/dev/pts`, `/proc`, `/sys`,
  `/tmp`) produces an advisory plan warning: the device is valid, but the later tmpfs mount can
  shadow it and silently lose e.g. `/run/secrets`. VM shares are mounted by the guest agent after
  boot and are not flagged. Exit code stays `0`; `--quiet-warnings` hides text only. Prefer `/opt/...`, `/etc/lxm/...` or `/secrets`. See
  [Manifest reference — Mounts](manifest.md#mounts).
* **Volume scopes and shared-writable sources (issue #60).** `volumes:` references are resolved
  during load; using a volume whose `scope:` is not in the instance's `groups:` is exit `3`, as is a
  literal mount equal to/under another tenant's registered scoped root. Two or more selected
  instances mounting the same source read-write add a deterministic warning to the plan. See
  [Manifest reference — Volumes](manifest.md#volumes-tenant-scoped-mount-sources).
* **Device passthrough (issue #59).** `devices:` changes appear as `devices[<name>]` diffs and plan
  an in-place `update` (never a recreate). The provider, not lxm, checks that the host device exists
  and is usable on the member. See [Manifest reference — Device passthrough](manifest.md#device-passthrough-devices).
* **Provider config passthrough (issue #59 enabler).** Explicit `config:` keys (for example
  `security.nesting`) appear as `config[<key>]` diffs and are reconciled in place via the internal
  `user.lxm.config.keys` ownership marker; lxm-managed/reserved keys are exit `3`. See
  [Manifest reference — Provider config](manifest.md#provider-config-passthrough-config).
* **Headline.** The summary line folds every executable plane — instance steps, network steps
  (`vswitches:`/`network_policy:`), raw-OVS steps (`ovs:`), and fleet host-route steps
  (`host_routes:` plus routes derived from member-homed vswitch segments) — into the same counters:
  `Plan: <c> to create, <u> to update, <r> to recreate, <d> to delete[, <s> to start][, <t> to stop],
  <n> noop across <m> manifest(s)`. The `to start`/`to stop` clauses appear only when non-zero.
  Observational (`noop`) steps — including host-route `check_route` observations — are never
  counted as changes; static checks are not counted at all. Host routes fold as
  `create_route`→`create`, `update_route`→`update`, `delete_route`→`delete`, `check_route`→`noop`.
* **Recipe drift is plan-visible.** When instances declare `recipes:`, a `Recipes: <n> to run,
  <m> unchanged` header follows the headline, with one line for every recipe that runs, reorders, or
  is forgotten, e.g.
  `run_recipe install on drift-demo (changed e838b372→a9a04546)`. Recipe-only drift leaves the
  instance's own `action` as `noop` by design (a config rewrite would be wrong), so this section —
  and `plan.summary_details.recipes_to_run` in JSON — is the signal to gate on.
* **Recipe membership vs order.** Only a change in the **relative order** of the declared recipes
  re-runs them: `plan` prints one `reorder_recipes <recipe> on <instance> (order)` line per declared
  recipe and the next apply re-runs every declared recipe in the new order. Adding a recipe prints
  `run_recipe <recipe> ... (new)` for the added one only; removing a recipe prints
  `forget_recipe <recipe> ... (removed)` only — existing recipes do not re-run. A retry after a
  failed/interrupted run is also `(new)`, because lxm clears the digest of a selected recipe that
  did not complete.
* **Host-route section.** After the network/raw-OVS sections, fleets that declare `host_routes:`
  (or member-homed vswitch segments) print a bounded-scope section; see
  [Host routes and member-homed segments](#host-routes-and-member-homed-segments) below.
* **`--force` preview.** `lxm plan --force` marks every declared recipe `run_recipe` with reason
  `force` so the preview matches what `apply --force` will execute.
* With `--format json` the full step list is emitted in the envelope's `plan` field, plus the
  additive `summary_details` breakdown and `steps[].recipes[]` arrays (see
  [Results & Exit Codes](results-and-exit-codes.md#plan-summary-details-and-recipe-fields)).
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

A fleet that declares recipes and fleet-scoped networks (real output for the repository examples;
the `Recipes:` section lists the provisioning work alongside the instance and network steps):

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

A host-route fleet adds its own section after the network plane (real output; `lab` is declared
`local` and the command ran inside a throwaway network namespace):

```text
$ lxm plan config/route-fleet.yaml
Plan: 1 to create, 0 to update, 0 to recreate, 0 to delete, 1 noop across 1 manifest(s)
Host routes: 1 step(s) on members lab
  * create_route 10.99.13.0/24 on lab via 10.30.1.107
```

`*` marks a changed step and `-` an observation (`check_route`, never executed); `members <scope>` is
the bounded set of hosts whose FIB this fleet observes, or `(none)` for an enabled block with an
empty scope. A route that already exists unchanged prints `Host routes: 0 step(s) on members lab`;
a disabled route plane prints no section.

---

## `lxm diff`

Show Plan scoped to a single instance.

```
Usage:
  lxm diff <config-file> <instance> [flags]
```

| Flag | Description |
|---|---|
| `--format string` | Output format (text\|json) (default "text") |
| `--offline` | Compute a daemon-less preview from manifests only (marks the plan offline) |

**Arguments:** exactly two — a manifest file path and the instance name.

**Exit codes:** `0` success · `2` invalid `--format` · `3` config error · `4` a declared
remote/target that cannot be resolved, or a failed read of live provider state.

**Notes:** `diff` loads one manifest, applies it to the named instance, and prints the field-level
differences for that instance's first step as
`Diff for instance <name> (action: <action>, changed: <bool>):`. It also prints the same `Recipes:`
section as `plan` — even when the instance action is `noop`, because recipe drift is deliberately
invisible in the instance action. Mount sources are placement-aware as in `plan`/`apply`: diff
validates them locally only when placement is provably this machine and prints the unverified-mount
warning otherwise (issue #53). Volume scope violations are exit `3`; device changes appear as
`devices[<name>]` diffs (issues #60, #59); text mode prints the aggregate plan warnings that JSON
already carries, including shadowed-mount warnings (issue #63), raw.qemu and port/socket advisories. Port diffs use `ports[<name>]` and
`ports[<name>].listen|connect|proto|nat` field names; socket diffs use `sockets[<name>]` and
`sockets[<name>].listen|connect|bind|uid|gid|mode`.
`diff` reads live state like `plan` and fails closed on a provider read error (exit `4`); pass
`--offline` for a daemon-less preview (`plan.offline: true` plus the offline warning). Text mode
ends with `Plan SHA-256: <hex>`; JSON exposes `plan.sha256`, which
`lxm apply --expect-plan-sha256` accepts.

Example (text):

```text
$ lxm diff docs/examples/dev-station.yaml dev-station
Diff for instance dev-station (action: create, changed: true):
  - status: old=absent -> new=present
  - image: old=<nil> -> new=ubuntu:22.04
```

A socket field change reports just that field (produced against LXD 6.10.1):

```text
$ lxm diff --provider lxd sockets-demo-changed.yaml sockets-demo
Diff for instance sockets-demo (action: update, changed: true):
  - sockets[broker].mode: old=0600 -> new=0660
```

Recipe drift is reported even for a converged instance (real output against the fake provider):

```text
$ lxm diff drift.yaml drift-demo
Diff for instance drift-demo (action: noop, changed: false):
Recipes: 1 to run, 0 unchanged
  run_recipe install on drift-demo (changed e838b372→a9a04546)
```

---

## `lxm list`

List fleet inventory (managed instances and live state).

```
Usage:
  lxm list [flags]
```

| Flag | Description |
|---|---|
| `--format string` | Output format (text\|json) (default "text") |
| `--name string` | Filter instance name by pattern |

**Arguments:** none.

**Exit codes:** `0` success · `2` invalid `--format` · `4` LXD error · `5` no instances match the filter criteria (`Error: no instances found matching filter criteria`).

**Notes:** `--name` is a regex pattern. `--group` and `--exclude-group` also apply. The `TYPE`
column is the live instance type; `--format json` adds the additive `type` field to each result
(the `container` key keeps the instance name for compatibility) and the additive `addresses[]`
array when the instance has a non-loopback address. Each address is
`{family, address, prefix?, interface?, scope?}` — IPv4 and IPv6, with the interface name and
scope so consumers can filter (for example `scope == "global"`); loopback is omitted and ordering is
deterministic. The text `IP` column remains the IPv4-only presentation of the same data.

```json
"addresses": [
  {"family": "inet",  "address": "10.171.13.47", "prefix": 24, "interface": "eth0", "scope": "global"},
  {"family": "inet6", "address": "fe80::1",      "prefix": 64, "interface": "eth1", "scope": "link"}
]
```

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

Show cloud-init, network, recipe, and snapshot status for an instance.

```
Usage:
  lxm status <name> [flags]
```

| Flag | Description |
|---|---|
| `--format string` | Output format (text\|json) (default "text") |

**Arguments:** exactly one — the target instance name.

**Exit codes:** `0` success · `2` invalid `--format` · `4` LXD error · `5` instance not found.

**Notes:** the header starts with `Instance:` and `Type:` (the live instance type). The recipe hash
trail lists the stored idempotency digests lxm uses to decide whether a recipe needs to run again
(`user.lxm.recipe.<id>.hash`, values `v2:<hex>`). The `Published Ports:` block lists the effective
local + profile proxy devices with ownership and NAT markers; the `Unix Sockets:` block lists the
effective Unix-socket proxies with `bind=` and any declared `uid`/`gid`/`mode` plus ownership (or
`(none)` when there are none). `--format json` carries the same data as
`results[0].published_ports` and `results[0].published_sockets`, plus the additive `type` field and
`addresses[]` array. `IP Address:` prints the primary IPv4 (first global, else first IPv4) from the
same address list; if the state read fails, lxm keeps the rest of the status output and reports a
warning instead of failing the command.

Example (text):

```text
$ lxm status dev-station
Instance:      dev-station
Type:          virtual-machine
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
Instance:      sockets-demo
Type:          container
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

Run a script across targeted fleet instances.

```
Usage:
  lxm run <target> <script> [flags]
```

| Flag | Description |
|---|---|
| `--dry-run` | Preview execution without modifying instances |
| `--env strings` | Environment variables |
| `--format string` | Output format (text\|json) (default "text") |
| `--run-as string` | User to run script as (default "root") |

**Arguments:** exactly two — the target (an instance name, or a manifest file/directory), and the local script path.

**Exit codes:** `0` success · `2` invalid `--format` or selector error · `3` config error or invalid `--env` key · `4` LXD error · `5` target not found or selector matches nothing · `6` a script failed on one or more instances.

**Notes:** `--env` takes repeatable `KEY=VAL` entries. Keys must match the POSIX identifier regex `^[a-zA-Z_][a-zA-Z0-9_]*$`.

---

## `lxm script`

Run a single script on an instance.

```
Usage:
  lxm script <name> <path> [user] [flags]
```

| Flag | Description |
|---|---|
| `--dry-run` | Preview execution without modifying the instance |
| `--env strings` | Environment variables |
| `--format string` | Output format (text\|json) (default "text") |
| `--run-as string` | User to run script as (default "root") |

**Arguments:** two or three — instance name, script path, and an optional positional `user`.

**Exit codes:** `0` success · `2` invalid `--format` · `3` config error or invalid `--env` key · `4` LXD error · `5` instance not found · `6` script execution failed.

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

**Arguments:** the operation is chosen by the first positional word, followed by the instance (and snapshot) names:

```text
lxm snapshot create <instance> <snapshot>
lxm snapshot delete <instance> <snapshot>
lxm snapshot list <instance>
lxm snapshot gc [instance] [--older-than DURATION] [--prefix PREFIX]
```

With no subcommand word, `lxm snapshot <instance>` lists that instance's snapshots.

**Exit codes:** `0` success · `2` missing required arguments or subcommand misuse · `4` LXD error · `5` instance not found.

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

**Arguments:** exactly two — instance name and snapshot name.

**Exit codes:** `0` success · `2` invalid `--format` · `4` LXD error · `5` instance not found.

!!! warning

    `rollback` restores the instance filesystem and state to the snapshot, discarding changes made since. It does not consult the manifest first — reconcile with `lxm apply` afterwards to bring the container back to your declared state.

---

## `lxm ssh`

Open an SSH session to an instance (hardened host-key verification).

```
Usage:
  lxm ssh <name> [ssh_args...]
```

`ssh` disables normal flag parsing and interprets its arguments itself, so the signature above is not printed by `--help`. The instance name is the first non-flag argument; everything after it is passed through to the local `ssh` client.

| Flag / option | Description |
|---|---|
| `--user <user>` / `-u <user>` / `--run-as <user>` | SSH user. Defaults to the manifest `user` (via `user.lxm.user`), then `root`. |
| `-i <identity>` / `--identity <identity>` | Identity file, passed as `-o IdentitiesOnly=yes -i <identity>`. |
| `--insecure` | Disable host-key verification (`StrictHostKeyChecking=no`, `UserKnownHostsFile=/dev/null`) with a warning. |
| `--dry-run` | Print the `ssh` invocation without running it. |
| `-o Option=Value` | Any other `-o` option is passed to `ssh`. |
| `--` | Everything after is passed to `ssh` verbatim. |

**Exit codes:** `0` success · `2` no arguments, or `--format json` (the interactive carve-out) · `4` LXD error · `5` instance not found · `6` host-key registration failed, the instance has no IPv4/is not running, or the `ssh` session failed.

**Notes:**

* On first connect, lxm registers the instance's host key into `~/.config/lxm/known_hosts` (overridable with `LXM_KNOWN_HOSTS_FILE`) under an advisory lock, then runs `ssh` with `StrictHostKeyChecking=yes`.
* Passing `--format json` is rejected with exit code 2 — `ssh` is interactive.

!!! warning

    `--insecure` and `-o StrictHostKeyChecking=no` / `-o UserKnownHostsFile=/dev/null` disable host-key verification and are printed as warnings. Never use them against instances you do not fully trust.

---

## `lxm shell`

Open an interactive shell in an instance.

```
Usage:
  lxm shell <name> [flags]
```

| Flag | Description |
|---|---|
| `--run-as string` | User to run shell as |

**Arguments:** exactly one — the target instance name.

**Exit codes:** `0` success · `2` `--format json` (the interactive carve-out) · `4` LXD error · `5` instance not found · `6` user resolution or interactive exec failed.

**Notes:** opens `/bin/bash -l` inside the instance over the provider websocket. The default user is `root` unless `--run-as` is given. Passing `--format json` is rejected with exit code 2.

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

**Notes:** checks provider socket reachability, the `network_acl` and `network_ovn` extensions (plus live, non-destructive throwaway probes for bridge ACL support and, only when a chassis is detected, OVN health), group membership (`lxd` for LXD, `incus-admin` for Incus), kernel idmapped-mount support, KVM hardware virtualization (`/dev/kvm`), and flags un-migrated manifests. The socket line names the resolved provider (`[OK] LXD socket reachable` / `[OK] Incus socket reachable`, issue #73), and a remote endpoint reports `[SKIP] Provider group membership (host-local check; this invocation targets a remote endpoint)` instead of a misleading warning.

`--format json` populates the additive `checks[]` array with one object per line —
`{"status": "OK"|"WARN"|"SKIP"|"INFO", "message": "…"}` — plus `warnings[]`; text output keeps the
historical `[OK] …` line format byte-for-byte. Warnings and `SKIP`/`INFO` lines never change the
exit code.

**AppArmor advisory (issue #73).** When the connected provider is **Incus 6.0.x** on a **Linux 7+**
host with AppArmor enabled, doctor prints
`[WARN] Incus 6.0.x on Linux 7.0+ AppArmor label stacking` and a warning explaining that intra-container
`signal(2)`/`ptrace(2)` peer checks can fail with `EACCES` because the container profile does not
match the kernel's stacked labels (`@{profile_name}//&unconfined`), with the scoped mitigation:

```yaml
config:
  raw.apparmor: "signal peer=@{profile_name}//&unconfined,\n    ptrace (read) peer=@{profile_name}//&unconfined,"
```

When the same provider/kernel combination is reached over a remote endpoint (AppArmor state cannot
be inspected there), the line is downgraded to `[INFO] … (AppArmor state cannot be verified on a
remote endpoint)`. The advisory never fires for LXD, kernels before 7.0, AppArmor-disabled hosts,
or Incus 6.1+, and it never changes the exit code. See
[Troubleshooting](../troubleshooting.md#incus-60x-on-linux-7-apparmor-eacces-issue-73).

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

Manage Incus and LXD remote endpoints, their trust material, and per-remote client certificates in
`~/.config/lxm/remotes.yaml`.

```
Usage:
  lxm remote [command]

Available Commands:
  add         Add a new remote server and enroll client trust certificate
  cert-status Show client certificate paths and expiry for configured remotes
  list        List configured remote endpoints
  remove      Remove a remote endpoint from config
  rotate-cert Rotate one remote's per-remote client certificate (server re-enrollment first)
  set-default Set the default remote for CLI operations
  set-project Set the default project for a remote endpoint
```

```
  lxm remote add <name> <address> [flags]
  lxm remote cert-status [name] [flags]
  lxm remote list [flags]
  lxm remote remove <name> [flags]
  lxm remote rotate-cert <name> [flags]
  lxm remote set-default <name> [flags]
  lxm remote set-project <remote> <project> [flags]
```

### `lxm remote add`

```
Usage:
  lxm remote add <name> <address> [flags]
```

| Flag | Description |
|---|---|
| `-y, --accept-certificate` | Automatically accept the server certificate fingerprint without prompting. |
| `--cert-validity string` | Lifetime for a generated per-remote certificate (e.g. `365d`, `8760h`; default `3650d`). Requires `--per-remote-cert`; bounded to 1 day – 3650 days. |
| `--client-cert string` | Existing client certificate path to use for this remote (requires `--client-key`). |
| `--client-key string` | Existing client key path to use for this remote (requires `--client-cert`). The key must not be group/other-readable. |
| `--insecure` | Disable TLS certificate verification (cannot be combined with certificate or fingerprint pinning, `--accept-certificate`, or `--token`). Insecure remotes are recorded in `remotes.yaml` with `insecure: true` and are not otherwise warned about at connect time in this release — audit `lxm remote list`/the file before trusting a host. |
| `--per-remote-cert` | Generate a dedicated client certificate pair for this remote under `<config>/certs/` (`<remote>.crt`/`<remote>.key`, key mode 0600). |
| `--project string` | Default project for this remote (default `"default"`). |
| `--provider string` | Server provider type (`incus`, `lxd`) (default `"incus"`). |
| `--server-fingerprint string` | Expected server certificate SHA-256 (plain or `:`-separated hex, case-insensitive); a mismatch aborts with exit `4` before anything is saved. Requires an `https://` address and cannot be combined with `--insecure`. |
| `--token string` | Trust token for remote server authentication. |

**Server trust is fail-closed (issue #74).** For an HTTPS endpoint the server certificate must be
trusted explicitly, by exactly one of:

1. the interactive `yes/no` prompt (only when stdin is a terminal),
2. `--server-fingerprint <sha256>` — discover the certificate, compare its SHA-256, abort on
   mismatch, then save the pinned certificate, or
3. `--accept-certificate`/`-y` — explicitly trust the discovered certificate.

An invocation **without any of these flags and with a non-interactive stdin fails closed with exit
`2`** instead of silently trusting whatever certificate answered:

```text
Error: refusing to trust an unverified server certificate in non-interactive mode; pass --server-fingerprint <sha256> to pin the expected certificate, --accept-certificate to explicitly trust the discovered one, or --insecure (not recommended)
```

Invalid `--server-fingerprint` values (wrong length, non-hex) are exit `2`; a mismatch against the
served certificate is exit `4`. `--per-remote-cert`, `--client-cert`/`--client-key`, and
`--cert-validity` only apply to HTTPS endpoints (exit `2` otherwise), and `--per-remote-cert` cannot
be combined with `--client-cert`/`--client-key`.

### `lxm remote cert-status`

```
Usage:
  lxm remote cert-status [name] [flags]
```

Reports the client certificate each configured remote uses: path, source (`per-remote` or
`shared`), subject common name, `NotBefore`/`NotAfter`, days remaining, expired flag, and the pinned
server fingerprint. With an argument, only that remote (unknown name is exit `5`). **Expiry is
advisory — the command exits `0` even for an expired certificate** (a warning is emitted and
`remote_certificates[].expired` is `true`). Text mode prints a table; `--format json` emits one
envelope with `remote_certificates[]` (see
[Results & Exit Codes](results-and-exit-codes.md#remote-certificate-fields-issue-74)).

### `lxm remote rotate-cert`

```
Usage:
  lxm remote rotate-cert <name> [flags]
```

| Flag | Description |
|---|---|
| `--cert-validity string` | Lifetime for the replacement certificate (e.g. `365d`, `8760h`; default `3650d`). |
| `--force` | **Required.** Confirm replacing the remote's credential files. |

Rotates **one per-remote** client certificate safely: the current (still trusted) certificate
enrolls the replacement on the server first — copying its trust record so a restricted credential
never silently becomes full-admin — and the local pair is swapped only after the server accepted it.
`--force` is required because the command replaces credential files. The generated pair is
validated before it is enrolled and before the swap. The previous files are kept next to the new
pair as `<name>.crt.bak.<unixts>` / `<name>.key.bak.<unixts>` and are reported, so a failed re-trust
is recoverable. Rotation does **not** revoke the old certificate on the server (see below);
`lxm remote remove` likewise leaves local certificate/key material in place rather than deleting it.

**Rotating a remote that uses the shared `~/.config/lxm/client.{crt,key}` pair is refused with exit
`2`** in this release: that pair is used by every remote that has no per-remote pair, so rotating it
would simultaneously break trust for all of them. Re-add the remote with `--per-remote-cert` to opt
in. Other failures: a remote whose configured paths do not exist/parse is exit `4` with nothing
written; a server rejection (or unreachable server) is exit `4` with the local pair unchanged.

After a successful rotation the server still trusts the old certificate: add the new certificate to
the server's trust store (for example `lxc config trust add <name>.crt` / `incus config trust add
<name>.crt`), verify `lxm remote cert-status <name>`, then remove the old certificate from the
server's trust store. lxm never deletes the backup automatically.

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

Inspect the managed provider's own image store, seed it from a simplestreams remote, publish a
configured instance as a golden image, and delete a superseded image. Every subcommand honours the
global `--provider/--remote/--project/--target` flags, so image work happens on the same daemon and
project the next apply targets. Images listed here are usable offline as
`image: local:<fingerprint-or-alias>` ([Image references](manifest.md#image)).

```
Usage:
  lxm image [flags]
  lxm image [command]

Available Commands:
  delete      Delete an image from the provider's local store
  import      Pull an image from a simplestreams remote into the provider's local store
  list        List images present in the provider's local store
  publish     Publish a stopped instance as a local image and create/repoint aliases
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
| `--format string` | Output format (text\|json) (default `"text"`). |
| `--type container\|virtual-machine` | Image type to import (default `container`). |
| `--remote-url <url>` | Override the simplestreams remote URL (default: the built-in remote named by `<remote>`). |

The image is pulled once by the daemon into the provider's local store; after that the cluster needs no route to the image server. `--dry-run` prints the import that would happen without pulling. Exit codes: `0` success · `3` non-remote/unknown remote · `4` pull failure.

### `lxm image publish`

```
Usage:
  lxm image publish <instance> [flags]
```

| Flag | Description |
|---|---|
| `--alias stringArray` | Alias to create or repoint; repeatable (`--alias golden/web`). Names may contain `/` but not `:` or control characters; duplicates are rejected (exit `2`). |
| `--compression string` | Compression algorithm forwarded to the provider (`none`, `gzip`, `xz`, `zstd`); requires the provider's `image_compression_algorithm` extension (exit `4` otherwise). |
| `--description string` | Image description, stored as the image property `description`; also used as the alias description when creating or explicitly repointing an alias. |
| `--force-stop` | Force-stop a running instance before publishing (leaves it stopped); mutually exclusive with `--stop`. |
| `--format string` | Output format (text\|json) (default `"text"`). |
| `--property stringArray` | Image property `key=value`; repeatable (standard keys: `os`, `release`, `variant`). Malformed values are exit `2`. |
| `--replace-alias` | Repoint an existing alias to the published image; requires at least one `--alias`. |
| `--stop` | Gracefully stop a running instance before publishing; it is left stopped. |

The image is published **by fingerprint first**, and aliases are written only after the publish
succeeds — so a failed publish never deletes or repoints a working golden-image alias. An existing
alias without `--replace-alias` is a usage error (exit `2`) detected *before* the publish, and the
message names the alias's current target. A running instance is refused (exit `2`) unless you pass
`--stop` or `--force-stop`: the stop is confirmed before publishing, the instance is **left
stopped**, and the command adds a warning saying so. Publishing an unchanged stopped instance twice
with the same flags normally returns the **same fingerprint** with `changed: false`; the fingerprint
is content+metadata-derived, so provider-side metadata (and `--property`/`--description`/
`--compression`) can produce a new one and `changed` is always computed from the observed result.
When the daemon refuses a duplicate image, the operation metadata still names the existing
fingerprint and the publish is an idempotent success. Aliases never participate
in the fingerprint, but the source instance, its metadata (properties and the `description`
property) and the compression do — changing `--property`/`--description`/`--compression` can produce
a new fingerprint, and a repointed alias reports `changed: true`. If the publish succeeds but an
alias write fails, the command exits `4`, reports the published fingerprint in the error and a
warning, and never auto-deletes the image.

`--dry-run` stops nothing, publishes nothing, and writes no alias; it reports
`action: "would-publish"` in JSON. `--format json` puts the **post-alias** view of the published
image in `images[]` and one `{action: "published", changed, ok, type}` item in `results[]` (see
[Results & Exit Codes](results-and-exit-codes.md#image-fields-issues-21-66)). Exit codes: `0` success or dry-run ·
`2` usage (including an existing alias without `--replace-alias` and a running instance without a
stop choice) · `4` publish/alias/compression failure · `5` instance not found.

### `lxm image delete`

```
Usage:
  lxm image delete <fingerprint|prefix|alias> [flags]
```

| Flag | Description |
|---|---|
| `--force` | Delete an image that still has aliases, or that is the base image (`volatile.base_image`) of an existing instance, and report everything that disappears with it. |
| `--format string` | Output format (text\|json) (default `"text"`). |

The reference may be a full fingerprint, a unique fingerprint prefix, or an exact alias name (the
alias target is resolved); an optional `local:` prefix is accepted. The provider removes every alias
pointing at the image together with it, so lxm adds the two safety gates: an image with aliases, and
an image used as an existing instance's base image, require `--force` (exit `2` with the references
listed otherwise). Forced cascades and instance usage are reported as warnings; existing instances
keep running but can no longer be recreated/rebuilt from the image. `--dry-run` resolves and reports
the deletion (including the alias cascade and instance usage) without deleting and **without
requiring `--force`**.

`--format json` reports the deleted (or would-be-deleted) image and its cascaded aliases in
`images[]` and one `{action: "deleted"|"would-delete", changed: true, ok: true}` item in
`results[]`. Exit codes: `0` success or dry-run · `2` an unforced aliased/in-use delete, or an
ambiguous fingerprint prefix · `4` provider failure · `5` reference not found.

---

## `lxm file`

Transfer single files between the local host and an instance through the provider file API, without
shelling out to the `incus`/`lxc` CLI. Both subcommands honour the global targeting flags
(`--provider`, `--remote`, `--project`, `--target`) and emit the standard `lxm/result/v1` envelope
with `--format json`.

```
Usage:
  lxm file [flags]
  lxm file [command]

Available Commands:
  pull        Copy a file from an instance to the local host (or stdout)
  push        Copy a local file (or stdin) into an instance
```

The target is always `<instance>:<remote-path>`. It is split on the **first** `:`; the guest path is
resolved root-relative and normalised with `path.Clean`, so `web:/etc/app.conf` and
`web:etc/app.conf` address the same file (a path that cleans to `/` is rejected with exit `2`).
There is no `remote:instance:path` form — select the remote with the global `--remote` flag. The
instance is pre-checked, so a mistyped name is exit `5` before any file work.

### `lxm file push`

```
Usage:
  lxm file push <local-path|-> <instance>:<remote-path> [flags]
```

| Flag | Description |
|---|---|
| `-p, --create-dirs` | Create missing parent directories in the guest (mode `0755`) through the provider directory API. |
| `--gid int` | Owner gid for a newly created file (default `0`; must be non-negative). |
| `--mode string` | Permissions for the guest file, octal `0000-0777` (default: the local file's mode; `0644` for stdin). Setuid/setgid/sticky bits cannot be represented through the provider file API and are rejected with exit `2`. |
| `--uid int` | Owner uid for a newly created file (default `0`; must be non-negative). |

`<local-path>` may be `-` to read the file body from stdin (spooled to a mode-`0600` host temporary
file, so large streams stay bounded). Push is a direct in-place write — the provider file API has no
temp+rename primitive, so an interrupted push can leave a truncated guest file. Explicit
`--mode/--uid/--gid` are applied to a newly created file and, on providers advertising the
`instances_files_modify_permissions` extension (LXD 5.21+), also to an existing file; elsewhere
(Incus) they apply only when the file is created and a warning is emitted. A missing guest parent
directory without `-p` is exit `4` with an actionable hint; `-p` creates the whole missing chain
idempotently (an existing non-directory ancestor is exit `4`). Text output reports the byte count,
mode, uid, gid and the full SHA-256 of the transferred bytes.

Exit codes: `0` success · `2` usage (bad/missing target, invalid `--mode`/`--uid`/`--gid`,
`--create-dirs` conflict, local read error) · `4` provider error (including a missing guest parent
without `-p`) · `5` instance not found.

### `lxm file pull`

```
Usage:
  lxm file pull <instance>:<remote-path> <local-path|-> [flags]
```

| Flag | Description |
|---|---|
| `-p, --create-dirs` | Create missing parent directories of `<local-path>`. |

`<local-path>` may be `-` to stream the raw file bytes to stdout (no text summary and no JSON
envelope, so `-` with `--format json` is exit `2` before any provider read). A local destination is
written atomically — a temporary file in the destination directory, synced and renamed into place —
so a failed or interrupted pull never truncates the existing destination; a **new** local file takes
the guest file's mode, while an existing local file keeps its mode. Directory and symlink pulls are
refused with exit `2` (the symlink message names the link target): the provider file API has no
portable recursive/target representation, and writing a link target as regular file content would
silently corrupt data.

Exit codes: `0` success · `2` usage or local write error (including directory/symlink pulls and
`-` with `--format json`) · `4` provider error or missing guest file · `5` instance not found.

JSON output adds `results[].path` (guest path) and `results[].size` (bytes) — see
[Results & Exit Codes](results-and-exit-codes.md#file-transfer-fields-issue-67). `--dry-run` mutates nothing:
text mode prints `Dry-run: would push …` / `Dry-run: would pull …`, JSON mode reports
`action: "would-push"` / `"would-pull"`.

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

`ovs.hosts` is the OVS-local transport form; the general fleet transport registry is the top-level
[`hosts:`](manifest.md#host-transports-hosts) block, which OVS falls back to for keys it does not declare locally
(and which [host routes](#host-routes-and-member-homed-segments) resolve through).

### `lxm ovs status`

```
Usage:
  lxm ovs status [flags]
```

Probes each OVS host and reports daemon/datapath version, conntrack support and per-bridge ownership (`lxm-managed` when the lxm marker is present, `unmanaged` otherwise — OVS alone cannot tell whether Incus owns a bridge). **Flags:** `--hosts NAME=TARGET` (repeatable; `TARGET` is `local` or `ssh://[user@]host[:port]`).

## Host routes and member-homed segments

There is no separate `lxm route` command. Fleet host routes (`host_routes:`) and the routes derived
from member-homed vswitch segments (`vswitches[].member`) are reconciled by `plan` and `apply` as a
fleet-scoped plane, after the network phase and before instance steps. The task guide is
[Managing host routes](../howto/manage-host-routes.md); the authoring fields are in the
[Manifest Reference](manifest.md#host-transports-hosts).

A minimal fleet declares a transport for each member and one route per `(member, destination)`:

```yaml
hosts:
  lab: local
  node2: ssh://root@10.30.1.107
host_routes:
  members: [lab, node2]        # optional explicit ownership scope
  entries:
    - member: lab
      destination: 10.99.13.0/24
      via: 10.30.1.107
```

`lxm plan` prints the route section and folds the steps into the headline counters; `lxm apply`
executes create/update/delete with `ip route` over the declared transport (no sudo injection — lxm
or the ssh user must be able to change the FIB):

```text
$ lxm plan config/route-fleet.yaml
Plan: 1 to create, 0 to update, 0 to recreate, 0 to delete, 1 noop across 1 manifest(s)
Host routes: 1 step(s) on members lab
  * create_route 10.99.13.0/24 on lab via 10.30.1.107
$ lxm apply config/route-fleet.yaml
Applied 1 change(s) across 1 instance(s); 1 unchanged; 1 host-route step(s)
```

Re-planning converges. An attribute change plans `update_route` with a diff (delete-and-add, with
rollback on failure); a declaration removed while `host_routes:` stays declared plans
`delete_route`:

```text
$ lxm plan config/route-fleet.yaml
Plan: 0 to create, 1 to update, 0 to recreate, 0 to delete, 1 noop across 1 manifest(s)
Host routes: 1 step(s) on members lab
  * update_route 10.99.13.0/24 on lab via 10.30.1.108 — via 10.30.1.107 -> 10.30.1.108
      via: 10.30.1.107 -> 10.30.1.108
```

A foreign route that already satisfies the declaration is reported as an observation and never
adopted (`- check_route … — already routed by an unmanaged route … — left alone`). A foreign or
connected route with a *different* next hop is exit `3` ("refusing to hijack a foreign route")
unless the entry sets `override: true`:

```text
$ lxm plan config/route-conflict.yaml
Error: planning host routes: route 10.99.14.0/24 on member "lab" is already routed by an unmanaged route (proto boot via 10.30.1.200, dev lxmrh0); refusing to hijack a foreign route — remove it, or set override: true on the host_routes entry
$ echo $?
3
```

To remove the last routes for a member, keep `host_routes:` declared with an explicit
`members:` scope and drop `entries:` — the cleanup-only form still observes those members and plans
`delete_route` for every managed route no longer declared:

```yaml
host_routes:
  proto: 88
  members: [lab]
```

The observation scope also includes the home member of every declared member-homed vswitch (a home
member carries no derived override route, but lxm must observe it to detect a re-home and to clean a
removed segment's stale override on another segment's home). An explicit `members:` list must
contain every route member **and** every segment home (exit `3` otherwise).

The JSON envelope adds `plan.route_steps`, `plan.summary_details.routes` and `route_results`
([Results & Exit Codes](results-and-exit-codes.md#route-plane-fields)); the `Host routes:` text
section is described under [`lxm plan`](#lxm-plan). Verify the live result with
`ip route show proto 88` and `ip route get <address>` on the member.

---

## Selector algebra

Fleet selection combines group membership and instance names when you pass `--group`, `--exclude-group`, and `--name`:

1. **Group union (OR):** multiple `--group` values — repeated flags or comma-separated lists — match an instance that has **any** of the groups (`-g dev,staging` or `-g dev -g staging`).
2. **Name intersection (AND):** combining `--group` and `--name` matches only instances that satisfy **both**.
3. **Empty match:** if a selector matches zero instances, the command exits `5` (`TARGET_NOT_FOUND`).
4. **Exclusion:** `--exclude-group` removes instances matching any listed group, and is applied before the other criteria.

`--name` is interpreted as a regular expression; a bare value like `dev-station` is anchored (`^dev-station$`).

## Fleet targeting is one target per invocation

`--provider`, `--remote`, `--target`, and `--project` choose the daemon connection for the whole
invocation. They are **not** per-instance placement controls: `--target` selects one cluster member
for the run, and per-instance placement within a single invocation is not supported.

One invocation binds exactly one value per targeting plane. When the loaded manifests disagree —
for example two manifests declaring `target: node1` and `target: node2` — the command fails before
touching the daemon with exit `3` (`CONFIG_ERROR`):

```text
$ lxm plan config/
Error: fleet contains conflicting cluster target nodes ("node1", "node2"); one lxm invocation resolves a single target — reconcile each target separately (one directory per target, or one manifest at a time), or pass --target to override every manifest for this run
$ echo $?
3
```

The same message shape covers conflicting `remote:`, `provider:`, and `project:` values. Workarounds,
in preference order:

1. **One directory per target** — split the fleet and run one invocation per directory (the intended
   model for genuinely mixed fleets).
2. **One manifest at a time** — target a single file for an ad-hoc operation.
3. **A deliberate `--target` override** — place the *whole invocation* on one member. This is not a
   fix for a mixed fleet: it overrides every manifest that declared a different member.

Passing any of the four flags suppresses the manifest-conflict check: the flags win (with
`LXM_REMOTE`, the `remotes.yaml` default, and local provider detection filling planes not passed)
and the manifests' targeting fields are ignored.

## Prune scope rules

`--prune` garbage-collects orphaned managed instances and is strictly scoped:

* **Directory targets only.** `apply` or `plan` on a single file with `--prune` exits `2`.
* **Orphan definition.** An instance is an orphan if it is managed (`user.lxm.managed=true`), matches the active selector set, and is not declared in any manifest under the target directory.
* **Effective scope.** Orphans are only considered inside `Target Directory ∩ Active Selectors` — pruning never reaches outside the directory you targeted or the instances your selectors match.

!!! warning

    `--prune` deletes instances permanently. It only touches instances lxm itself marked as managed and missing from the targeted directory, but any data in them is gone.

## Related

* [Results & Exit Codes](results-and-exit-codes.md) — the `lxm/result/v1` JSON envelope and the full exit-code catalog.
* [Manifest Reference](manifest.md) — every manifest field.
* [Environment Variables](environment-variables.md) — `LXM_*` variables and precedence.
