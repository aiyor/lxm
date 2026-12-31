# lxm v2 CLI Specification

## 1. Overview & Command Hierarchy

`lxm` provides a unified, structured command-line interface for managing Incus/LXD instance fleets
(containers and virtual machines). All commands adhere to standardized flag parsing, exit code
categorization, and structured result envelope formatting. Human-facing messages use the neutral
noun **instance**; type-aware wording (`container` / `virtual machine`) is used only where the live
instance type has actually been fetched (readiness diagnostics).

The binary registers 23 subcommands plus the auto-generated `help` command (this tree is a verbatim
copy of `lxm --help`):

```
lxm
├── apply       Reconcile desired state (manifests) against live instances
├── compile     Emit resolved v2 manifests and migrate legacy v1 configs
├── completion  Generate the autocompletion script for the specified shell
├── diff        Show Plan scoped to a single instance
├── disk        Manage storage disks and custom volumes
├── doctor      Run fleet and host diagnostic checks
├── file        Transfer single files between the local host and an instance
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

---

## 2. Global Persistent Flags

The following persistent flags are defined on the `lxm` root command:

| Flag | Short | Type | Description |
| :--- | :---: | :--- | :--- |
| `--dry-run` | | `bool` | Show what would change without applying mutations. |
| `--debug` | | `bool` | Enable verbose debug logging (`slog.LevelDebug`). |
| `--wait` | | `bool` | Wait for cloud-init readiness before executing recipes; forces `wait.required: true`. |
| `--force` | | `bool` | Two meanings, both owned by this flag: (a) re-run every declared recipe even when its stored digest matches (and mark the plan's recipes `reason: force`), and (b) allow destructive recreate/rebuild gates (snapshot-purging rebuild, recreate fallback). See §4.3. |
| `--include-hidden` | | `bool` | Include `_`-prefixed base config files during directory discovery. |
| `--format` | | `string` | Output format: `text` (default) or `json` (`lxm/result/v1` envelope). |
| `--group` | `-g` | `stringSlice` | Filter instances matching ANY specified group tag (OR union). |
| `--exclude-group` | | `stringSlice` | Exclude instances matching ANY specified group tag. |
| `--quiet-warnings` | | `bool` | Suppress `Warning:` lines in **text** output. The JSON envelope's `warnings` array and every exit code are unchanged. |
| `--provider` | | `string` | Provider type for this invocation (`incus`, `lxd`, or `auto`); overrides every manifest. |
| `--remote` | | `string` | Remote for this invocation, from `~/.config/lxm/remotes.yaml`; overrides every manifest. |
| `--target` | | `string` | Cluster member node for this invocation; overrides every manifest's `target:`. Not a per-instance or per-object placement control — see §5. |
| `--project` | | `string` | Project for this invocation; overrides every manifest. |
| `--version` | | `bool` | Display version information and exit. |

`--provider`, `--remote`, `--target` and `--project` are **invocation-wide** overrides. When any of
them is set, the invocation resolves all four targeting planes from flags (plus `LXM_REMOTE`, the
`remotes.yaml` default, and local auto-detection for planes not passed) and the manifests'
`provider:`/`remote:`/`target:`/`project:` fields are not consulted at all. When none is set, those
manifest fields must agree across every manifest loaded by the invocation (§5).

---

## 3. Exit Code Catalog

`lxm` returns categorized exit codes to allow scripts and automation pipelines to distinguish failure modes:

| Exit Code | Code Name | Description |
| :---: | :--- | :--- |
| **0** | `OK` | Command completed successfully with no errors. |
| **1** | `INTERNAL_ERROR` | Unhandled error, panic, or internal logic failure. |
| **2** | `USAGE_ERROR` | Invalid command arguments, flag syntax, or TTY carve-out violation. |
| **3** | `CONFIG_ERROR` | YAML syntax error, schema validation failure, unbound variable, conflicting fleet targeting, recipe plan error, or host-route declaration/foreign-route conflict. |
| **4** | `PROVIDER_ERROR` | Provider (LXD/Incus) daemon connection failure, API error, TLS handshake failure, ETag concurrency conflict, or host-route transport/verification failure. |
| **5** | `TARGET_NOT_FOUND` | Instance name, snapshot, or selector target set not found (empty match). |
| **6** | `EXEC_FAILED` | Recipe execution failure, non-zero script exit code, or command error. |
| **7** | `WAIT_TIMEOUT` | Readiness wait timeout exceeded (cloud-init, exec, network, or VM agent boot gate). |
| **8** | `ASSERTION_FAILED` | A declared data-plane assertion (or post-apply live check) with `severity: error` drifted; the command's mutations, if any, completed. |

Additional `CONFIG_ERROR` (exit 3) cases owned by this spec:

* Conflicting fleet-level targeting: two or more loaded manifests declare different `target:`,
  `remote:`, `provider:` or `project:` values (§5).
* Recipe plan errors (§4.2): a declared recipe file is missing/unreadable, malformed, or two
  recipes of one instance collide on the same `user.lxm.recipe.<id>.hash` key.
* Host-route declaration errors: an invalid/unresolvable route member, a member that resolves to
  the same host as another member, a reserved `host_routes.proto` tag, a duplicate/conflicting
  `(member, destination)` declaration, a route outside the explicit `host_routes.members:` scope,
  and a foreign route on a declared destination without `override: true` ("refusing to hijack a
  foreign route").

Host-route transport and kernel failures (permission/CAP_NET_ADMIN, missing `ip`/iproute2,
`ssh` BatchMode auth or known_hosts failure, a post-apply FIB verification that the declared route
did not take effect) are exit `4` (`PROVIDER_ERROR`). A route-only apply is therefore
machine-distinguishable from a declaration error.

Ports-specific `CONFIG_ERROR` (exit 3) cases: duplicate listener across instances (wildcard deltas
included), unmarked `proxy-<name>` ownership collision, invalid/non-canonical endpoint, NAT
policy violations, VM without `nat: true`, and NAT on a non-bridged/routed NIC (OVN, macvlan, physical, sriov). See
[`PORTS-SPEC.md`](PORTS-SPEC.md) §13.

Sockets-specific `CONFIG_ERROR` (exit 3) cases: invalid Unix endpoint (relative/non-clean/abstract/
overlong/non-`unix:` scheme), duplicate socket name, duplicate host-side socket path across the
fleet, duplicate instance-side listen path within one instance, invalid `bind`/`uid`/`gid`/`mode`,
`sockets:` on a virtual machine, NIC/device-name collision, and unmarked `socket-<name>` ownership
collision. A daemon that lacks the `proxy_unix` (or `proxy_unix_dac_properties`) extension fails
with exit 4. See [`SOCKETS-SPEC.md`](SOCKETS-SPEC.md) §14.

---

## 4. Command Reference

### 4.1 `lxm init`
Initializes starter `_base.yaml` and `config/dev.yaml` manifests in the target directory.

```bash
lxm init [target_dir] [flags]
```
* **Arguments**: Optional target directory path (default: `.`).
* **Flags**: `--force` (global): overwrite existing `_base.yaml`/`config/dev.yaml` files.
* **Exit Codes**: `0` (success), `2` (target files exist without `--force`).

### 4.2 `lxm plan`
Computes and previews the deterministic reconciliation plan comparing manifests against live
provider state.

```bash
lxm plan <file|dir> [--name N] [--prune] [--format json|text]
```
* **Arguments**: Exactly 1 argument specifying a manifest file or directory path.
* **Flags**:
  * `--name`: Filter instance name by pattern.
  * `--prune`: Include delete steps for orphaned instances in directory targets.
  * `--format`: Output format (`text` or `json`).
  * `--offline` (issues #71): compute the preview from manifests only; no provider is contacted and
    the plan is marked `plan.offline: true`.
  * `--force` (global): preview the forced recipe re-run that `apply --force` would execute; every
    declared recipe is marked `run_recipe` with `reason: force` (forget/reorder actions untouched)
    and `summary_details.recipes_to_run` counts the previewed runs.
* **Exit Codes**: `0` (success), `2` (single-file `--prune`, usage error, or a declared
  provider/remote/target/project that cannot be resolved), `3` (config error, conflicting fleet
  targeting, missing/unreadable recipe file, recipe key collision), `4` (provider extension gate
  failure, no provider reachable without `--offline`, or a reached provider that cannot return live
  state), `5` (empty match or missing file).

**Live state is fail-closed (issue #71).** Once a provider connection exists, a failure to read the
live instance inventory, image-alias inventory or a referenced storage pool is
`PROVIDER_ERROR` (exit `4`) — a half-read fleet is never planned as “everything is create”. With no
declared targeting (`--remote/--provider/--project/--target`, manifest targeting, `LXM_REMOTE`/
`LXM_PROVIDER`/`LXM_PROJECT`/`LXM_TARGET`, or a non-local default remote in `remotes.yaml`) an
unreachable daemon is also exit `4` with a hint to pass `--offline`; the explicit `--offline`
preview remains available and is marked `plan.offline` with a deterministic warning.

**Plan digest (issue #71).** `plan`/`diff` print `Plan SHA-256: <hex>` as the final text line and
expose `plan.sha256` in JSON. The digest covers every executable plane (instance/network/OVS/route
steps and their payloads) plus `plan.targeting`/`plan.force`, and excludes volatile fields (`etag`,
`config_base_dir`, warnings/checks, `wait`/`wait_policy`, recipe-preview annotations) as documented
in [`SPEC_RESULT.md`](SPEC_RESULT.md) §2. `lxm apply --expect-plan-sha256 <hex>` binds a reviewed
plan to the apply that executes it.

**Power transitions (issue #69).** When a running container's restart-required `config:` key changes,
the step carries `power_transition: "restart"`, the text plan prints a `Transitions:` block, and a
warning names the keys; apply performs stop → PUT → start. A daemon-recorded pending idmap change
(`volatile.idmap.next != volatile.idmap.current`) with a converged config produces a warning instead
(lxm never restarts an otherwise noop instance). See `SPEC_MANIFEST.md` §config for the key table.

**Summary line.** The headline folds **every executable reconciliation plane** — instance steps,
network steps (`vswitches:`/`network_policy:`), raw-OVS steps (`ovs:`), and fleet host-route steps
(`host_routes:` / member-homed vswitch segments) — into the seven v1 counters (see
[`SPEC_RESULT.md`](SPEC_RESULT.md) §2 for the exact mapping):

```
Plan: <C> to create, <U> to update, <R> to recreate, <D> to delete[, <S> to start][, <T> to stop], <N> noop across <M> manifest(s)
```

`to start` / `to stop` clauses are printed **only when non-zero**, so a plan without power
transitions keeps the pre-#47 line byte-for-byte. `M` is the number of selected manifests, not the
number of instances. Observations (`noop` steps, raw-OVS steps with `changed: false`, host-route
`check_route` steps) are counted as `noop`, never as changes. Static `checks` are advisory and are
never counted. Host-route folding is `create_route`→`create`, `update_route`→`update`,
`delete_route`→`delete`, `check_route`→`noop`.

Example (instance create + 4 network steps):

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

**Mount-source validation (issue #53).** A mount source is relative to the member that runs the
instance. `plan`/`apply` validate it locally only when placement is provably this machine: a
standalone local untargeted daemon, or a targeted invocation whose target equals the local daemon's
own member identity (verified through an untargeted identity probe). For a remote provider
endpoint, a target on another member, or a scheduler-placed instance the source is not stat'ed here
and an **unverified mount** warning naming the source and the placement reason joins the aggregate
warning set. A local missing source stays `CONFIG_ERROR` (exit 3). `status: absent` instances skip
the check; only instance-lifecycle commands validate placement (`lxm compile`, `verify`, `ovs` are
structural-only).

**Mount volumes and shared-writable warning (issues #60, #59).** `volumes:` entries are resolved
into ordinary mounts during load; a volume whose `scope:` is not in the instance's `groups:` is a
`CONFIG_ERROR` (exit 3), as is an unknown volume or a literal mount under another tenant's
registered scoped volume root. Across the selected instances, two or more read-write mounts of the
same source add a deterministic aggregate warning (`instances a, b mount "…" read-write; concurrent
writes are not coordinated by the filesystem`); read-only sharing is silent. Provider `devices:`
(issue #59) appear as `devices[<name>]` diffs and are in-place updates, never re-creates; a device
add/change/removal contributes an `update` step. The provider still validates host-device existence
and type on the member. Explicit provider `config:` keys (the `security.nesting` enabler) appear as
`config[<key>]` diffs and are reconciled in place through the `user.lxm.config.keys` ownership
marker; lxm-managed/reserved keys are rejected with exit 3.

**Shadowed mount destinations (issue #63, containers only).** When a mount `path` is equal to or
under a directory the container init commonly mounts as tmpfs (`/run`, `/var/run`, `/run/lock`, `/var/lock`, `/dev`, `/dev/shm`,
`/dev/pts`, `/proc`, `/sys`, `/tmp`), `plan`/`apply` emit an advisory warning: the device is valid but
the later tmpfs may shadow it, making the path (and credentials) unreachable while every diagnostic
still looks healthy. Warning only, exit 0; `--quiet-warnings` hides text but keeps JSON warnings.
`status: absent` does not warn; `devices:` are unaffected, and VM shares (mounted by the guest agent
after boot) are not flagged.

**Text section order.** The plan body is deterministic: headline, `Recipes:`, `Network:`, inline raw
OVS steps, inline `Host routes:`, then the aggregate `Warning:` block (stderr) and `Checks:`. Each
section is omitted when its plane is empty. Inline step warnings are printed under their owning
line and removed from the aggregate block, so they appear once; `--quiet-warnings` suppresses both
forms in text mode while the JSON `warnings` array keeps them.

**Recipe section.** Instance-level recipe drift never changes the owning `Step.Action` (that would
trigger a spurious config PUT and misreport an update). Instead the plan prints a `Recipes:` section
after the headline whenever any instance declares or forgets a recipe:

```
Recipes: <R> to run, <U> unchanged[, <F> to forget]
  run_recipe <name> on <instance> (new|changed <old8>→<new8>|rerun: always|force|create|recreate|order)
  reorder_recipes <name> on <instance> (order)
  forget_recipe <name> on <instance> (removed)
