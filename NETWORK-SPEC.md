# NETWORK-SPEC — Managed Virtual Switches & Network Segmentation

**Feature**: `vswitches:` and `network_policy:` — declarative management of LXD virtual bridges and
group-based traffic policy, compiled deterministically into LXD network ACLs.

**Status**: IMPLEMENTED and verified against a real LXD 6.9 daemon (nftables backend). This
document is the authoritative specification of the feature as shipped; the behavior described here
is pinned to LXD 6.9 at implementation time.

**Schema**: `lxm/config/v2`. Companion user documentation: `docs/howto/configure-networking.md`,
`docs/howto/manage-host-routes.md` (host routes and member-homed segments), `docs/reference/manifest.md`,
`docs/reference/results-and-exit-codes.md`, `docs/reference/conntrack-lifecycle.md`.
Host-route mechanics are specified in [`ROUTES-SPEC.md`](ROUTES-SPEC.md).

---

## 1. Overview & Goals

`lxm` attaches NIC devices to bridges (`nictype: bridged`, parent defaulting to `lxdbr0`), but by
default does not manage the LXD network objects themselves. This feature adds:

1. **`vswitches:`** — declarative management of LXD *managed virtual switches* (bridges), so VM and
   container fleets can live on separate networks with controlled inter-network traffic.
