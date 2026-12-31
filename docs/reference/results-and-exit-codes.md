# Results & Exit Codes

Every `lxm` command returns a categorized numeric exit code, and every command can emit a structured JSON envelope on stdout with `--format json`. Together they give scripts and agents a deterministic, parseable interface.

This page is the single user-facing source of truth for both. The machine contract lives in `SPEC_RESULT.md`; the JSON transcripts below are verbatim output from the shipped binary.

## The `lxm/result/v1` envelope

Pass `--format json` to any command (except the interactive `shell` and `ssh` carve-outs) and lxm writes one JSON document to **stdout**. Human-readable logging stays on **stderr**, so the two never mix.

```json
{
  "schema": "lxm/result/v1",
  "command": "init",
  "ok": true,
  "target": ".",
  "plan": {
    "summary": {}
  },
  "results": [],
  "warnings": [],
  "errors": [],
  "exit_code": 0
}
```

### Top-level fields

| Field | Type | Meaning |
|---|---|---|
| `schema` | string | Always `"lxm/result/v1"`. |
| `command` | string | The executed subcommand (`plan`, `apply`, `list`, …). |
| `ok` | bool | `true` if and only if `exit_code` is `0`. |
| `target` | string | The first positional argument passed to the command, when any. |
| `plan` | object | `summary` (per-action counts across every executable plane), additive `summary_details`, `steps`, `network_steps`, `ovs_steps`, `route_steps`, and `checks` for `plan`/`apply`; additive `sha256` and `offline` (issue #71). Otherwise an empty `summary`. |
| `results` | array | Per-instance operation results (`container`, additive `type`, `action`, `changed`, `ok`, `duration_ms`, additive `recipes_run`/`recipes_skipped`, additive `addresses`, additive `power_transition`, and the exec/file fields `stdout`/`stderr`/`command_exit_code`/`path`/`size`); `list`/`status` add the additive `published_ports` and `published_sockets` arrays |
| `ovs_results` | array | Per-step raw-OVS execution outcomes from `apply` (`kind`, `bridge`, `host`, `changed`, `ok`, `error`). Present only when the manifests declare `ovs:`. |
| `route_results` | array | Per-step host-route execution outcomes from `apply` (`kind`, `member`, `destination`, `changed`, `ok`, `duration_ms`, `error`). Present only when the plan contains host-route steps. |
| `images` | array | Provider-local image inventory from `lxm image list`, `lxm image import`, `lxm image publish`, and `lxm image delete` (`fingerprint`, `type`, `architecture`, `aliases`, `os`, `release`). See [Image fields](#image-fields-issues-21-66). |
| `remotes` | object | Configured remote-endpoint map from `lxm remote list --format json` (issue #70), keyed by remote name (`address`, `provider`, `project`, `protocol?`, `default?`, `server_fingerprint`). |
| `default_remote` | string | Name of the configured default remote, alongside `remotes` (issue #70). |
| `remote_certificates` | array | Per-remote client-certificate facts from `lxm remote cert-status` (issue #74). See [Remote certificate fields](#remote-certificate-fields-issue-74). |
| `checks` | array | Diagnostic check lines from `lxm doctor --format json` (issue #73): `{status, message}`. See [Doctor checks](#doctor-checks-issue-73). |
| `warnings` | array | Warning message strings emitted during execution. Unaffected by `--quiet-warnings` (that flag only hides text-mode `Warning:` lines). |
| `errors` | array | Error objects (`code`, `container`, `message`, `retryable`) when `exit_code != 0`. |
| `exit_code` | int | The categorized process exit code (0–8). |

### Structural invariants

1. **Schema version.** Every envelope begins with `"schema": "lxm/result/v1"`.
2. **Boolean invariant.** `ok` is `true` *if and only if* `exit_code` is `0`.
3. **No null fields.** Slices and maps are always initialized (`[]` and `{}`), never `null` — so `jq '.errors'` always returns an array, never a null.
4. **Stream separation.** Structured results on stdout; human logging on stderr.

## Exit code catalog

| Exit | Error code | Meaning | Typical trigger |
|:---:|---|---|---|
| **0** | `""` | Success. | Command completed with no errors. |
| **1** | `INTERNAL_ERROR` | Unhandled panic or internal failure. | Unexpected runtime failure, interrupt/cancellation. |
| **2** | `USAGE_ERROR` | Invalid arguments, flag syntax, or interactive carve-out. | `--prune` on a single file; `--format json` on `shell`/`ssh`; a non-interactive `lxm remote add` without `--server-fingerprint`/`--accept-certificate`; `lxm image publish` of a running instance without `--stop`/`--force-stop`; an existing image alias without `--replace-alias`; an unforced aliased/in-use `lxm image delete`; `lxm file pull … -` with `--format json`. |
| **3** | `CONFIG_ERROR` | YAML/schema validation failure, unbound variable, conflicting fleet targeting, a recipe plan error, or a host-route declaration/foreign-route conflict. | Unknown key, bad mount path, unbound `{{ .Env.X }}`, manifests disagreeing on `target:`, a declared recipe file missing, "refusing to hijack a foreign route". |
| **4** | `PROVIDER_ERROR` | LXD daemon/API error, socket error, ETag conflict, a plan-digest mismatch, or a host-route transport/verification failure. | Connection refused, ETag `412` drift, `apply --expect-plan-sha256` mismatch, a failed live-state read during `plan`/`diff`, a `--server-fingerprint` mismatch, an image publish/alias/delete failure, route command denied (no CAP_NET_ADMIN), `ip` missing, ssh BatchMode auth failure, post-apply route verification failure. |
| **5** | `TARGET_NOT_FOUND` | Instance, snapshot, image, or target set not found. | Selector matches zero instances; missing file; `lxm image publish` instance or `lxm image delete` reference not found. |
| **6** | `EXEC_FAILED` | Recipe or script execution failed. | A recipe script exits non-zero. |
| **7** | `WAIT_TIMEOUT` | Readiness wait timed out. | Cloud-init, exec, network, or VM agent boot gate deadline exceeded. |
| **8** | `ASSERTION_FAILED` | A declared data-plane assertion (or post-apply check) failed. The fleet mutation itself succeeded. | `lxm verify` drift with `severity: error`; `lxm apply` completed but a live assertion failed. |

### Exit code → error code mapping

Each envelope error object's `code` maps 1-to-1 to its exit class. Scripts should branch on the **numeric exit code** (it is what the shell sees) and use `code` for machine-readable attribution.

| Exit | `code` in envelope |
|:---:|---|
| 0 | `""` |
| 1 | `INTERNAL_ERROR` |
| 2 | `USAGE_ERROR` |
| 3 | `CONFIG_ERROR` |
| 4 | `PROVIDER_ERROR` |
| 5 | `TARGET_NOT_FOUND` |
| 6 | `EXEC_FAILED` |
| 7 | `WAIT_TIMEOUT` |
| 8 | `ASSERTION_FAILED` |

Two error details worth knowing:

* `retryable: true` appears on ETag (drift) errors — re-computing the plan and re-applying will resolve them.
* `CONFIG_WARN_EMPTY_RECIPE` is emitted as a **warning** (not an error) by `lxm compile` when it prunes a recipe group with empty/comment-only scripts.

Fleet-level and recipe cases that also map to exit `3` (`CONFIG_ERROR`):

* **Conflicting fleet targeting.** Two loaded manifests declare different `target:` (or `remote:`,
  `provider:`, `project:`) values; one invocation can only resolve a single value per plane.
* **Missing/unreadable recipe at plan time.** A declared recipe file or recipe metadata file cannot
  be read, or fails `lxm/recipe/v1` validation — plan and apply must not disagree about the recipe
  set.
* **Recipe hash-key collision.** Two recipes of one instance resolve to the same
  `user.lxm.recipe.<id>.hash` key (for example `a-b.sh` and `a_b.sh`); rename one or give it a
  metadata `name`.

## Warnings and `--quiet-warnings`

Warnings are informational: they never change the exit code. Text mode prints them as
`Warning: <message>` lines on **stderr**; JSON mode carries the same strings in the top-level
`warnings` array.

`lxm --quiet-warnings <command>` (or `--quiet-warnings` after the command) suppresses the
`Warning:` lines **only**. The JSON `warnings` array is unchanged, and a warning never becomes an
error, so machine consumers cannot be blinded by the flag.

Warnings printed inline under their owning plan step (raw-OVS and host-route `warning:` lines) are
removed from the aggregate text `Warning:` block, so text mode never renders one warning twice; the
JSON envelope keeps the complete set once in the top-level `warnings` array.

**Warning order.** `plan` output is deterministic — warnings follow declaration/step order and
map-derived names are sorted — so repeated plans produce byte-identical stderr and JSON. `apply` is
deterministic for the fleet-scoped phases (network, raw OVS, host routes), but its **instance**
steps run concurrently: per-step warnings (readiness fallbacks, recipe skips) are appended in
step-completion order and may appear in a different order between runs. The set is stable; do not
compare apply stderr byte-for-byte or depend on instance-warning order.

Typical recurring warnings are the never-delete notices for lxm-managed objects that are no longer
declared (networks, ACLs, OVS bridges/telemetry); each message names its remedies (re-declare,
`lxm vswitch gc`, manual deletion) and the `--quiet-warnings` opt-out.

## Plan summary details and recipe fields

`plan.summary` keeps the seven stable v1 keys but counts every executable plane; `plan.summary_details`
breaks that down additively and is omitted when there is no network/raw-OVS plane and no recipe work:

| Field | Meaning |
|---|---|
| `summary_details.instances` | Instance-step counters (always present when `summary_details` is). |
| `summary_details.network` | Network-step counters, omitted when the fleet has no network steps. |
| `summary_details.ovs` | Raw-OVS step counters, omitted when the fleet has no `ovs:` steps. |
| `summary_details.routes` | Host-route step counters, omitted when the fleet has no route steps. `check_route` observations count as `noop`. |
| `summary_details.recipes_to_run` | Predicted recipe executions (`run_recipe` + `reorder_recipes`), omitted when zero. |

Recipe drift is deliberately invisible in the instance `action` (a recipe-only change must not look
like a config update), so `plan.steps[].recipes[]` carries the detail:

```json
"recipes": [
  {
    "path": "recipes/install.sh",
    "run_as": "root",
    "key": "user.lxm.recipe.recipes_install_sh.hash",
    "action": "run_recipe",
    "reason": "changed",
    "hash": "v2:<hex>",
    "stored_hash": "v2:<hex>",
    "changed": true
  }
]
```

`action` is `run_recipe`, `noop_recipe`, `reorder_recipes`, or `forget_recipe`; `reason` is `new`,
`changed`, `order`, `rerun_always`, `force`, `create`, `recreate`, or `removed`. Apply
reports execution per instance with the additive `results[].recipes_run` (names) and
`results[].recipes_skipped` (count) fields. A recipe-only run makes its result `changed: true`
because real work happened, even though no `plan.summary` counter moved.

Final state-machine notes:

* `reorder_recipes` re-runs every declared recipe, but it is emitted only when the *relative order*
  of the recipe keys common to the stored and declared lists changed. Adding a recipe yields
  `run_recipe … (new)` only; removing one yields `forget_recipe … (removed)` only.
* `reason: new` also covers a retry: a selected recipe whose previous run failed, was interrupted,
  or was deferred on a stopped/recreated guest has its stored digest cleared, so the next plan has
  no baseline and reports `new`.
* `recipes_skipped` counts declared recipes that did not execute for **any** reason (digest match,
  stopped/planned-stop guest, deferred recreate, converged noop) — it is not only digest-match
  skips; it is not set when a recipe fails. A dry run predicts the same names/skips as the real
  apply on the common paths (the known exception is a `recreate` power-state edge: an in-place
  rebuild keeps a running guest running and `--no-start` does not stop it).

`results[].container` remains the stable v1 key for the instance **name** even though text output
says "instance"; `results[].type` (`container` / `virtual-machine`, emitted by `list`/`status`) is
the additive field to read when the type matters.

### Instance address fields (issue #54)

`lxm list` and `lxm status` add `results[].addresses[]` (omitted when the instance has no state or
no non-loopback address). Each entry is `{family, address, prefix?, interface?, scope?}`:
`family` is `inet`/`inet6`, `address` is the literal address, `prefix` is the prefix length reported by
the daemon's netmask field — Incus/LXD send a decimal CIDR length such as `24`; dotted/coloned mask
forms are accepted as a fallback for older/mock daemons — and is omitted when unknown/out of range,
including `/0`, `interface` is the instance NIC name,
and `scope` is the daemon scope (`global`, `link`, `host`, …). Loopback interfaces/addresses are
excluded; IPv6 link-local entries are included with `scope: "link"` so consumers can filter. Order is
deterministic (interface, family, scope, address).

```json
"addresses": [
  {"family": "inet",  "address": "10.171.13.47", "prefix": 24, "interface": "eth0", "scope": "global"},
  {"family": "inet6", "address": "fe80::1",      "prefix": 64, "interface": "eth1", "scope": "link"}
]
```

The text list `IP` column keeps its IPv4-only rendering; the text `status` `IP Address:` line prints
the primary IPv4 from the same list (`global` first, then any IPv4). Addresses are additive to
`lxm/result/v1`: no schema bump and no key changes. A status address read failure is reported in
`warnings` and leaves the array empty rather than hiding the rest of the status data.

Useful jq:

```bash
# all globally reachable instance addresses
jq -r '.results[] | "\(.container): " + ([.addresses[]? | select(.scope=="global") | .address] | join(", "))' result.json

# instances with no IPv6 address (broken dual-stack)
jq -e '[.results[] | select(([.addresses[]? | select(.family=="inet6")] | length) == 0)] | length == 0' result.json
```

## Plan digest and offline marking (issue #71)

`plan`, `diff`, and `apply` expose the plan's semantic digest and the provider plane it was computed
against. All fields are additive; consumers that do not know them can ignore them.

| Field | Type | Meaning |
|---|---|---|
| `plan.sha256` | string | Lowercase-hex SHA-256 of the plan's semantic content (domain prefix `lxm/plan-digest/v1`). |
| `plan.offline` | bool | `true` when the plan was computed from manifests only (`plan`/`diff --offline`); omitted for a live plan. |

The digest binds the mutations the plan would perform (instance steps, network steps, raw-OVS steps,
host-route steps, recipe identity) together with the resolved provider plane
(`provider`/`remote`/`project`/`target`; carried in the plan and its digest, not as a separate
envelope field). It deliberately excludes
volatile or advisory content — live `ETag`s, absolute `manifest`/`config_base_dir` paths, `warnings`,
static `checks`, the `--wait` policy, recipe preview annotations (`action`/`reason`/`changed`),
`plan.offline`, and the digest itself — so live-only drift that changes no planned action still
matches a reviewed digest, while any change to what `apply` would do does not.

`lxm apply --expect-plan-sha256 <hex>` recomputes the digest of the fresh plan and exits `4` on a
mismatch **before** the confirmation gate and before any mutation; text output ends with
`Plan SHA-256: <hex>` for `plan`, `diff`, and `apply`. A malformed digest is exit `2`.

```bash
# Review → bind → apply
sha=$(lxm plan config/ --format json | jq -r '.plan.sha256')
lxm plan config/ > plan.txt            # the human-reviewed preview
lxm apply config/ --expect-plan-sha256 "$sha" --yes
```

An offline preview says so explicitly: text mode prints
`Offline plan: live provider state was not read; existing instances are treated as absent` and JSON
carries `plan.offline: true` plus one deterministic `offline plan: …` warning in `warnings[]`. An
offline plan is never a substitute for a live plan in automation — `plan`/`diff` fail closed (exit
`4`) when a provider was reached but its inventory could not be read.

## Exec output and power transitions (issues #68, #69)

`lxm run` and `lxm script` add the executed command's own output to each result item:

| Field | Type | Meaning |
|---|---|---|
| `results[].stdout` | string | Captured standard output of the command on that instance. Surfaced on failure too, so machine callers can diagnose without re-running in text mode. |
| `results[].stderr` | string | Captured standard error. When the command produced none and the exec itself failed, carries the provider error message. |
| `results[].command_exit_code` | int | Exit code of the command inside the guest. Omitted for `0`, so envelopes from invocations that never ran a script are unchanged; a non-zero value means the guest command failed (the envelope's own `exit_code` still classifies the overall command, e.g. `6` for an execution failure). |

`apply` mirrors the plan's power transition on each result:

| Field | Type | Meaning |
|---|---|---|
| `results[].power_transition` | string | `"start"`, `"stop"`, or `"restart"` when the step changed the instance's power state, or when a restart-required container `config:` key (issue #69) forced a stop/start around the update. Omitted when the step did not change the power state. |

## File transfer fields (issue #67)

`lxm file push` and `lxm file pull` add exactly one result item per transfer. The fields are
additive to `lxm/result/v1`:

| Field | Type | Meaning |
|---|---|---|
| `results[].path` | string | The **guest** path after root-relative `path.Clean` normalization (for example `/etc/app/config.yaml`). A local path never appears in the envelope. |
| `results[].size` | int | Bytes transferred. Omitted (0) for `--dry-run`. |
| `results[].container` | string | The instance name (the stable legacy key). |
| `results[].action` | string | `pushed`, `pulled`, `would-push`, or `would-pull`. |
| `results[].changed` / `ok` | bool | `true` on a successful transfer, including a dry run. |

`command` is `push` or `pull`. The top-level `target` remains the first positional argument — the
local path for `push` — so machine callers should read `results[].container` / `results[].path`.
Text mode additionally reports the guest `mode`, `uid`, `gid` (and the push `sha256`); those are
human-facing only. `file pull … -` writes raw bytes to stdout and therefore rejects `--format json`
with exit `2`; the only JSON that can appear for that invocation is the error envelope for the usage
failure (with no `results[]` item).

## Image fields (issues #21, #66)

`images[]` reports the provider's own image store for `lxm image list` (issue #21) and for the new
`publish`/`delete` verbs (issue #66): `{fingerprint, type?, architecture?, aliases?, os?, release?}`.
Every listed fingerprint/alias is usable as `image: local:<ref>` with no fetch.

| Command | `results[]` item | `images[]` content | Warnings worth reading |
|---|---|---|---|
| `lxm image import` | `action: "imported"` | — | — |
| `lxm image publish` | `action: "published"` (or `"would-publish"`), `type`, `changed`, `ok` | The **post-alias** view of the published fingerprint (aliases as requested, `os`/`release` from properties) | `instance "x" was stopped to publish and is left stopped`; `alias "a" repointed from <old> to <new>`; on a failed alias write after a successful publish: `image "<fingerprint>" was published but alias "<name>" could not be set: …` (exit `4`, the image is left in the store for cleanup) |
| `lxm image delete` | `action: "deleted"` (or `"would-delete"`), `changed`, `ok` | The deleted image with the aliases the daemon cascaded with it | `image still referenced by aliases: … (removed with --force)`; `image is the base image of instances: …; they keep running, but recreate/rebuild will need the image again` |

`changed` is `false` for a publish that reused an existing fingerprint and changed no alias. A
`--dry-run` never mutates: `would-publish` reports the instance (the fingerprint is unknown, so
`images[]` is empty), while `would-delete` reports the resolved image and the cascade `--force`
would perform.

## Remote certificate fields (issue #74)

`lxm remote cert-status --format json` emits one envelope whose `remote_certificates[]` array carries
one entry per remote (or the single named remote):

| Field | Type | Meaning |
|---|---|---|
| `remote` | string | Remote name. |
| `certificate` | string | Absolute path of the client certificate in use. |
| `key` | string | Absolute path of its private key (omitted when unknown). |
| `source` | string | `per-remote` when the remote has its own pair, `shared` when it uses `~/.config/lxm/client.{crt,key}`. |
| `common_name` | string | Certificate subject CN (omitted when the pair cannot be parsed). |
| `not_before` / `not_after` | string | RFC 3339 UTC timestamps. |
| `days_remaining` | int | Whole days until `not_after` (negative once expired). |
| `expired` | bool | `true` once `not_after` has passed. |
| `server_fingerprint` | string | Pinned server certificate SHA-256, when one was recorded. |

Expiry is **advisory**: the command exits `0` and reports the state; an expired or unparsable pair
adds a warning (`remote "x": client certificate expired on …`). `--format json` remains a single
document — issue #70 also fixed `lxm remote list --format json`, which now emits one envelope with
`remotes`/`default_remote` instead of two concatenated documents.

## Doctor checks (issue #73)

`lxm doctor --format json` populates `checks[]` with one object per diagnostic line:

```json
"checks": [
  {"status": "OK", "message": "LXD socket reachable"},
  {"status": "WARN", "message": "KVM hardware virtualization (permission denied)"},
  {"status": "SKIP", "message": "provider OVN chassis capability (OVN not installed or no chassis detected)"}
]
```

`status` is one of `OK`, `WARN`, `SKIP`, `INFO`; `message` is the text after the status tag (text
mode keeps printing the historical `[OK] …` lines byte-for-byte). Actionable findings also continue
to appear in the top-level `warnings[]` array, and no check changes the exit code (`0` unless the
provider socket is unreachable when `--skip-remote` is not set). See
[Diagnosing with doctor](../howto/diagnose-with-doctor.md).

## Route plane fields

Fleets that declare [`host_routes:`](manifest.md#host-routes-host_routes) — or member-homed vswitch
segments — add a fleet-scoped route plane. It is fully additive to `lxm/result/v1`:

* **`plan.route_steps[]`** — `{kind, member, destination, via?, device?, metric?, override?, derived?,
  changed, summary?, diff?, warnings?}`. `kind` is `create_route`, `update_route`, `delete_route`,
  or `check_route`; `check_route` is an observation (`changed: false`, never executed) that carries
  warnings only. `derived: "vswitch:<name>"` marks a route generated from a member-homed vswitch
  segment instead of an explicit entry. `metric` is omitted for an unpinned route (the kernel's
  family default is not part of the declared intent and is never compared); a `check_route`
  observation carries the observed metric (which may be `0`).
* **`plan.summary_details.routes`** — the route plane's seven counters; folds into `plan.summary`
  (`create_route`→`create`, `update_route`→`update`, `delete_route`→`delete`,
  `check_route`→`noop`).
* **`route_results[]`** — `apply` execution outcomes, in execution order:
  `{kind, member, destination, changed, ok, duration_ms?, error?}`. `ok: false` means the command
  failed, or the post-apply verification failed (the executor re-observes the FIB and proves the
  declared route actually won; a surviving foreign route or missing managed route is exit `4`).
  Route changes are also folded into the apply headline's change count, and the
  `; N host-route step(s)` suffix reports the number of planned route steps.
* **Phase ordering.** Routes apply after the pre-instance network phase and before any instance
  mutation; a failure aborts the apply before instances are touched. `--dry-run` executes no host
  command and emits no `route_results`, but still counts pending **changed** route steps as changes.
* **Exit mapping.** Declaration problems and foreign-route conflicts are `CONFIG_ERROR` (exit `3`);
  transport failures (permission/CAP_NET_ADMIN, missing `ip`, ssh BatchMode) and failed
  post-apply verification are `PROVIDER_ERROR` (exit `4`). When the best-effort rollback of an
  already-executed step fails too, the secondary rollback failure is included in the step's
  `error` string and the apply error text alongside the primary failure.

Verified excerpt from `lxm apply --format json` (route installed inside a throwaway network
namespace; the anchor instance is a converged `noop`):

```json
"plan": {
  "summary": {"create": 0, "update": 1, "recreate": 0, "delete": 0, "start": 0, "stop": 0, "noop": 1},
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
      "diff": [{"field": "via", "old": "10.30.1.107", "new": "10.30.1.108", "requires_recreate": false}]
    }
  ]
},
"route_results": [
  {"kind": "update_route", "member": "lab", "destination": "10.99.13.0/24",
   "changed": true, "ok": true, "duration_ms": 3}
]
```

## Verified envelopes

### Success (`lxm init --format json`)

```json
{
  "schema": "lxm/result/v1",
  "command": "init",
  "ok": true,
  "target": ".",
  "plan": {
    "summary": {}
  },
  "results": [],
  "warnings": [],
  "errors": [],
  "exit_code": 0
}
```

### Error — `TARGET_NOT_FOUND` (`lxm list --format json --name zzz-nomatch`)

```json
{
  "schema": "lxm/result/v1",
  "command": "list",
  "ok": false,
  "target": "",
  "plan": {
    "summary": {}
  },
  "results": [],
  "warnings": [],
  "errors": [
    {
      "code": "TARGET_NOT_FOUND",
      "message": "no instances found matching filter criteria",
      "retryable": false
    }
  ],
  "exit_code": 5
}
```

### Error — `USAGE_ERROR` carve-out (`lxm shell --format json nomatch`)

The interactive commands reject `--format json` with exit code 2, but they still emit the envelope:

```json
{
  "schema": "lxm/result/v1",
  "command": "shell",
  "ok": false,
  "target": "nomatch",
  "plan": {
    "summary": {}
  },
  "results": [],
  "warnings": [],
  "errors": [
    {
      "code": "USAGE_ERROR",
      "message": "interactive command shell rejects --format json",
      "retryable": false
    }
  ],
  "exit_code": 2
}
```

### Error — `CONFIG_ERROR` (`lxm plan --format json` on a manifest whose mount source does not exist **on a provably-local placement**)

```json
{
  "schema": "lxm/result/v1",
  "command": "plan",
  "ok": false,
  "target": "docs/examples/dev-station.yaml",
  "plan": {
    "summary": {}
  },
  "results": [],
  "warnings": [],
  "errors": [
    {
      "code": "CONFIG_ERROR",
      "message": "config validation \"docs/examples/dev-station.yaml\": mount 0: source path \"/tmp/projects\" does not exist on the placement host: stat /tmp/projects: no such file or directory",
      "retryable": false
    }
  ],
  "exit_code": 3
}
```

## Driving automation from the envelope

Because the envelope always has the same shape, `jq` recipes are stable across commands:

**Check success and read the exit code:**

```bash
lxm plan config/ --format json | jq -r '.exit_code'
```

**Branch on the plan summary:**

```bash
lxm apply config/ --format json > result.json
jq -e '.plan.summary.create == 0' result.json > /dev/null && echo "nothing to create"
```

**Gate on any pending change across planes (including network, raw-OVS and host-route steps):**

```bash
# Fails (exit 1) when anything is pending in any folded counter.
jq -e '([.plan.summary[]] | add) - .plan.summary.noop == 0' result.json > /dev/null \
  && echo "converged" || echo "changes pending"
```

**Gate on pending route drift (route-only changes are folded into `summary`, but the per-plane
view is easier to report):**

```bash
# Any changed host-route step?
jq -e '[.plan.route_steps[]? | select(.changed)] | length == 0' plan.json > /dev/null \
  && echo "routes converged" || echo "route changes pending"

# Which routes change and on which member?
jq -r '.plan.route_steps[]? | select(.changed) | "\(.kind) \(.destination) on \(.member) via \(.via)"' plan.json

# Did every executed route step verify (ok=false includes a failed post-apply check)?
jq -e '[.route_results[]? | select(.ok != true)] | length == 0' result.json > /dev/null \
  && echo "routes verified" || echo "route failure — see .route_results[].error"
```

**Gate on recipe drift (recipe-only drift leaves the instance action `noop`):**

```bash
jq -e '.plan.summary_details.recipes_to_run // 0 > 0' plan.json > /dev/null \
  && echo "recipes would run"

# Which recipes and why?
jq -r '.plan.steps[].recipes[]? | select(.action != "noop_recipe") | "\(.action) \(.path) (\(.reason))"' plan.json
```

**Check what recipes actually ran in an apply:**

```bash
jq -r '.results[] | select((.recipes_run // []) | length > 0) | "\(.container): \(.recipes_run | join(", "))"' result.json
```

**Print the first error message:**

```bash
lxm plan config/ --format json | jq -r '.errors[0].message'
```

**Check for retryable (ETag drift) errors:**

```bash
lxm apply config/ --format json | jq -e '.errors[] | select(.retryable == true)' > /dev/null \
  && echo "drift detected — re-plan and re-apply" || echo "clean"
```

**Fail the pipeline unless the exit code is zero:**

```bash
exit_code=$(lxm plan config/ --format json | jq -r '.exit_code')
[ "$exit_code" -eq 0 ]
```

## Network steps & results

Fleets that use [`vswitches:` / `network_policy:`](manifest.md#virtual-switches-vswitches) produce
an additional, additive surface in the envelope:

* **`plan.summary` is folded across planes.** A network-only change is counted in the same seven
  counters (`create_acl`/`create_vswitch` → `create`, `update_acl`/`update_vswitch` → `update`,
  `delete_vswitch` → `delete`), so `jq -e '.plan.summary.create == 0 and .plan.summary.update == 0'`
  no longer passes while a network step is pending. The same is true for raw-OVS and host-route
  steps (the query must look at the whole summary, not only instance steps).
  `plan.summary_details.network` carries the network counters separately when you need the old
  instance-only view.
* **`plan.checks`** — static routing/topology checks (and, after `apply`, live data-plane assertion
  results). Each entry is `{name, kind, status, message, static, severity?}` where `status` is
  `ok`, `drift`, `warn`, or `skip`. See `ROUTING-SPEC.md` in the repository root (§4 static, §5 live).
* **`plan.ovs_steps`** — raw Open vSwitch reconciliation steps (bridges, flows, L3 ports, mirrors,
  QoS, telemetry) when a manifest declares `ovs:`. Each entry is
  `{kind, bridge, host, changed, summary?, diff?, warnings?}`. See `OVS-SPEC.md` in the repository root §5.
* **`plan.network_steps`** — the reconciliation steps for LXD network ACLs and vswitches, executed
  *before* instance steps (`create_acl`/`update_acl` before `create_vswitch`/`update_vswitch`, so
  a network can always reference its ACL). Each step carries `kind`, `name`, and the payload.
  `create_acl` steps carry a `rules` count diff; `update_acl` steps also carry `diff` entries
  for the `rules` count plus per-rule
  `ingress.added`/`ingress.removed`/`egress.added`/`egress.removed` changes.
* **`network_results`** — the per-step execution outcome from `apply`, alongside `results`:
  `{name, kind, changed, ok, duration_ms}`. A network-step failure is therefore machine-
  distinguishable from an instance-step failure, and aborts the apply **before any instance step
  runs** (networks are prerequisites).
* A failed network step also appears in `errors` with the failing object's name in the `name`
  field (instance errors use `container`).

```bash
# Show the network steps a fleet needs:
lxm plan config/ --format json | jq '.plan.network_steps[] | [.kind, .name]'

# Show the per-plane counts behind the folded summary:
lxm plan config/ --format json | jq '.plan.summary_details'

# Fail a pipeline when a static topology check reports drift:
lxm plan config/ --format json | jq -e '[.plan.checks[]? | select(.status == "drift")] | length == 0'

# Inspect raw-OVS steps (present only when ovs: is declared):
lxm plan config/ --format json | jq '.plan.ovs_steps[]? | [.kind, .bridge, .summary]'

# Verify every network step applied cleanly:
lxm apply config/ --format json | jq -e '.network_results[] | select(.ok != true)' > /dev/null \
  && echo "network failure" || echo "networks clean"
```

## Unix-socket proxy fields

Fleets that declare [`sockets:`](manifest.md#unix-socket-proxies-sockets) add a second proxy
surface without changing existing consumers:

* **`results[].published_sockets`** (`array`, `omitempty`): present on `lxm list` and `lxm status`
  results for every Unix-domain `proxy` device in the instance's effective device set (local +
  profile-provided), sorted by device name:
  `{device, name?, listen, connect, bind, uid?, gid?, mode?, managed}`.
  `listen`/`connect` carry the canonical `unix:` form; `uid`/`gid` are numbers; `mode` is the
  canonical quoted octal string when declared; `name` is derived from a `socket-<name>` device name
  and omitted otherwise; `managed` reflects the `user.lxm.managed` marker (foreign Unix proxy
  devices are included with `managed: false`). `uid`/`gid`/`mode` are omitted when the manifest does
  not declare them — apply the daemon defaults (`uid`/`gid` `0`, `mode` `0644`) if you need the
  effective DAC posture. TCP/UDP `proxy` devices stay in `published_ports`; malformed or non-Unix
  `proxy` devices appear in neither array.
* No envelope version bump; the field is omitted entirely when there are no Unix proxy devices, so
  existing consumers see byte-identical envelopes for socket-free fleets.
* `plan.steps[].diff` uses `sockets[<name>]` (add/remove) and
  `sockets[<name>].listen|connect|bind|uid|gid|mode` (change) field names; create/update payloads
  (`instances_post`/`instance_put`) carry the `socket-*` device maps. An anomalous marker-carrying
  device under a non-`socket-<name>` name is retired with a `devices[<device>]` diff.
* Socket plan warnings (`bind: host` host-local exposure, non-canonical device repair,
  profile shadowing, host-side listener handoff) use the existing top-level `warnings` array; socket
  config errors use the existing exit-3 `CONFIG_ERROR` path (messages catalogued in
  [`SOCKETS-SPEC.md`](https://github.com/aiyor/lxm/blob/main/SOCKETS-SPEC.md) §14), and a missing
  `proxy_unix` daemon capability is exit `4` (`PROVIDER_ERROR`).

Verified excerpt from `lxm list --format json` on a fleet with one socket pair:

```json
{
  "container": "sockets-demo",
  "published_sockets": [
    {
      "device": "socket-agent",
      "name": "agent",
      "listen": "unix:/tmp/lxm-docs-demo/agent.sock",
      "connect": "unix:/run/sshigit/agent.sock",
      "bind": "host",
      "uid": 1000,
      "gid": 1000,
      "mode": "0600",
      "managed": true
    },
    {
      "device": "socket-broker",
      "name": "broker",
      "listen": "unix:/var/tmp/sshigit-broker.sock",
      "connect": "unix:/run/sshigit-broker/sockets-demo.sock",
      "bind": "instance",
      "uid": 1000,
      "gid": 1000,
      "mode": "0600",
      "managed": true
    }
  ]
}
```

A socket field change appears as an ordinary field diff, and `lxm diff` renders it the same way:

```text
$ lxm diff --provider lxd sockets-demo-changed.yaml sockets-demo
Diff for instance sockets-demo (action: update, changed: true):
  - sockets[broker].mode: old=0600 -> new=0660
```

## Related

* [CLI Reference](cli.md) — per-command exit codes and flags.
* [Automating in CI](../howto/automate-ci.md) — end-to-end pipeline patterns.
* [Troubleshooting](../troubleshooting.md) — exit-code → cause → fix matrix.
