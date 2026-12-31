# lxm/result/v1 Machine Interface Specification

## 1. Overview & Stability Contract

`lxm` provides a machine-readable JSON result envelope format (`lxm/result/v1`) emitted on `stdout` when `--format json` is passed to any command (excluding interactive TTY sessions like `lxm shell` and `lxm ssh`).

### Structural Invariants
1. **Schema Version**: Every envelope includes `"schema": "lxm/result/v1"`.
2. **Boolean Invariant**: `ok` is `true` *if and only if* the command exit code is `0`.
3. **No Null Fields**: Slices and maps are always initialized (`[]` and `{}`), never `null`.
4. **Stderr Diagnostics**: Human-readable logging (`slog`) remains on `stderr`; structured command results reside on `stdout`.

---

## 2. JSON Envelope Structure

```json
{
  "schema": "lxm/result/v1",
  "command": "apply",
  "ok": true,
  "target": "config/dev.yaml",
  "plan": {
    "summary": {
      "create": 1,
      "update": 0,
      "recreate": 0,
      "delete": 0,
      "start": 0,
      "stop": 0,
      "noop": 0
    },
    "steps": [ ... ]
  },
  "results": [],
  "warnings": [],
  "errors": [],
  "exit_code": 0
}
```

### Top-Level Fields
* `schema` (`string`): The schema identifier string (`"lxm/result/v1"`).
* `command` (`string`): Name of the executed subcommand (e.g. `"plan"`, `"apply"`, `"list"`).
* `ok` (`bool`): `true` if `exit_code == 0`, `false` otherwise.
* `target` (`string`): Target argument passed to the command (if applicable).
* `plan` (`object`): Plan summary map and step list (populated for `plan` and `apply`), plus the
  additive per-plane breakdown `summary_details` and the additive `network_steps`, `ovs_steps`,
  `route_steps` and `checks` arrays when those planes are non-empty.
* `results` (`array`): List of individual instance operation result items (`ResultItem`; see below).
* `network_results` (`array`, additive): List of network-step result items (`NetworkResult`) for
  `vswitches:`/`network_policy:` fleets.
* `ovs_results` (`array`, additive): List of raw-OVS step result items (`OVSResult`) for `ovs:` fleets.
* `route_results` (`array`, additive): List of host-route step result items (`RouteResult`) from
  `apply` for `host_routes:` fleets and member-homed vswitch segments (issue #46; see
  §"Host-Route Additive Fields").
* `images` (`array`, additive): Provider-local image inventory (`ImageInfo`) from `lxm image list`,
  and the published image from `lxm image publish` (post-alias view).