```

`run_recipe` and `reorder_recipes` both count toward `to run`. The same information is machine
readable as `plan.steps[].recipes[]` and `plan.summary_details.recipes_to_run` (§4.2 JSON below; see
[`SPEC_RESULT.md`](SPEC_RESULT.md) §2). `--format json` additionally carries, per instance step,
`recipes[]` with `name`, `path`, `run_as`, `key`, `action` (`run_recipe`/`noop_recipe`/
`reorder_recipes`/`forget_recipe`), `reason`, `hash` (desired `v2:<hex>` digest), `stored_hash`
(live digest, omitted when absent), `changed`, and `rerun_always`.

Final recipe decision rules (plan and apply share one implementation):

* **Relative order only.** A `reorder_recipes` action means "the relative order of the recipe hash
  keys common to the stored and declared lists changed"; every declared recipe is re-run in the new
  order. Adding a recipe plans `run_recipe ... (new)` only for the added recipe; removing one plans
  `forget_recipe ... (removed)` only — survivors do not re-run.
* **`reason: new` is also a retry.** A selected recipe whose previous run failed, was interrupted,
  or was deferred on a stopped/recreated guest has its stored digest cleared, so the next plan
  reports `(new)` even though the recipe is not literally new. The plan cannot distinguish the two
  and never claims `(changed)` without a baseline digest.
* **Stopped/deferred work is plan-visible.** A step that stops the guest still lists its predicted
  recipe runs; `apply` warns `<type> "<name>" is not running after the planned stop; skipping N
  recipe(s)` (or `is not running; skipping …` for an already-stopped guest) and writes no digest or
  order key, so the work is retried after start.
* `lxm plan --force` previews the forced re-run as `run_recipe ... (force)`; `forget_recipe` and
  `reorder_recipes` actions keep their own action/reason.

**JSON additions.** `plan.summary` keeps exactly the seven v1 keys with the folded values.
`plan.summary_details` is **additive** and emitted only when the plan has a network plane, a raw-OVS
plane, or recipe work:

```json
"summary_details": {
  "instances": {"create": 9, "update": 0, "recreate": 0, "delete": 0, "start": 0, "stop": 0, "noop": 1},
  "network":   {"create": 4, "update": 0, "recreate": 0, "delete": 0, "start": 0, "stop": 0, "noop": 0},
  "recipes_to_run": 2
}
```

(An `ovs` plane, when declared, appears with the same seven counters; see
[`SPEC_RESULT.md`](SPEC_RESULT.md) §2. A route plane appears as `summary_details.routes` and
`plan.route_steps`; `apply` additionally reports `route_results` — see §4.22.)

**Host routes section.** Fleets that declare `host_routes:` (or member-homed vswitch segments)
print an inline section after the OVS section:

```
Host routes: <N> step(s) on members <scope>
  * create_route 10.99.13.0/24 on lab via 10.30.1.107
  * update_route 10.99.11.0/24 on node2 via 10.30.1.149 metric 100
      via: 10.30.1.148 -> 10.30.1.149
  - check_route 10.99.12.0/24 on node2 via 10.30.1.148 — already routed by an unmanaged route (proto dhcp via 10.30.1.148) — left alone