2. **`network_policy:`** — a group-based traffic policy compiled deterministically into **LXD
   network ACLs**, supporting:
   - isolated networks (outbound internet only; cannot initiate traffic toward any internal
     network),
   - networks that communicate mutually,
   - network groups: intra-group allow, inter-group deny by default, with explicit selective
     allowances between groups,
   - scoped external grants: explicit external IPv4 CIDRs/ports admitted inbound
     (`ingress_allow`) or outbound from an `internet: false` group (`egress_allow`, issue #75).

### 1.1 Why "vswitches"

LXD manages five network types: `bridge`, `ovn`, `macvlan`, `physical`, `sriov`. Only `bridge` and
`ovn` are *managed switches* with LXD-run IPAM/DHCP; macvlan/physical/sriov are passthrough uplink
types that never carry a managed subnet. The umbrella term **vswitch** covers exactly — and only —
that object family. v1 manages `type: bridge`; `ovn` is a future additive relaxation that unlocks
the stronger OVN ACL feature set. The instance-level `networks:` field (NIC list) keeps its name;
NICs join a vswitch via the existing `parent:` key.

### 1.2 Locked design principles

1. **The vswitch subnet is explicit.** Every managed vswitch declares its IPv4 CIDR. All ACL
   compilation uses concrete CIDR subjects — never LXD selector syntax (`@internal`/`@external`),
   which is OVN-only and unsupported on bridges.
2. **Deny-by-default inside the policy world; untouched outside.** Only vswitches assigned a
   `group` receive ACLs. Ungrouped vswitches keep stock LXD behavior (fully open, NAT-routed).
3. **Additive plan schema.** Network reconciliation steps are separate step entries executed
   strictly before instance steps.
4. **Unmanaged-by-omission.** Removing a vswitch from manifests stops managing it; `lxm` never
   deletes networks or ACLs in v1.
5. **Isolation defaults conservative.** Where a trade-off exists between operator convenience and
   isolation, isolation wins; convenience is available via explicit opt-in.

## 2. Verified LXD constraints (these drive the design)

Constraints were verified against the LXD 6.x reference documentation:
[How to configure network ACLs](https://documentation.ubuntu.com/lxd/en/latest/howto/network_acls/),
[Network ACLs reference](https://documentation.ubuntu.com/lxd/en/latest/reference/network_acls/),
[Bridge network reference](https://documentation.ubuntu.com/lxd/en/latest/reference/network_bridge/).

| # | Constraint (paraphrased from the docs) | Consequence for this feature |
| :- | :-- | :-- |
| C1 | Bridge ACLs apply only on the boundary between the bridge and the LXD host; they **cannot** filter traffic between instances on the same bridge. | **Segmentation granularity is per-vswitch.** Instances that must be isolated from each other MUST be on separate vswitches. No intra-vswitch rules are generated. |
| C2 | ACL groups and network selectors (`@internal`/`@external`) are **not supported on bridges** (OVN-only). | Compilation uses only concrete CIDR subjects. "Internet" is an `allow` to `0.0.0.0/0` plus higher-priority explicit `reject` rules for internal CIDRs (C3). |
| C3 | Rule priority is **action-based**, not list-order: `drop` > `reject` > `allow` > default action (default `reject`). | Explicit `reject` rules deterministically outrank any `allow` regardless of specificity. This is the enforcement backbone — and the reason subtraction must be done by **CIDR decomposition**, not list removal (§5.2). |
| C4 | LXD baseline network service rules are added **before** ACL rules and cannot be blocked by them. | DHCP/DNS from instances to the vswitch gateway (`.1`) is guaranteed. `lxm` generates no service rules and cannot break them. |
| C5 | `allow` rules are **stateful** in both directions (the `allow-stateless` variant is the explicit opt-out; documented in Incus, same lineage — the LXD docs do not state this explicitly). Bridge ACLs prepend `ct state established,related accept` to the shared chain; OVN maps `allow` to `allow-related` (LXD nftables ACL templates and `acl_ovn.go`; the same evidence is recorded in the G12 compiler comment, `internal/network/compile.go`). | One-way policies and **scoped egress grants** depend on this: return traffic needs no ingress rule (R5/R13). Verified on real LXD 6.9 (gate T1, §13) and LXD 5.21.11 for external egress (gate T12, §13). |
| C6 | With the `iptables` firewall driver, IP-range subjects (a–b form) are unsupported. | Only CIDR subjects are generated. (The backend is chosen daemon-side and is not API-observable per network; CIDR-only rules make the backend choice irrelevant.) |
| C7 | ACLs are available for bridge and OVN networks (`network_acl` API extension, LXD ≥ 4.10). | Prerequisite gate + `lxm doctor` bridge-ACL probe (§8.4). |
| C8 | LXD validates `security.acls` references at network create/update time — referencing a missing ACL is an API error. | Execution ordering: ACLs must exist before the vswitches that reference them (§8.3). |
| C9 | The ACL default ingress `reject` also applies to **host→instance** traffic on a bridge; the host is not implicitly exempt. Verified by the issue-#14 reporter on LXD 5.21.9 (default reject blocks host SSH; gateway-`/32` ingress allow restores it) and consistent with bridge ACL enforcement being host-boundary traffic. | Host access needs an explicit ingress allow from the gateway ⇒ `vswitches[].host_access` (R11/G10), default off. |
| C10 | **A member-local Incus/LXD managed network is impossible.** `incus network create <name> --target <member>` creates only a **pending definition** with member-specific keys (`parent`, `bridge.external_interfaces`, `bgp.*.nexthop`, `tunnel.*`); `ipv4.address` and every other cluster-wide key are rejected there. The network only becomes usable after a **targetless** create that instantiates it on **every** cluster member; a member that was not staged makes the commit fail (`Network not defined on nodes: <member>`). A pending network has no usable bridge and cannot carry instance NICs. Incus documents that all cluster members must define identical networks (Incus docs, *cluster configuration — networks*: <https://linuxcontainers.org/incus/docs/main/howto/cluster_config_networks>); verified against the Incus v7.3.0 daemon source (`cmd/incusd/networks.go`: member-targeted POST → `CreatePendingNetwork`; targetless POST → notify every node) and the repo's mock daemon tests. | A vswitch is always **cluster-wide**. Issue #45's "create on the named member only" mechanism is not implementable; `vswitches[].member` declares only the segment's **routing home** and lxm derives managed override routes on the other members (§8.7, [`ROUTES-SPEC.md`](ROUTES-SPEC.md) §8). |

> **Version pinning.** C1–C8 were verified against LXD 6.9; C9 was verified on LXD 5.21.9 as part
> of the issue-#14 evidence and is exercised by the host_access feature; C10 was verified against
> the Incus v7.3.0 daemon source and upstream cluster docs, and is encoded by the repo's cluster
> mock. Scoped external egress (`egress_allow`, issue #75) is live-verified on LXD 5.21.11
> (bridge ACLs) and source-verified for OVN (`allow` → `allow-related`, direction via
> `inport`/`outport`) but not live-tested on an OVN chassis (§13, T12). The `network_acl`
> extension's 4.10 floor reflects its **OVN** origin; **bridge** ACL support arrived in a later LXD
> release. The authoritative capability check is the `lxm doctor` probe, which creates and deletes
> a throwaway bridge ACL for real (§8.4).

## 3. Manifest Schema

> **Schema authority.** The canonical manifest-schema reference for `vswitches:` and
> `network_policy:` is [`SPEC_MANIFEST.md`](SPEC_MANIFEST.md) (§3.6/§3.7), which mirrors the CUE
> schemas in `internal/config/schemas/v2.cue`. The tables below are a self-contained summary for
> this feature spec and must be kept in sync with `SPEC_MANIFEST.md`.

Both new sections are **fleet-scoped** and typically live in `_base.yaml`; they are unioned across
all loaded manifests for an invocation (§7).

```yaml
schema: lxm/config/v2
base: true

vswitches:
  - name: vmbr0
    ipv4: 10.30.0.1/24        # required; gateway must be the first usable host
    group: vms                # optional; assigns to a network group

  - name: cbr0
    ipv4: 10.40.0.1/24
    group: containers

  - name: svcbr0
    ipv4: 10.50.0.1/24
    group: services

  # Quarantine: outbound internet only, cannot reach any internal network.
  # host_access keeps the LXD host able to reach instances (e.g. a reverse proxy).
  - name: labbr0
    ipv4: 10.60.0.1/24
    group: quarantine
    host_access: true

network_policy:
  internal_cidrs:             # additive to the locked default internal set (§5.2)
    - 192.168.77.0/24         # e.g. the host's physical LAN
  allow:
    - from: vms
      to: services            # vms ⇄ services, fully mutual
    - from: containers
      to: services
      direction: egress       # one-way: containers may initiate; services may not
  ingress_allow:              # external clients (e.g. a tailnet) -> selected group ports
    - to: quarantine
      source: 100.99.45.41/32 # explicit IPv4 CIDR; no hostnames
      protocol: tcp
      ports: ["22", "3000-3999"]
  egress_allow:               # scoped external destinations for internet: false groups
    - from: quarantine
      destination: 192.0.2.10/32  # explicit IPv4 CIDR; wildcard/over-broad rejected
      protocol: tcp
      ports: ["3128"]         # optional; omitted = all ports
```

### 3.1 `vswitches` field reference

| Field | Type | Default | Rules |
| :-- | :-- | :-- | :-- |
| `name` | string | — (required) | `^[a-z][a-z0-9-]{0,30}$`. The provider network name; referenced by instance `networks[].parent`. |
| `type` | string | `"bridge"` | `"bridge"` \| `"ovn"`. `"bridge"` creates a local Linux bridge; `"ovn"` creates an Open Virtual Network overlay switch spanning cluster nodes. **Immutable after create** (change ⇒ plan error, exit 3). |
| `parent` | string | — | Uplink parent network (e.g. `lxdbr0` / `incusbr0`). **Required on `type: ovn`** (**immutable after create**, change ⇒ plan error, exit 3); optional/ignored on `type: bridge`. |
| `driver` | string | `"native"` | → `bridge.driver`. `"native" \| "openvswitch"`. Bridge-only (forbidden on `type: ovn`). **Immutable after create** (change ⇒ plan error, exit 3). |
| `ipv4` | string | — (required) | Coarse CUE regex, then Go validation: `net.ParseCIDR`, address must equal the **first usable host** (`network IP + 1`), prefix length ∈ **[8, 29]**. Rationale: `/8` is the largest sane supernet; `/29` is the smallest practical for DHCP (8 addresses ⇒ network + gateway `.1` + broadcast leave 5 usable hosts). `10.10.50.1/16` is rejected — it is not the first host of `10.10.0.0/16`. **Immutable after create** (change ⇒ plan error, exit 3). |
| `ipv6` | string | `"none"` | v1: only `"none"` (IPv6 policy compilation is deferred — accepting a CIDR without compiling policy for it would be a silent security hole). |
| `nat` | bool | `true` | → `ipv4.nat`. |
| `group` | string | — | Optional group membership. Absence ⇒ managed for addressing only (no ACLs). Removing `group` later detaches the ACL (§8.2). |
| `internet` | bool | `true` | Only meaningful with `group`. `true` ⇒ egress to the internet allowed. `false` ⇒ fully internal group (internet-bound egress rejected) — `egress_allow` is the declarative exception mechanism for explicit external destinations on such groups. |
| `mtu` | int | — | Optional MTU override (maps to `bridge.mtu` on OVN; must be ∈ [576, 65535]). |
| `host_access` | bool | `false` | Bridge-only opt-in: emit ingress `allow source=<gateway>/32 destination=<subnet>` so the LXD host is not blocked by the ACL default-reject (R11/G10). Requires `group`; rejected on `type: ovn` (host traffic traverses the OVN logical router; use a bridge, or leave the OVN vswitch ungrouped and manage its ACL manually in v1). |
| `config` | map[string]string | — | Optional backend-specific passthrough options (managed keys take strict precedence). Passthrough keys are reconciled additively on create and update: keys declared in `config` set or update live provider network options, while omitted keys are preserved (to delete an unmanaged passthrough key, use `lxc/incus network unset`). On adopted networks, manifest passthrough keys overwrite existing live values. |
| `member` | string | — | **Routing home** of a member-homed segment (issue #45): the cluster member the segment's subnet is routed to (a cluster member name, or a `hosts:`/fleet transport key). It does **not** change the network object — Incus/LXD cannot create a member-local managed network (C10) — it derives managed override routes for this subnet on every other member (§8.7, [`ROUTES-SPEC.md`](ROUTES-SPEC.md) §8). Requires a clustered provider; rejected on `type: ovn` (an OVN segment is routed by the OVN fabric). |
| `via` | string | — | Optional pinned IPv4 underlay address of the home member, used as the next hop of the derived routes (overrides the address derived from `hosts[<home>]` / the cluster member URL). Requires `member:`; must be a usable unicast IPv4 literal (unspecified, multicast and loopback rejected). It is a routing-only field: never sent to the provider network config. |

Fixed, non-configurable (locked for determinism): `ipv4.dhcp: true`, `dns.domain: lxd`, no
`ipv4.routes`. **The manifest has no per-vswitch routes surface by design**: routes are either
device-scoped (`ovs.bridges[].l3_ports[].routes[]`, OVS-SPEC §3.4) or host-scoped
(`host_routes:`, [`ROUTES-SPEC.md`](ROUTES-SPEC.md)) — never implied by a vswitch.

`nat` and `internet` are independent but coupled: `nat: false` + `internet: true` emits a wildcard
egress with no source NAT (RFC1918 sources dropped upstream) — `lxm plan` warns on this
combination. `internet: false` does **not** imply `nat: false`; it blocks egress at the ACL,
leaving `ipv4.nat` under operator control. A fully internal group (`internet: false`) must use the
gateway as DNS (C4 baseline) or an internal resolver; external DNS is rejected by the egress
default.

### 3.2 `network_policy` field reference

```yaml
network_policy:
  internal_cidrs:              # optional; ADDITIVE to the locked default internal set (§5.2)
    - 192.168.77.0/24
  allow:
    - from: <group>            # required; a group with ≥1 vswitch
      to: <group>              # required; a group with ≥1 vswitch
      direction: both          # "both" (default, mutual) | "egress" (one-way initiation)
  ingress_allow:               # optional; external source -> target group
    - to: <group>              # required; a group with ≥1 vswitch
      source: <ipv4-cidr>      # required; canonical IPv4 CIDR (netip), no hostnames/zones/4-in-6
      protocol: tcp            # "tcp" (default) | "udp"
      ports: ["22", "3000-3999"] # optional; omitted = all ports
  egress_allow:                # optional; group -> scoped external destination (issue #75)
    - from: <group>            # required; a group with ≥1 vswitch
      destination: <ipv4-cidr> # required; canonical IPv4 CIDR, prefix length ≥ /8
      protocol: tcp            # "tcp" (default) | "udp"
      ports: ["443", "3128"]   # optional; omitted = all ports
```

`ingress_allow` fields:

| Field | Type | Default | Rules |
| :-- | :-- | :-- | :-- |
| `to` | string | — (required) | Target group; must have ≥1 present vswitch (unknown ⇒ exit 3). The rule is compiled into every vswitch of that group. |
| `source` | string | — (required) | Explicit IPv4 CIDR. Canonicalized with `net/netip` to the masked prefix; bare addresses, hostnames, zones, 4-in-6 literals, and IPv6 are rejected. A source overlapping a target vswitch subnet is rejected (intra-switch traffic is unfiltered, C1); a source overlapping **another** managed vswitch subnet warns (use a group-to-group allow for managed peers); `0.0.0.0/0` is allowed but produces a plan warning. |
| `protocol` | string | `"tcp"` | `"tcp"` \| `"udp"`. |
| `ports` | []string | — | Optional LXD ACL destination-port syntax: single ports, `a-b` ranges, and comma-separated lists. Canonicalized (leading zeros removed), sorted, and deduplicated; values must be 1–65535 and a range must have `start < end` (use a single port for equal endpoints). Omitted/empty ⇒ all ports. |

`egress_allow` fields (issue #75 — scoped external egress from a group, the symmetric counterpart
of `ingress_allow`):

| Field | Type | Default | Rules |
| :-- | :-- | :-- | :-- |
| `from` | string | — (required) | Source group; must have ≥1 vswitch (unknown ⇒ exit 3: `network_policy.egress_allow: group "<name>" has no vswitches assigned`). The rule is compiled into every vswitch of that group whose `internet` is `false`. |
| `destination` | string | — (required) | Explicit IPv4 CIDR, canonicalized with `net/netip` to the masked prefix. Bare addresses (`use <addr>/32`), hostnames, zones, 4-in-6 literals and IPv6 are rejected; `0.0.0.0/0` is rejected with a pointer to `internet: true`; **every prefix shorter than `/8` is rejected** (the message names the prefix length) so the `/1` + `/1` decomposition trick cannot re-open the internet. A destination overlapping any declared vswitch subnet is rejected with a pointer to a group-to-group `allow:` (managed peers are reached by policy, not by external CIDR grants). A destination overlapping `169.254.0.0/16` (cloud metadata/link-local) is **rejected**: an isolation feature must not be able to re-open metadata endpoints. Destinations inside operator `internal_cidrs` are allowed but warned (the issue's corporate/tailnet use case). |
| `protocol` | string | `"tcp"` | `"tcp"` \| `"udp"`. Materialized when empty (the issue's "required if ports set" is a premise correction: `ingress_allow` behaves identically). |
| `ports` | []string | — | Same LXD ACL destination-port syntax and canonicalization as `ingress_allow` (§3.2): single ports, `a-b` ranges and comma lists; leading zeros removed, sorted, deduplicated; 1–65535; `start < end`. Omitted/empty ⇒ all ports. Duplicate normalized rules within one manifest ⇒ exit 3. |

Ingress grants are **ingress-only**: they admit new flows from `source` to the target group's
instances on the selected protocol/ports and do not create egress allowances or change
`internal_cidrs` / G7/G8 behavior. Scoped external **egress** is the separate `egress_allow`
(R13): it admits new flows *from* a group's subnet to an external destination on the selected
protocol/ports, only on `internet: false` vswitches, and needs no ingress counterpart (C5).
Removal of either grant revokes new flows on the next apply (established conntrack entries persist,
§9). Duplicate normalized rules within one manifest are rejected; the same rule declared identically
in multiple fleet manifests dedups silently.

`egress_allow` fleet-time warnings (deterministic, attributed to the declaring file; none of them
abort the plan):

* **`internet: true` group is ineffective** — for a vswitch with the G7 wildcard allow, an egress
  grant is subsumed: `network_policy.egress_allow: group "<g>" has internet: true, so all egress is
  already allowed; the rule for <destination> has no effect (egress_allow is for internet: false
  groups)`. The compiler skips the rule on every `internet: true` vswitch of the group; in a mixed
  group it is still emitted on the `internet: false` vswitches (the warning only fires when *all*
  of the group's vswitches are `internet: true`).
* **Link-local / cloud metadata** — a destination overlapping `169.254.0.0/16` (e.g.
  `169.254.169.254/32`) is **rejected** (exit 3): `… overlaps the link-local/cloud-metadata range
  (169.254.0.0/16); egress_allow must not re-open metadata endpoints — declare a specific routable
  service CIDR instead`.
* **Internal-set destination** — a destination inside the canonical internal CIDR set (defaults ∪
  `internal_cidrs` ∪ managed subnets): `… is inside the internal CIDR set; prefer a group-to-group
  allow when the destination is a managed network`.

Like `allow`, `ingress_allow` and `egress_allow` participate in **whole-object `network_policy`
inheritance**: a leaf declaring any `network_policy` object replaces the inherited base object
wholesale. Declare all three lists in the same layer (typically `_base.yaml`).

* `network_policy` is a **scalar object within a single manifest tree**: presence-wins
  whole-value replacement in inheritance (no field-level merge, no `remove`/`replace` directives).
  The "additive" language on `internal_cidrs` refers to the locked default internal set, not to
  inheritance. Across sibling manifests the `allow`, `ingress_allow`, `egress_allow`, and
  `internal_cidrs` lists are **unioned and deduplicated** (§7).
* `from == to` is legal but redundant (intra-group is already allowed); flagged by a plan warning.
* An entry referencing an unknown group ⇒ exit 3:
  `network_policy: group "<name>" has no vswitches assigned`.
* Duplicate `(from, to, direction)` entries: **identical** duplicates dedup silently; the same
  `(from, to)` pair with a **differing** `direction` ⇒ exit 3.
* `internal_cidrs` entries must be valid CIDRs; duplicates dedup silently.

## 4. Policy Semantics (R1–R13)

For traffic **crossing a vswitch boundary** (leaving one vswitch toward another network or the
outside; see C1 for the intra-vswitch caveat), with `allow` stateful (C5, verified):

| # | Rule | Semantic |
| :- | :-- | :-- |
| R1 | Intra-vswitch | Instances on the same vswitch communicate at L2 **without filtering** (C1). Segmentation is per-vswitch, full stop. |
| R2 | Intra-group | Instances on vswitches sharing a `group` may communicate unrestricted, mutually. |
| R3 | Inter-group | **Denied (reject) by default** in both directions unless an `allow` matches — enforced by explicit reject rules (when a wildcard internet allow exists, C3) and by the ACL default action (reject). |
| R4 | `direction: both` | Vswitches of `from` and `to` receive mirrored egress+ingress allows toward/from each other's subnets — full mutual communication. |
| R5 | `direction: egress` | Vswitches of `from` get egress-allow to `to` subnets; vswitches of `to` get ingress-allow from `from` subnets (so the flow is admitted at the destination boundary). `to` gets **no** egress-allow toward `from` — `to` cannot initiate toward `from`. Return traffic of `from`-initiated flows rides the stateful allow (C5). **Verified on real LXD 6.9 (gate T1(a)).** |
| R6 | Internet | `internet: true` (default): egress `allow` to `0.0.0.0/0` **plus** explicit `reject` rules covering every internal CIDR not decomposed out by a permitted allowance (C2+C3). `internet: false`: no wildcard allow; egress to non-internal destinations hits the reject default. |
| R7 | Isolation requirement | An "isolated, outbound-internet-only" network = a group with **no** `allow` entries referencing it and default `internet: true`: the wildcard allow is neutralized for all internal CIDRs by R6 rejects (including its own subnet and the host gateway — §5.2); no ingress allows exist, so nothing can initiate toward it. |
| R8 | Bridge services | DHCP/DNS from instances to the vswitch gateway is guaranteed by LXD baseline rules (C4). All other host-bound traffic on the gateway IP is rejected by the own-subnet reject (§5.2). |
| R9 | Ungrouped vswitches | No ACLs generated; routing/NAT per stock LXD. Grouped→ungrouped traffic follows stock LXD routing (allowed) — if a grouped network must not reach an ungrouped internal network, that network **must** be assigned to a group (the policy world is opt-in per vswitch). |
| R10 | Multi-NIC bypass (invariant + warning) | An instance with NICs on vswitches from ≥2 distinct groups can forward traffic between them if guest IP forwarding is enabled (the policy filters vswitch boundaries, not guest routing). `lxm plan` warns: `instance "<n>" NICs span network groups [<g1>, <g2>]; guest routing may bypass network_policy`. Preventing this is out of scope for v1. |
| R11 | Host access | A grouped **bridge** vswitch with `host_access: true` admits ingress from its own gateway address (`<ipv4>/32`) to its subnet (G10). Without it, the host is subject to the default ingress reject (verified empirically on LXD 5.21.9); DHCP/DNS remain baseline-allowed (C4). This does not widen inter-group or internet access. OVN is rejected in v1 (the host source traverses the logical router). |
| R12 | External ingress grant | `network_policy.ingress_allow` emits ingress `allow` rules on every vswitch of the target group, matching an explicit external IPv4 CIDR and optional protocol/ports (G11). Unmatched ingress still hits the reject default; removing a grant revokes new flows at the next apply. |
| R13 | Scoped external egress grant | `network_policy.egress_allow` emits egress `allow` rules on every `internet: false` vswitch of the `from` group, with `source = <that vswitch's subnet>`, `destination = <rule CIDR>` and optional protocol/destination ports (G12). Unmatched egress still hits the reject default; the grant is stateful (C5), so **no ingress counterpart is generated**. It is ineffective (and warned about) on `internet: true` groups, whose G7 wildcard already admits all egress and whose G8 rejects outrank CIDR allows. Removing a grant revokes new flows at the next apply (`update_acl`, `tightened: true`). |

## 5. Compilation to LXD Network ACLs (deterministic)

For every grouped vswitch `V` (subnet `S_V`, group `G_V`):

1. Create/own exactly one ACL: **name `lxm-<vswitch-name>`**,
   `config: {"user.lxm.managed": "true"}`, description
   `"lxm managed policy for vswitch <V> (group <G_V>)"`.
2. Apply it to the network with:
   * `security.acls: lxm-<vswitch-name>`
   * `security.acls.default.ingress.action: reject`
   * `security.acls.default.egress.action: reject`
3. Rule set for `V` — **CIDR subjects only** (C2, C6), all rules `state: enabled`.

Compilation is a **pure function** of `(vswitches, network_policy)`: identical input yields
byte-identical ACLs. No `drop` rules are emitted in v1 (locked): `reject` (ICMP admin-prohibited)
matches LXD's own default-action semantics and gives fast-fail diagnostics.

### 5.1 Generator matrix (single vantage point)

All generators are formulated from the ACL being compiled — vswitch `V` in group `G_V` with subnet
`S_V`; `S_P` is the subnet of vswitch `P`.

| Gen | Direction | Action | Source | Destination | Trigger |
| :-- | :-- | :-- | :-- | :-- | :-- |
| G0 | egress + ingress | allow | `S_V` | `S_V` | **OVN only** (R1): permits intra-switch traffic under default-reject |
| G1 | egress | allow | `S_V` | `S_P` ∀ P ∈ G_V, P ≠ V | intra-group (R2) |
| G2 | ingress | allow | `S_P` ∀ P ∈ G_V, P ≠ V | `S_V` | intra-group (R2) |
| G3 | egress | allow | `S_V` | `S_P` ∀ P ∈ H | policy `from G_V → H`, `direction: both \| egress` (R4/R5) |
| G4 | egress | allow | `S_V` | `S_P` ∀ P ∈ F | policy `from F → G_V`, `direction: both` (reciprocal egress leg of R4) |
| G5 | ingress | allow | `S_P` ∀ P ∈ H | `S_V` | policy `from G_V → H`, `direction: both` (mirror ingress leg of R4) |
| G6 | ingress | allow | `S_P` ∀ P ∈ F | `S_V` | policy `from F → G_V`, `direction: both \| egress` — admits F-initiated flows at V's boundary (R4/R5) |
| G7 | egress | allow | `S_V` | `0.0.0.0/0` | only when `internet: true` on V (R6) |
| G8 | egress | **reject** | `S_V` | `Decompose(InternalSet, PermittedEgress(V) ∪ ({S_V} ∪ DNSResolvers if OVN)) ∪ ({S_V} if Bridge)` | only when G7 exists (otherwise the reject default covers) |
| G9 | egress | **reject** | `S_V` | `<resolver>/32` (ports `1-52,54-65535` TCP/UDP, ICMP4) | **OVN only**: port guards restricting carved resolver access strictly to DNS (port 53) |
| G10 | ingress | allow | `V.gateway/32` | `S_V` | `host_access: true` on a **bridge** vswitch (R11) |
| G11 | ingress | allow | `R.source` ∀ R ∈ `ingress_allow`, R.to = `G_V` | `S_V` | external ingress grants (R12); optional `protocol` + `destination_port` from the rule |
| G12 | egress | allow | `S_V` | `R.destination` ∀ R ∈ `egress_allow`, R.from = `G_V` | scoped external egress grants (R13), **only when V has `internet: false`**; optional `protocol` + `destination_port` from the rule |

`PermittedEgress(V)` = the union of destination subnets produced by G1, G3, G4 (all ≠ `S_V`).

No other rules are generated; everything unmatched hits the reject defaults. G10/G11 are
ingress-only and do not change the G7/G8 egress model. G12 is egress-only and is generated only on
`internet: false` vswitches (a mixed group gets it on its `internet: false` vswitches only); it
needs no ingress mirror because ACL allows are stateful (C5). The rule is compiled before dedupe and
the deterministic sort, so declaration order across fleet manifests cannot affect the ACL.
Deterministic ordering within each ACL:
`(direction, action, source, destination, protocol, destination_port, icmp_type)`, then deduplicated.

### 5.2 Internal set, decomposition & host protection

**Why decomposition is mandatory.** If G8 subtracted *list entries* from the internal set, the provider's
action-priority model (C3) would still evaluate `reject S_V → 10.0.0.0/8` before
`allow S_V → 10.50.0.0/24` — shadowing every inter-group allow inside RFC1918 space. The fix is
true **CIDR carve-out by prefix decomposition**:

> `SubtractCIDRs(supernet, carveOuts)` replaces each supernet with the maximal set of
> non-overlapping sub-prefixes excluding the carved-out ranges. `10.0.0.0/8 \ 10.50.0.0/24`
> produces exactly 16 prefixes — one sibling per level from `/9` to `/24`.

Compliance requirement (enforced by a property test): the emitted reject set contains **no CIDR
overlapping any G1/G3/G4 destination** (and for OVN, no CIDR overlapping `S_V` or `DNSResolvers`).

**Default internal set (locked)** — managed vswitch subnets ∪ operator `internal_cidrs` ∪:

```
10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 100.64.0.0/10, 127.0.0.0/8, 169.254.0.0/16,
::1/128, fe80::/10, fc00::/7
```

**Canonicalization (locked)**: before decomposition, the internal set is canonicalized by removing
any CIDR subsumed by another member, regardless of provenance. E.g. an operator `192.168.77.0/24`
is already covered by the default `192.168.0.0/16` and contributes no extra reject rule; an
operator `10.0.0.0/8` merges with the identical default.

**Why the RFC1918 supernets stay.** Scoping the default set to "other managed vswitch subnets +
loopback/link-local" would silently weaken the isolation guarantee — a quarantined network could
initiate toward the host's physical LAN unless the operator remembered to declare it. Keeping the
supernets + decomposing costs a bounded, small rule set and preserves both LAN-isolation default
and host protection.

**Own-subnet & DNS Resolver protection: Bridge vs OVN.**
- **Bridge vswitches**: `S_V` is **always** in the G8 reject set. Because the bridge gateway (e.g. `10.60.0.1`) is an IP alias on the host OS network namespace, this rejects instance→host traffic on the gateway IP (SSH, API, host-bound listeners) — with the sole exception of DHCP/DNS (C4, R8). Intra-bridge traffic bypasses the ACL filter (C1) and is unaffected.
- **Host access (G10, opt-in)**: the same default-reject also applies to **host→instance** ingress, so a host-side reverse proxy/SSH jump host is blocked by default. `host_access: true` adds the explicit ingress allow `source=<gateway>/32 → destination=S_V` (all protocols/ports), restoring host access without changing inter-group or internet policy. It is bridge-only; OVN host traffic traverses the logical router and is rejected in v1. This rule is ingress-only and does not carve the gateway out of the egress G8 set (instances still cannot initiate to host services).
- **OVN vswitches**: The gateway IP lives inside an isolated OVN logical router datapath. OVN evaluates ACLs on every logical switch port; therefore, `S_V` is **carved out** of G8 and permitted via **G0** (`allow S_V → S_V`) so intra-switch traffic communicates freely under default-reject.
- **OVN DNS Resolution on `internet: true` (R8 / G9)**: In LXD/Incus, OVN inherits DNS upstream from the parent uplink bridge gateway IP or configured nameservers (`<resolver>/32`). Because explicit `reject` rules outrank `allow` rules, general RFC1918 reject rules would block DNS to private resolvers. LXM automatically derives resolver IPs (from `vs.DNSResolvers` → `vs.Config["dns.nameservers"]` → `parent.Config["dns.nameservers"]` → `parent.Config["ipv4.address"]` / `volatile.network.ipv4.address`). For internal/RFC1918 resolvers, LXM carves `<resolver>/32` out of the G8 reject set and installs **G9 port-guard reject rules** (`1-52,54-65535` for TCP/UDP, plus ICMP4) on that `/32`. This permits UDP/TCP port 53 DNS queries to pass while strictly blocking SSH, LXD API, and all other host ports. (Public resolvers like `1.1.1.1` are permitted by G7 and bypass G8/G9, avoiding unnecessary port guards).
- **OVN DNS Exfiltration Prevention on `internet: false` (R8 / EC-18)**: On `internet: false` OVN networks, LXM emits explicit reject rules on port 53 UDP/TCP to external/uplink resolvers (`<resolver>/32`). In OVN, the provider daemon maps `reject` rules to priority 400 (overriding the daemon's baseline priority 200 DNS allow) to seal outbound DNS leakage on isolated networks. In-network resolvers inside `S_V` are preserved and remain accessible via G0 (`allow S_V → S_V`) for intra-subnet name resolution. (On Linux bridges, the action priority model is separately enforced by nftables ordering drop and reject rules before allow).

**Compiler Purity**: `network.Compile(Fleet)` remains a deterministic pure function of the `Fleet` data structure (including `VSwitch.DNSResolvers` and `VSwitch.Internet`). Plan-time reconcilers auto-derive runtime resolver properties into the `Fleet` model before compiling.

**Host non-RFC1918 addresses (documented caveat).** The internal set covers RFC1918 space,
operator `internal_cidrs`, and managed vswitch subnets — but **not** the host's public/routable
addresses (e.g. a cloud host's public IP). Such addresses are reachable from `internet: true`
groups via the G7 wildcard. Operators whose hosts expose services on non-RFC1918 addresses must
declare them in `network_policy.internal_cidrs`; `lxm` cannot infer them. (The RFC1918 defaults
already cover `100.64.0.0/10` CGNAT space, loopback, and link-local.)

**Rule-count guard.** If the compiled reject set for any vswitch exceeds **256 reject rules**,
`lxm plan` emits a warning (fragmentation from many carve-outs); compilation still proceeds.

### 5.3 Worked example

Given the §3 manifest (`vms` 10.30.0.0/24, `containers` 10.40.0.0/24, `services` 10.50.0.0/24,
`quarantine` 10.60.0.0/24; default internal set):

* **VM/container separation** — VM NICs `parent: vmbr0`, container NICs `parent: cbr0`; different
  subnets, different vswitches; inter-group traffic denied by R3 (no `vms ↔ containers` allow).
* **Isolated internet-only (`quarantine`)** — its ACL contains exactly:
  * egress allow 10.60.0.0/24 → 0.0.0.0/0 (G7);
  * egress reject 10.60.0.0/24 → `10.0.0.0/8` (incl. own subnet — no carve-outs exist for
    quarantine), `172.16.0.0/12`, `192.168.0.0/16`, `100.64.0.0/10`, `127.0.0.0/8`,
    `169.254.0.0/16` (G8 — rejects outrank the G7 allow, C3);
  * ingress: no allow rules → default reject (nothing can initiate in);
  * ingress: if `host_access: true`, additionally `allow 10.60.0.1/32 → 10.60.0.0/24`
    (G10), so the host can reach instances; intra-group/inter-group rules remain unchanged.
  * DHCP/DNS to 10.60.0.1 still works (C4); everything else on 10.60.0.1 is rejected.
* **Mutual communication** — put vswitches in one group (R2/G1–G2), e.g. two vswitches both
  `group: vms`.
* **Group matrix** — `vms ⇄ services` mutual (R4: G3+G5 on vmbr0, G4+G6 on svcbr0);
  `containers → services` one-way (R5: G3 on cbr0, G6 on svcbr0, no reciprocal egress);
  `quarantine ↔ anything-internal` denied (R3/R6). For vmbr0, G8 carves 10.50.0.0/24 out of
  `10.0.0.0/8` (decomposition) so the G3 allow is not shadowed.
* **External grant on quarantine** — `ingress_allow: [{to: quarantine, source: 100.99.45.41/32,
  protocol: tcp, ports: ["22","3000-3999"]}]` adds one ingress allow
  `100.99.45.41/32 → 10.60.0.0/24 dport 22,3000-3999` to `lxm-labbr0` only (G11); every other
  source or port still hits the default reject. Removing the rule makes the next plan an
  `update_acl` with `ingress.removed` and `tightened: true`.
* **Scoped external egress on quarantine** — `egress_allow: [{from: quarantine,
  destination: 192.0.2.10/32, protocol: tcp, ports: ["3128"]}]` adds one egress allow
  `10.60.0.0/24 → 192.0.2.10/32 tcp dport 3128` to `lxm-labbr0` (G12). Because the ACL's default
  egress action is `reject` (R6), every other external destination/port stays refused; the return
  leg is admitted by the stateful `ct state established,related accept` path (C5), so no ingress
  rule is emitted. Removing the rule makes the next plan an `update_acl` with `egress.removed` and
  `tightened: true`. On a group whose vswitches are `internet: true` the rule is skipped and the
  plan warns it has no effect.

## 6. Instance NIC Integration

* `networks[].parent` (existing field, default `lxdbr0`) is the join key. No `NetworkConfig`
  change is required.
* **NIC subnet membership check (plan-time, exit 3)**: if an instance declares `networks[].ipv4`
  and the referenced parent is a declared vswitch, `lxm plan` asserts the IP falls within the
  vswitch's CIDR; violation ⇒ exit 3:
  `instance "<n>": NIC "<dev>" static IP <ip> is outside parent vswitch "<parent>" subnet <cidr>`.
* **Unknown-parent warning**: a NIC `parent` naming neither a live LXD network nor a declared
  vswitch ⇒ plan warning:
  `instance "<n>": NIC parent "<p>" is not a known LXD network or declared vswitch`.
  This check consults the **live** LXD network set (fetched for every plan), so a vswitch-less
  fleet using the stock `lxdbr0` produces no false warning.
* **Multi-NIC group-span warning (R10)**: NICs on vswitches from ≥2 distinct groups ⇒ plan
  warning.
* Recommended pattern: a VM `_base.yaml` sets `networks: [{name: eth0, parent: vmbr0}]`; a
  container base sets `parent: cbr0`.

## 7. Fleet union, inheritance & conflicts

* Desired vswitches = the union of `vswitches:` across **all** loaded manifests for the
  invocation.
* Two manifests declaring the same vswitch name with **different** resolved specs ⇒ exit 3:
  `vswitch "<name>" declared with conflicting specs in "<fileA>" and "<fileB>"`. **Identical**
  duplicate declarations dedup silently. A base-vs-leaf conflict cites the base path and the leaf
  path.
* **Base files are not standalone manifests**: YAML discovery skips `_`-prefixed files, so a
  `vswitches:`/`network_policy:` block in `_base.yaml` reaches the fleet only via `include` into
  each leaf, which carries a copy. Dedup-on-identical is what makes the recommended `_base.yaml`
  placement work. **Within a single merged tree**, identical redeclarations are likewise allowed
  (deduplicated); only the fleet union reports conflicts, with both file paths.
* **`network_policy` across sibling manifests**: `allow` entries, `ingress_allow` grants,
  `egress_allow` grants, and `internal_cidrs` are unioned and deduplicated. A conflicting
  `(from, to)` pair (differing `direction`) ⇒ exit 3:
  `network_policy: conflicting declarations for "<from>" → "<to>" (both vs egress) in "<fileA>" and "<fileB>"`.
  Identical normalized ingress rules dedup; semantically distinct protocol/port grants are all
  retained. Identical normalized egress rules dedup; a duplicate rule **within one manifest** is
  exit 3 (`network_policy.egress_allow[i]: duplicate rule for group …`), while identical rules
  across manifests dedup. Target-group existence, source/target-subnet overlap, wildcard /
  over-broad / metadata / internal-set warnings are validated fleet-wide at union time (after all
  manifests are loaded).
* **Selector-scope invariant**: when `-g`/`--name` filters which instances are applied, `vswitches`
  and `network_policy` are still compiled against the **entire loaded manifest set**, not the
  filtered subset — otherwise peer vswitches would vanish from the group registry and produce
  false exit-3 errors. Network steps are always executed in full.
* **Single-file invocations** (`lxm plan config/x.yaml`) manage only that file's vswitches and
  policy.
* **Worked example.** `_base.yaml` declares `vswitches: [vmbr0]` and
  `network_policy: {allow: [{from: vms, to: services}]}`. Two leaves each `include: [../_base.yaml]`.
  The union deduplicates the two identical `vmbr0` declarations and the two identical `allow`
  entries, yielding one vswitch and one allow. Had a leaf overridden `vmbr0`'s `ipv4`, that is a
  base-vs-leaf spec conflict ⇒ exit 3.

## 8. Reconciliation & Execution Model

### 8.1 Plan model (additive)

`Plan` gains `NetworkSteps []NetworkStep` (`json:"network_steps"`), executed before instance
`Steps`. Schema string stays `lxm/plan/v1` (additive field):

```go
type NetworkStep struct {
    Kind      string             // "create_acl" | "update_acl" | "create_vswitch" | "update_vswitch"
    Name      string             // vswitch or ACL name
    Changed   bool
    Diff      []FieldDiff        // `rules` count summary + ingress.added/removed, egress.added/removed
    Tightened bool               // update_acl removes/narrows allows (§9)
    ACLPost   *provider.NetworkACLCreateRequest
    ACLPut    *provider.NetworkACLUpdateRequest
    NetPost   *provider.NetworkCreateRequest
    NetPut    *provider.NetworkUpdateRequest
    Member    string               // segment routing home when vswitches[].member is set (issue #45);
                                   // informational only — the provider call stays cluster-wide (§8.7)
    StageMembers []string          // create_vswitch, clustered bridge: members staged pending (§8.6)
    ClusterWide  map[string]string // json commit_config; create_vswitch, clustered bridge: config committed targetless (§8.6)
    MemberConfig map[string]string // member-specific staging subset (empty for today's fields, §8.6)
}
```

### 8.2 Reconciliation rules (per vswitch)

| Live state | Desired | Action |
| :-- | :-- | :-- |
| missing | present | `create_acl` (+ `create_vswitch`) — §8.3 ordering |
| exists, mutable drift | present | `update_vswitch` — mutable keys only: `ipv4.nat`, `security.acls*`, description |
| exists, immutable drift (`ipv4.address`, `driver`) | present | **Plan error, exit 3**; message tells the operator to migrate instances to a new vswitch name |
| exists | absent from manifests | **Unmanage only** — no deletion, no ACL detach; plan warning `vswitch "<name>" no longer declared; left unmanaged (lxm never deletes networks)` |
| exists, unmanaged by lxm | declared in manifests | Adopt: mutable keys reconciled; **adoption refuses if `security.acls` already contains a foreign ACL** (exit 3) to avoid clobbering hand-written policy |
| exists, grouped (ACL attached) | same vswitch, `group` removed | `update_vswitch` removing `lxm-<name>` from `security.acls` and clearing `security.acls.default.*`; the orphaned ACL is left unmanaged and its description is annotated `unattached (group removed)` |

ACL reconciliation: `lxm` owns exactly the ACLs named `lxm-<vswitch>` (marker
`user.lxm.managed=true`). Rules are diffed as an order-independent set — any drift ⇒ `update_acl`
with the fully recomputed rule list. Foreign ACLs on a managed vswitch are preserved verbatim
`security.acls` entries are compared **order-insensitively**, so a differently-ordered ACL list
never causes perpetual update churn. An existing `lxm-<name>` ACL **without** the lxm marker
(hand-written) is overwritten but first flagged by a plan warning. Ordering carries no precedence
(C3): a foreign ACL's `allow` cannot loosen `lxm-<vswitch>`'s compiled `reject` rules.

### 8.3 Execution ordering (driven by C8)

1. **`create/update_acl` steps** — standalone objects (`/1.0/network-acls`), no dependencies.
2. **`create/update_vswitch` steps** — can now safely reference the guaranteed-present `lxm-<name>`
   ACLs in `security.acls`.
3. **Instance steps** — NICs attach to fully configured vswitches.

Within the network phase, the first failing step **short-circuits** the remaining network steps
(avoiding cascading "ACL not found" errors); any network-phase failure **aborts the apply before
any instance step runs**. All steps fetch a fresh ETag immediately before their update.

### 8.4 Prerequisites gating & `lxm doctor`

* `HasExtension("network_acl")` is required when any **grouped** vswitch is declared; missing ⇒
  exit 4 with an explicit message.
* `lxm doctor` runs the authoritative **bridge-ACL probe**: it creates and deletes a throwaway
  bridge ACL. This is the functional gate, because the extension's 4.10 floor reflects its OVN
  origin and bridge ACL support arrived later.
* The firewall backend (nftables vs xtables/iptables) is chosen **daemon-side at startup** and is
  **not API-observable per network**, so there is no `lxm doctor` iptables check. Because the
  compiler emits CIDR-only subjects (never a–b ranges, C6), the backend choice cannot affect rule
  correctness.
* The ACL listing in `lxm plan/apply` is gated on `HasExtension("network_acl")`; the network
  listing (needed for the NIC unknown-parent check) runs for every plan whenever the service
  exposes the network surface. A live-state **listing failure is fatal** (exit 4) — planning
  against an empty live set would propose create steps for existing objects and silently skip the
  adoption-refusal/foreign-ACL checks.

### 8.5 Verified cross-bridge behavior (gate T2)

Inter-group policies need the destination bridge's source-subnet rules to match the **original**
source. Verified on LXD 6.9: inter-bridge traffic **is** source-NAT'd to the destination bridge's
gateway (destination guests observe `_gateway.lxd` as the peer source) — **but** LXD evaluates
bridge ACLs in the forward/filter path **before** per-bridge postrouting SNAT, so the source-subnet
rules match the pre-NAT source and R2/R4/R5 hold unchanged. The guarantee therefore rests on
**netfilter implementation ordering**, not an LXD contract, and is pinned to the nftables backend
on LXD 6.9 at implementation time. Operators whose host-side policy keys on real source IPs must
account for the gateway source address seen by destination guests. No `nat` default change or
compiler revision was required.

### 8.6 Clustered network staging (issues #20, #23)

On an Incus/LXD **cluster** a managed bridge cannot be created by a single API call that carries
the cluster-wide configuration. The network object is created in two phases, and the daemon
**rejects cluster-wide keys — and every `user.*` key — in a member-targeted (`--target <member>`)
request** (issue #20):

```
Error: Config key "user.lxm.managed" may not be used as member-specific key
```

The verified Incus sequence for a clustered bridge (issue #20) is:

```bash
# Phase 1 — stage a pending definition on EVERY member (no cluster-wide keys).
for member in node1 node2 node3; do
  incus network create vmbr0 --type=bridge --target "$member"
done

# Phase 2 — commit the cluster-wide config ONCE, targetless.
incus network create vmbr0 --type=bridge \
  bridge.driver=openvswitch \
  ipv4.address=10.30.30.1/24 ipv4.nat=false ipv6.address=none \
  dns.domain=lxd user.lxm.managed=true
```

The phase-1 request carries only the member-specific config subset; for lxm's current `vswitches:`
field set that subset is **empty**, so the staged request is just name/type plus an empty config
map. It must **not** carry the description: Incus 6.16+ rejects a member-targeted create that sets
one (`The network description cannot be set for a specific member`), because the description is
cluster-wide. The phase-2 targetless commit carries the **full** config, including the description
(current Incus applies it there; on releases whose targetless commit does not set the description it
is reconciled by the next `apply` as ordinary mutable drift).

**Key classification.** `provider.SplitStagedNetworkConfig` (`internal/provider/net_stage.go`)
classifies keys by namespace; the classification encodes the daemon contract directly and never
matches on error text.

| Key namespace | Class | Notes |
| :-- | :-- | :-- |
| `bridge.*` — `bridge.driver`, `bridge.mtu`, … | **cluster-wide** | lxm's model: a vswitch is configured identically on every member |
| `ipv4.*` — `ipv4.address`, `ipv4.nat`, `ipv4.dhcp` | **cluster-wide** | verified issue #20 |
| `ipv6.*` — `ipv6.address` | **cluster-wide** | |
| `dns.*` — `dns.domain`, `dns.nameservers` | **cluster-wide** | |
| `security.*` — `security.acls`, `security.acls.default.*.action` | **cluster-wide** | |
| `user.*` — `user.lxm.managed`, every other `user.*` key | **cluster-wide only** | illegal in a member-targeted request (issue #20) |
| anything else | **member-specific** | reserved for future per-member overrides; today's field set emits none |

**What lxm does.**

1. **Phase 1 — stage per member** (`CreateNetwork` on a clustered provider, `type != "ovn"`):
   list cluster members and target a pending create at **every** member with
   name/type and the member-specific config subset only.
   A member-targeted create is the only per-member staging signal: `GetNetwork` is
   cluster-scoped and succeeds for a network staged on *any* member, so a probe-based skip leaves
   the remaining members unstaged and the phase-2 commit fails with
   `Network not defined on nodes: <member>` (issue #42). Idempotency therefore comes from the
   create itself: a member that already has the definition answers "already defined on
   member/node", which is success for staging; any other staging error aborts. The daemon dialects
   are: Incus 6.0.3+ HTTP 409 `Network %q is already defined on member %q`; Incus 6.0.0–6.0.2
   HTTP 400 with the same message; LXD 5.0.1+ HTTP 400 `The network is already defined on
   member %q`; LXD 5.0.0 HTTP 400 with "node" instead of "member". The driver matches the status
   plus the stable `already defined on ` prefix (except that Incus' 409 is unambiguous), so an
   unrelated 400/409 is never swallowed.

   **Recovery limitation (pre-existing, #20/#23).** A network left in the `Pending` state by an
   interrupted pre-1.9.2 apply is still visible to `plan` as an existing network, so a plain re-run
   plans `update_vswitch`; the targetless commit then fails with `Cannot update network global
   config when not in created state`. Delete the pending network first
   (`incus network delete <name>` or `lxc network delete <name>`) and re-apply. Concurrent applies
   can still race at the commit (the loser sees "The network is already created"); only the
   staging phase is idempotent.
2. **Phase 2 — commit cluster-wide**: one targetless create with the full config finalizes the
   network on every member; `lxm` then polls until the daemon status leaves `Pending` (§8.3
   timeout behavior).
3. **Single node** — one targetless create with the full config; no staging.
4. **OVN exemption** — OVN networks are daemon-wide logical switches and are created with a single
   call; no per-member staging, no staging surface.

Failures are precise and attributed: a staging error names both the network and the member
(`failed to stage network "<net>" on cluster member "<member>": …`), and a staging failure aborts
before the global commit.

**Plan surface.** `create_vswitch` steps carry the two phases additively (`lxm/plan/v1`, issue
#23). Text output:

```
Network: 1 step(s)
  create_vswitch vmbr0
      stage on node1, node2, node3 (pending, member-specific config)
      commit cluster-wide: bridge.driver=openvswitch dns.domain=lxd ipv4.address=10.30.30.1/24 ipv4.dhcp=true ipv4.nat=false ipv6.address=none user.lxm.managed=true
```

JSON envelope (`plan`):

```json
{
  "kind": "create_vswitch",
  "name": "vmbr0",
  "stage_members": ["node1", "node2", "node3"],
  "commit_config": {
    "bridge.driver": "openvswitch",
    "ipv4.address": "10.30.30.1/24",
    "user.lxm.managed": "true"
  }
}
```

| Field | Populated when | Meaning |
| :-- | :-- | :-- |
| `stage_members` | clustered provider, bridge `create_vswitch` | sorted member names receiving the pending phase-1 request |
| `commit_config` | clustered provider, bridge `create_vswitch` | cluster-wide config sent by the phase-2 targetless create |
| `member_config` | only when the member-specific subset is non-empty | config sent per member in phase 1; **omitted today** |

The fields are populated **only for `create_vswitch` steps**: `update_vswitch` mutates an existing
network (already cluster-wide), and OVN creates have no staging phase. They are omitted entirely on
a single node. Cluster discovery is advisory and lazy: `plan` probes `IsClustered` /
`GetClusterMembers` only when a bridge creation is pending; if either probe fails the plan proceeds
as a single-node plan (no staging lines) rather than failing — a cluster-discovery hiccup must never
block a plan.

Per-member **network configuration** is not expressible in the manifest today, and C10 explains why
a member-local managed network cannot exist: every vswitch field maps to a cluster-wide key and the
provider instantiates the object on every member. `vswitches[].member` / `vswitches[].via` do not
change that: they are **not** sent to the provider network config (`stage_members`,
`commit_config`, `member_config` are unaffected by them); they declare only the segment's routing
home, which is materialised as derived host routes on the other members (§8.7). If genuine
per-member config keys are ever added, they will classify as member-specific and appear in
`member_config` without changing the two-phase protocol. The issue #20 Incus sequence is verified by
the reporter; lxm's implementation is covered by unit tests against an in-memory daemon that
reproduces the member-specific rejection (no live cluster is available in CI).

### 8.7 Member-homed segments (issue #45)

> C10 explains why a managed network cannot be member-local. This subsection specifies what
> `vswitches[].member` / `.via` actually do. The **routing** half — derivation, ownership, the
> drift table, execution, removal/re-home and limitations — is owned by
> [`ROUTES-SPEC.md`](ROUTES-SPEC.md) §8; keep the two sections in sync.

**The network object stays cluster-wide; only the routing home is declared.** `member:` names a
cluster member; `via:` optionally pins that member's IPv4 underlay address. Neither field is sent to
the provider: `NetPost`/`NetPut`, `stage_members`, `commit_config` and `member_config` are
unchanged, and the ordinary two-phase staging/commit sequence (§8.6) applies. What changes is the
**routing outcome**: the home member keeps its connected route for the segment subnet, while every
**other** cluster member receives a derived managed override route `<subnet> via <home-underlay>`
(installed by the route phase, ROUTES-SPEC §7). This removes the black hole where every member
claimed a remote segment locally.

```yaml
vswitches:
  - name: l3-a
    ipv4: 10.99.11.1/24
    member: lab              # routing home (network stays cluster-wide)
  - name: l3-c
    ipv4: 10.99.13.1/24
    member: node2
    via: 10.30.1.149         # optional: pin the home underlay address
hosts:
  lab: local
  node2: ssh://root@10.30.1.149
```

**Semantics.**

1. **Derived routes.** One managed override route per *other* cluster member, derived from the
   vswitch declaration and visible in the plan as `create_route`/`update_route`/`delete_route`
   steps with `derived: "vswitch:<name>"`. The derived plane is enabled by the vswitch declaration
   itself; an explicit `host_routes:` block is not required.
2. **Explicit precedence.** An explicit `host_routes` entry for the same `(member, destination)`
   wins over the derived route, with a plan warning naming the shadowed vswitch. This is the escape
   hatch for non-standard next hops.
3. **Home underlay resolution.** `via:` (validated unicast IPv4) → host of an explicit
   `hosts[<home>]` ssh target → host of the cluster member URL. If none is an IPv4 literal, plan
   exits 3 with the remediation; `via:` is the recommended form when the home member is local or its
   API URL is not the routing underlay.
4. **Single-member cluster.** No derived route is needed (the sole member holds the connected
   route) and no underlay address resolves; the plan contains only the network step.
5. **Provider requirement.** `member:` requires a clustered provider; a standalone provider is exit
   3, `type: ovn` is rejected (an OVN segment is routed by the OVN fabric), an unknown member is
   exit 3, and a provider whose cluster state cannot be read during an online plan/apply is exit 4
   (never a silent skip of the derived routes). An offline plan (no provider) degrades to a warning.
6. **Duplicate-gateway caveat.** Incus still configures the segment's gateway address on every
   member. On non-home members that address is backed by the — now overridden — connected route; the
   derived route is what makes them forward. Until the route phase runs (first apply, or after a
   reboot before the next apply) a non-home member can claim and black-hole the subnet locally, and
   because routes are runtime FIB state the topology needs the next `apply` to be restored.
7. **Placement.** Instances attaching to a member-homed segment must be placed on its home member:
   only that member serves the gateway locally. Plan warns when a live instance's NIC (`network:` or
   `parent:` key, profile-expanded devices included) attaches on another member, and when a leaf
   manifest declares `target:` on a non-home member before the instance exists. Placement is a
   provider scheduling property — lxm warns, it never moves instances.
8. **Removal / re-home.** Removing the vswitch declaration leaves the Incus network unmanaged
   (never deleted, §8.2) and retires its derived routes via the route plane on every member that
   remains in the route-plane observation scope (ROUTES-SPEC §4.5/§8.3). Every declared
   member-homed **home member is always part of that scope** — an explicit `host_routes.members:`
   list that omits one is exit 3 — so a stale override left on a home (the re-home case) is
   observable even without a `members:` list; a former non-home member with no other route-plane
   role is no longer observed once the declaration is gone, so cleanup of a removed **explicit**
   entry still requires an explicit `host_routes.members:` scope. Changing `member:` on an existing
   vswitch (re-home) cannot be applied safely — the destroyed connected route is not restored
   automatically — and plan detects the stale override and fails with remediation instructions; it
   does not auto-repair. Re-creating the Incus network on the new home is the supported path.
9. **Plan surface.** The network step carries the home member informationally (`member` in the JSON
   `NetworkStep`); text output renders `create_vswitch <name> (segment homed on <member>; network
   object stays cluster-wide)`. The route steps are a separate `Host routes:` section.

**Verification.** Unit coverage: config/CUE/union of `member`/`via`, derivation math (URL vs
explicit ssh vs `via`), explicit precedence, single-member skip, offline/unknown-member/standalone
errors, placement warnings over `Devices`/`ExpandedDevices`/manifest `target:`, and command-level
plan/apply surfaces. Live multi-host cluster verification of the derived routing is a manual
pre-release gate (TESTING.md §2.1); the local-transport route plane is exercised on a real kernel by
`make -C simulation test-host-routes`.

## 9. Conntrack lifecycle after policy tightening

ACL `update_acl` steps change the **rule set**, not the **flow table**. Established connections
ride the kernel's conntrack `established,related` accept path, which sits ahead of the ACL chains.

* **Old flows outlive tightened policy.** A connection permitted before a tightening keeps flowing
  until its conntrack entry expires (kernel default for established TCP:
  `nf_conntrack_tcp_timeout_established` = **432000 s ≈ 5 days**). New connections are rejected
  immediately. **Verified on real LXD 6.9.** This applies to both directions and therefore to
  `ingress_allow` and `egress_allow` removal alike: revoking a scoped egress grant blocks new
  outbound flows on the next apply while pre-existing flows keep riding `established,related`
  (verified for egress on LXD 5.21.11, §13 T12).
* **`lxm` never flushes conntrack in v1.** Flushing requires host-root `conntrack`/`nft` and has
  blast radius beyond lxm-managed objects (Docker, other bridges, host sockets share the table); it
  would violate the tool's least-privilege posture.
* **Plan-time visibility**: when an `update_acl` step **removes or narrows** allow rules
  (`Tightened`), `lxm apply` emits:
  `ACL "<name>" tightened; pre-existing connections may persist until conntrack expiry (see docs: conntrack lifecycle)`.
  A widening that is fully covered by the desired allows does **not** warn. Coverage is
  evaluated pairwise per live rule, so replacing one allow with several narrower allows whose
  union covers it may conservatively warn.
* **Operational runbook** (manual, after tightening with live flows):
  1. Scoped delete: `sudo conntrack -D -d <newly-blocked-cidr>` (or `-s <src> -d <dst>`).
  2. Instance restart — destroys the veth pair and its conntrack entries (no host privileges).
  3. Full flush `sudo conntrack -F` — discouraged sledgehammer.

Full user documentation: `docs/reference/conntrack-lifecycle.md`.

## 10. Result Envelope & Exit Codes

* `lxm plan/apply --format json`: `network_steps` renders inside the `plan` object (additive).
  `create_acl` steps carry a `rules` count summary; `update_acl` steps carry a `rules` count plus
  per-rule `ingress.added`/`ingress.removed`/`egress.added`/`egress.removed` entries, so
  host-access, ingress-grant and `egress_allow` changes are visible without diffing the full
  `acl_put` payload. Removing an `egress_allow` rule yields `egress.removed` and sets
  `tightened: true` (same `allowsRemoved` rule as ingress, §9).
  `apply` adds a top-level `network_results: [{name, kind, changed, ok, duration_ms}]` alongside
  `results`, so a network-phase failure is machine-distinguishable from an instance-phase failure.
  A failed network step also appears in `errors` with the failing object's name in the `name` field
  (instance errors use `container`).
* Exit codes: manifest/policy/union conflicts, IPAM violations, NIC-subnet violations ⇒ `3`
  (`CONFIG_ERROR`); LXD API/extension errors, including `create_acl`/`create_vswitch` failures and
  live-state listing failures ⇒ `4` (`PROVIDER_ERROR`). No new codes.
* **Phase-abort**: a network-step LXD error aborts the apply before any instance step runs; the
  envelope's `network_results` records the failing step and its `PROVIDER_ERROR` (exit 4) surfaces in
  the top-level `errors` array.

## 11. Provider Service Surface (`internal/provider`)

The provider-agnostic `NetworkService` (implemented by the LXD, Incus and fake drivers) — no SDK
types cross the interface boundary:

```go
type NetworkService interface {
    GetNetworks(ctx context.Context) ([]Network, error)
    GetNetwork(ctx context.Context, name string) (*Network, string, error)
    CreateNetwork(ctx context.Context, net NetworkCreateRequest) error
    UpdateNetwork(ctx context.Context, name string, net NetworkUpdateRequest, etag string) error
    DeleteNetwork(ctx context.Context, name string) error
    GetNetworkACLs(ctx context.Context) ([]NetworkACL, error)
    GetNetworkACL(ctx context.Context, name string) (*NetworkACL, string, error)
    CreateNetworkACL(ctx context.Context, acl NetworkACLCreateRequest) error
    UpdateNetworkACL(ctx context.Context, name string, acl NetworkACLUpdateRequest, etag string) error
    DeleteNetworkACL(ctx context.Context, name string) error
}
```

`provider.NetworkACLRule` carries `Action`/`Source`/`Destination`/`Protocol`/`SourcePort`/
`DestinationPort`/`ICMPType`/`ICMPCode`/`State`/`Description`; the compiler emits CIDR-only subjects
(§5). In-memory fakes (`internal/provider/fake`) back the same interface for unit/integration tests.

## 12. Implementation Notes

> The manifest-side details below (Go structs, merge semantics, CUE schemas) are documented
> canonically in [`SPEC_MANIFEST.md`](SPEC_MANIFEST.md); they are summarized here for the feature
> spec.

**Go structs (`internal/config`)** — `VSwitchConfig` (`Name`, `Type`, `Driver`, `IPv4`, `IPv6`,
`NAT *bool`, `Group`, `Internet *bool`, `HostAccess bool`; `NAT`/`Internet` nil defaults to `true`),
`NetworkPolicyRule` (`From`, `To`, `Direction`; empty = `both`), `IngressAllowRule` (`To`,
`Source`, `Protocol`, `Ports`), `EgressAllowRule` (`From`, `Destination`, `Protocol`, `Ports`;
issue #75), `NetworkPolicy` (`InternalCIDRs`, `Allow`, `IngressAllow`, `EgressAllow`), added to
`Config` as `VSwitches []VSwitchConfig` and `NetworkPolicy *NetworkPolicy`. Both grant lists are
canonicalized in `LoadConfig` by pure `NormalizeIngressAllow` / `NormalizeEgressAllow` helpers
(`internal/config/network_policy_egress.go`), which materialize defaults, reject invalid/duplicate
rules, and produce the deterministic form the compiler consumes; `EgressAllow` rules are sorted
(group, destination, protocol, ports) so the fleet union and golden ACLs are order-independent.

**Merge semantics (`MergeConfigs`)** — `VSwitches`: list-concat within an include chain (like
`Mounts`/`Networks`); `NetworkPolicy`: whole-value presence-wins replacement within a tree;
`remove`/`replace` directives gain **no** `vswitches` fields (removal is fleet-scoped
"unmanage by omission"). Defaults (`type: bridge`, `driver: native`, `ipv6: none`, `nat`/`internet`
true, `direction: both`) are materialized at load so the strict resolved schema round-trips.

**CUE (`internal/config/schemas/v2.cue`)** — `#VSwitchObjAuthoring`/`#VSwitchObjResolved`,
`#PolicyRuleAuthoring`, `#IngressAllowObjAuthoring`/`#IngressAllowObjResolved` and
`#EgressAllowObjAuthoring`/`#EgressAllowObjResolved`; `vswitches`/`network_policy` added to both
`#LXM_AUTHORING` and `#LXM_RESOLVED`. The authoring regexes for `ipv4`/`destination` are
deliberately coarse; all numeric checks (first-usable-host, `/8`–`/29`, CIDR/loopback/policy
validation, group resolution) are Go-side post-merge.

**Go-side post-merge validation (exit 3)** — `ipv4` first-usable-host + mask bounds; duplicate
names (deduplicated identically, conflicts deferred to the fleet union with attribution);
overlapping subnets; `internet: false` without `group`; valid `internal_cidrs`;
`host_access` requires a group and is bridge-only; `ingress_allow` source/protocol/ports
canonicalization, duplicate-rule rejection, target-group existence, source/target-subnet
overlap, and wildcard warnings; `egress_allow` destination/protocol/ports canonicalization,
wildcard and sub-`/8` rejection, duplicate-rule rejection, `from`-group existence,
destination/managed-subnet overlap (exit 3), and the metadata/internal-set/`internet: true`
ineffective warnings (§3.2).

## 13. Verification & Test Plan

Unit coverage: config parsing/defaults/validation; compiler golden rule sets (quarantine 7-rule
set, mutual mirror, one-way no-reciprocal-egress, determinism, CIDR-only subjects, `internet:
false`); G8 decomposition golden (`10.0.0.0/8 \ 10.50.0.0/24` → 16 disjoint prefixes) and the
property that no reject overlaps any G1/G3/G4 destination; internal-set canonicalization;
reconciler matrix (create/update/adopt/unmanage/detach, immutable refusal, foreign-ACL refusal,
order-insensitive `security.acls`, `Tightened` on narrowing only, orphaned-ACL annotation);
clustered two-phase staging (key-classification split, per-member staging excludes every
cluster-wide/`user.*` key — enforced by a mock reproducing the Incus member-specific rejection —
plan surface, OVN exemption, discovery-failure tolerance);
executor ordering/phase-abort/`network_results`; host-access/ingress-grant compiler golden rules;
`ingress_allow` canonicalization/validation matrix; `egress_allow` canonicalization/validation
matrix (bare address, wildcard, sub-`/8`, IPv6/4-in-6, port grammar, per-manifest duplicate
rejection, cross-manifest dedupe, group existence, managed-subnet overlap, metadata/internal-set/
`internet: true` warnings); G12 golden rules on `internet: false` vswitches (multi-rule ordering,
`internet: true` vswitches skipped, OVN rule shape, no egress rules when omitted, no ingress
counterpart); ACL rule-level plan diffs
and create/update/remove/`tightened` idempotency for ingress and egress grants; CLI end-to-end
envelope `network_steps`/`network_results` (including `ingress.added`/`ingress.removed`/
`egress.added`/`egress.removed` diffs), extension gate, NIC-subnet exit 3, live-state listing
error exit 4, vswitch-less no-false-warning. **Member-homed segments
(issue #45):** `member`/`via` config/CUE/union validation (including conflicts and `via` without
`member`), derivation math (cluster URL vs explicit ssh target vs `via`), explicit-entry precedence
with warning, single-member-cluster skip, offline-plan warning, standalone/OVN/unknown-member exit
3, cluster-state-read failure exit 4, re-home detection (exit 3 with remediation), placement
warnings over live `Devices`/`ExpandedDevices` and manifest `target:`, plan surface for
`NetworkStep.member`, and the shared route-plane tests owned by ROUTES-SPEC §13. `task lint` clean;
full suite race-clean.

Integration gates on a real LXD 6.9 daemon, run in a disposable nested-LXD harness (the
`simulation/` tree in the working checkout — a per-host development artifact that is not shipped
with the repository):

| Gate | Result |
| :-- | :-- |
| R2 intra-group, R3 separation, R4 mutual, R5 one-way, R6/R7 quarantine | **PASS** (7/7 matrix) |
| **T1(a)** stateful one-way over TCP | **PASS** — forward flow + reply traffic complete; reverse-initiated connection rejected |
| **T1(c)** host-gateway exposure | **PASS** — gateway SSH refused in 2 ms (fast-fail reject); DHCP/DNS still work (C4 baseline) |
| **T2** cross-bridge source-NAT | See §8.5 — guests see the gateway source, but ACLs match pre-NAT; R2/R4/R5 hold |
| Conntrack lifecycle | **PASS** — established flow survives a tightening; new connection rejected; tightening warning emitted; kernel timeout 432000 s confirmed |
| Idempotency | Re-apply after a clean apply produces 0 network steps and 5 instance noops |
| **T1-OVN** cross-subnet forward connection | **PASS** — forward HTTP connection from web to db allowed |
| **T2-OVN** inter-group isolation | **PASS** — reverse connection from db to web rejected by OpenFlow ACL |
| **T3-OVN** intra-switch overlay | **PASS** — intra-switch overlay traffic between instances freely permitted (G0 invariant) |
| **T5-OVN** zero-drift idempotency | **PASS** — re-apply after clean apply produces 0 network steps and 3 instance noops |
| **T6-OVN** guest DNS resolution | **PASS** — DNS queries to uplink resolver pass via G8 `/32` carve-out |
| **T7-OVN** host gateway port protection | **PASS** — host gateway SSH access rejected by G9 non-DNS port guards |
| **WAN egress** | **PASS** — 0% packet loss on 1.1.1.1 egress ping |
| **T10 host_access / T11 ingress_allow** | **PASS on LXD 6.10.1 (bridge)** — baseline grouped bridge: host ping 100% loss and SSH `Connection refused`; after `host_access: true`, host SSH banner + ping 0% loss; after `ingress_allow` `100.99.45.41/32 tcp/22`, the same tailnet-source client received the SSH banner while the gateway path remained allowed; removal produced `update_acl` with `tightened: true` and revoked both (SSH refused, ping 100% loss); re-plan was a no-op. Incus and OVN host access were not live-tested (OVN host access is rejected by design). |
| **T12 scoped external egress (`egress_allow`, issue #75)** | **PASS on LXD 5.21.11 (bridge)** — on an `internet: false` group, one `egress_allow` rule to an external destination on the declared protocol/port admitted the flow end-to-end (host listener answered HTTP 200, return traffic included via the stateful `established,related` path); another port on the same destination and an unrelated external destination were refused by the default egress reject; removing the rule produced an `update_acl` step with `egress.removed` and `tightened: true` and revoked new connections; a re-plan was a no-op. **OVN/Incus: not live-verified here** (no OVN chassis / Incus daemon in this environment); the rule shape is source-verified as equivalent (`allow` → `allow-related`, direction via `inport`/`outport`), leaving "no live OVN gate" as the residual risk. |
| **Member-homed segment routing (#45)** | **Unit + command-level verified; live multi-host cluster gate pending.** Derivation, precedence, single-member, placement and re-home rejection are covered by tests; the route half is exercised on a real kernel by `make -C simulation test-host-routes` (TESTING.md §2.1). No live two-member cluster was available in CI, so derived routes across real members remain a manual pre-release gate. |

**Residual limitations (v1).** Both grant families (`ingress_allow` and `egress_allow`) are
**IPv4-only**: sources/destinations must be explicit IPv4 CIDRs (no hostnames, zones, bare
addresses, 4-in-6 or IPv6), and neither family models per-rule logging. `egress_allow` is
meaningful only for `internet: false` groups (on `internet: true` the rule is skipped with an
"ineffective" warning), and its OVN parity is source-verified only — a real OVN chassis gate
remains a manual pre-release item (§14 item 8/10).

## 14. Locked Decisions & Open Questions

1. **Per-instance NIC ACLs: rejected for v1.** Network-level ACLs keep the model fleet-abstract;
   per-vswitch granularity (C1) is the documented invariant. Per-instance overrides may be
   revisited in a future v2.
2. **OVN phase keeps concrete CIDR subjects.** One deterministic compiler, identical golden output
   on bridge and OVN backends; `@internal`/`@external` selectors remain unused.
3. **Network forwards / load balancers: unmanaged in v1.** Inbound exposure is a distinct concern
   from internal segmentation.
4. **`reject` vs `drop`: v1 emits `reject` only** — matches LXD default-action semantics and gives
   fast-fail diagnostics; a per-group `drop` knob is a future additive option.
5. **Internal-set default: RFC1918 supernets retained with mandatory CIDR decomposition** —
   preserves LAN-isolation default and host protection.
6. **Conntrack is not flushed on policy tightening** — established flows persist until conntrack
   expiry; flushing is a host-admin runbook action, not automated.
7. **`host_access` is bridge-only in v1.** OVN host traffic traverses the logical router and the
   gateway-`/32` source model does not apply without live verification; config validation rejects it
   with a clear error rather than emitting a possibly-ineffective rule.
8. **`ingress_allow` and `egress_allow` are IPv4-only in v1.** Sources/destinations are explicit
   CIDRs (no hostnames/zones/bare addresses/4-in-6). The two families keep their deliberate
   asymmetry: an ingress wildcard `0.0.0.0/0` is allowed with a warning, while `egress_allow`
   rejects it and every prefix shorter than `/8` (the `/1` + `/1` decomposition of `0.0.0.0/0`
   cannot re-open the internet); ingress sources overlapping the target vswitch subnet are
   rejected because intra-switch traffic is unfiltered (C1), while egress destinations overlapping
   *any* managed vswitch subnet are rejected with a pointer to a group-to-group `allow` and
   internal-set destinations are warning-only and `169.254.0.0/16` destinations are rejected.
   Egress grants are meaningful only
   on `internet: false` groups: on `internet: true` the G7 wildcard already admits all egress and
   the G8 rejects outrank CIDR allows, so the rule is skipped with a deterministic "no effect"
   warning (a warning, not an error — the configuration may be transitional). Neither family models
   per-rule logging. Live evidence is bridge-based (ingress: issue #14 on LXD 5.21.9, re-run on
   6.10.1; egress: issue #75 on LXD 5.21.11); the same rule model is compiled for OVN ACLs but OVN
   is not live-verified in v1.
9. **Plan ACL diffs are rule-level.** `update_acl` steps carry additive
   `ingress.added`/`ingress.removed`/`egress.added`/`egress.removed` `FieldDiff` entries alongside the
   existing `rules` count summary; this is additive to `lxm/plan/v1` and keeps grant changes
   visible without comparing raw ACL payloads.
10. **`egress_allow` is egress-only, stateful, and has no ingress mirror.** Return traffic rides the
    ACL's stateful accept path (C5); the compiler emits no counterpart rule. Destinations inside
    `internal_cidrs` are allowed (the corporate/tailnet use case) rather than rejected; only
    managed-vswitch subnets are refused as destinations. OVN parity is source-verified, not live
    (§2, §13 T12).

**Mask bounds `/8`–`/29` (locked).** `/8` is the floor (a large supernet costs nothing
correctness-wise because the compiler decomposes CIDRs); `/29` is the ceiling. Caveat: `/8`
vswitches overlap every RFC1918 supernet and maximize decomposition output, so the >256-rule
warning fires more readily for `/8` fleets with dense allow matrices — a warning, not an error.

**R5 is never demoted to "best-effort".** If a future LXD version breaks stateful inter-bridge
allows (C5), R5 is re-specified (mirror ingress allow, or drop the one-way `egress`), not
documented away.
