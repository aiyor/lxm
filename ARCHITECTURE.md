# lxm v2 Architecture Specification

## 1. Overview & Design Principles

`lxm` is a declarative, infrastructure-as-code fleet management tool for Incus and LXD container and virtual machine fleets. It allows operators to define desired fleet states in structured YAML manifests, compile them into deterministic reconciliation plans, and execute mutations safely and idempotently across Incus and LXD daemons.

The architecture is guided by nine foundational design principles:

1. **Reconciliation as a Control Loop**: `lxm` computes pure, deterministic diffs (**Plans**) comparing desired state (manifests) against live infrastructure (Incus / LXD daemon). Mutation occurs solely through a thin, isolated executor.
2. **The Plan as a First-Class Artifact**: Diffs are materialized, serializable (`--format json`), and machine-readable. Previews (`lxm plan`) and execution (`lxm apply`) consume identical plan objects.
3. **Machine Interface First**: Every CLI command (excluding interactive TTY sessions) outputs structured `lxm/result/v1` JSON envelopes on `--format json`. Exit codes are strictly categorized (0–8; `8` = `ASSERTION_FAILED`, a declared data-plane invariant did not hold while the mutation itself succeeded).
4. **Compiled Manifests**: Source YAML manifests undergo a deterministic 6-step compilation pipeline. All inheritance, directives (`remove`, `replace`), variables (`vars:`), and template parameters (`{{ .Env.* }}`) are fully resolved before plan computation.
5. **Safety by Default**: Dry-run previewing is comprehensive. Destructive steps (e.g. `recreate` fallbacks, snapshot purges) require explicit `--force` flags. Automatic snapshots precede recipe execution.
6. **Security by Default**: SSH host key verification is enforced via a tool-managed `known_hosts` file with advisory file locking (`syscall.Flock`). Sudo passwordless access and SSH key injection are strictly opt-in.
7. **Modular Domain Packages**: Domain logic resides within isolated, testable packages (`config`, `plan`, `apply`, `fleet`, `recipe`, `provider`, `output`).
8. **Selectable & Bounded Parallel Fleet Operations**: Targeting uses expressive selector algebra (union across groups, intersection with names). Fleet execution is bounded and attributable per-container.
9. **Leverage Quality Open Source**: Built using canonical Go libraries (`cobra`, `yaml.v3`, Incus Go SDK `github.com/lxc/incus/v7/client`, LXD client SDK `github.com/canonical/lxd/client`, `cuelang.org/go`, `x/term`, `errgroup`).
10. **Tagged & Enumerable Ownership**: Every object `lxm` creates — instances, networks, ACLs, devices, storage volumes, snapshots, images — is tagged with `user.lxm.managed: "true"` (plus provenance keys where useful), and every tagged object is discoverable through a single inventory surface. Ownership is marker-based, never name-based (see §4.5). Raw-OVS state extends this with a cookie range for flows (declared `id` → cookie) and an explicit Incus-managed XOR lxm-managed invariant per bridge.
    One resource cannot carry `user.*` at all: **kernel routes** have no user metadata, so the host-route plane uses the kernel's own RTPROT tag (`proto`, default 88) as its enumerable ownership marker — the FIB-native analogue of `user.lxm.managed` (§4.5).

---

## 2. Component Topology & Package Architecture