```

* `*` marks a changed step (create/update/delete); `-` marks an observation (`check_route`), which
  is never executed.
* The observation scope is always rendered: `<scope>` is the comma-separated bounded member set
  whose FIB this fleet owns (explicit `host_routes.members:`, or the declared/derived route members
  plus the home member of every declared member-homed vswitch), or `(none)` for an enabled block
  with an empty scope. A nil (disabled) route plane prints no section at all.
* Each step line carries the destination, member, next hop (`via`), optional `dev`, optional pinned
  `metric`, a summary after ` — `, and `(derived from vswitch:<name>)` for a route generated by a
  member-homed vswitch segment.
* Step warnings (foreign-route override, orphaned-managed-route deletion, unexpected route shape)
  print inline as `      warning: …` and are de-duplicated from the aggregate block.

See [`SPEC_RESULT.md`](SPEC_RESULT.md) §2 for the plane → counter mapping and the
`results[].recipes_run`/`recipes_skipped` apply fields; `docs/reference/cli.md` mirrors this text.
* **Published ports**: diffs appear as `ports[<name>]` (add/remove) and
  `ports[<name>].listen|connect|proto|nat` (change); an anomalous marker-carrying device under a
  non-`proxy-<name>` name is retired with `devices[<device>]`; create payloads include the
  `proxy-*` devices.
  Non-loopback/wildcard listens, profile-shadowed proxies, and listener handoffs produce warnings.
  Offline plans cannot detect an unmarked device collision (apply always can).
* **Unix sockets**: diffs appear as `sockets[<name>]` (add/remove) and
  `sockets[<name>].listen|connect|bind|uid|gid|mode` (change); create/update payloads include the
  `socket-*` devices. `bind: host` host-local exposure, non-canonical managed-device repair,
  profile-shadowed socket devices and host-side listener handoffs produce warnings. A missing
  `proxy_unix`/`proxy_unix_dac_properties` daemon capability is exit 4; offline plans skip that
  gate.

### 4.3 `lxm apply`
Computes the reconciliation plan and applies required mutations against the provider daemon.

```bash
lxm apply <file|dir> [--name N] [--rename-to NAME] [--prune] [--no-start] [--jobs N]
```
* **Arguments**: Exactly 1 argument specifying a manifest file or directory path.
* **Flags**:
  * `--name`: Filter instance name by pattern.
  * `--rename-to`: Override instance target name (single-file targets only).
  * `--prune`: Garbage-collect orphaned managed instances (directory targets only; exit `2` on single-file).
  * `--no-start`: Do not start stopped instances after applying updates. It does **not** suppress a
    restart-required restart: a running container whose restart-required `config:` key changes is
    still stopped and started (the config change only takes effect on restart).
  * `--jobs`: Number of concurrent instance operations (default 5).
  * `--expect-plan-sha256 <hex>` (issue #71): abort with `PROVIDER_ERROR` (exit `4`) before any
    mutation unless the freshly computed plan's digest equals the reviewed one; a malformed digest
    is `USAGE_ERROR` (exit `2`). The digest is printed/`plan.sha256`-carried by `plan`/`diff`.
    `plan.targeting` and `plan.force` are hashed: review a forced apply with `plan --force` (a plain
    plan's digest is rejected by `apply --force`), and `--expect-plan-sha256` is refused together
    with `--no-start` (exit `2`) because a reviewed plan cannot express the post-apply power
    suppression. `--rename-to` is apply-only and likewise cannot be bound.
  * `--yes`/`-y`, `--auto-approve`: approve a destructive plan without the interactive gate.

**Mount-source validation (issue #53).** Mount sources are member-relative. `apply` validates them
locally only when placement is provably this machine (standalone local untargeted daemon, or a
target that the local daemon confirms is its own member via an untargeted identity probe);
otherwise it prints an unverified-mount warning and lets the provider reject a missing path at
create. On an apply failure, deferred plan/report warnings are printed before the error, and a
create/update/recreate failure on a step carrying `mount<N>` host mounts is annotated with the
member-relative source paths. A local missing source is `CONFIG_ERROR` (exit 3). See
`SPEC_MANIFEST.md` §4.2.

**Volumes/devices (issues #60, #59).** Volume references are resolved during load and apply the
registry policy; scope violations are `CONFIG_ERROR` (exit 3) before any mutation. Device
add/change/remove is a normal in-place update (no restart/recreate planned); the provider validates
host-device existence/type on the member and its error is surfaced in the apply result.

**Apply headline.** After the executor finishes (or predicts, in a dry run), `apply` prints exactly
one summary line. It counts *instance step outcomes* — not plan steps, not manifests — so a plan
that is partly noop reports both numbers:

```
Applied <C> change(s) across <M> instance(s); <K> unchanged[; <N> network step(s)][; <H> host-route step(s)][; <R> recipe(s) run]
Dry-run: <C> change(s) would apply across <M> instance(s); <K> unchanged[; <N> network step(s)][; <H> host-route step(s)][; <R> recipe(s) would run]
```

* `<C>` = result items with `changed: true`. A recipe-only run on an otherwise converged instance
  sets its result `changed: true` (real work happened), even though no plan counter moved.
  Fleet-scoped changed host-route results are folded into `<C>` as well, so a route-only apply does
  not report `0 change(s)`; in a dry run, pending **changed** route steps are counted as changes
  (route observations are not).
* `<M>` = number of **distinct** instance names in the results (never the manifest count).
* `<K>` = result items with `changed: false`.
* `; <N> network step(s)` when at least one network result exists (executed, or predicted in a dry
  run); the count is the number of `network_results` items, not an action tally.
* `; <H> host-route step(s)` when the plan contains any host-route step (changed or observation);
  the count is the number of `plan.route_steps` entries, matching the plan section's `N`. It is
  appended only when non-zero and after the network suffix.
* `; <R> recipe(s) run` when at least one recipe executed; in a dry run the same prediction reads
  `recipe(s) would run`.
* A dry run is prefixed `Dry-run:` and never says `Applied`.

```text
$ lxm apply config/dev.yaml
Applied 1 change(s) across 1 instance(s); 0 unchanged; 2 network step(s); 1 recipe(s) run
$ lxm apply config/dev.yaml          # converged
Applied 0 change(s) across 1 instance(s); 1 unchanged