* `remotes` / `default_remote` (additive, issue #70): the registry rendered by `lxm remote list`.
* `remote_certificates` (`array`, additive, issue #74): client-certificate expiry facts from
  `lxm remote cert-status`.
* `checks` (`array`, additive, issue #73): `{status, message}` diagnostic lines from `lxm doctor`.
* `warnings` (`array`): List of warning message strings emitted during execution.
* `errors` (`array`): List of error objects (`ErrorInfo`) when `exit_code != 0`.
* `exit_code` (`int`): Categorized numeric process exit code (0–8).

### Plan Summary Counting Rules (issue #47, D2)

`plan.summary` keeps the seven stable v1 keys (`create`, `update`, `recreate`, `delete`, `start`,
`stop`, `noop`) but their **values now count every executable reconciliation plane**, not instance
steps only. This is the fix for the reported defect where a network-only change printed
`0 to update`:

| Plane | Source step kind | Folded counter |
| :-- | :-- | :-- |
| Instances | `Step.Action`: `create` / `update` / `recreate` / `delete` / `start` / `stop` / `noop` | same name |
| Network | `NetworkStep.Kind`: `create_acl`, `create_vswitch` | `create` |
| Network | `NetworkStep.Kind`: `update_acl`, `update_vswitch` | `update` |
| Network | `NetworkStep.Kind`: `delete_vswitch` | `delete` |
| Raw OVS | `OVSStep.Kind` `create_bridge` | `create` |
| Raw OVS | `OVSStep.Kind` `delete_bridge` | `delete` |
| Raw OVS | any changed step (`update_bridge`, `reconcile_*`) | `update` |
| Raw OVS | any `changed: false` step (observation) | `noop` |
| Host routes | `RouteStep.Kind` `create_route` | `create` |
| Host routes | `RouteStep.Kind` `update_route` | `update` |
| Host routes | `RouteStep.Kind` `delete_route` | `delete` |
| Host routes | `RouteStep.Kind` `check_route` (or any `changed: false` step) | `noop` (observation; never a change) |
| Checks | `plan.checks` | **never counted** (advisory) |

`start`/`stop` exist only on the instance plane. A plane with no steps contributes nothing, so a
fleet without `vswitches:`/`ovs:`/`host_routes:` produces exactly the same counters as before the
change. The text headline prints the `to start`/`to stop` clauses only when those counters are
non-zero
([`SPEC_CLI.md`](SPEC_CLI.md) §4.2).

`plan.summary_details` is the **additive** per-plane breakdown. It is omitted entirely when the plan
has no network plane, no raw-OVS plane, no host-route plane, and no recipe work — so those fleets
keep a byte-identical v1 envelope:

```json
"summary_details": {
  "instances": {"create": 1, "update": 0, "recreate": 0, "delete": 0, "start": 0, "stop": 0, "noop": 1},
  "network":   {"create": 2, "update": 0, "recreate": 0, "delete": 0, "start": 0, "stop": 0, "noop": 0},
  "ovs":       {"create": 1, "update": 0, "recreate": 0, "delete": 0, "start": 0, "stop": 0, "noop": 1},
  "routes":    {"create": 1, "update": 0, "recreate": 0, "delete": 1, "start": 0, "stop": 0, "noop": 0},
  "recipes_to_run": 2
}
```

* `instances` is always present when `summary_details` is present.
* `network` / `ovs` / `routes` are omitted when that plane has no steps. Each present plane has the
  same seven-key shape (planes other than instances never populate `start`/`stop`).
* `routes` follows the folding table above: `check_route` observations increment `noop`, never a
  change counter. `summary` and every plane are computed in one place, so the three envelope
  surfaces (`summary`, `summary_details`, `route_steps`) cannot disagree.
* `recipes_to_run` counts predicted recipe executions (see below) and is omitted when zero — recipe
  drift never changes `Step.Action`, so this field is the machine-readable trigger CI needs.

### Result Items (`results[]`)

`ResultItem` fields:

* `container` (`string`, stable v1 key): the instance **name**. The key is retained verbatim for
  machine compatibility even though human-facing output says "instance"; treat it as a legacy alias
  for the instance name. `errors[].container` keeps the same convention.
* `type` (`string`, additive): `"container"` or `"virtual-machine"`. Emitted by `lxm list` and
  `lxm status` from the live instance type (issue #47, D1); older consumers can ignore it.
* `addresses` (`array`, additive, `omitempty`): structured network addresses emitted by `lxm list`
  and `lxm status` (issue #54). See "Instance Address Additive Fields" below; older consumers can
  ignore it.
* `action` (`string`): the executed (or planned) step action.
* `changed` (`bool`): real work happened. A **recipe-only run on an otherwise converged instance is
  `changed: true`** because execution occurred.
* `ok` (`bool`), `duration_ms` (`int`).
* `published_ports` / `published_sockets` (additive arrays; see their sections below).
* `recipes_run` (`array`, `omitempty`): names of the recipes actually executed for that instance in
  this apply (issue #48, R2). A dry run reports its predicted names in `recipes_run` as well; check
  the invocation's dry-run intent when the distinction matters.
* `recipes_skipped` (`int`, `omitempty`): **declared recipes that did not execute in this apply, for
  any reason** — the stored digest still matched, the guest was stopped (or the plan stops it), the
  step was a converged `noop` with recipes, or the recipe phase was deferred. It is not limited to
  digest-match skips; `--force` and `rerun: always` recipes are run and therefore never counted
  skipped. On a recipe **failure** the field is not set (0) even though declared recipes after the
  failure did not execute. A dry run predicts the same counts as the real apply on the common paths;
  the one known divergence is a `recreate` power-state edge (an in-place rebuild keeps a running
  guest running, and `--no-start` does not stop it), where a dry run can over- or under-predict.

### Instance Address Additive Fields (issue #54)

`lxm list` and `lxm status` report the instance's current addresses as an additive array; text
output derives its `IP` column / `IP Address:` line from the same data. The array is omitted when
the instance has no state or no non-loopback address.

* **`results[].addresses[]`** (`array`, `omitempty`) — one object per address:
  `{family, address, prefix?, interface?, scope?}`.
  * `family` (`string`): `"inet"` or `"inet6"` as reported by the daemon.
  * `address` (`string`): the literal address (IPv4 or IPv6, no CIDR suffix).
  * `prefix` (`int`, `omitempty`): prefix length reported by the daemon's netmask field
    (Incus/LXD report a decimal CIDR length such as `24`; the dotted/coloned mask form is accepted
    for older/mock daemons). Omitted when absent/out of range/malformed/non-contiguous (including a
    `/0`).
  * `interface` (`string`, `omitempty`): the instance interface the address belongs to (for example
    `eth0`).
  * `scope` (`string`, `omitempty`): daemon scope (`global`, `link`, `host`, `site`, …). Consumers
    that want only reachable addresses filter on `scope == "global"`; link-local IPv6 entries are
    included and marked `scope: "link"`.
* **Filtering and order.** Loopback interfaces (`lo`, `lo:*`) and loopback addresses are omitted.
  Both address families are included. Order is deterministic: interface, then family (`inet`
  before `inet6`), then scope (global before site/link/host), then address. This removes the old
  map-order nondeterminism of the single `GetIP` value.
* **Text output.** The list `IP` column keeps its historical IPv4-only rendering; the status
  `IP Address:` line prints the primary IPv4 (first `global`, else first IPv4) from the same list.
  The text selection is a presentation filter over the same array and cannot disagree with the
  structured data.
* **Compatibility.** Purely additive to `lxm/result/v1` (no schema bump, no key changes). A status
  address read failure is a warning in `warnings` and leaves `addresses` empty rather than hiding
  the rest of the status output.

### Network-Scoped Additive Fields

Fleets that use `vswitches:` / `network_policy:` extend the envelope without changing existing
consumers:

* **`plan.network_steps`** (`array` of `NetworkStep`): reconciliation steps for LXD network ACLs
  and vswitches, executed **before** instance steps — ACL steps (`create_acl`/`update_acl`) before
  vswitch steps (`create_vswitch`/`update_vswitch`), satisfying the C8 dependency (a network may
  reference only existing ACLs). Each step carries `kind`, `name`, `diff`, `changed`, and the
  request payload (`acl_post`/`acl_put`/`network_post`/`network_put`). `create_acl` diffs include
  the `rules` count; `update_acl` diffs include the `rules` count plus additive
  `ingress.added`/`ingress.removed`/`egress.added`/`egress.removed` entries.
* **`network_results`** (`array` of `NetworkResult`): per-step outcomes from `apply` —
  `{name, kind, changed, ok, duration_ms, error?}` — so a phase-1 (network) failure is
  machine-distinguishable from a phase-3 (instance) failure.
* **`errors[]` for network steps** carry the failing object's name in the `name` field (instance
  errors use `container`).
* **Phase-abort**: a network-step LXD error aborts the apply before any instance step runs;
  `network_results` records the failing step and its `PROVIDER_ERROR` (exit 4) surfaces in the top-level
  `errors` array.

Exit-code mapping is unchanged and shared with the instance plane: manifest/policy/union/IPAM/NIC
violations ⇒ `3` (`CONFIG_ERROR`); LXD API/extension errors (including `create_acl`/
`create_vswitch`) ⇒ `4` (`PROVIDER_ERROR`).

### Host-Route Additive Fields (issues #46 and #45)

Fleets that declare fleet-scoped [`host_routes:`](SPEC_MANIFEST.md) — or member-homed vswitch
segments (`vswitches[].member`, which derive override routes) — extend the envelope without
changing existing consumers. Host routes are kernel FIB entries on declared fleet members, so the
unit is a `(member, destination)` route, not an instance. See `ROUTES-SPEC.md` for the feature
contract.

* **`plan.route_steps`** (`array`, `omitempty` of `RouteStep`): the host-route reconciliation steps,
  rendered in deterministic order (kind, then member, destination, next hop). Each step carries:

  | Field | Type | Meaning |
  | :-- | :-- | :-- |
  | `kind` | enum | `create_route`, `update_route`, `delete_route`, `check_route`. |
  | `member` | string | Cluster member / `hosts:` key the route is planned on. |
  | `destination` | string | Canonical masked CIDR (`net/netip`, IPv4 or IPv6). |
  | `via` | string, `omitempty` | Gateway IP. Omitted for a foreign connected/kernel route observation. |
  | `device` | string, `omitempty` | Declared or observed device pin. |
  | `metric` | int, `omitempty` | Pinned metric for a declared route; omitted means "unpinned" (the kernel's family default is not part of the intent and is never compared). A `check_route` observation carries the **observed** metric instead (which may be `0`). |
  | `override` | bool, `omitempty` | The declaration grants permission to replace a foreign/connected route. |
  | `derived` | string, `omitempty` | Provenance marker when the step was generated from another declaration instead of a `host_routes.entries` item — `vswitch:<name>` for a member-homed segment route (#45). |
  | `changed` | bool | `true` for create/update/delete; `false` for an observation. |
  | `summary` | string, `omitempty` | Why the step exists, e.g. `via 10.30.1.107 -> 10.30.1.108` or `managed route no longer declared`. |
  | `diff` | array, `omitempty` | `FieldDiff` entries (`field`, `old`, `new`) for attribute changes. |
  | `warnings` | array, `omitempty` | Step-scoped warnings (foreign-route override, orphan deletion, unexpected route shape). |

  `check_route` is observational: `changed: false`, never executed, and it carries warnings only.
  It exists so plan output can say "a foreign route already satisfies this declaration; lxm does
  not adopt it". It folds into `noop`, never into a change counter.
* **`plan.summary_details.routes`** (`object`, additive): the route plane's seven-key counters
  (`create_route`→`create`, `update_route`→`update`, `delete_route`→`delete`, `check_route`→`noop`).
  Omitted when the fleet has no route steps. `plan.summary` is folded across this plane in the same
  way as network/OVS (see the folding table above).
* **`route_results`** (`array`, `omitempty` of `RouteResult`): per-step execution outcomes from
  `apply`, in execution order. Each entry is
  `{kind, member, destination, changed, ok, duration_ms?, error?}`. `ok` is `false` when the step's
  commands failed **or when post-apply verification failed** — the executor re-observes the FIB
  after mutating it and proves the declared route actually won (no surviving foreign route on an
  override destination, exactly one matching managed route for a create/update, no surviving
  managed route for a delete). A verification failure is exit `4` (`PROVIDER_ERROR`), rolls the
  executed changes back best-effort, and never reports `ok: true` for a step whose intent was not
  reached. When the best-effort rollback of an already-executed step fails as well, that secondary
  failure is included in the step's `error` string (and in the apply error text) alongside the
  primary failure, so the operator knows the FIB may be left partially changed. Observational
  `check_route` steps that are executed as part of a route-aware apply appear with
  `changed: false, ok: true`.
* **Phase ordering.** The route phase runs **after** the pre-instance network phase (a `via` may be
  an address on a network created there) and **before any instance mutation** (an instance must not
  start before the routes it needs exist). A route-step failure aborts the apply before the instance
  phase; a plan with route steps and no wired route applier is `INTERNAL_ERROR` (exit 1) rather than
  a silent skip. `--dry-run` executes nothing and emits no `route_results`.
* **Observation scope.** Steps exist only for the bounded route-plane scope: the explicit
  `host_routes.members:` list when declared, otherwise the union of explicit-entry members, derived
  override-route targets, and the home member of every declared member-homed vswitch. Unrelated
  `hosts:`/`ovs.hosts:` keys and unrelated cluster members never appear in `route_steps`; a home
  member is observed for re-home/orphan detection even though it carries no derived route of its
  own.
* **Additive only.** The route plane does not bump the envelope schema (still `lxm/result/v1`) and
  does not change any existing key: `plan.route_steps` / `plan.summary_details.routes` /
  `route_results` are omitted when the fleet has no route plane, and the legacy `container` key and
  seven-key `plan.summary` shape are untouched.
* **Dry-run counting.** `apply --dry-run` still reports pending route changes: the text headline
  counts pending changed route steps as changes (observations are not changes) and keeps the
  `; N host-route step(s)` suffix. See [`SPEC_CLI.md`](SPEC_CLI.md) §4.3.
* **Exit mapping.** Configuration/declaration problems and foreign-route conflicts are exit `3`
  (`CONFIG_ERROR`); transport failures (permission, missing `ip`, ssh auth/known_hosts) and failed
  post-apply verification are exit `4` (`PROVIDER_ERROR`). The distinction is carried in `errors[]`
  as `CONFIG_ERROR` / `PROVIDER_ERROR`.

### Plan Step Additions for Recipes (issue #48)

Recipe execution is part of the declarative plan but never changes the owning instance step's
`action` (a recipe-only drift stays `action: "noop"`, `changed: false`). The plan exposes it as an
additive `plan.steps[].recipes[]` array:

| Field | Type | Meaning |
| :-- | :-- | :-- |
| `name` | string, `omitempty` | Metadata `name`, omitted for a plain script. |
| `path` | string | Declared script/metadata path (manifest-relative). |
| `run_as` | string | Effective run-as (metadata `run_as` → group `run_as` → `root`). The YAML loader materialises `run_as: root` for every group that does not declare one, so `root` is the real default; there is no fallback to the manifest `user`. |
| `key` | string | Stored state key: `user.lxm.recipe.<id>.hash`. |
| `action` | enum | `run_recipe`, `noop_recipe`, `reorder_recipes` (re-runs every declared recipe in the new order), `forget_recipe` (stale key cleanup). |
| `reason` | enum, `omitempty` | `new`, `changed`, `order`, `rerun_always`, `force`, `create`, `recreate`, `removed`. |
| `hash` | string, `omitempty` | Desired resolved digest, `v2:<hex>`. |
| `stored_hash` | string, `omitempty` | Live digest; omitted when no digest is stored. |
| `changed` | bool, `omitempty` | Whether this recipe contributes change. |
| `rerun_always` | bool, `omitempty` | Group declares `rerun: always`. |

`run_recipe` and `reorder_recipes` are the actions that execute; `summary_details.recipes_to_run`
counts them. Plan-time recipe errors (missing/unreadable file, malformed metadata, hash-key
collision) are `CONFIG_ERROR` (exit 3) — plan and apply must agree about the recipe set.

**Final state-machine semantics (issue #48, review round 2).** Plan and apply share one decision
implementation, so these rules are identical in both:

* **Membership changes do not re-run survivors.** Only the *relative order* of the hash keys common
  to the stored and declared lists counts as reorder drift (`reorder_recipes`, which re-runs every
  declared recipe in the new order). Adding a recipe plans `run_recipe`/`reason: new` for the new
  recipe only; removing one plans `forget_recipe`/`reason: removed` only. An empty stored order is a
  legacy "unknown baseline" and never reports drift, so upgrading lxm does not mass re-run recipes.
* **The order key is written only when the reorder is settled.** `user.lxm.recipe.order` is updated
  after the whole selected set completed. A failed or interrupted reorder, or a reorder deferred on
  a stopped guest, keeps the old order value so the next apply retries it.
* **Incomplete recipes lose their digest.** A recipe selected to run but not completed (failure,
  interrupt, deferred stop, or a stopped/recreated guest) has its stored digest **cleared**; recipes
  that completed keep their new digest. Clearing is what makes the next plan report
  `run_recipe`/`reason: new` and retry — without it a preserved old digest could equal the desired
  one and silently claim convergence. `reason: new` therefore means "no stored digest", which
  covers both a genuinely new recipe and the retry after an incomplete run; the plan cannot tell
  them apart and does not claim `changed` without a baseline.
* **Stopped/deferred execution.** A step that stops the guest (`stop` action, `state: stopped`, or
  `--no-start`) runs no recipe: every declared recipe is counted skipped, the warning names the
  reason (`is not running after the planned stop; skipping N recipe(s)` for a planned stop,
  `is not running; skipping N recipe(s)` for an already-stopped guest), and no digest or order key is
  written. A stopped **recreate** clears the skipped digests because the rebuild already replaced
  the root filesystem.
* **`--force` / plan preview.** `lxm plan --force` marks every declared `run_recipe`/`noop_recipe` as
  `run_recipe`/`reason: force`; `forget_recipe` and `reorder_recipes` actions are left untouched
  (a reorder still reports `reason: order`). `summary_details.recipes_to_run` counts the preview.
* **Completed recipes keep their digests across failures.** Only the selected-but-incomplete set is
  cleared, so a failed apply retries exactly the failed recipe(s), not the whole group.

### Port-Scoped Additive Fields

Manifests that declare `ports:` extend `ResultItem` without changing existing consumers:

* **`results[].published_ports`** (`array`, `omitempty`): present on `lxm list` and `lxm status`
  results for every proxy device in the instance's effective device set (local + profile-provided):
  `{device, name?, proto, listen, connect, nat, managed}` (sorted by `device`).
  `managed` reflects the `user.lxm.managed` marker (foreign proxy devices are included with
  `managed: false`); `name` is derived from a `proxy-<name>` device name and omitted otherwise.
* No envelope version bump; the field is omitted entirely when there are no proxy devices, so
  existing consumers see byte-identical envelopes for port-free fleets.
* `plan.steps[].diff` uses `ports[<name>]` (add/remove) and
  `ports[<name>].listen|connect|proto|nat` (change) field names; create/update payloads
  (`instances_post`/`instance_put`) carry the `proxy-*` device maps. An anomalous marker-carrying
  proxy device under a non-`proxy-<name>` name is retired with a `devices[<device>]` diff.
* Port plan warnings (non-loopback/wildcard exposure, profile shadow, listener handoff) use the
  existing top-level `warnings` array; port config errors use the existing exit-3
  `CONFIG_ERROR` path with the messages catalogued in [`PORTS-SPEC.md`](PORTS-SPEC.md) §13.

### Socket-Scoped Additive Fields

Manifests that declare `sockets:` extend `ResultItem` without changing existing consumers:

* **`results[].published_sockets`** (`array`, `omitempty`): present on `lxm list` and `lxm status`
  results for every Unix-domain `proxy` device in the instance's effective device set (local +
  profile-provided): `{device, name?, listen, connect, bind, uid?, gid?, mode?, managed}` (sorted
  by `device`). `listen`/`connect` are canonical `unix:` paths; `uid`/`gid` are numbers and `mode`
  is the canonical quoted octal string when declared; `name` is derived from a `socket-<name>`
  device name and omitted otherwise; `managed` reflects the `user.lxm.managed` marker (foreign Unix
  proxy devices are included with `managed: false`). TCP/UDP `proxy` devices remain in
  `published_ports` only; malformed or non-Unix `proxy` devices appear in neither array.
* No envelope version bump; the field is omitted entirely when there are no Unix proxy devices, so
  existing consumers see byte-identical envelopes for socket-free fleets.
* `plan.steps[].diff` uses `sockets[<name>]` (add/remove) and
  `sockets[<name>].listen|connect|bind|uid|gid|mode` (change) field names; create/update payloads
  (`instances_post`/`instance_put`) carry the `socket-*` device maps. An anomalous marker-carrying
  device under a non-`socket-<name>` name is retired with a `devices[<device>]` diff.
* Socket plan warnings (`bind: host` host-local exposure, non-canonical managed-device repair,
  profile shadow, host-side listener handoff) use the existing top-level `warnings` array; socket
  config errors use the existing exit-3 `CONFIG_ERROR` path with the messages catalogued in
  [`SOCKETS-SPEC.md`](SOCKETS-SPEC.md) §14, and a missing `proxy_unix` daemon capability is exit
  `4` (`PROVIDER_ERROR`).

### Routing / Data-Plane Assertion Additive Fields

Manifests that declare `routing:` / `assertions:` (issues #27–#32) extend the plan block without
changing existing consumers:

* **`plan.checks`** (`array`, `omitempty` of `CheckResult`): `{name, kind?, status, message?,
  static?, severity?}`. `status` is one of `ok`, `drift`, `warn`, `skip`. `static: true` marks a
  check evaluated by `plan` from the manifest alone; live checks (run by `apply` after the fleet
  converges, or by `lxm verify`) carry `static: false` and the declared `severity`
  (`error` fails the command with exit 1; `warn` reports only). `kind` is a coarse family
  (`routing`, `topology`, `mtu`, `assertion`). Skips always carry the reason in `message` — a check
  that could not run is never reported as a pass. See [`ROUTING-SPEC.md`](ROUTING-SPEC.md) §5.
* `lxm verify` populates `plan.checks` the same way (`command: "verify"`), so the envelope is the
  machine-readable form of the human check report.
* Static checks never change `exit_code`; only live `error`-severity drift does (exit 1). Apply still
  leaves the mutated fleet in place when a post-apply check fails (observation, not rollback).

### Raw-OVS Additive Fields

Fleets that declare `ovs:` (issue #26) extend the plan and result blocks:

* **`plan.ovs_steps`** (`array`, `omitempty` of `OVSStep`): `{kind, bridge, host?, changed,
  summary?, diff?, warnings?}` — raw Open vSwitch reconciliation steps (bridges, flows, L3 internal
  ports, SPAN mirrors, QoS, NetFlow/sFlow), ordered by kind. `host` is the `ovs.hosts` key (omitted
  for the local host).
* **`ovs_results`** (`array`, `omitempty` of `OVSResult`): per-step execution outcomes from `apply` —
  `{kind, bridge, host?, changed, ok, error?}`.
* Configuration errors (dual ownership, duplicate flow id/cookie collision, malformed compiled match,
  immutable bridge drift) use exit `3` (`CONFIG_ERROR`); transport/daemon failures (missing
  `ovs-vsctl`, non-zero command, unreachable SSH host) use exit `4` (`PROVIDER_ERROR`). See
  [`OVS-SPEC.md`](OVS-SPEC.md) §9.
* `lxm ovs plan` / `lxm ovs status` populate the same fields/structures for inspection commands.

### Image-Scoped Additive Fields

`lxm image list` (issue #21) adds:

* **`images`** (`array`, `omitempty` of `ImageInfo`): `{fingerprint, type?, architecture?, aliases?,
  os?, release?}` — the provider's own image store. Every listed fingerprint/alias is usable as
  `image: local:<ref>` with no fetch (see [`IMAGE-SPEC.md`](IMAGE-SPEC.md) §2.5).

### Additive Fields for Issues #66–#75

These fields are additive to `lxm/result/v1`; omitted unless the owning command ran, so existing
consumers see byte-identical JSON.

* **`plan.targeting`** (`object`, `omitempty`, issue #71): `{provider, remote, project, target}` —
  the provider plane the plan and digest were computed against; included in `sha256`.
* **`plan.force`** (`bool`, `omitempty`, issue #71): `true` when the plan was computed with `--force`.
  It is part of `sha256`, so a digest reviewed from a plain `plan` is rejected by
  `apply --force` (and vice versa): run `plan --force` to review a forced apply.
* **`plan.sha256`** (`string`, `omitempty`, issue #71): deterministic SHA-256 of the plan's
  executable content (`lxm/plan-digest/v1`). `lxm apply --expect-plan-sha256 <hex>` compares the
  fresh plan's digest before mutating and aborts with `PROVIDER_ERROR` (exit 4) on mismatch or
  `USAGE_ERROR` (exit 2) on a malformed digest. Excluded from the digest: `steps[].etag`,
  `steps[].config_base_dir`, the manifest path, warnings/checks, `plan.offline`/`plan.sha256`
  itself, `steps[].wait`/`wait_policy` (apply's `--wait` does not change mutations), and the
  recipe-preview annotations `action`/`reason`/`changed` (force is bound via `plan.force`, so a
  forced apply must be reviewed with `plan --force`). `apply --expect-plan-sha256` combined with
  `--no-start` is refused with `USAGE_ERROR` (exit 2): a reviewed plan cannot express the
  post-apply power suppression. `diff` prints a single-instance-plane digest only (not a fleet
  digest).
  `plan.targeting{provider,remote,project,target}` **is** included, so a digest reviewed against one
  plane cannot authorize another.
* **`plan.offline`** (`bool`, `omitempty`, issue #71): `true` only for the explicit
  `--offline` preview. A preview without `--offline` fails closed (exit 4) when no provider is
  reachable; a connected provider that cannot return live state is also exit 4 — never a silently
  empty fleet. Offline previews always carry a deterministic `warnings[]` entry.
* **`results[].stdout` / `results[].stderr` / `results[].command_exit_code`** (`string`/`string`/
  `int`, additive, issue #68): per-instance output and exit status for `lxm script` and `lxm run`,
  including failure results (`command_exit_code` omitted when 0). Output is not truncated.
* **`results[].path` / `results[].size`** (`string`/`int64`, additive, issue #67): guest path and
  transferred byte count for `lxm file push|pull` (`action: pushed|pulled`, or `would-*` on
  `--dry-run`).
* **`results[].power_transition`** (`string`, additive, issues #69): mirrors the plan step's
  `start|stop|restart`, so apply results show when a restart-required container `config:` change
  caused a restart.
* **`plan_steps[].power_transition = "restart"`** (issue #69): scheduled when a running container's
  restart-required `config:` key changes (see `SPEC_MANIFEST.md` §config); the plan warning names the
  keys. A daemon-recorded pending idmap change (`volatile.idmap.next != current`) with a converged
  config adds a warning instead, because lxm does not restart an otherwise noop instance.
* **`remote_certificates[]`** (issue #74): `{remote, certificate, key?, source:
  per-remote|shared, common_name?, not_before?, not_after?, days_remaining, expired,
  server_fingerprint?}` from `lxm remote cert-status`. Exit stays 0 for expired/expiring
  certificates (advisory); warnings name expired remotes.
* **`checks[]`** (issue #73): `{status: OK|WARN|SKIP|INFO, message}` from `lxm doctor`. Doctor
  warnings also flow through `warnings[]`.
* **`remotes`/`default_remote`** (issue #70): `{address, provider?, project?, protocol?, default?,
  server_fingerprint?}` keyed by remote name; replaces the former raw config document so
  `lxm remote list --format json` is exactly one JSON document. `remote add/remove/set-default/
  set-project` emit one `results[]` entry instead of human text in JSON mode.
* **`images[]` for publish** (issue #66): the published image's post-alias view
  `{fingerprint, type, architecture, aliases, os?, release?}`; publish results use
  `action: published` (or `would-publish`).

---

## 3. Exit Code to Error Code Mapping Catalog

Every envelope error object specifies a string `code` that maps 1-to-1 to its corresponding CLI exit code class (`ExitCodeToErrorCode` in `internal/output/envelope.go`):

| Exit Code | String Error Code | Description | Example Trigger |
| :---: | :--- | :--- | :--- |
| **0** | `""` | Success / OK. | Command completed successfully. |
| **1** | `INTERNAL_ERROR` | Unhandled panic, runtime error, or internal crash. | Unexpected runtime failure or context error. |
| **2** | `USAGE_ERROR` | Flag parsing error, missing arguments, or TTY carve-out. | Passing `--format json` to `lxm shell`. |
| **3** | `CONFIG_ERROR` | Schema validation failure, YAML error, unbound variable, conflicting fleet targeting, recipe plan error. | Unbound variable `{{ .Env.MISSING }}`; manifests disagreeing on `target:`; a declared recipe file missing. |
| **4** | `PROVIDER_ERROR` | LXD daemon API error, socket error, ETag conflict. | Daemon connection refused or ETag 412 drift. |
| **5** | `TARGET_NOT_FOUND` | Instance name, snapshot, or target set not found. | Selector matching 0 instances or missing target file. |
| **6** | `EXEC_FAILED` | Recipe execution error, non-zero script exit code. | Recipe bash script returning non-zero exit status. |
| **7** | `WAIT_TIMEOUT` | Readiness gate timeout (cloud-init, exec, network, or VM agent boot). | Cloud-init wait deadline exceeded (10m); a required `wait.exec` probe never succeeds. |
| **8** | `ASSERTION_FAILED` | A declared data-plane assertion failed (the command's mutations, if any, completed). | `lxm verify` drift with `severity: error`; `lxm apply` after a failed live assertion probe. |

### Error Sub-Codes & Additional Info
* `CONFIG_WARN_EMPTY_RECIPE`: Emitted as a warning during `lxm compile` when empty/scriptless recipe groups are pruned.
* `retryable` (`bool`): Set to `true` on ETag mismatch errors (`412 Precondition Failed`) to indicate that re-computing the plan and re-applying will resolve the drift.

### Warnings Contract (issue #47, D4)

* Warnings are emitted as `Warning: <message>` lines on **stderr** in text mode, and as the
  top-level `warnings` string array in JSON mode. The two carry the same messages.
* The global `--quiet-warnings` flag suppresses text-mode `Warning:` lines **only**. The JSON
  `warnings` array is unchanged, and no exit code changes: a warning never fails a command and
  hiding it never makes one succeed silently for machine consumers. Both `lxm --quiet-warnings
  <cmd>` and `lxm <cmd> --quiet-warnings` are accepted (it is a persistent flag).
* Warnings printed inline under their owning step (raw-OVS `warning:` lines and host-route
  `warning:` lines) are removed from the aggregate text `Warning:` block, so one warning is never
  rendered twice in text mode (issue #47, N8). The JSON `warnings` array still carries the complete
  set exactly once (the step-scoped copies stay in `plan.ovs_steps[].warnings` /
  `plan.route_steps[].warnings`; the top-level array is de-duplicated by message).
* **Warning order.** `plan` and `apply` warnings are collected in declaration/step order, and
  map-derived names (unmanaged network/ACL/bridge names, plan step ordering) are sorted before
  emission, so repeated `plan` runs produce byte-identical stderr and JSON. `apply` is different for
  the **instance phase only**: instance steps run concurrently, so their per-step warnings (readiness
  fallbacks, recipe skips) are appended in step-completion order and may appear in a different order
  between runs. The warning *set* is stable; scripts must not rely on instance-warning order.
  Fleet-scoped phases (network, raw OVS, host routes) are sequential and deterministic.

---

## 4. Example Result Envelopes

### 4.1 Success Envelope (`lxm apply --format json`)
```json
{
  "schema": "lxm/result/v1",
  "command": "apply",
  "ok": true,
  "target": "config/dev.yaml",
  "plan": {
    "summary": {
      "create": 1,
      "update": 0,
      "recreate": 0,
      "delete": 0,
      "start": 0,
      "stop": 0,
      "noop": 0
    },
    "summary_details": {
      "instances": {
        "create": 1, "update": 0, "recreate": 0, "delete": 0,
        "start": 0, "stop": 0, "noop": 0
      },
      "recipes_to_run": 1
    }
  },
  "results": [
    {
      "container": "dev-station",
      "action": "create",
      "changed": true,
      "ok": true,
      "duration_ms": 1240,
      "recipes_run": ["install"]
    }
  ],
  "warnings": [],
  "errors": [],
  "exit_code": 0
}
```

Notes on the example: `summary_details` is present because this apply predicted a recipe run; a
plain instance-only fleet without recipes omits it and the envelope is byte-identical to v1 except
for the corrected counter values. See [`SPEC_CLI.md`](SPEC_CLI.md) §4.3 for the text headline
(`Applied 1 change(s) across 1 instance(s); 0 unchanged; 1 recipe(s) run`) and §4.2 for the recipe
plan surface.

### 4.2 Error Envelope (Usage Error)
```json
{
  "schema": "lxm/result/v1",
  "command": "plan",
  "ok": false,
  "target": "",
  "plan": {
    "summary": {}
  },
  "results": [],
  "warnings": [],
  "errors": [
    {
      "code": "USAGE_ERROR",
      "message": "accepts 1 arg(s), received 0",
      "retryable": false
    }
  ],
  "exit_code": 2
}
```

### 4.3 Route Plane Envelope (`lxm apply --format json`, real output)

A fleet with one explicit host route on member `lab` (the only route plane in the plan; the anchor
instance is a converged `noop`, which keeps the seven folded counters honest):

```json
"plan": {
  "summary": {
    "create": 0,
    "update": 1,
    "recreate": 0,
    "delete": 0,
    "start": 0,
    "stop": 0,
    "noop": 1
  },
  "summary_details": {
    "instances": {"create": 0, "update": 0, "recreate": 0, "delete": 0, "start": 0, "stop": 0, "noop": 1},
    "routes":    {"create": 0, "update": 1, "recreate": 0, "delete": 0, "start": 0, "stop": 0, "noop": 0}
  },
  "route_steps": [
    {
      "kind": "update_route",
      "member": "lab",
      "destination": "10.99.13.0/24",
      "via": "10.30.1.108",
      "changed": true,
      "summary": "via 10.30.1.107 -> 10.30.1.108",
      "diff": [
        {"field": "via", "old": "10.30.1.107", "new": "10.30.1.108", "requires_recreate": false}
      ]
    }
  ]
},
"route_results": [
    {
      "kind": "update_route",
      "member": "lab",
      "destination": "10.99.13.0/24",
      "changed": true,
      "ok": true,
      "duration_ms": 3
    }
]
```

`summary_details.routes` is additive and omitted for fleets without a route plane; the route
execution is folded into `summary.update` and into the text headline's `; N host-route step(s)`
suffix ([`SPEC_CLI.md`](SPEC_CLI.md) §4.3).