```mermaid
graph TD
    CLI["cmd/lxm (Cobra CLI Shell & Version Wiring)"] --> Output["internal/output (Result Envelopes & Exit Codes)"]
    CLI --> Config["internal/config (Manifest Compilation & CUE Validation)"]
    CLI --> Fleet["internal/fleet (Inventory, Selectors & Host Keys)"]
    CLI --> Plan["internal/plan (Reconciler & Diff Engine)"]
    CLI --> Network["internal/network (ACL Compiler & Generators G0-G11)"]
    CLI --> Apply["internal/apply (Plan Executor & ETag Control)"]
    CLI --> Remote["internal/provider/remote (mTLS, Trust & Remotes Config)"]
    CLI --> Assert["internal/assert (Static Topology & Live Data-Plane Probes)"]
    CLI --> OVS["internal/ovs (Raw Open vSwitch Reconciler & Transport)"]
    CLI --> Hostexec["internal/hostexec (Shared Host Transport)"]
    CLI --> Routes["internal/routes (Host FIB Reconciler)"]

    Config --> Recipe["internal/recipe (Recipe Metadata & Script Validation)"]
    Config --> Proxy["internal/proxydevice (Shared Proxy Ownership & Namespace)"]
    Config --> Ports["internal/ports (TCP/UDP Endpoint Rules & Proxy Encoding)"]
    Config --> Sockets["internal/sockets (Unix-Socket Endpoint & Proxy Encoding)"]
    Plan --> Ports
    Plan --> Sockets
    Plan --> Proxy
    Fleet --> Ports
    Fleet --> Sockets
    Plan --> Network
    Assert --> Plan
    Assert --> Config
    OVS --> Plan
    OVS --> Config
    OVS --> Hostexec
    Routes --> Hostexec
    Routes --> Plan
    Routes --> Config
    Plan --> Provider["internal/provider (Driver Interface & Models)"]
    Apply --> Provider
    Apply --> Recipe
    Apply --> Fleet
    Fleet --> Provider
    Remote --> Provider
    Provider --> Incus["internal/provider/incus (Incus 7.x Client Driver)"]
    Provider --> LXD["internal/provider/lxd (LXD Client Driver)"]
    Provider --> Common["internal/provider/common (Shared Mechanics)"]
    Provider --> Fake["internal/provider/fake (In-Memory Test Driver)"]
```

### Package Responsibilities