$ lxm apply config/route-fleet.yaml  # host-route plane
Applied 1 change(s) across 1 instance(s); 1 unchanged; 1 host-route step(s)
$ lxm apply config/route-fleet.yaml --dry-run
Dry-run: 1 change(s) would apply across 1 instance(s); 1 unchanged; 1 host-route step(s)
```

**`--force` (both meanings).** `--force` re-runs every declared recipe regardless of its stored
digest, and it is also the gate that permits a destructive `recreate`/rebuild when the instance has
snapshots (`rebuild: WARNING — all instance snapshots will be permanently destroyed (requires
--force)`; `recreate fallback requires --force`). One flag, two safety rails: plan first
(`lxm plan --force` previews the recipe half).
* **Published ports**: same plan surface as `lxm plan`. Listener handoffs are warned about but not
  ordered; Phase-2 instance steps run concurrently, so use `--jobs 1` when a listener is expected to
  move between instances in one apply, or re-run apply if the claim races.
* **Unix sockets**: same plan surface as `lxm plan`; socket devices are hotpluggable, so a
  socket-only change is an online update with no restart. A `bind: host` host-side listener handoff
  is warned about but not ordered (use `--jobs 1` or re-run apply if the claim races).
* **Host routes**: the route phase runs after the pre-instance network phase and before any instance
  mutation. Configuration/foreign-route conflicts exit `3`; transport/permission failures and a
  failed post-apply FIB verification exit `4`, and the apply aborts before the instance phase.
  `--format json` adds the additive `route_results` array (§4.22).
* **Destructive gate**: the interactive confirmation counts instance deletes/recreates, network
  `delete_vswitch` steps, raw-OVS `delete_bridge` steps, and host-route `delete_route` steps. The
  prompt lists each kind, e.g. `Plan will delete 1 object(s) and delete 2 host route(s). Apply this
  plan? [y/N]: `. Route deletions are gated because removing a connected route is not restorable by
  a later apply.

### 4.4 `lxm diff`
**Mount sources (issue #53).** `diff` uses the same placement-aware mount validation as `plan`:
it stats the source only when placement is provably this machine and emits an unverified-mount
warning otherwise. Local missing sources remain `CONFIG_ERROR` (exit 3). Volume references are
resolved during load and scope violations are exit 3; device changes appear as `devices[<name>]`
diffs. The fleet-wide shared-writable warning needs more than one instance, so `diff` does not
emit it.

Previews the reconciliation plan for a single target instance against a specific manifest file.

```bash
lxm diff <config-file> <instance> [flags]
```
* **Arguments**: Exactly 2 arguments: the manifest file path and instance name.
* **Flags**: `--offline` (issue #71, see `plan`); `diff` also prints `Plan SHA-256:` and a
  `Transitions:` block, and fails closed on live-state read errors exactly like `plan`.
  The `diff` digest covers the **single-instance plane only** (it is not the fleet plan), so it is
  only accepted by `apply --expect-plan-sha256` when the apply plan is exactly that instance; use
  `plan` for the review→apply binding. `apply`-only inputs that change post-apply behaviour outside
  the plan (`--rename-to`, `--no-start`) are rejected or cannot match — documented in §4.3.
* **Text output**: `Diff for instance <name> (action: <action>, changed: <bool>):` followed by one
  `  - <field>: old=<old> -> new=<new>` line per field diff, then the same `Recipes:` section as
  `plan` — printed even when the instance action is `noop`, because recipe drift is deliberately
  invisible in `Step.Action` (issue #48). Device diffs render `devices[<name>]` with the provider
  view (`unix-char kvm path=/dev/kvm source=/dev/kvm uid=0 required=false`), never Go pointer
  addresses; JSON diff values use lowercase device fields. Explicit config diffs render
  `config[<key>]` (and the internal ownership claim as `config[<key>].owned`). Shadowed-mount
warnings (issue #63) are printed in text `diff` as well as carried in the JSON `warnings` array;
text diff prints the same aggregate plan warnings JSON already carries (raw.qemu, ports/sockets,
shadowed mounts).
* **Published ports**: port diffs use the same `ports[...]` field names; add/remove values render
  as `tcp 127.0.0.1:8080 -> 127.0.0.1:80 (nat)`.
* **Unix sockets**: diffs use `sockets[...]` field names; add/remove values render via
  `SocketConfig.String()` as `unix:/run/a.sock -> unix:/run/b.sock (bind=instance, uid=1000,
  gid=1000, mode=0660)`, and a field change renders e.g. `sockets[broker].mode: old=0600 ->
  new=0660`.

### 4.5 `lxm list`
Displays managed fleet inventory, live instance status, IP addresses, groups, and base images.

```bash
lxm list [--name N] [--format json|text]
```
* **Text output**: `NAME`, `TYPE`, `STATUS`, `MANAGED`, `GROUPS`, `IMAGE`, `IP`, `PORTS`,
  `SOCKETS`. `TYPE` is the live instance type (`container` / `virtual-machine`).
* **JSON output**: every `results[]` item carries the additive `type` field alongside the stable
  v1 `container` key (which keeps the instance name for compatibility), and the additive
  `addresses[]` array (`family`, `address`, `prefix?`, `interface?`, `scope?`; issue #54) when the
  instance has a non-loopback address. The text `IP` column is the IPv4-only presentation of the
  same data.
* **Published ports**: text output gains a `PORTS` column (managed publishers only, e.g.
  `127.0.0.1:8080->127.0.0.1:80`; UDP is `udp:`-prefixed, NAT suffixed ` (nat)`; `-` when none).
  JSON `results[].published_ports[]` is an additive `lxm/result/v1` field.
* **Unix sockets**: text output gains a `SOCKETS` column (managed sockets only, e.g.
  `unix:/run/a.sock->unix:/run/b.sock`; ` (instance)` is appended for `bind: instance`, entries are
  comma-separated, `-` when none). JSON `results[].published_sockets[]` is additive.

### 4.6 `lxm status`
Displays detailed operational status, device mounts, networks, and recipe execution trails for an
instance.

```bash
lxm status <name> [flags]
```
* **Arguments**: Exactly 1 argument specifying the target instance name.
* **Text header**: the first two lines are `Instance:` (the name) and `Type:` (the live type), then
  `Status:`, `Architecture:`, `IP Address:`, `Managed:`, `Groups:`. The `Recipe Hash Trail:` block
  lists the stored `user.lxm.recipe.*.hash` digests.
* **JSON output**: `results[0]` carries the additive `type` field alongside the stable `container`
  key and the additive `addresses[]` array (issue #54) for every non-loopback address (IPv4 and
  IPv6, with `prefix`/`interface`/`scope`). The `IP Address:` line is the primary IPv4 derived from
  the same data; an address read failure is reported as a warning and leaves the array empty.
* **Published ports**: text gains a `Published Ports:` block listing managed and foreign proxy
  devices (`<name>: <proto> <listen> -> <connect> (managed|foreign)`); JSON
  `results[].published_ports[]` is additive.
* **Unix sockets**: text gains a `Unix Sockets:` block listing managed and foreign Unix proxy
  devices (`<name>: <listen> -> <connect> (bind=<host|instance>[, uid=…, gid=…, mode=…],
  <managed|foreign>)`) or `(none)`; JSON `results[].published_sockets[]` is additive.

### 4.7 `lxm compile`
Compiles and migrates legacy v1 manifests to the `lxm/config/v2` schema format.

```bash
lxm compile <target> [--in-place]
```
* **Flags**: `--in-place`: Atomically rewrite source files with compiled v2 manifests.

### 4.8 `lxm doctor`
Performs environment diagnostic checks (provider-aware socket reachability, provider host group
membership, network-ACL/OVN/OVS capability probes, kernel idmapped mounts, KVM access, manifest
schema migration status, and the Incus 6.0.x/Linux 7.0+ AppArmor advisory — issue #73).

```bash
lxm doctor [target_dir] [--skip-remote] [--format json|text]
```
* **Flags**: `--skip-remote`: Skip remote/provider reachability checks.
* **Provider-aware output**: the socket line names the connected provider (`[OK] Incus socket
  reachable` / `[OK] LXD socket reachable`); the host group check uses `incus-admin` on Incus and
  `lxd` on LXD, and reports `[SKIP]` with the reason for remote endpoints or unknown provider
  types instead of a wrong warning.
* **AppArmor advisory (issue #73)**: when the connected provider is Incus `6.0.x`, the daemon host
  kernel is Linux `>= 7.0`, and AppArmor is enabled locally, doctor emits `[WARN] Incus 6.0.x on
  Linux 7.0+ AppArmor label stacking` with the scoped `config.raw.apparmor` mitigation
  (`signal peer=@{profile_name}//&unconfined`, `ptrace (read) peer=@{profile_name}//&unconfined`)
  (`target_dir` is still used by the other checks). On a remote
  endpoint the AppArmor state is unknowable, so the same version/kernel combination is reported as
  `[INFO]`; LXD, kernels `< 7.0`, disallowed AppArmor, and fixed Incus versions are silent.
