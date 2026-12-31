# LXM Testing Strategy & Verification Guide

This document defines the comprehensive testing strategy for **LXM**. It establishes the required test workflows and pre-release gates to validate multi-provider support across **Canonical LXD**, **Incus**, and **OVN** distributed networking.

---

## 1. Testing Philosophy & Cadence

LXM employs a two-tier testing hierarchy. Because full end-to-end provisioning requires live hypervisors/daemons and kernel resources, exhaustive end-to-end tests are executed at major release milestones, while fast unit and static analysis gates run continuously.

```mermaid
flowchart TD
    subgraph Tier1["Tier 1: Continuous Automated CI (Every Commit / PR)"]
        A[Go Test with Race Detector] --> B[Go Vet & Static Analysis]
        B --> C[GolangCI-Lint]
        C --> D[Provider Layer Boundary & Import Checks]
    end

    subgraph Tier2["Tier 2: Pre-Release End-to-End Test Suite (Major Milestones)"]
        E[LXD Host Environment] --> G[Container & VM Lifecycle]
        F[Incus Lab Environment] --> G
        G --> H[Network & Policy Enforcement]
        H --> I[In-Guest Exec & Interactive Terminal]
        I --> J[Cluster & Remote Transport Validation]
        J --> K[Idempotency & Zero-Drift Verification]
    end

    Tier1 --> Tier2
```

### Testing Cadence
1. **Continuous (CI / Local Dev)**:
   - Executed on every pull request and commit.
   - 100% mocked via `internal/provider/fake` and `net/http/httptest`.
   - Completes in seconds.
2. **Pre-Release Milestone Gates**:
   - Executed prior to tagging releases or merging major architectural milestones.
   - Validates live reconciliation against both **Canonical LXD** and **Incus** daemons.

---

## 2. Multi-Provider Coverage Matrix

All core LXM features must be validated across the supported hypervisors and configuration permutations:

| Capability Area | Canonical LXD (6.x+) | Incus (6.x+) | OVN (Implemented) | Verification Method |
| :--- | :--- | :--- | :--- | :--- |
| **Container Creation & Update** | Supported | Supported | Supported | `lxm apply` + config mutation |
| **VM (UEFI Secureboot)** | Supported (`boot.mode`) | Supported (`security.secureboot`) | Supported | VM boot + agent handshake |
| **VM (UEFI NoSecureboot)** | Supported (`boot.mode`) | Supported (`security.secureboot=false`) | Supported | VM boot + agent handshake |
| **VM (Legacy BIOS / CSM)** | Supported (`boot.mode=bios`) | Supported (`security.csm=true`) | Supported | VM boot + agent handshake |
| **Host Directory Mounts** | Supported (`mounts`) | Supported (`mounts`) | Supported | In-guest file I/O & dynamic update |
| **Shadowed mount destinations (issue #63)** | Implemented (static gate) | Implemented (static gate) | N/A | `internal/plan` + `cmd/lxm` tests: prefix matrix, absent/safe paths, plan/apply/diff text+JSON warnings; live image-dependent E2E is heuristic |
| **Tenant-Scoped Mount Volumes (`volumes:`)** | Implemented (static gate) | Implemented (static gate) | N/A | `internal/config`/`internal/plan`/`cmd/lxm` tests: resolution, scope errors, literal-root guard, shared-writable warning; live multi-tenant E2E pending |
| **Device Passthrough (`devices:`)** | Implemented (static gate) | Implemented (static gate) | N/A | `internal/config`/`internal/plan`/`cmd/lxm` tests: create/update/remove/in-place/idempotence; live `/dev/kvm` gate pending |
| **Provider Config Passthrough (`config:`)** | Implemented (static gate) | Implemented (static gate) | N/A | reserved-key validation, marker-managed diff/removal, idempotence; live `security.nesting` gate pending |
| **Managed Storage Disks** | Supported (`disks`) | Supported (`disks`) | Supported | Custom pool volume allocation |
| **Disk Detach & Volume Delete** | Supported (`attach: false` / `status: absent`) | Supported | Supported | Device detachment & volume lifecycle |
| **VSwitch (Bridge)** | Supported (`bridge`) | Supported (`bridge`) | N/A | Bridge creation & IPAM |
| **VSwitch (OVN)** | Supported | Supported | Supported (`ovn`) | `test-ovn-e2e.sh`, run per provider (§2.1) |
| **Network ACLs / Policies** | Supported (`network_acl`) | Supported (`network_acl`) | Supported | Kernel / OVN packet drop & ping test |
| **Published Ports (`ports:`)** | Supported (`proxy`, `nat`) | Supported (`proxy`, `nat`; ≥6.15 for `user.*` device-key semantics) | N/A | `test-ports-e2e.sh`; host-side TCP/UDP connect, device inspect, idempotency |
| **Unix Sockets (`sockets:`)** | Supported (`proxy`, `proxy_unix`, `proxy_unix_dac_properties`); live-verified on LXD 6.10.1 | Implemented; **live gate pending** (Incus daemon not reachable in the verification environment) | N/A | `test-sockets-e2e.sh`; `bind=instance`/`bind=host` reachability, DAC ownership, per-instance isolation, idempotency |
| **In-Guest Script Execution** | Supported | Supported | Supported | `lxm script` exit codes |
| **Interactive Terminal Raw Mode** | Supported | Supported | Supported | `lxm shell` window resize / signals |
| **Remote HTTPS / mTLS** | Supported | Supported | Supported | Token trust handoff & remote apply |
| **Clustered Member Staging** | Supported | Supported | Supported | `lxm apply` on multi-node cluster; member-targeted create is rejected by the mock if it carries a cluster-wide key |
| **Provider-Local Images (`local:`)** | Supported (unit + fake store) | Supported (unit + fake store) | N/A | `lxm image list|import`; no-fetch plan/create |
| **Raw OVS Provider (`ovs:`)** | Supported (host OVS, CLI transport) | Supported | N/A | No live OVS in this environment; add `test-ovs-e2e.sh` |
| **Routing Assertions (`routing:`/`assertions:`)** | Supported (unit + live ping/path-MTU) | Supported | N/A | FRR fabric gate pending; static rules and payload probes exercised |
| **Recipe provisioning (`recipes:`, digest state, drift visibility)** | Supported (fake-driver unit + CLI tests; live gate pending) | Supported (same) | N/A | Pillar 1 scenarios 5–8; `internal/plan/recipes_test.go`, `internal/apply/recipes_test.go`, `internal/recipe/recipe_test.go`, `cmd/lxm/recipes_test.go` |
| **Readiness gates (`wait:`, VM boot completion, exec fallback)** | Supported (scripted fake-driver units) | Supported (same) | N/A | Pillar 1 scenario 8; `internal/apply/readiness_test.go`, `cmd/lxm/recipes_test.go` (`TestRun_WaitExecFailClosed`) |
| **Host routes & member-homed L3 routing (`host_routes:`, `hosts:`, `vswitches[].member`, issues #45/#46)** | Supported (unit + command-level; real-kernel netns E2E) | Supported (same) | N/A | `make -C simulation test-host-routes` (manual, root); `internal/routes/*_test.go`, `internal/config/{hosts,host_routes}_test.go`, `cmd/lxm/{host_routes_integration,member_segments}_test.go`, `internal/apply/route_phase_test.go`; live multi-host cluster gate pending (Pillar 10) |

> **Per-provider OVN note**: OVN e2e coverage is only meaningful when the gate (`test-ovn-e2e.sh`)
> has passed live against **each** daemon. A single run against whichever CLI happens to be present
> does **not** satisfy the "LXD: Supported" / "Incus: Supported" claims above — run it once with
> `PROVIDER_CLI=lxc` (LXD) and once with `PROVIDER_CLI=incus` (Incus), or via the `test-ovn-lxd` /
> `test-ovn-incus` Make targets (§4).

### 2.1 Feature → E2E Gate Registry & Coverage Rule

Every major feature must ship a dedicated end-to-end gate, be recorded in this registry, and be
wired into the Pre-Release procedures (§4). A feature may **not** be considered "verified" until its
gate has passed live against **each** supported provider it touches.

| Major Feature | Unit / Golden / Property Tests | E2E Gate | Providers | Wired into |
| :-- | :-- | :-- | :-- | :-- |
| Managed virtual switches & segmentation (`bridge`) | `internal/network`, `internal/plan`, `internal/config` | `simulation/scripts/test-lxd-e2e.sh` | LXD; Incus lab | §4 Step 2 / Step 3 |
| Dual-provider engine (Incus) | `internal/provider/{fake,incus,lxd}` | `simulation/scripts/test-incus-e2e.sh`; `simulation/incus` Makefile (`test-local` / `test-remote` / `test-cluster-placement`) | Incus | §4 Step 3 |
| OVN virtual switches & microsegmentation (`type: ovn`) | `internal/network` (G0/G8 golden + decomposition property), `internal/plan` (immutable drift), `internal/config` (parent/driver/MTU) | `simulation/scripts/test-ovn-e2e.sh` | LXD **and** Incus (run per provider) | §4 Step 2 / Step 3 |
| VM data disks (`disks:`) | `internal/config`, `internal/apply` | `test-lxd-e2e.sh` (disk lifecycle steps) | LXD | §4 Step 2 |
| Declarative port publishing (`ports:`) | `internal/ports`, `internal/config`, `internal/plan`, `internal/fleet`, `internal/network`, `cmd/lxm` | `simulation/scripts/test-ports-e2e.sh` | LXD **and** Incus (run per provider) | §4 Step 2 / Step 3 + Pillar 6 |
| Mount volumes & tenant scope (`volumes:`, issue #60) | `internal/config`, `internal/plan`, `cmd/lxm` | `cmd/lxm/issues_59_60_test.go` + `internal/config/volumes_test.go` | static gates | plan/apply exit codes, warnings, payloads |
| Device passthrough (`devices:`, issue #59) | `internal/config`, `internal/plan`, `cmd/lxm` | `cmd/lxm/issues_59_60_test.go` + `internal/plan/devices_test.go` | static gates | create/update/remove payloads, idempotence |
| Provider config passthrough (`config:`, #59 enabler) | `internal/config`, `internal/plan`, `cmd/lxm` | `internal/config/instance_config_test.go` + `internal/plan/instance_config_test.go` | static gates | reserved keys, marker ownership, idempotence |
| Declarative Unix-socket proxying (`sockets:`) | `internal/sockets`, `internal/proxydevice`, `internal/config`, `internal/plan`, `internal/fleet`, `internal/output`, `cmd/lxm` | `simulation/scripts/test-sockets-e2e.sh` | LXD verified (6.10.1, 11/11); Incus pending (run per provider) | §4 Step 2 / Step 3 + Pillar 7 |
| Host access & external ingress grants (`host_access`, `ingress_allow`) | `internal/config`, `internal/network`, `internal/plan`, `cmd/lxm` | Live LXD 6.10.1 bridge run: default host block, `host_access` restore, tailnet-source TCP grant, removal/revocation, idempotent re-plan | LXD verified; Incus pending | §4 Step 2 / Step 3 |
| Declarative deletion & `--prune` | `internal/plan`, `internal/apply` | **(gap — no E2E gate yet)** | — | Pillar 1 §3 scenario 4 |
| Cloud images (`image_remotes`) | `internal/config/image.go` | **(gap — no E2E gate yet)** | — | — |
| Clustered network staging (`vswitches:` on a cluster, issues #20/#23) | `internal/provider/{incus,lxd}` (mock enforces the member-specific rejection), `internal/plan`, `cmd/lxm` | `simulation/incus` cluster placement gate + a staged-create scenario (pending: no live cluster in this environment) | Incus/LXD cluster | §4 Step 3 |
| Provider-local images & airgapped (`image: local:`, `lxm image list\|import`, issues #21/#34) | `internal/config/image.go`, `internal/plan`, `cmd/lxm/image.go` | **(gap — needs a live provider store; import/list unit tests with the fake driver cover the logic)** | LXD; Incus | New |
| Adoption ergonomics (omitted `user:`, unmanaged-subnet adoption, derived image identity, issue #33) | `internal/config`, `internal/plan`, `internal/fleet` | `internal/fleet` + live `lxm list`/`lxm plan` comparison against a hand-created container (LXD verified during development; add to `test-lxd-e2e.sh`) | LXD; Incus | §4 Step 2 |
| Post-create failure semantics (issue #34) | `internal/apply` | Fake-driver unit tests (exec-not-found soft skip; created-and-managed message); live-image case covered by the non-cloud-init scenario | LXD; Incus | Pillar 1 |
| Routing & data-plane assertions (`routing:`, `assertions:`, `lxm verify`, issues #27–#32) | `internal/assert` (static rules + FRR JSON fixtures), `cmd/lxm` (plan/apply/verify integration), `internal/config` | **(gap — needs a live FRR fabric for the BGP probes; payload/reachability probes were exercised on a real LXD container)** | FRR inside LXD/Incus containers | New |
| Raw Open vSwitch provider (`ovs:`, issue #26) | `internal/ovs` (runner/canonicalisation/reconciler/status; 82% coverage), `cmd/lxm` (plan/apply/doctor/ovs) | **(gap — no OVS daemon in this environment; add a `test-ovs-e2e.sh` on a node with `openvswitch-switch`)** | Hosts running OVS | New |
| Fleet host routes & member-homed segment routing (`hosts:`, `host_routes:`, `vswitches[].member`/`via`, issues #45/#46) | `internal/routes` (parser/drift table/executor/resolve incl. IPv6, metric pin, override add-first + rollback, exact deletion, verification), `internal/config` (`hosts`, `host_routes`, vswitch member/via, union/CUE/migrator), `internal/hostexec` (shared transport), `internal/plan` + `internal/apply` (route steps, summary folding, Phase 1.5 ordering, abort/dry-run), `cmd/lxm` (plan/apply text+JSON, exit 3/4, bounded scope, re-home guard, derived routes, placement warnings) | **`make -C simulation test-host-routes`** (`simulation/scripts/test-host-routes-e2e.sh`; root + netns + reachable provider; stages: create/converge, IPv6, update, foreign conflict, override, override+metric, failed add, removal, plane-only cleanup, unrelated-host scope, permission hint, ssh transport) — **Tier-2 manual gate**; live multi-host cluster run for derived `member:` routes pending | Any Linux host with iproute2/`ip -j`; provider daemon for apply's instance phases | §4 Step 2 (host) + Pillar 10 |
| Recipe provisioning, drift visibility & state migration (`recipes:`, issues #47/#48) | `internal/plan` (`recipes_test.go`: create/unchanged/new/changed/run_as/reorder/recreate/removal/collision/missing file), `internal/apply` (`recipes_test.go`: per-recipe skip, force, recreate, order, stopped instance, failure persistence; `readiness_test.go`), `internal/recipe` (digest v2 coverage + legacy tolerance), `cmd/lxm` (`recipes_test.go`, `output_test.go`: plan/apply/diff text + JSON) | **live Pillar 1 scenarios 5–8 (fake-driver today; add to `test-lxd-e2e.sh` for the LXD host gate)** | LXD; Incus | §4 Step 2 + Pillar 1 |
| Container filesystem storage volumes (`disks:` on containers, issue #72) | `internal/config` (accept/block-mode/bus guard), `internal/plan` (device shape, filesystem VolumeOps, shadow warning), `cmd/lxm` | live LXD gate: create + noop + online grow + detach-only removal + recreate/detach data persistence (verified LXD 5.21.11) | LXD verified; Incus pending | §4 Step 2 |
| Scoped external egress (`network_policy.egress_allow`, issue #75) | `internal/config` (canonicalization/validation), `internal/network` (union/validation/compile), `internal/plan` (ACL diff/tighten) | live LXD bridge gate: allowed port reachable, other internal port and external destination rejected, removal revokes, idempotent re-plan (verified LXD 5.21.11) | LXD verified; OVN/Incus source-verified only | §4 Step 2 |
| Plan digest + explicit offline preview (`plan.sha256`, `--offline`, `apply --expect-plan-sha256`, issue #71) | `internal/plan` digest determinism/exclusion tests, `cmd/lxm` offline/fail-closed/binding tests | live LXD gate: plan digest stable across identical runs; apply mismatch aborts before mutation; corrupt manifest changes the digest | LXD verified | §4 Step 1 (CLI) + Step 2 |
| File transfer (`lxm file push|pull`, issue #67) | `cmd/lxm` file tests (round trip, modes, stdin/stdout, create-dirs, dir/symlink refusal, JSON) | live LXD gate: 1 MiB binary round trip, mode/uid/gid on create, overwrite warning, `-p`, stdout streaming (verified LXD 5.21.11) | LXD verified; Incus source/fake only | §4 Step 2 |
| Image publish/delete (`lxm image publish|delete`, issue #66) | `cmd/lxm` image publish tests (ordering, failure-preserves-alias, collision, idempotence, delete force gates, JSON) | live LXD gate: publish stopped container, alias create/repoint, alias preserved on publish failure, delete by alias/fingerprint dry-run; live mutation gate pending in this environment | LXD partially verified (read-only + dry-run) | §4 Step 2 |
| Remote trust hardening (`--server-fingerprint`, per-remote certs, cert-status/rotate-cert, issue #74) | `internal/provider/remote` (fingerprint parse/match, cert generation/validity/perms, mTLS enrollment helper), `cmd/lxm` (fail-closed add, pinning, rotation, cert-status) | httptest mTLS server gate for online re-enrollment; live remote node gate pending (no remote daemon in this environment) | TLS harness verified | §4 Step 1 (unit) |
| Doctor provider awareness + Incus/Linux-7 AppArmor advisory (issue #73) | `cmd/lxm` doctor tests (version/kernel/AppArmor matrix, group/provider labels, checks[] JSON) | live LXD gate: provider-aware lines, no false-positive advisory on LXD; Incus 6.0.x host gate pending | LXD verified (negative case) | §4 Step 2 |
| Script/run delivery & machine output (`--env` commas, JSON stdout/stderr, argv delivery, issue #68) | `internal/recipe`, `internal/apply`, `cmd/lxm` tests | live LXD gate: 210 KiB script, stdin-EOF semantics, no body in `/proc/<pid>/cmdline`, comma env, failure JSON (verified LXD 5.21.11) | LXD verified | §4 Step 2 |
| Restart-required container config keys (issue #69) | `internal/plan` classification matrices, `internal/apply` stop/put/start ordering, `cmd/lxm` plan/apply/diff text+JSON | live LXD gate: `security.privileged` change restarts and takes effect (`uid_map`), `raw.apparmor` hot-applies without restart, pending-idmap warning | LXD verified | §4 Step 2 |
| Docs examples & CLI conformance (user-guide gates) | — (offline static gate) | `.github/workflows/docs.yml`: `lxm <cmd> --help` Usage-line conformance for every non-interactive command, `docs/examples/` + every per-tutorial subdirectory compile with zero `CONFIG_WARN`, `plan` on `dev-station.yaml`/`sockets-demo.yaml`, `doctor --skip-remote docs/examples/`, `mkdocs build --strict`, markdown-link-check | Any | `.github/workflows/docs.yml` (runs on `docs/**`/`mkdocs.yml` changes) |

**Coverage rule.**
- *Major feature* (new provider backend, new network type, new resource lifecycle) ⇒ a dedicated
  E2E script wired into Step 2/3 and a registry row above, verified live against every affected
  provider before the feature is marked done.
- *Minor change* (bug fix, CLI flag, validation tweak, edge case) ⇒ targeted unit / golden /
  property tests in the touched package, plus the relevant edge-case scenario in the affected Pillar
  below. The full E2E suite is not required for minor changes, but the touched area must have its
  edge cases exercised.

---

## 3. Core Test Pillars

### Pillar 1: Container & Virtual Machine Lifecycle

Validates instance provisioning, in-place reconciliation, power management, rebuilds, and storage snapshot rollback.

```mermaid
sequenceDiagram
    autonumber
    actor Dev as Developer / LXM
    participant Daemon as Provider Daemon (LXD / Incus)
    participant Guest as Container / VM

    Dev->>Daemon: lxm plan (Compute initial drift)
    Dev->>Daemon: lxm apply (Create instance + vswitch + ACL)
    Daemon->>Guest: Start instance & wait for guest agent
    Dev->>Guest: lxm script (Validate in-guest execution)
    Dev->>Daemon: lxm snapshot create (Capture point-in-time)
    Dev->>Daemon: lxm apply (In-place config & limit mutation)
    Dev->>Daemon: lxm rollback (Restore snapshot)
    Dev->>Daemon: lxm plan (Verify idempotency: 0 changes)
```

#### Test Scenarios:
1. **Creation & Boot Verification**:
   - Provision a Linux container (`type: container`).
   - Provision a Linux virtual machine (`type: virtual-machine`, `boot_mode: uefi-nosecureboot`, resource limits: CPU/Memory/Disk).
   - Assert guest agent connectivity (`wait.agent: 1m`).
2. **In-Place Mutation & Rebuild**:
   - Mutate environment variables, CPU limits, memory limits, and custom devices.
   - Assert changes are applied in-place without instance recreation.
   - Update instance image; assert `lxm apply` safely rebuilds or recreates according to policy.
3. **Snapshot & Rollback**:
   - Create snapshot: `lxm snapshot <instance> snap1`.
   - Mutate guest state (e.g. create a file in guest).
   - Rollback snapshot: `lxm rollback <instance> snap1`.
   - Assert guest state was restored.
4. **Orphan Pruning**:
   - Delete instance from manifest.
   - Run `lxm apply --prune .`.
   - Assert orphaned instances are cleanly stopped and deleted.
5. **Recipe drift visibility & state (issues #47/#48)**:
   - Add `recipes:` to an already-converged instance; `lxm plan` must print
     `Recipes: N to run, 0 unchanged` plus one `run_recipe ... (new)` line per recipe while the
     instance line stays `noop`; `lxm apply` runs them and reports `; N recipe(s) run`.
   - Re-plan: `Recipes: 0 to run, N unchanged`; apply executes **zero** recipes.
   - Edit one script: plan shows `run_recipe <name> on <instance> (changed <old8>→<new8>)`; apply
     re-runs **only that recipe** (per-recipe skip), not the whole instance's recipe set.
   - Add a recipe to the middle of the list: plan shows `run_recipe <new> ... (new)` for **only**
     the added recipe; apply runs only it and re-runs no survivor.
   - Change the group list order (a relative-order change of the recipes present in both the stored
     and declared order): plan shows `reorder_recipes <recipe> on <instance> (order)` per recipe;
     apply re-runs every declared recipe in the new declared order. A pure add/remove is **not**
     reorder drift.
   - Remove a recipe from the manifest: plan shows `forget_recipe ... (removed)` and apply deletes
     the stale `user.lxm.recipe.*.hash` key without executing anything and without re-running the
     survivors.
   - Legacy-digest migration: seed a live instance with a matching pre-v2 bare 64-hex digest;
     plan/apply report the recipe unchanged, apply upgrades the value to `v2:<hex>` **without**
     running it (no mass re-run on upgrade).
   - `lxm plan --force` previews the forced re-run (`reason: force`) and `lxm apply --force` runs
     every declared recipe; a recreate with preserved digests re-runs all recipes **without**
     `--force` (the rebuild preserves `user.*`).
6. **Recipe failure semantics**:
   - Make the second of two recipes fail; assert exit 6, the post-mutation annotation ("instance
     ... was created/updated ... re-running apply is safe"), the first recipe's digest persisted,
     the failed recipe's selected-but-uncompleted digest **cleared** (not left matching), and the
     next apply — without `--force` — reports `run_recipe ... (new)` for the failed recipe only and
     runs only it.
   - Interrupt an apply mid-recipe: the interrupted recipe's digest is cleared using a short
     detached-context write, so the next plan retries it instead of claiming convergence.
   - Fail a recipe during a `recreate`: the rebuild preserves `user.*`, so the failed recipe's old
     matching digest must be cleared; the next apply retries only that recipe.
7. **Stopped-instance recipe skip**:
   - Declare `state: stopped` with a new recipe; apply must skip execution with the warning
     `<container|virtual machine> "<name>" is not running; skipping N recipe(s)`, **not** reconcile
     the order key (a pending reorder must retry after start), and leave the digest absent so a
     later start+apply runs it.
   - Reorder recipes on a stopped instance, then start it and apply: the reorder is retried (the
     order key was not written while the guest was stopped) and every recipe runs in the new order.
   - A stopped **recreate** is the exception: the rebuild replaced the root filesystem, so the
     skipped recipes' digests are cleared and they run after a later start.
8. **Readiness fallback & fail-closed `wait.exec`**:
   - On an image without cloud-init: apply warns `cloud-init not installed on <type> "<name>";
     falling back to exec readiness`, then `waiting for exec on "<name>" (no cloud-init)`, and
     succeeds when the exec probe succeeds (issue #34 preservation: a missing cloud-init alone must
     not fail a successful create).
   - On an image without cloud-init and no explicit `wait.network`/`wait.exec`: the implicit
     `wait.network: 60s` gate is skipped and apply warns
     `no readiness gate available on <type> "<name>" (no cloud-init; declare wait.exec to fail closed)`.
   - On an image without cloud-init but with an **explicit** `wait.network` (or `wait.exec`):
     the network gate stays active and can fail with exit 7 as declared.
   - Network gate with a missing `hostname` binary (exit 127 **or** the daemon's
     `executable file not found` exec error): warns `hostname not installed on <type> "<name>"
     (skipping network wait)` and skips the gate instead of polling to the timeout.
   - With `wait.exec` + `required: true` and an exec probe that never succeeds: exit 7 with
     `exec readiness probe timed out after ...`; with `required: false` the same case warns only.
   - A cloud-init **exec error** (the daemon could not run the probe, not a missing binary) is
     `PROVIDER_ERROR`/exit 4 for both `required: true` and `required: false` — `required` governs
     gate timeouts, not provider exec failures.
   - VM boot gate: scripted `systemctl is-system-running` returning exit 1 / `starting` is **not**
     ready; `running`/`degraded` is; a required agent timeout exits 7 and the message says
     `virtual machine`.

---

### Pillar 2: Network & Micro-Segmentation Policies

Validates software-defined virtual switches (bridges and OVN overlays) and network ACL policy compilation.

```mermaid
flowchart LR
    subgraph WebGroup["Group: web (vswitch: lxd-webbr0 / 10.70.0.0/24)"]
        Web1["lxd-c-web (10.70.0.98)"]
    end

    subgraph DBGroup["Group: db (vswitch: lxd-dbbr0 / 10.75.0.0/24)"]
        DB1["lxd-c-db (10.75.0.223)"]
    end

    Web1 -->|Egress ALLOW (TCP/ICMP)| DB1
    DB1 -.->|Egress REJECT (Port Unreachable)| Web1
    Web1 -->|Internet Egress ALLOW| External["0.0.0.0/0"]
    DB1 -.->|RFC1918 Egress REJECT| ExternalPrivate["10.0.0.0/8"]
```

#### Test Scenarios:
1. **vswitch & ACL CRUD**:
   - Plan and apply manifests defining isolated vswitches (`group: web`, `group: db`).
   - Verify ACL rules attached to bridges (`security.acls` and `security.acls.default.ingress.action: reject`).
2. **Traffic Isolation & Policy Enforcement**:
   - **Allowed Direction (Web $\rightarrow$ DB)**: Verify connection or ICMP reachability from `web` to `db`.
   - **Blocked Direction (DB $\rightarrow$ Web)**: Verify packet drop or ICMP destination port unreachable when `db` attempts to initiate connections to `web`.
   - **Intra-Group Isolation**: Verify instances within the same group can communicate by default.
   - **RFC1918 Egress Carve-Outs**: Verify egress to internet (`0.0.0.0/0`) is allowed while private subnets (`10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`) are blocked when not explicitly allowed.
3. **Host access & external ingress grants (issue #14)**:
   - **Default host block**: with a grouped bridge and no `host_access`, assert host→instance SSH is rejected by the ingress default; enable `host_access: true`, re-plan (one `update_acl` with `ingress.added` from the gateway `/32`), apply, and assert host SSH succeeds while instance→host gateway services remain blocked.
   - **External grant**: apply `ingress_allow` for a source CIDR and port range; assert the selected source/port is admitted and other ports/sources still hit the reject default. Remove the grant, assert `ingress.removed`/`tightened: true`, apply, and assert new connections are refused (established flows may persist until conntrack expiry).
   - **Validation/idempotency**: invalid CIDR/port/protocol, duplicate rules, unknown target group, ungrouped/OVN `host_access`, wildcard-source warning; a second plan after apply is a no-op.
4. **OVN Overlay Networks (`type: ovn`)** — executed by `simulation/scripts/test-ovn-e2e.sh`, run against **both** LXD and Incus:
   - **Provisioning**: create OVN networks with mandatory `parent` uplink binding; verify `type: ovn` and router/switch allocation; verify `mtu:` maps to `bridge.mtu` (Geneve 1442 default) and reconciles on drift.
   - **G0 intra-switch (T3-OVN)**: instances on the same OVN switch (same subnet) communicate unhindered under `security.acls.default.*.action: reject` — the crux of the OVN compiler.
   - **Cross-subnet forward (T1-OVN)**: policy `web → db` permits the forward flow; replies ride conntrack (stateful).
   - **Reverse isolation (T2-OVN)**: `db → web` initiation is rejected; must be asserted with a hard failure on violation.
   - **G8 decomposition & quarantine**: `internet: true` allows WAN egress while RFC1918 / `internal_cidrs` / sibling subnets are rejected; the emitted reject set never overlaps the own subnet or any permitted egress (property-tested in `internal/network`).
   - **DNS Resolution on `internet: true` (T6-OVN)**: assert instance DNS resolution through the carved-out uplink resolver on grouped OVN networks.
   - **Host Gateway Port Protection (T7-OVN)**: assert that non-DNS ports (SSH `:22`, API `:8443`, web services) on the carved host gateway resolver `/32` are strictly rejected by G9 port guards.
   - **Isolated Network DNS Leak-Seal (T8-OVN)**: assert that on `internet: false` OVN networks, port 53 access to the upstream uplink resolver is rejected.
   - **In-Network Resolver & Intra-Switch DNS (T9-OVN)**: assert that in-network DNS resolvers located within `S_V` remain accessible via G0 on `internet: false` networks without being blocked (R8).
   - **Immutability (Exit 3)**: in-place drift of `type`, `parent`, or `ipv4` is refused at plan time.
   - **Extension gating (Exit 4)**: planning refuses OVN vswitches when the provider lacks the `network_ovn` extension.
   - **Zero-drift (T5-OVN)**: a re-plan immediately after apply reports 0 steps.
   - **Cluster (T4-OVN)**: cross-node Geneve connectivity on a multi-node cluster — **known gap**, not yet covered by the single-node script; must be added before OVN can be declared cluster-verified.

---

### Pillar 3: Command Execution & Interactive Terminal

Validates both non-interactive script execution and raw PTY terminal streaming.

#### Test Scenarios:
1. **Non-Interactive Batch Execution (`lxm script` / `lxm run`)**:
   - Stream standard output and standard error separately.
   - Propagate non-zero exit codes (e.g. exit code `42` returned as `42`).
   - Handle command timeout and context cancellation.
2. **Interactive Terminal (`lxm shell`)**:
   - Terminal raw mode (`term.MakeRaw`) and clean terminal restoration on exit.
   - Terminal window resize (`SIGWINCH`) propagating to remote container/VM session.
   - Interrupt forwarding (`SIGINT` / Ctrl+C) forwarded to in-guest process without terminating LXM client.

---

### Pillar 4: Cluster Placement & Remote HTTPS Transport

Validates multi-node cluster awareness and secure remote API communication over TLS/mTLS.

#### Test Scenarios:
1. **mTLS Token Handoff**:
   - Add remote using trust token: `lxm remote add <name> https://<ip>:8443 --token <token> --provider <lxd|incus>`.
   - Verify certificate trust and project selection.
2. **Cluster Member Staging**:
   - On a multi-node cluster, verify pending networks are staged on all online cluster members prior to cluster-wide network creation.
   - Verify instance targeted placement via `target: <node-name>`.

---

### Pillar 5: Storage Volumes, Directory Mounts & Disk Lifecycle

Validates host filesystem pass-through mounts, managed storage disk provisioning, hotplugging, detachment, and safe volume deletion.

```mermaid
flowchart TD
    subgraph Provisioning["1. Provisioning Phase"]
        M1["Host Directory Mounts (shift, readonly)"]
        D1["Custom Storage Volumes (size, pool)"]
    end

    subgraph DynamicMutation["2. Post-Provisioning Lifecycle"]
        M2["Dynamic Mount Addition / Removal"]
        D2["Dynamic Disk Hotplug (New volume)"]
        D3["Disk Detach (attach: false - Volume Preserved)"]
        D4["Disk Deletion (status: absent - Volume Purged)"]
    end

    Provisioning --> DynamicMutation
```

#### Test Scenarios:
1. **Host Directory Mounts (`mounts`)**:
   - **Initial Provisioning**: Configure directory pass-through with UID/GID shifting (`shift: true`), read-only (`readonly: true`), or recursive flags. Verify file accessibility from inside container and VM.
   - **Dynamic Addition**: Add a new host mount to an existing instance manifest and run `lxm apply`. Verify new mount path is immediately available without recreation.
   - **Dynamic Removal**: Remove a host mount from the manifest and run `lxm apply`. Verify device entry is unmapped.
2. **Managed Storage Disks (`disks`)**:
   - **Initial Volume Allocation**: Define custom block or filesystem storage disks (`size: 10GiB`, `pool: default`, `path: /var/lib/data`). Verify custom storage volume is created in Phase 0 before instance attach.
   - **Dynamic Hotplug**: Append an additional managed disk to a live instance manifest. Verify disk volume is created and attached without recreation.
   - **Disk Detachment (`attach: false`)**: Set `attach: false` on an attached disk. Verify device is removed from instance while underlying storage volume remains preserved in the storage pool.
   - **Disk & Volume Deletion (`status: absent`)**: Set `status: absent` on a managed disk. Verify instance device is detached and custom storage volume is deleted from the storage pool.

### Pillar 6: Declarative Port Publishing (`ports:`)

Validates proxy-device reconciliation, host-side reachability, fleet-wide listener constraints, and
the NAT/VM path. Live coverage lives in `simulation/scripts/test-ports-e2e.sh`; the fake-driver
suites exercise the plan/apply/CLI surfaces deterministically (`internal/ports`,
`internal/config/ports_test.go`, `internal/plan/ports_test.go`, `internal/fleet`,
`internal/network`, `cmd/lxm/ports_test.go`).

#### Test Scenarios:
1. **Container non-NAT create/update/remove**: apply `ports: [{name: web, listen: 127.0.0.1:PORT, connect: 127.0.0.1:80}]` to a container running a local HTTP server; assert host `curl 127.0.0.1:PORT` returns the served body; change `listen`, apply, assert old port closes and new one serves; remove the entry, apply, assert the `proxy-web` device is gone and the port is closed.
2. **Idempotency**: re-plan after apply ⇒ `noop`; device map byte-identical.
3. **Fleet conflict & ownership**: two manifests declaring the same listener ⇒ `lxm plan` exit 3 citing both files; a hand-created unmarked `proxy-web` device ⇒ plan/apply exit 3 (no adoption); a malformed marker-carrying device is repaired/removed rather than failing the plan.
4. **VM NAT**: apply a VM with a static bridged IPv4 and `nat: true`; assert the host listen address forwards to the guest service. VM without `nat: true` and loopback+NAT manifests are rejected with exit 3 before any daemon mutation.
5. **Unsupported NAT parent guard**: `nat: true` with the connect NIC on a declared OVN vswitch or a live OVN/macvlan/physical/sriov network ⇒ exit 3 (daemon NAT path only supports bridged/routed NICs).
6. **Listener handoff warning**: move a listener from instance A to B in one plan; assert the warning in text/JSON; with default concurrency, allow `-j 1` to guarantee ordering, or re-run apply.
7. **Output surfaces**: `lxm list`/`lxm status` text and `--format json` expose `published_ports`; `lxm diff` shows `ports[...]` fields; envelopes remain valid `lxm/result/v1` without a version bump.

### Pillar 7: Declarative Unix-Socket Proxying (`sockets:`)

Validates proxy-device reconciliation for Unix-domain sockets in both directions (`bind: instance`
and `bind: host`), listening-socket DAC ownership, path-uniqueness constraints, and the shared
ports/sockets ownership namespace. Live coverage lives in
`simulation/scripts/test-sockets-e2e.sh`; the fake-driver suites exercise the plan/apply/CLI
surfaces deterministically (`internal/sockets`, `internal/proxydevice`,
`internal/config/sockets_test.go`, `internal/plan/sockets_test.go`, `internal/fleet`,
`internal/output`, `cmd/lxm/sockets_test.go`). The gate passed **11/11 scenarios on LXD 6.10.1
LTS** (exit 0); Incus coverage is pending (see §2).

#### Test Scenarios:
1. **`bind: instance` create/forward**: apply a container socket whose `listen` path is created inside the instance and whose `connect` path is a host-owned socket; assert the instance-side listener exists with the declared `uid`/`gid`/`mode` and that a client inside the container reaches the host service.
2. **Access control**: with mode `0600` owned by uid 1000, assert the owner connects and a different uid is denied; a broker that is absent produces a clean client failure, and a restarted broker reconnects on the next connection (per-connection relay).
3. **Idempotency**: re-plan after apply ⇒ `noop`; a socket field change applies as an online update with no restart.
4. **Per-instance isolation**: two instances may declare the same instance-side `listen` path while reaching distinct host sockets through distinct per-instance devices.
5. **`bind: host` direction**: a host-side listener with host DAC relays to a container-side service; the host-side socket appears with the declared `uid`/`gid`/`mode`.
6. **Fleet & ownership constraints**: duplicate host-side path across manifests ⇒ plan exit 3 citing both files; duplicate instance-side listen path within one instance ⇒ exit 3; an unmarked `socket-<name>` device ⇒ plan/apply exit 3 (no adoption); a malformed marker-carrying device is repaired/removed rather than failing the plan.
7. **Container-only & capability gates**: `sockets:` on a virtual machine ⇒ exit 3; a provider lacking `proxy_unix` (or `proxy_unix_dac_properties` with `uid`/`gid`/`mode`) ⇒ exit 4.
8. **Lifecycle & failure modes**: a missing listening-side parent directory fails cleanly at apply (exit 4); device removal retires the device; the documented stale instance-side socket file remains (harmless, no longer relays) and is re-used when a socket is re-added on the same path; host-side cleanup is LXD `bind: host`-only and Incus never removes it; re-plan after removal is a noop.
9. **Output surfaces**: `lxm list` `SOCKETS` column, `lxm status` `Unix Sockets:` block, `lxm diff` `sockets[...]` fields, and additive `published_sockets` in `--format json`; envelopes remain valid `lxm/result/v1` without a version bump.

### Pillar 8: Routing Intent & Data-Plane Assertions (`routing:` / `assertions:`)

Validates the observation-only routing model (issues #27–#32): the static topology rules, the live
FRR/payload probes, severity semantics, and the plan/apply/verify surfaces. Unit coverage lives in
`internal/assert/{static_test,live_test}.go` (table-driven manifests + fake `provider.Driver` with
FRR JSON fixtures), `cmd/lxm/checks_test.go` (plan static-check surface and post-apply live checks)
and `internal/config` (validation/inference). `cmd/lxm/verify.go` prints the check report and exits
`8` (`ASSERTION_FAILED`) on severity-error drift.

#### Test Scenarios:
1. **Static topology rules**: single route reflector with ≥2 clients warns (`routing/single-reflector`); two reflectors with a client missing one warns (`routing/reflector-redundancy`); overlapping `originate` prefixes warn (`routing/prefix-overlap`); originate-and-peer-with-overlapping-origin warns (`routing/degenerate-topology`); reflector/client on different parents without `next_hop_self` warns (`topology/next-hop`); mixed-MTU multicasts warn (`mtu/mixed-path`); unresolved assertion references warn.
2. **Addressing resolution (PR-review F3)**: peers resolve via `routing.address`, `networks[].ipv4` and `router_id`; an unresolved **iBGP** peer warns (`routing/unresolved-peer`) instead of silently disabling the topology rules; an annotated reflector remains analysable under its raw address when no instance declares it; off-fleet eBGP peers are not reported.
3. **Live probes**: ICMP/TCP reachability ok/drift; path-MTU DF probe drifts when the payload is not end-to-end usable; `bgp-peer` established-with-low-`PfxRcd` drifts; prefix absent from the RIB vs absent from the BGP table are distinct drifts; RIB-failure drift; `path-diversity` below `min_paths` drifts; missing `vtysh`/`ping` is a `skip` with the reason (never a pass); `severity: warn` drift does not fail the command.
4. **Surfaces**: `lxm plan` prints `Checks:` and serialises `plan.checks[]`; `lxm apply` runs the same live probes post-convergence and exits 8 on drift without rolling back; `lxm verify` reports the same checks read-only (`--static-only`/`--skip-static`).
5. **Compile gate**: `docs/examples/routing/` compiles with zero `CONFIG_WARN` and its static checks report the intentional single-reflector warning.

### Pillar 9: Raw Open vSwitch Provider (`ovs:`)

Validates the raw-OVS reconciler (issue #26) without requiring a live datapath: the `Runner`
transport is injected, so every OVS command is asserted at argv level. Coverage lives in
`internal/ovs/*_test.go` (cookie identity, canonicalisation parity against prototype-quoted real
`dump-flows` lines, reconcile/execute idempotency, foreign-flow safety, mirror/QoS/telemetry,
status parsing) and `cmd/lxm/ovs_integration_test.go` (plan/apply/doctor wiring, ownership-conflict
exit 3, warning propagation).

#### Test Scenarios:
1. **Flow identity & safety**: `id` → cookie is stable; cookie 0 (table-miss) is never foreign; a foreign cookie is reported and never deleted in any operation; an action/match change is an update (delete-by-cookie + add), not add+delete; two ids colliding on one crc32 is a plan error.
2. **Idempotency**: re-plan after apply ⇒ zero changes; re-apply ⇒ zero mutating commands.
3. **Objects**: bridge create/update (immutable `fail_mode`/`datapath_id` drift is a hard error), L3 internal ports + addresses/routes, SPAN mirrors, ingress policing, NetFlow/sFlow create/replace/clear; undeclared lxm objects are warned about, never deleted.
4. **Ownership**: a bridge also declared with `driver: openvswitch` is refused (exit 3); an unmarked existing bridge warns; the lxm marker is written on create.
5. **Surfaces**: `lxm plan` prints `OVS: N step(s)` and serialises `plan.ovs_steps[]`; warnings reach the plan warning surface; `lxm apply` runs the steps before the network/instance phases and records `ovs_results[]`; `lxm ovs plan|status` are read-only; `lxm doctor` reports host capability/ownership when the target dir declares `ovs:`.
6. **Operator diagnostics (PR-review F1/F2/F4)**: a `Permission denied` database-socket failure adds the privilege/socket/transport hint; a missing `ovs-vsctl` explains the local-host default and how to declare `bridges[].member`; `lxm ovs plan --hosts NAME=TARGET` overrides a declared host for one run and malformed overrides exit 2.

### Pillar 10: Fleet Host Routes & Member-Homed Segments (`host_routes:`, `hosts:`, `vswitches[].member`; issues #45/#46)

Validates the fleet host-route plane and the routing half of member-homed segments. The full
feature contract is [`ROUTES-SPEC.md`](ROUTES-SPEC.md); the network object is NETWORK-SPEC §8.7.
Unit/command-level coverage lives in `internal/routes` (observation parser, drift table, executor,
resolver, error hints), `internal/config` (`hosts`/`host_routes`/vswitch member+via, union, CUE,
migrator), `internal/plan`/`internal/apply` (route steps, summary folding, Phase-1.5 ordering,
abort and dry-run), `cmd/lxm` (plan/apply text+JSON, derived routes, re-home guard, placement
warnings) and `internal/hostexec` (shared transport).

#### Test Scenarios:
1. **Create/update/delete & idempotency**: apply installs a `proto 88` route; re-plan converges;
   changing `via` plans `update_route`; removing the last declaration plans `delete_route`; only
   lxm-tagged routes are mutated and unrelated routes are untouched.
2. **IPv6 & metrics**: an IPv6 destination applies and converges despite the kernel's `metric
   1024` default; a pinned nonzero IPv6 metric converges; `metric: 0` on IPv6 is rejected at
   config load (exit 3). IPv4 override with a pinned metric must remove the connected route
   (FIB-key change), not leave it winning.
3. **Foreign routes & override**: a foreign route with different intent is exit 3 without
   `override: true`; with it, the exact foreign/connected route is replaced and post-apply
   verification fails (exit 4) if a foreign route survives. A foreign route with identical intent
   is an observation, never adopted.
4. **Override safety/rollback**: an override whose add fails (unreachable gateway) leaves the
   connected route intact (add-first); a pinned-metric collision exact-deletes with rollback; a
   verification failure rolls back executed actions and reports `route_results[].ok=false` with the
   error (and any rollback failure) on the result and the apply error.
5. **Removal/cleanup scope**: `entries: []` with an explicit `members:` scope deletes orphaned
   managed routes; the home member of each declared member-homed vswitch is part of the
   observation scope (so re-home is detectable and another segment's home host is cleaned);
   unrelated `hosts:`/`ovs.hosts:` keys and unrelated cluster members are never contacted and can
   never lose routes; deleting the whole block unmanages and leaves routes.
6. **Derived member-homed routing (#45)**: a `vswitches[].member` segment derives one override
   route per other cluster member via the home underlay (URL, explicit ssh target, or `via:`);
   explicit `host_routes` entries win with a warning; a single-member cluster derives nothing; a
   non-clustered provider / OVN segment / unknown member / unresolvable underlay exits 3; an
   unreadable cluster state during an online plan/apply exits 4; re-homing a segment fails the plan
   with remediation instead of looping traffic.
7. **Placement warnings**: a live instance NIC (`network:`/`parent:`, profile-expanded devices) on
   a non-home member, and a leaf manifest `target:` on a non-home member before creation, warn;
   never an error (placement is a provider scheduling property).
8. **Forwarding advisories**: `net.ipv4.ip_forward=0` (and IPv6 `conf/all/forwarding` for v6 route
   work) warns on affected members including the home member of a homed segment; an unreadable
   `/proc` warns instead of failing; the exit code is unchanged.
9. **Transport & exit codes**: `hosts:`/`ovs.hosts` merged-view conflicts are exit 3; an
   unresolvable member is exit 3; a transport/`ip` failure is exit 4 with the permission / missing
   iproute2 / old-`ip -j` / ssh auth-vs-connection hint; `--target` does not filter route members;
   the interactive destructive gate counts `delete_route` steps and a declined prompt preserves the
   routes.

#### Manual real-kernel gate

`sudo make -C simulation test-host-routes` runs `simulation/scripts/test-host-routes-e2e.sh`:
root, iproute2 6.x, a reachable LXD/Incus daemon for apply's instance phases, and a built lxm
binary. The local-transport stages run inside a dedicated network namespace (create/converge,
IPv6, update, foreign conflict, override, override+metric, failed add, removal, plane-only
cleanup, bounded scope, permission hint); the ssh stage runs in the host namespace and is skipped
gracefully when no BatchMode ssh to localhost is usable. This is a **manual Tier-2 pre-release
gate**, not a CI workflow. Live multi-host verification of derived `member:` routes is still
pending (no privileged multi-host cluster in CI) and must be run on the lab cluster before the
member-homed feature is claimed live-verified.

---

## 4. Pre-Release Test Execution Procedures

Prior to merging any release or milestone branch, follow this step-by-step verification checklist.

### Step 1: Automated Unit & Static Analysis Gate

```bash
# 1. Run full test suite with race detector
go test -count=1 -race ./...

# 2. Run static analysis and linting
go vet ./...
golangci-lint run ./...

# 3. Verify zero forbidden dependencies in core packages
! grep -rE "canonical/lxd" internal/plan internal/apply internal/config internal/network internal/output internal/fleet cmd/lxm
! grep -rE "canonical/lxd/shared/units" internal/

# 4. Build release binary
go build -o bin/lxm ./cmd/lxm
```

**Docs examples & CLI-reference gate** (mirrors `.github/workflows/docs.yml`; run whenever a change
touches user-visible strings, flags, or `docs/**`):

```bash
# 1. Every documented command Usage line must match the binary byte-for-byte
doc=docs/reference/cli.md
for cmd in apply plan diff list status init run script snapshot rollback shell include compile doctor completion file; do
  usage="$(./bin/lxm "$cmd" --help 2>&1 | sed -n '/^Usage:/{n;p;}')"
  grep -qF -- "$usage" "$doc" || { echo "MISSING usage: $cmd -> $usage"; exit 1; }
done
grep -qF -- "  lxm ssh <name> [ssh_args...]" "$doc"
# Nested subcommands (issues #66/#67/#74) — mirrors .github/workflows/docs.yml.
for nested in "file push" "file pull" "image publish" "image delete" "remote add" "remote cert-status" "remote rotate-cert"; do
  read -r -a parts <<< "$nested"
  usage="$(./bin/lxm "${parts[@]}" --help 2>&1 | sed -n '/^Usage:/{n;p;}')"
  grep -qF -- "$usage" "$doc" || { echo "MISSING usage: $nested -> $usage"; exit 1; }
done

# 2. Every example manifest directory compiles with zero CONFIG_WARN
targets=(docs/examples/)
for d in docs/examples/*/; do
  grep -lE '^name:|^schema:|^base:|^image:' "$d"*.yaml "$d"*.yml >/dev/null 2>&1 && targets+=("$d")
done
for target in "${targets[@]}"; do
  out="$(./bin/lxm compile "$target" 2>&1)" || { echo "$out"; exit 1; }
  echo "$out" | grep -q CONFIG_WARN && { echo "warnings in $target"; exit 1; }
done

# 3. Offline plan gates and doctor smoke (--offline is explicit since issue #71)
mkdir -p /tmp/projects && ./bin/lxm plan --offline docs/examples/dev-station.yaml
./bin/lxm plan --offline docs/examples/sockets-demo.yaml
./bin/lxm doctor --skip-remote docs/examples/
./bin/lxm doctor --skip-remote docs/examples/ --format json | jq -e '.checks | length > 0'

# 3b. Plan-digest gate (issue #71): the digest is deterministic and bound to apply.
digest_a="$(./bin/lxm plan --offline docs/examples/dev-station.yaml 2>/dev/null | sed -n 's/^Plan SHA-256: //p')"
digest_b="$(./bin/lxm plan --offline docs/examples/dev-station.yaml 2>/dev/null | sed -n 's/^Plan SHA-256: //p')"
[ -n "$digest_a" ] && [ "$digest_a" = "$digest_b" ] || { echo "plan digest is not deterministic"; exit 1; }

# 4. Site build (strict) when MkDocs is available
mkdocs build --strict
```

> **Root specs are not built by MkDocs.** `.github/workflows/docs.yml` only triggers on
> `docs/**`/`mkdocs.yml` changes, so a change confined to root specs (`ROUTES-SPEC.md`,
> `SPEC_MANIFEST.md`, …) does not run the site gate. When a spec edit adds or renumbers a section
> that another spec or `docs/**` references as `§N`, verify every added cross-reference by grepping
> the target file for the heading (there is no automated anchor checker today), and run the docs
> gate locally if the change also touches `docs/**`.

---

### Step 2: Canonical LXD Live Verification (Host)

Execute the end-to-end verification against the local Canonical LXD daemon:

```bash
# 1. Run doctor diagnostics
./bin/lxm doctor

# 2. Execute automated LXD E2E test (bridge networks, containers/VMs, mounts, disks, ACLs)
./simulation/scripts/test-lxd-e2e.sh

# 3. Execute automated OVN E2E test against the LXD host
PROVIDER_CLI=lxc ./simulation/scripts/test-ovn-e2e.sh

# 4. Execute automated Unix-socket proxy E2E test (bind=instance, bind=host, DAC, isolation, cleanup)
PROVIDER_CLI=lxc ./simulation/scripts/test-sockets-e2e.sh

# 5. File transfer gate (issue #67): round trip binary bytes and modes.
./bin/lxm file push ./README.md lxd-test-web:/tmp/lxm-readme.md --mode 0640
./bin/lxm file pull lxd-test-web:/tmp/lxm-readme.md /tmp/lxm-readme.out
cmp ./README.md /tmp/lxm-readme.out && echo "file round trip OK"

# 6. Image publish gate (issue #66): publish a stopped probe instance and delete the image again.
#    (Run on a disposable instance; the publish/delete e2e mutation gate.)
./bin/lxm image publish lxd-test-web --alias lxm-e2e/golden --replace-alias
./bin/lxm image delete lxm-e2e/golden --force

# 7. Scoped egress gate (issue #75): apply the `docs/examples` network with an egress_allow rule and
#    verify the allowed external endpoint is reachable while other destinations stay refused.

# 8. Execute the fleet host-route E2E gate (root + network namespace; Tier-2 manual gate).
#    Needs a reachable provider for apply's instance phases; the ssh stage skips without sshd/key.
sudo LXM_BIN="$PWD/bin/lxm" make -C simulation test-host-routes
```

> OVN on LXD requires the daemon to expose the `network_ovn` + `network_acl` extensions (the script
> skips gracefully if the host lacks OVN support). Run the OVN gate again against Incus in Step 3 —
> a single-provider pass does not satisfy the matrix's "Supported" claims for both daemons.

*Manual LXD Test Steps:*
```bash
# Create scratch manifest directory
mkdir -p .scratch/test_lxd
cat << 'EOF' > .scratch/test_lxd/_base.yaml
schema: lxm/config/v2
base: true
provider: lxd
image: images:debian/12/cloud
user: debian
wait: { agent: 1m }
vswitches:
  - name: lxd-test-webbr0
    ipv4: 10.70.0.1/24
    group: web
  - name: lxd-test-dbbr0
    ipv4: 10.75.0.1/24
    group: db
network_policy:
  allow:
    - from: web
      to: db
      direction: egress
EOF

cat << 'EOF' > .scratch/test_lxd/web.yaml
schema: lxm/config/v2
include: [_base.yaml]
name: lxd-test-web
type: container
status: present
groups: [web]
networks: [{ name: eth0, parent: lxd-test-webbr0 }]
EOF

cat << 'EOF' > .scratch/test_lxd/db.yaml
schema: lxm/config/v2
include: [_base.yaml]
name: lxd-test-db
type: virtual-machine
status: present
groups: [db]
vm: { boot_mode: uefi-nosecureboot }
limits: { cpu: 2, memory: 2GiB, disk: 10GiB }
networks: [{ name: eth0, parent: lxd-test-dbbr0 }]
EOF

# Plan, apply, and verify
./bin/lxm plan .scratch/test_lxd
./bin/lxm apply .scratch/test_lxd

# Verify in-guest command execution
./bin/lxm script lxd-test-web -- uname -a
./bin/lxm script lxd-test-db -- uname -a

# Verify policy enforcement (DB must NOT be able to reach Web — assert both directions)
WEB_IP=$(lxc list "^lxd-test-web$" --format json | jq -r '.[0].state.network.eth0.addresses[] | select(.family=="inet").address')
DB_IP=$(lxc list "^lxd-test-db$" --format json | jq -r '.[0].state.network.enp5s0.addresses[] | select(.family=="inet").address')
if ! lxc exec lxd-test-web -- ping -c 2 -W 2 "$DB_IP" >/dev/null 2>&1; then
    echo "FAIL: Web -> DB traffic was blocked (policy allows web -> db)"
    exit 1
fi
echo "PASS: Web -> DB allowed as configured"
if lxc exec lxd-test-db -- ping -c 2 -W 2 "$WEB_IP" >/dev/null 2>&1; then
    echo "FAIL: DB -> Web traffic was NOT blocked"
    exit 1
fi
echo "PASS: DB -> Web blocked as configured"

# Verify idempotency
./bin/lxm plan .scratch/test_lxd  # Must return: 0 to create, 0 to update, 0 to recreate, 0 to delete

# Clean up
lxc delete -f lxd-test-web lxd-test-db
lxc network delete lxd-test-webbr0
lxc network delete lxd-test-dbbr0
lxc network acl delete lxm-lxd-test-webbr0
lxc network acl delete lxm-lxd-test-dbbr0
rm -rf .scratch/test_lxd
```

---

### Step 3: Incus Live Verification (Incus Lab VM / Cluster)

Execute the end-to-end verification against an Incus daemon / cluster:

```bash
# 1. Provision Incus Lab VM (if not already running)
make -C simulation/incus provision

# 2. Run in-VM single-node Incus verification
make -C simulation/incus test-local

# 3. Test remote HTTPS mTLS communication from host to Incus Lab VM
make -C simulation/incus test-remote

# 4. Execute the automated OVN E2E suite inside the Incus Lab VM
#    (rebuilds the in-VM lxm binary, then runs test-ovn-e2e.sh; skips if the
#    inner Incus lacks the network_ovn extension)
make -C simulation/incus test-ovn

# 5. Multi-node cluster verification (2-node Incus cluster: Geneve overlays, placement)
make -C simulation/incus cluster-2node
make -C simulation/incus test-cluster-placement

# 6. Execute the Unix-socket proxy E2E suite against the Incus daemon
#    (pending: Incus was not reachable in the verification environment; the
#    script is provider-parameterized and must pass before Incus is claimed)
PROVIDER_CLI=incus ./simulation/scripts/test-sockets-e2e.sh

# 7. Verify in-guest script execution, snapshots, and idempotency
lxc exec lxm-incus-lab -- su - lxm -c 'lxm plan /opt/lxm-src/simulation/incus/vm/lab/single-node'

# 8. Member-homed segment routing (#45) on the multi-node lab cluster — apply a
#    vswitches[].member fleet (with hosts: transports) and verify the derived
#    override routes on the other member(s), plan convergence, and the re-home
#    rejection. Manual: no privileged multi-host cluster in CI.
```

---

## 5. Failure Remediation & Diagnostic Protocols

If a pre-release gate fails:

1. **Daemon Socket Reachability**:
   - For LXD: Check `ls -la /var/snap/lxd/common/lxd/unix.socket` and `lxc info`.
   - For Incus: Check `ls -la /var/lib/incus/unix.socket` and `incus info`.
2. **Network ACL & Firewall Blockages**:
   - Check nftables / iptables rules: `sudo nft list ruleset | grep lxm`.
   - Verify `security.acls` on the bridge device.
3. **VM Agent Timers**:
   - If VM agent handshake times out, verify KVM acceleration (`/dev/kvm` read/write permissions) and guest `incus-agent` or `lxd-agent` services.
4. **ETag Conflict Retries**:
   - If concurrent modifications cause HTTP 412 / ETag mismatch errors, ensure driver re-fetches latest state before applying mutations.
5. **OVN DNS Resolution** (known risk area, Pillar 2):
   - If instance DNS fails on a grouped OVN network, remember that the provider prioritizes rules by action (`drop > reject > allow`), so lxm's G8 rejects (e.g. `10.0.0.0/9`) out-rank both the G7 wildcard allow and daemon default routing. A private uplink resolver (e.g. `10.0.3.1`) falls inside the reject set.
   - Verify with `getent hosts deb.debian.org` (or `incus exec <c> -- getent hosts ...`); check `network show <ovn>` for the advertised `dns.nameservers`.
   - Remediation: set `dns.nameservers` on the OVN network to non-RFC1918 resolvers, or carve the uplink subnet/DNS out of the reject set (compiler change), or declare the uplink as a permitted egress.
