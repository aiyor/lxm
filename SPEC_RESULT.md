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
* `plan` (`object`): Plan summary map and step list (populated for `plan` and `apply`).
* `results` (`array`): List of individual container operation result items (`ResultItem`).
* `network_results` (`array`, additive): List of network-step result items (`NetworkResult`) for
  `vswitches:`/`network_policy:` fleets.
* `ovs_results` (`array`, additive): List of raw-OVS step result items (`OVSResult`) for `ovs:` fleets.
* `images` (`array`, additive): Provider-local image inventory (`ImageInfo`) from `lxm image list`.
* `warnings` (`array`): List of warning message strings emitted during execution.
* `errors` (`array`): List of error objects (`ErrorInfo`) when `exit_code != 0`.
* `exit_code` (`int`): Categorized numeric process exit code (0–7).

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

---

## 3. Exit Code to Error Code Mapping Catalog

Every envelope error object specifies a string `code` that maps 1-to-1 to its corresponding CLI exit code class (`ExitCodeToErrorCode` in `internal/output/envelope.go`):

| Exit Code | String Error Code | Description | Example Trigger |
| :---: | :--- | :--- | :--- |
| **0** | `""` | Success / OK. | Command completed successfully. |
| **1** | `INTERNAL_ERROR` | Unhandled panic, runtime error, or internal crash. | Unexpected runtime failure or context error. |
| **2** | `USAGE_ERROR` | Flag parsing error, missing arguments, or TTY carve-out. | Passing `--format json` to `lxm shell`. |
| **3** | `CONFIG_ERROR` | Schema validation failure, YAML error, unbound variable. | Unbound variable `{{ .Env.MISSING }}`. |
| **4** | `PROVIDER_ERROR` | LXD daemon API error, socket error, ETag conflict. | Daemon connection refused or ETag 412 drift. |
| **5** | `TARGET_NOT_FOUND` | Container name, snapshot, or target set not found. | Selector matching 0 containers or missing target file. |
| **6** | `EXEC_FAILED` | Recipe execution error, non-zero script exit code. | Recipe bash script returning non-zero exit status. |
| **7** | `WAIT_TIMEOUT` | Cloud-init or network readiness timeout exceeded. | Cloud-init wait deadline exceeded (10m). |
| **8** | `ASSERTION_FAILED` | A declared data-plane assertion failed (the command's mutations, if any, completed). | `lxm verify` drift with `severity: error`; `lxm apply` after a failed live assertion probe. |

### Error Sub-Codes & Additional Info
* `CONFIG_WARN_EMPTY_RECIPE`: Emitted as a warning during `lxm compile` when empty/scriptless recipe groups are pruned.
* `retryable` (`bool`): Set to `true` on ETag mismatch errors (`412 Precondition Failed`) to indicate that re-computing the plan and re-applying will resolve the drift.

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
    }
  },
  "results": [
    {
      "container": "dev-station",
      "action": "create",
      "changed": true,
      "ok": true,
      "duration_ms": 1240
    }
  ],
  "warnings": [],
  "errors": [],
  "exit_code": 0
}
```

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