* **Machine interface**: exit stays `0` (advisory). `--format json` emits the additive
  `checks[]` (`{status, message}`) and `warnings[]` arrays while text keeps the historical
  `[OK]/[WARN]/[SKIP]/[INFO]` lines.

### 4.9 `lxm shell` (Interactive Carve-Out)
Opens an interactive TTY shell session inside a live instance via native provider websocket streaming.

```bash
lxm shell <name> [--run-as USER]
```
* **Flags**: `--run-as`: Target user account inside the instance (default: `root`).
* **Carve-Out Rule**: Passing `--format json` to `lxm shell` is explicitly rejected with **exit code 2**.

### 4.10 `lxm ssh` (Interactive Carve-Out)
Establishes an OpenSSH connection to an instance using tool-managed `known_hosts` key verification.

```bash
lxm ssh <name> [ssh_args...]
```
* **Security & Options**: Host keys are registered on first connect via `ssh-keyscan` under advisory file lock (`syscall.Flock`). Options disabling verification (`-o StrictHostKeyChecking=no`, `-o UserKnownHostsFile=/dev/null`) trigger a security warning.
* **Carve-Out Rule**: Passing `--format json` to `lxm ssh` is explicitly rejected with **exit code 2**.

### 4.11 `lxm snapshot`
Manages instance snapshots (create, delete, list, gc). The operation is selected by the first
positional word; the command itself has no cobra subcommands.