* **`cmd/lxm`**: Serves as the CLI entry point and wiring layer. Parses cobra flags, wires signal contexts (`signal.NotifyContext`), handles version stamping (`version`, `commit`, `date`), routes commands (including `lxm remote`, `lxm doctor`, `lxm vswitch gc`), and emits structured results to `internal/output`.
* **`internal/config`**: Owns manifest loading, presence-wins scalar merging, recursive struct merging, list inheritance directives (`remove`, `replace`), template parameter expansion (`{{ .Env.* }}`, `{{ .Vars.* }}`), remote routing (`provider`, `remote`, `target`, `project`, `remotes`), published-port and Unix-socket proxy validation (`ports:`, `sockets:`), and CUE schema validation against `#LXM_AUTHORING` and `#LXM_RESOLVED`.
* **`internal/proxydevice`**: Owns the shared LXD/Incus `proxy`-device primitives used by both declarative proxy features: the ownership marker (`user.lxm.managed`), the namespace marker (`user.lxm.kind`) that partitions the ports and sockets namespaces over the one daemon device type, and the endpoint scheme/boolean parsers the daemons use. Kept stdlib-only so config/plan/fleet/output can share it without cycles.
* **`internal/ports`**: Dependency-free single source of truth for the published-port model: endpoint parse/canonicalization (`netip`, explicit IP literal, 1–65535, no hostnames/zones/4-in-6), dual-stack wildcard listener-conflict semantics, proxy-device encode/decode and marker-based ownership, daemon truthiness for `nat`, and the shared `PublishedPort` JSON projection.
* **`internal/sockets`**: Dependency-free single source of truth for the Unix-socket proxy model: `unix:<absolute path>` parse/canonicalization within the Linux `sun_path` limit, `bind` host/instance direction parsing, listening-socket `uid`/`gid`/`mode` validation/canonicalization, `socket-<name>` device encode/decode, sockets-namespace ownership predicates, and the shared `PublishedSocket` JSON projection.
* **`internal/network`**: Implements the deterministic network compilation and validation engine. Evaluates fleet-scoped virtual switch unions, compiles group-based `network_policy` into network ACLs via generators (G0 intra-switch rules, G1–G2 intra-group, G3–G4 inter-group allow, G5–G6 stateful return, G7 internet egress, G8 internal reject with multi-source DNS carveouts, G9 host gateway port guards, G10 opt-in host-access gateway ingress, G11 external ingress grants), performs CIDR prefix decomposition, and validates instance-NIC integrity.
* **`internal/provider`**: Declares the unified `Driver` interface combining instance, network, storage, image, cluster, and project services with method scoping (`UseProject`, `UseTarget`).
* **`internal/provider/incus`**: Implements `provider.Driver` wrapping the canonical Incus 7.x SDK (`github.com/lxc/incus/v7/client`).
* **`internal/provider/lxd`**: Implements `provider.Driver` wrapping the canonical LXD client SDK (`github.com/canonical/lxd/client`).
* **`internal/provider/common`**: Single-sourced cross-provider mechanics shared by every driver — error/ETag classification, `boot.mode` ↔ `security.secureboot`/`security.csm` translation (VM-gated), byte-size parsing, user-env/UID resolution, IPv4 extraction, async-operation waiting, and interactive-terminal exec. Keeps the LXD and Incus drivers as thin SDK mappings.
* **`internal/provider/fake`**: `FakeDriver`, the universal in-memory `provider.Driver` used by the entire test suite (instances, snapshots, volumes, networks, ACLs, images, cluster, projects) with thread safety and seeding helpers.
* **`internal/provider/remote`**: Manages remote endpoints in `~/.config/lxm/remotes.yaml` with file locking (`remotes.lock`), generates client mTLS certificate pairs (`client.crt`/`client.key`), provides trust-token enrollment, and resolves target drivers dynamically.
* **`internal/plan`**: Implements the reconciliation diff engine. Compares compiled `Manifest` objects against provider instance and network states to generate deterministic `Plan` objects comprising actionable `Step` items (`create`, `update`, `recreate`, `delete`, `start`, `stop`) plus fleet-scoped `NetworkStep`, `OVSStep`, `RouteStep` and `CheckResult` entries. Owns published-port and Unix-socket proxy device diffing/repair, unmarked-device collision errors, proxy plan warnings, and listener-handoff detection for both `ports:` and `sockets:`. `Summarize` folds every executable plane (instances, network, raw OVS, host routes) into the seven summary counters and returns the additive per-plane breakdown (`summary_details`); recipe work is counted separately as `recipes_to_run`.
* **`internal/apply`**: Executes computed `Plan` steps against the provider driver. Enforces Optimistic Concurrency Control (OCC) via single-step ETag discipline, manages automatic snapshots, executes recipes, handles operation cancellation (`op.Cancel()`), orchestrates network creation with member staging and polling, runs the fleet host-route phase (after pre-instance networks, before instances) through an injected `RouteApplier`, and purges host keys on container deletion/recreate.
* **`internal/fleet`**: Provides fleet inventory retrieval, selector evaluation (OR across repeated `-g`/`--group` flags, AND with `--name`), `KnownHostsManager` with advisory file locking (`syscall.Flock`), published-port and published-socket inventory projection, and `--prune` orphan garbage collection.
* **`internal/recipe`**: Loads script bodies and metadata files (`lxm/recipe/v1`), validates POSIX environment variable names, executes script logic inside containers, and manages path-qualified recipe hash metadata (`user.lxm.recipe.<cleaned-relative-path>.hash`).
* **`internal/assert`**: Implements the routing/data-plane assertion feature area (issues #27–#32). Static checks are pure manifest analysis — single-reflector SPOF, reflector-redundancy partiality, originated-prefix overlap, degenerate path-selection topologies, next-hop reachability topology, mixed-MTU paths, and assertion sanity — published as advisory `plan.CheckResult`s. Live probes execute inside declared instances through the provider exec API: ICMP/TCP reachability, DF payload probes for path MTU, and FRR `vtysh` JSON inspection (peer state/prefix counts, origination, RIB failure, path diversity). Never generates routing configuration; explicit non-goals are recorded in `ROUTING-SPEC.md`.
* **`internal/ovs`**: Implements the raw Open vSwitch provider (issue #26): a live-state reader (`ovs-vsctl --format=json`, `ovs-ofctl dump-flows`, `ip`), and a reconciler/executor for lxm-owned bridges, OpenFlow flows, L3 internal ports, SPAN mirrors, per-port QoS and NetFlow/sFlow. Flow identity is the declared `id` hashed into a reserved cookie tag; only lxm-cookie flows are ever deleted, foreign flows are reported and left untouched. Enforces the ownership invariant (a bridge is Incus-managed XOR lxm-managed) and classifies bridge ownership for `lxm doctor`/`lxm ovs status`. Command execution goes through `internal/hostexec` (`local`/`ssh://`, CLI — not OVSDB).
* **`internal/hostexec`**: Owns the one host-command transport shared by every feature that mutates host state (raw OVS, fleet host routes): an injectable `Runner`, local argv execution, and an `ssh -o BatchMode=yes -o ConnectTimeout=10 [-p PORT] [USER@]HOST -- '<POSIX-quoted command>'` contract with no sudo injection and no interactive prompts. `internal/ovs` keeps thin aliases over it. The execution contract is specified in `OVS-SPEC.md` §8.1.
* **`internal/routes`**: Implements the fleet host-route plane (issue #46) and the routing half of member-homed segments (issue #45): bounded live-FIB observation through `hostexec` (`ip -j route show proto <p>` plus exact-destination probes), a pure reconciler implementing the ROUTES-SPEC drift table (create/update/delete/observation, foreign-route safety, override add-before-delete, exact deletion), an executor with re-observation, post-apply verification and rollback, and a manager façade that also emits advisory forwarding-precondition warnings. Ownership is the kernel RTPROT tag (`proto`, default 88); lxm never touches routes it cannot attribute.
* **`internal/output`**: Standardizes stdout/stderr emission using the `lxm/result/v1` JSON envelope format (`schema`, `command`, `ok`, `target`, `plan`, `results`, `warnings`, `errors`, `exit_code`) and enforces the 1-to-1 exit code to error code mapping catalog (`ExitCodeToErrorCode`).

---

## 3. Dataflow & Execution Lifecycle

```mermaid
sequenceDiagram
    autonumber
    actor User
    participant CLI as cmd/lxm
    participant Config as internal/config
    participant Fleet as internal/fleet
    participant Plan as internal/plan
    participant Apply as internal/apply
    participant Driver as Provider Driver (Incus/LXD)

    User->>CLI: lxm apply config/dev.yaml -g dev
    CLI->>Config: LoadConfig("config/dev.yaml")
    Config-->>CLI: *config.Config
    CLI->>Fleet: GetInventory(ctx, svc)
    Fleet->>Driver: ListInstances(ctx)
    Driver-->>Fleet: []provider.Instance
    Fleet-->>CLI: Live Fleet Inventory
    CLI->>Fleet: NewSelector(Opts) & FilterConfigs()
    Fleet-->>CLI: Selected Target Configs
    CLI->>Plan: Reconciler.Compute(Config, LiveSnapshots, HasRebuild)
    Plan-->>CLI: Deterministic Plan
    CLI->>Apply: Executor.Apply(ctx, Plan, Opts)
    loop Per Container Step
        Apply->>Driver: GetInstance(ctx, name) (Fetch Fresh ETag)
        Apply->>Driver: UpdateInstance / RebuildInstance / ExecInstance
        Apply->>Fleet: Purge/Register KnownHosts (Flock Protected)
    end
    Apply-->>CLI: ApplyReport
    CLI->>User: lxm/result/v1 JSON Envelope or Text Output
```

**Apply phase order (single source of truth: `internal/apply/apply.go`).** Fleet-scoped work runs in
a fixed order so that every dependency exists before a consumer starts, and every phase aborts the
apply before any later mutation when it fails:

```
command layer   raw-OVS steps                      (bridge/link prerequisites; before the executor)
Phase -1        remote-image fetch ops
Phase 0         storage volume create/grow
Phase 1         pre-instance network steps         (ACLs, then vswitches; member staging + commit)
Phase 1.5       fleet host routes                  (ROUTES-SPEC §7; needs Phase-1 addresses)
Phase 2         instance steps                     (create/update/recreate/start/stop, wait, recipes)
Phase 3         post-instance volume deletions
Phase 4         post-instance network deletions    (delete_vswitch)
```

Network steps come first because vswitch ACL references and subnet gateways must exist before
routes and instances; host routes come next because a route's next hop may be a Phase-1 address and
instances must not start before their routes exist; instance steps are the only concurrent phase.
The route phase is skipped entirely on `--dry-run`, and a plan containing route steps that reaches
an executor with no route applier wired is an internal error rather than a silent skip.

---

## 4. Key Architectural Mechanisms

### 4.1 Two-Schema CUE Boundary
Configuration validation is divided into two distinct CUE schemas residing in `internal/config/schemas/`:
* **`#LXM_AUTHORING` (`v2.cue`)**: Used for pre-compilation validation and IDE schema export. Accepts user shorthands (string/map mounts, recipe string lists, `~` tilde sources, `vars:` declarations).
* **`#LXM_RESOLVED` (`v2.cue`)**: The strict, authoritative security gate applied to compiled manifests. Rejects all shorthands, directives, and unknown fields. Enforces absolute source paths (`source: =~"^/"`) and clean, non-system mount destinations (`#CleanMountPath`).

### 4.2 Single-Step ETag Discipline & OCC
To prevent stomping concurrent external modifications:
1. Plan computation records the plan-time ETag.
2. Before the first mutating operation of a step, the executor verifies the ETag matches the plan-time ETag. If drift occurred, execution halts with exit code 4 (`retryable: true`).
3. For multi-operation steps (e.g. snapshot -> update -> write recipe hash), the executor fetches a fresh ETag immediately prior to each `PUT`/`PATCH` call.

### 4.3 Advisory File Locking (`syscall.Flock`)
Concurrent fleet operations and parallel SSH connections manipulate `~/.config/lxm/known_hosts`. All reads, `ssh-keyscan` registrations, and `ssh-keygen -R` purges are serialized using `syscall.Flock` on `~/.config/lxm/known_hosts.lock`.

### 4.4 Operation Cancellation & Interactive Carve-Out
* **Cancellation**: Long-running LXD operations are bound to `signal.NotifyContext`. Upon receiving `SIGINT` (Ctrl+C) or `SIGTERM`, the executor invokes `op.Cancel()` on active LXD operations and logs interrupted containers.
* **Interactive Carve-Out**: `lxm shell` and `lxm ssh` attach directly to raw TTY terminal streams. Passing `--format json` to these commands is explicitly rejected with exit code 2.

### 4.5 Ownership Markers & Unified Inventory

`lxm` distinguishes *its own* resources from foreign ones via a single ownership predicate — the
`user.lxm.managed: "true"` config key — never via naming. Name conventions (`lxm-<vswitch>` for
ACLs, `<instance>-<name>` for managed volumes, `user.lxm.snap.` for snapshots, canonical image
aliases) are ergonomic labels only; the marker is the authority for adopt/ignore/GC decisions.

Current tagging status across every resource class:

| Resource | Marker today | Enumerated by |
| :-- | :-- | :-- |
| Instances (containers/VMs) | `user.lxm.managed=true` ✓ | `lxm list` (`internal/fleet/inventory.go`) |
| Networks (vswitch bridges) | `user.lxm.managed=true` ✓ | plan reconcile only |
| Network ACLs (`lxm-<name>`) | `user.lxm.managed=true` ✓ | plan reconcile only |
| NIC devices | Managed as part of instance configuration (`internal/plan/plan.go`) | — |
| Proxy devices (`proxy-*` ports, `socket-*` sockets) | `user.lxm.managed=true` ✓, plus `user.lxm.kind=socket` for the sockets namespace (`internal/proxydevice`) | `lxm list`/`lxm status` (`published_ports`, `published_sockets`) |
| Mount devices | **no marker** | — |
| Storage volumes (disks) | **no marker** (`config: {size}` only) | — |
| Snapshots | name-prefix only (`user.lxm.snap.<inst>-<ts>`) | `lxm snapshot gc --prefix` |
| Images | canonical alias only (`ubuntu/22.04`, `ubuntu/22.04/vm`) | — |
| Host routes (kernel FIB) | **no `user.*`** — kernel RTPROT tag `proto` (default `88`, configurable) | route plane (`ip [-6] -j route show proto <p>`, main table only) |
| Recipe state (`recipes:`) | `user.lxm.recipe.<id>.hash` (`v2:` digest) + `user.lxm.recipe.order` (ordered key list) — instance config keys, not object markers | plan/apply digest comparison; `lxm status` `Recipe Hash Trail:` |

**Kernel-FIB exception (`host_routes:`).** Routes are the only resource class whose marker is a
kernel attribute rather than a config key. The configured RTPROT tag is the entire ownership
predicate: `ip route show proto <p>` enumerates lxm's routes, and lxm never touches a route it
cannot attribute. The tag carries **no per-fleet identity**, which produces the documented
single-fleet-per-proto-per-host invariant (two lxm fleets sharing a tag on one member delete each
other's routes; use a distinct `proto:` per fleet, ROUTES-SPEC §4.4). Deleting the whole
`host_routes:` block *unmanages* the plane (routes are left in place) — the same unmanage-by-omission
rule as networks/OVS bridges.

**Recipe state keys** are not an ownership marker for an object: they record *what ran* so a later
apply can be idempotent. The v2 digest covers the resolved execution inputs (scripts, effective
run-as, sudo/snapshot/retries/env); the order key records the declared sequence and is written only
when a reorder is settled. Planning compares the desired digests with the live keys and never
mutates an instance for recipe-only drift (SPEC_MANIFEST §3.16).

The principle decomposes into two requirements, both tracked as gaps until closed:

1. **Uniform tagging.** Every class must carry `user.lxm.managed=true` at creation. Outstanding gaps:
   storage volumes (closed by the deletion/lifecycle feature), mount devices, and the NIC-device
   marker in the plan path. Snapshots and images currently rely on prefix/alias identity; a decision
   on whether they need a config marker is deferred but recorded here.
2. **Unified enumeration.** One surface must list every tagged object by marker. Today `lxm list`
   covers instances only; networks, ACLs, volumes, snapshots, and images each require a distinct
   probe. The inventory surface (`internal/fleet`) is the designated home for a
   marker-keyed, cross-resource enumeration (e.g. `lxm list --all` or per-resource subcommands).

### 4.6 OVN Virtual Switching & Distributed Datapath Architecture

`lxm` supports two virtual switch backends via `vswitches:`: local Linux Bridges (`type: bridge`) and Open Virtual Network distributed overlay switches (`type: ovn`).

```mermaid
graph TD
    subgraph Host / Cluster Datapath
        VS[vswitches: declaration] --> Bridge[type: bridge - Linux Bridge]
        VS --> OVN[type: ovn - OVN Overlay Switch]
        Bridge --> L2Host[Host Namespace Gateway / Bridge Boundary]
        OVN --> Uplink[Parent Uplink Network: lxdbr0 / incusbr0]
        OVN --> Geneve[Distributed Geneve Tunnels across Cluster Nodes]
    end

    subgraph ACL Compiler Engine (internal/network)
        G0[G0: Intra-switch allow S_V -> S_V (OVN only)]
        G12[G1-G2: Intra-group mutual allow]
        G34[G3-G4: Inter-group direction-aware allow]
        G8[G8: Internal reject with /32 DNS carveouts]
        G9[G9: Host gateway non-DNS port guards]
        G10[G10: Host-access gateway ingress allow - bridge]
        G11[G11: External ingress grants]
    end

    OVN --> G0
    OVN --> G8
    OVN --> G9
    Bridge --> G10
    Bridge --> G11
    OVN --> G11
```

1. **Datapath & ACL Filtering Differences**:
   * **Linux Bridge (`type: bridge`)**: ACLs attach at the boundary between the bridge and host OS namespace. Intra-bridge traffic bypasses the ACL filter (unfiltered L2). The bridge gateway is an IP alias on the host namespace; G8 rejects instance-to-host gateway traffic while preserving DHCP/DNS via provider baseline rules. The same default-reject also blocks host→instance ingress, so `host_access: true` opts in to the G10 gateway-`/32` ingress allow on that bridge.
   * **OVN Overlay (`type: ovn`)**: Operates as a distributed OpenFlow logical switch spanning cluster nodes via Geneve tunnels. Because OVN evaluates ACLs on every logical switch port under a default-reject policy, intra-switch traffic would be blocked without explicit rules. `internal/network` emits **G0** intra-switch allow rules (`allow S_V → S_V`) for OVN virtual switches so instances on the same OVN switch communicate freely.
2. **DNS Resolver Derivation, Leak-Sealing & Host Gateway Protection**:
   * OVN virtual switches derive IPv4 DNS resolvers via a strict 4-step precedence chain in `internal/plan/network.go` (`deriveDNSResolvers`): explicit `VSwitch.DNSResolvers` → vswitch `config["dns.nameservers"]` → uplink parent `config["dns.nameservers"]` → uplink parent `ipv4.address` gateway (IPv4 only, filtered via `To4()`).
   * **G8** generates `/32` resolver carve-out rules permitting UDP/TCP port 53 for internal/RFC1918 resolvers while rejecting all other internal/RFC1918 traffic (public resolvers like `1.1.1.1` are permitted by the G7 wildcard and need no carveout).
   * On **`internet: false`** OVN networks, the compiler emits explicit port 53 (UDP & TCP) reject rules targeting derived upstream resolvers (skipping in-subnet resolvers so intra-subnet DNS resolution continues working). In OVN, the provider daemon maps `reject` to priority 400 (overriding its baseline priority 200 DNS allow), strictly sealing outbound DNS leaks.
   * **G9** port guards explicitly block non-DNS host ports (SSH, API listeners) on the gateway IP.
3. **Cluster Member Staging vs. OVN Creation Polling**:
   * For Linux Bridges (`type: bridge`) on multi-node clusters, the driver performs two-phase cluster member staging (`stageNetworkOnMembers`) with node-specific configurations before cluster-wide activation.
   * Distributed OVN overlay networks (`type: ovn`) are cluster-wide database objects and explicitly bypass per-member staging. Instead, the driver executes fail-closed polling to verify that newly created OVN networks transition out of the `Pending` state before any instance NIC devices are attached.
4. **Host Access & External Ingress Grants (G10/G11)**:
   * `host_access: true` on a grouped **bridge** emits an ingress allow from the bridge gateway (`<ipv4>/32`) to the vswitch subnet so a host-side reverse proxy/SSH jump host can reach instances under the default-reject ACL. It is bridge-only in v1; OVN host traffic traverses the logical router and is rejected at config validation.
   * `network_policy.ingress_allow` emits ingress-only allow rules on every vswitch of the target group, admitting explicit external IPv4 CIDRs on an optional TCP/UDP protocol and port set. Sources are canonicalized with `net/netip`; target-subnet overlaps are rejected because intra-switch traffic is unfiltered; wildcard sources warn. Removal is a tightening ACL update and revokes new flows on the next apply.
5. **Provider Capability Gating & Doctor Probing**:
   * Basic OVN capability is checked via `hasOVNSupport` (accepting `network_ovn`, `network_ovn_nat`, or `network_ovn_acl`). Policy-managed OVN virtual switches (`group:`) configure `security.acls`, which relies on `network_ovn_acl` and `network_acl` support in the provider daemon.
   * `lxm doctor` executes a unique, leak-free throwaway OVN network probe when an active IPv4 uplink bridge is present on the host to verify end-to-end OVS/OVN database connectivity.