```bash
lxm snapshot create <name> <snapshot>
lxm snapshot delete <name> <snapshot>
lxm snapshot list <name>
lxm snapshot gc [name] [--older-than DURATION] [--prefix PREFIX]
```
`--delete NAME` deletes a named snapshot; `--gc` prunes snapshots matching `--prefix` (default
`user.lxm.snap.`) older than `--older-than`.

### 4.12 `lxm rollback`
Rolls back an instance to a named snapshot.

```bash
lxm rollback <name> <snapshot> [flags]
```

### 4.13 `lxm run` & `lxm script`
Executes a local script file across an instance or fleet directory (`run`), or inside a single
instance (`script`).

```bash
lxm run <target> <script> [--run-as USER] [--env KEY=VAL]
lxm script <name> <path> [user] [--run-as USER] [--env KEY=VAL]
```
* **Arguments**:
  * `run`: Exactly 2 arguments (`target` instance or fleet directory, and `script`).
  * `script`: 2 to 3 arguments (`name`, `path`, and optional positional `user`).
* **Flags**: `--run-as USER` (default: `root`), `--env KEY=VAL` (repeatable environment variables
  map; values keep their commas — the flag is not CSV-split, issue #68).
* **Delivery & output (issue #68)**: the script body is pushed to a mode-0700 temporary file inside
  the guest owned by the target user and executed as `/bin/bash -l <file>`; it is removed on every
  exit path. The guest command line carries only the temporary path (no `MAX_ARG_STRLEN` limit — a
  200 KiB script runs — and no script text in `/proc/<pid>/cmdline`), and the script's stdin keeps
  the pre-existing EOF behaviour. `--format json` populates one `results[]` entry per instance with
  the additive `stdout`, `stderr` and `command_exit_code` fields, including on failure; text mode
  streams stdout as before. Output is not truncated. Exit codes: `0` success, `2` usage,
  `3` invalid `--env`, `5` target not found, `6` script/exec failure.

### 4.14 `lxm completion`
Generates shell autocompletion scripts for `bash`, `zsh`, `fish`, or `powershell`.

```bash
lxm completion <bash|zsh|fish|powershell>
```

### 4.15 `lxm include` (Stub Command)
Adds an include directive to all configs in a target directory (registered stub command).

```bash
lxm include <config_dir> <include_file>
```

### 4.16 `lxm remote`
Manages remote Incus and LXD daemon endpoints, trust token enrollment, and client mTLS credentials:

```bash
# List configured remotes (one lxm/result/v1 document in JSON mode — issue #70)
lxm remote list [--format json|text]

# Add a remote endpoint and enroll client mTLS certificate via trust token
lxm remote add <name> <address> [--token TOKEN] [--provider incus|lxd] [--project PROJECT]
                              [--server-fingerprint SHA256] [--accept-certificate|-y] [--insecure]
                              [--per-remote-cert] [--client-cert PATH --client-key PATH]
                              [--cert-validity 365d]

# Remove a remote configuration
lxm remote remove <name>

# Switch default remote
lxm remote set-default <name>

# Set default project for remote
lxm remote set-project <name> <project>

# Inspect client-certificate expiry and rotate a per-remote credential
lxm remote cert-status [name]
lxm remote rotate-cert <name> --force [--cert-validity 365d]
```

**Trust and credentials (issue #74).**
* An HTTPS `remote add` must make an explicit trust decision: interactive `yes/no`, a pinned
  `--server-fingerprint` (plain or colon-separated SHA-256; mismatch is `PROVIDER_ERROR` exit `4`
  and nothing is saved), `--accept-certificate`, or `--insecure`. Non-interactive invocations
  without one of those flags **fail closed** (`USAGE_ERROR` exit `2`); UNIX-socket remotes are
  unaffected.
* `--insecure` cannot be combined with pinning/accepting, nor with `--token`
  (`USAGE_ERROR`): a trust token must never travel over an unverified TLS connection.
* The client certificate defaults to the shared `~/.config/lxm/client.{crt,key}` pair.
  `--per-remote-cert` generates a dedicated 0600 ECDSA pair under `<config>/certs/<name>.{crt,key}`
  (remote names are validated — no path traversal); `--client-cert/--client-key` reuse an existing
  pair, and `--cert-validity` bounds generated lifetimes to 1–3650 days. The resolver uses the
  per-remote pair when configured and refuses a key readable by group/other.
* `remote cert-status` reports expiry per remote (text and additive
  `remote_certificates[]` JSON; expiry is advisory, exit `0`). `remote rotate-cert` performs safe
  two-phase rotation: the still-trusted old pair enrolls the replacement on the server, copying
  `restricted`/`projects`/`name` so a restricted credential cannot silently become full-admin; only
  then are the local files swapped, keeping `.bak.<unixts>` copies. It requires `--force` because it
  replaces credential files, and validates the generated pair before enrolling/swapping. Remotes
  using the shared pair are refused (rotating it would break every remote that shares it) — re-add
  with `--per-remote-cert`. Rotation does **not** revoke the old certificate on the server: the
  command prints the old fingerprint to remove, and `remote remove` leaves local key material in
  place (it never deletes certificates). The server must trust the new certificate.
* `remote list`/`add`/`remove`/`set-default`/`set-project` emit exactly one JSON document in JSON
  mode (mutations report a `results[]` entry instead of human text).

### 4.17 `lxm disk`
Manages storage disks and custom volumes:

```bash
lxm disk gc [file|dir]
```
Garbage-collects unreferenced lxm-managed storage volumes (`user.lxm.managed=true`).

### 4.18 `lxm vswitch`
Manages virtual switches and network ACLs:

```bash
lxm vswitch gc [file|dir]
```
Garbage-collects orphaned lxm-managed network ACLs (`lxm-<name>`) that no active vswitch
declaration references. It does **not** delete networks: `plan`/`apply` never delete a network
whose declaration was removed (they warn instead — see the warnings contract in
[`SPEC_RESULT.md`](SPEC_RESULT.md) and [`NETWORK-SPEC.md`](NETWORK-SPEC.md) §8.2).

### 4.19 `lxm image`
Inspects and seeds the provider's local image store ([`IMAGE-SPEC.md`](IMAGE-SPEC.md) §8):

```bash
lxm image list [flags]
lxm image import <remote:alias> [--alias NAME] [--type container|virtual-machine] [--remote-url URL]
lxm image publish <instance> [--alias NAME]... [--replace-alias] [--description TEXT]
                            [--property KEY=VALUE]... [--compression none|gzip|xz|zstd]
                            [--stop|--force-stop]
lxm image delete <fingerprint|prefix|alias> [--force]
```

`image publish` (issue #66) publishes a stopped instance by fingerprint **first** and writes aliases
only afterwards, so a failed publish never deletes or repoints the previous alias; `--alias` is
repeatable, an existing alias requires `--replace-alias`, and repointing preserves its description
unless `--description` is given. `--description` is stored as the image property `description`
(providers have no image description field). `--stop`/`--force-stop` stop a running instance before
publishing and leave it stopped. Publishing an unchanged stopped instance twice is idempotent when
the daemon reproduces the fingerprint (`changed:false`); the fingerprint is content+metadata-derived,
so `--property`/`--description`/`--compression` and provider-side metadata can produce a new
fingerprint (`changed:true`). Only the alias set never participates in the fingerprint.
`image delete` resolves a full fingerprint, a unique fingerprint prefix, an alias, or a `local:`
reference; images with aliases or used as an instance base image require `--force` and the command
reports every alias that disappears with them. Both commands support `--dry-run`; JSON stays a
single document and publish/deletes populate `images[]` and `results[]`.

See [`IMAGE-SPEC.md`](IMAGE-SPEC.md) §2.6 for the full contract.
`image list` emits the additive `images` envelope array; `image import` pulls one simplestreams
remote image into the provider-local store so airgapped clusters can use
`image: local:<fingerprint|alias>`. Exit codes: `0` success, `3` non-remote/unknown remote,
`4` pull failure.

### 4.20 `lxm verify`
Evaluates declared data-plane assertions without applying manifests:

```bash
lxm verify <file|dir> [--static-only] [--skip-static]
```
Static topology checks are advisory (`WARN`) and run from the manifests alone; live probes run
inside the declared instances through the provider exec API. A skip is reported with its reason and
never counted as a pass. Exit codes: `0` all error-severity checks pass, `3` config error (including
conflicting fleet targeting), `4` provider error, `8` (`ASSERTION_FAILED`) at least one
`severity: error` assertion drifts. See [`ROUTING-SPEC.md`](ROUTING-SPEC.md) §5.

### 4.21 `lxm ovs`
Inspects raw Open vSwitch state that lxm owns (read-only; apply happens through `lxm apply`):

```bash
lxm ovs plan <file|dir> [--hosts NAME=TARGET]
lxm ovs status [--hosts NAME=TARGET]
```
See [`OVS-SPEC.md`](OVS-SPEC.md) §9.

### 4.22 Host routes & member-homed segments (surface on `plan`/`apply`)
There is no dedicated `route` command: fleet host routes are reconciled by `plan`/`apply` exactly
like the other infrastructure planes (issue #46), and member-homed vswitch segments derive their
routes from the network declaration (issue #45). See
[`ROUTES-SPEC.md`](ROUTES-SPEC.md) for the feature contract and
[`docs/howto/manage-host-routes.md`](docs/howto/manage-host-routes.md) for the task guide.

* **Authoring.** Top-level `hosts:` declares the host transport registry
  (`local` or `ssh://[user@]host[:port]`); top-level `host_routes:` declares `proto` (default 88),
  an optional explicit `members:` ownership scope, and `entries:` of
  `{member, destination, via, metric?, device?, override?}`. A `vswitches[]` entry may declare
  `member:` (home cluster member) and `via:` (underlay next hop); lxm derives override routes for
  that subnet on every other cluster member.
  `hosts:` is shared with raw OVS (whose `ovs.hosts:` remains the OVS-local form and is a
  fallback); a key declared with two different targets is exit `3`.
* **Observation scope is bounded and explicit.** The route plane observes exactly the members in
  `host_routes.members:` when declared, otherwise the union of (a) members named by explicit
  entries, (b) derived override-route targets, and (c) the **home member of every declared
  member-homed vswitch**. Home members are in scope even though they carry no derived override
  route: that is what makes re-home detection work without `members:`, and lets a removed
  member-homed segment's stale override be cleaned on a member that is still another segment's
  home. An explicit `members:` list must include every declared/derived route member **and** every
  segment home (exit `3` otherwise). Unrelated `hosts:`/`ovs.hosts:` keys and cluster members are
  never contacted and can never lose routes. Deleting the entire `host_routes:` block disables the
  plane (lxm keeps no hidden state); to clean up the last **explicit** route for a member, keep the
  block with `members: [...]` and an empty/omitted `entries:` list — that cleanup-only form plans
  `delete_route` for every orphaned managed route in scope.
* **Ownership.** Kernel routes have no metadata, so lxm tags the routes it installs with an
  unassigned kernel route protocol (`proto`, default 88) and only ever mutates routes returned by
  `ip route show proto <p>` — plus, with `override: true`, the exact foreign route observed on a
  declared destination. One fleet must use one `proto` value; other lxm fleets or routing daemons
  using the same tag are indistinguishable, so give each fleet that shares hosts its own tag.
* **Conflicts.** A foreign (unmanaged/connected) route on a declared destination is exit `3` unless
  the entry sets `override: true`; an override is real work and prints a plan warning. A route that
  already satisfies the declaration is reported as an observation (`check_route`) and never
  adopted.
* **Text output.** `plan` prints the `Host routes:` section (§4.2) and folds the steps into the
  headline; `apply` appends `; N host-route step(s)` and counts route results in its change count.
  `--format json` adds `plan.route_steps`, `plan.summary_details.routes` and `route_results` to the
  envelope ([`SPEC_RESULT.md`](SPEC_RESULT.md) §"Host-Route Additive Fields").
* **Exit codes.** `plan`/`apply` exit `3` for declaration/foreign-route problems and `4` for
  transport or kernel failures (including a failed post-apply verification). `apply --dry-run`
  performs no host command and emits no `route_results`, but still counts pending route changes.
* **Privilege.** Route commands run through the host transport with **no sudo injection**: lxm must
  run as root (or with `CAP_NET_ADMIN`), and an `ssh://` target must log in as a privileged user
  with `BatchMode=yes` (key auth + known_hosts, no password/prompt).
* **Member-homed caveats.** The Incus/LXD network object is still created cluster-wide (daemon
  contract); the derived routes are what make non-home members forward instead of black-holing.
  Place workloads for the segment on its home member (`target:`); lxm warns when a live instance or
  a manifest `target:` disagrees. Re-homing an existing segment is refused with remediation
  instructions because the connected route destroyed by the previous override is not restored
  automatically.

---

### 4.23 `lxm file`
Transfers one file between the local host and an instance through the provider file API (issue
#67). No `incus`/`lxc` CLI is invoked; `--provider/--remote/--project/--target` apply as for every
other command.

```bash
lxm file push <local-path|-> <instance>:<remote-path> [--mode 0640] [--uid N] [--gid N] [--create-dirs|-p]
lxm file pull <instance>:<remote-path> <local-path|-> [--create-dirs|-p]
```
* **Push**: `<local-path>` `-` reads stdin (spooled to a 0600 host temporary file, removed after).
  `--mode` accepts octal `0000`–`0777` only (setuid/setgid/sticky cannot round-trip through the file
  API); the default is the local file's mode (`0644` for stdin). `--uid/--gid` default `0` and apply
  to newly created files; on providers advertising `instances_files_modify_permissions` (LXD) they
  also apply to an existing file, otherwise a warning says they only apply on create (Incus).
  `-p/--create-dirs` creates missing guest parents through the provider directory API (mode 0755).
  The write overwrites an existing file in place (the file API has no atomic replace).
* **Pull**: directory and symlink pulls are refused (`USAGE_ERROR` exit `2`) with the link target in
  the message. A local destination is written to a temporary file in the destination directory and
  renamed, so an interrupted pull never truncates an existing file; a newly created local file takes
  the guest mode, an existing file keeps its mode. `-` writes only the raw bytes to stdout and is
  rejected together with `--format json` (exit `2`, before any provider read).
* **JSON**: one `results[]` entry `{container, action: pushed|pulled|would-push|would-pull, changed,
  ok, path, size}`. Exit codes: `0` success, `2` usage/local error, `4` provider error or missing
  guest file, `5` instance not found, `1` internal.

---

## 5. Selector Algebra & Targeting Rules

Fleet selection filters instances based on group membership and instance names:

1. **Group Union (OR)**: Multiple `--group` flags or comma-separated lists evaluate as a union (`-g dev,staging` or `-g dev -g staging`).
2. **Group x Name Intersection (AND)**: Combining `--group` and `--name` evaluates as an intersection.
3. **Empty Selector Match**: If selector evaluation matches zero instances, the command exits with **exit code 5** (`TARGET_NOT_FOUND`).

### Fleet-level targeting is one target per invocation

`provider:`, `remote:`, `target:` and `project:` are **fleet-resolution hints, not placement
attributes**. One `lxm` invocation binds exactly one provider, one remote, one cluster member target,
and one project; every manifest loaded by the invocation must agree on each plane it declares. This
is a deliberate constraint of the daemon connection model, not a missing feature:

* The provider driver is resolved once per invocation and shared by every step.
* `target:` selects the cluster member that receives the invocation; it is never a per-instance
  placement control (per-instance placement is not supported).

When two loaded manifests declare different values for a plane, `plan`/`apply`/`diff`/`verify` fail
with **exit code 3** (`CONFIG_ERROR`) before any daemon mutation. The message names both values and
the real workarounds, e.g.:

```
fleet contains conflicting cluster target nodes ("node1", "node2"); one lxm invocation resolves a
single target — reconcile each target separately (one directory per target, or one manifest at a
time), or pass --target to override every manifest for this run
```

The same message shape is used for `remote targets` (`--remote`), `provider targets` (`--provider`),
and `project targets` (`--project`). Workarounds, in preference order:

1. **One directory per target.** Split the fleet into per-target directories and run one invocation
   per directory — the intended model for genuinely mixed fleets.
2. **One manifest at a time.** Target a single file when an ad-hoc operation spans targets.
3. **Deliberate `--target` override.** Pass the flag to place *the whole invocation* on one member.
   This is not a fix for mixed fleets: it overrides every manifest, including ones that declared a
   different member.

Passing any of `--provider`/`--remote`/`--target`/`--project` suppresses the manifest-conflict check
entirely: the flag values win and manifest targeting fields are ignored (§2).

`--target` is a daemon-connection selector, not a fleet filter: it does **not** narrow the
host-route observation scope, which is always the explicit `host_routes.members:` list (or the
declared/derived route members) from `host_routes`. Members outside that scope are never contacted;
members inside it are resolved through `hosts:`/`ovs.hosts:` or the provider's cluster membership,
never through `--target`.

---

## 6. Prune Scope Rules

Orphan garbage collection via `--prune` operates under strict scope boundaries:

* **Directory Target Only**: `--prune` is accepted only when targeting a directory (e.g. `lxm apply config/ --prune`). Invoking `apply` or `plan` on a single file with `--prune` exits immediately with **exit code 2**.
* **Orphan Definition**: An instance is considered an orphan *iff* it is managed (`user.lxm.managed=true`), matches the active selector set, and is NOT declared in any manifest within the target directory.
* **Effective Scope**: `Prune Scope = Target Directory ∩ Active Selectors`.
