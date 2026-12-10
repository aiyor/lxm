# OVS-SPEC — Raw Open vSwitch Provider

**Feature**: the fleet-scoped `ovs:` manifest block and the raw-OVS provider that reconciles
bridges, OpenFlow flows, L3 internal ports, SPAN mirrors, per-port QoS and NetFlow/sFlow telemetry
directly through `ovs-vsctl`/`ovs-ofctl`/`ip`.

**Status**: IMPLEMENTED in `internal/ovs` and exposed as `lxm ovs status` / `lxm ovs plan`. The
reconciliation engine is a faithful port of the working prototype measured against OVS 3.7.1
(2026-12-04, issue #26). **No OVS daemon is installed on the development host of this change**, so
every live-datapath claim in this document is either inherited from the prototype's measurements or
listed as unverified in §14.

**Schema**: `lxm/config/v2` (`ovs:` block). Companion user documentation:
`docs/howto/manage-raw-ovs.md`. Example fleet: `docs/examples/ovs/`.

---

## 1. Overview & scope

`lxm` reaches Open vSwitch today only through Incus (`vswitches[].driver: openvswitch` →
`bridge.driver`). That single key is the entire OVS surface Incus exposes, and it has two
consequences measured in issue #26:

1. **Incus ACLs on an OVS bridge are compiled but not enforced.** On Incus 6.0.5 the same
   `ingress drop tcp/9999` ACL blocks traffic on a native Linux bridge and silently does nothing on
   an OVS bridge — while `nft list chain bridge incus fwd.oa.<veth>` shows the rule present. The
   likely cause is that Incus installs `table bridge incus` (an L2 netdev hook) and a veth enslaved
   to OVS does not traverse kernel bridge-netfilter the same way.
2. **Most OVS features have no Incus surface at all**: L3 via internal ports, stateful conntrack
   ACLs, SPAN mirroring, per-flow QoS, NetFlow/sFlow.

Raw OVS does all of it correctly when driven directly, and the prototype proved it: OpenFlow
`icmp,actions=drop` and `tcp_dst=22,actions=drop` enforce, internal ports with IPs become real
routed interfaces, `create Mirror` + `set Bridge mirrors` attaches SPAN, `ingress_policing_rate`
applies, NetFlow/sFlow configure.

The raw-OVS provider is therefore a **sibling** to the Incus driver, not an extension of it:

```
lxm  (desired state, plan/apply, drift detection)
 ├── Incus driver  → instances, native bridges (Incus owns policy)
 └── OVS driver    → flows, L3, mirrors, QoS, telemetry (lxm owns policy)
```

**Scope.** Declarative ownership of OVS bridges and the objects attached to them, for the subset
modelled in §3. **Out of scope**: instance NIC attachment (§13), OVN (§13), OVSDB-native transport
(§8.3), BGP/EVPN, flow-table optimisation.

---

## 2. Ownership invariant

> **A bridge is either Incus-managed or lxm-managed — never both.**

Two controllers on one OVS bridge produce silent, hard-to-diagnose drift: each reconciles state the
other believes it owns. The invariant is enforced in two places.

### 2.1 Declaration-time enforcement (hard error)

`config.CollectOvs` unions the fleet's `ovs:` blocks and rejects a bridge declared by both
providers. Plan exits `3` (CONFIG_ERROR):

```
ovs bridge "ovslab0" is declared by both ovs.bridges[] (lxm-managed, base.yaml)
and vswitches[] with driver: openvswitch (Incus-managed, lab.yaml);
a bridge must have exactly one owner
```

The same union rejects two conflicting declarations of one bridge (different members or specs) and
conflicting `ovs.hosts`/`cookie_prefix` declarations. Identical declarations inherited by several
leaf manifests dedupe silently.

### 2.2 Runtime marking

* **Bridges lxm creates** carry `other-config:lxm-managed=true`. The marker survives reboots and
  OVS restarts and is what `lxm ovs status` classifies on.
* **Flows lxm creates** live inside its cookie range (§4). A flow outside that range is *foreign*:
  reported, never read as ours, never modified.
* A declared bridge that already exists **without** the marker is warned about at plan time and
  otherwise reconciled (it may predate the manifest), but the warning is explicit:

  ```
  bridge "ovslab0" exists and is not marked lxm-managed; it may be owned by Incus
  — verify before applying
  ```

OVS itself cannot tell whether a bridge is Incus-managed: Incus records that in its own database.
Therefore every unmarked bridge is reported as `unmanaged` with a note that its owner is unknown
from OVS alone (§10) — the tool never guesses.

**Route ownership is separate from bridge/flow ownership.** This provider's `l3_ports[].routes[]`
are **device-scoped** routes installed on an lxm-owned OVS internal port; they are reconciled by
replacing the declared forms and are **never deleted** when undeclared (§3.4, §6.4). Host-scoped
static routes — routes not tied to any OVS port, tagged with a kernel RTPROT protocol — are the
separate `host_routes:` plane owned by [`ROUTES-SPEC.md`](ROUTES-SPEC.md): only that plane performs
proto-tagged orphan deletion, and only within its declared member scope. Neither plane's
*automatic* deletion ever targets the other's routes (the host-route plane only orphan-deletes
routes carrying its own RTPROT tag); the one explicit crossing is a `host_routes` entry with
`override: true`, which is the operator granting permission to replace a foreign route — including
an OVS-installed L3-port route if a destination is declared by both features. Treat such an overlap
as a genuine conflict and pick one owner.

---

## 3. Manifest schema

`ovs:` is **fleet-scoped**: it normally lives once in a `_base.yaml`, is inherited by leaf
manifests, and is unioned across all loaded manifests for an invocation (the same rule as
`vswitches:`/`network_policy:`). The CUE schema in `internal/config/schemas/v2.cue` accepts the
block; Go-side normalisation, defaults and semantic validation live in `internal/config/ovs.go`.

```yaml
ovs:
  cookie_prefix: "0x6c78"        # default; one per fleet/datapath
  hosts:                         # named transports
    lab: local                   # or ssh://[user@]host[:port]
  bridges:
    - name: lxm-lab0             # 1–15 chars, starts with a letter
      member: lab                # key in ovs.hosts; REQUIRED when lxm runs elsewhere
      fail_mode: secure          # standalone | secure; immutable after create
      datapath_id: "00000000000000a1"  # optional pin; immutable after create
      flows: [...]               # OpenFlow, reconciled by id → cookie
      l3_ports: [...]            # OVS internal ports + addresses + routes
      mirrors: [...]             # SPAN mirrors
      qos: [...]                 # per-port ingress policing
      netflow: {...}             # one NetFlow exporter per bridge
      sflow: {...}               # one sFlow exporter per bridge
```

### 3.1 Top-level fields

| Field | Type | Default | Semantics |
| :-- | :-- | :-- | :-- |
| `cookie_prefix` | string | `"0x6c78"` | 16-bit OpenFlow cookie tag (`0x0001`–`0xffff`) identifying flows lxm owns. Change it only when two lxm instances share one datapath. |
| `hosts` | map[string]string | `{}` | Named transports: `local` or `ssh://[user@]host[:port]`. Keys match `^[a-zA-Z][a-zA-Z0-9_-]{0,30}$`. |
| `bridges` | list | `[]` | Bridges lxm owns outright (§3.2). |

### 3.2 `bridges[]`

| Field | Type | Required | Semantics |
| :-- | :-- | :-- | :-- |
| `name` | string | yes | OVS bridge name, 1–15 chars `[a-zA-Z][a-zA-Z0-9_-]*`. Identity for reconciliation. |
| `member` | string | no | Key in `ovs.hosts`: the node whose `ovs-vswitchd` owns this bridge. Empty/absent = **the machine lxm itself runs on** — set it whenever the bridge lives on a declared remote node, otherwise the plan/apply targets the wrong host (and fails confusingly when that host has no OVS). |
| `fail_mode` | `standalone` \| `secure` | no | Set at create. **Immutable** after creation: drift is a plan error (§7.2). Absent = leave OVS default. |
| `datapath_id` | 1–16 hex digits | no | Pins the datapath ID via `other-config:datapath-id` at create. **Immutable** after creation. |
| `flows` | list | no | §3.3. |
| `l3_ports` | list | no | §3.4. |
| `mirrors` | list | no | §3.5. |
| `qos` | list | no | §3.6. |
| `netflow` / `sflow` | object | no | §3.7. |

### 3.3 `flows[]`

| Field | Type | Required | Semantics |
| :-- | :-- | :-- | :-- |
| `id` | string | yes | Stable identity: `^[a-z0-9][a-z0-9_.-]{0,63}$`, unique per bridge. Compiles to the cookie (§4). Changing actions/match under the same `id` is an **update**. |
| `priority` | int 0–65535 | yes | OpenFlow priority. |
| `table` | int 0–254 | no | Default `0`. Table 0 is not printed in dumps; non-zero tables are part of the canonical form. |
| `match` | mapping | no | Modelled match allow-list, closed (unknown keys fail loudly). Empty/absent = wildcard. |
| `actions` | ordered list | yes (≥1) | Symbolic actions (`drop`, `normal`, `output:3`, …) or the escape hatch `{raw: "<openflow>"}` for anything outside the modelled vocabulary (for example stateful conntrack: `{raw: "ct(table=0)"}`). **Order is significant.** Raw actions are reported by plan. |

Modelled match fields: `in_port`, `dl_src`, `dl_dst`, `dl_type`, `vlan_vid`, `ip_proto`, `nw_src`,
`nw_dst`, `tcp_src`, `tcp_dst`, `udp_src`, `udp_dst`, `icmp_type`, `icmp_code`, `ct_state`, `ip`,
`tcp`, `udp`, `icmp`, `ipv6`, `arp`. Scalars that accept numeric and keyword spellings are
canonicalised at load time (`ip_proto: 6` → `tcp`, `dl_type: 2048` → `ip`). Port fields imply their
protocol (`tcp_dst: 22` without `ip_proto` means `tcp,tp_dst=22`); contradictory combinations
(e.g. `tcp_dst` + `udp_dst`) are a plan error. The tcp/udp/icmp shorthand is the IPv4 spelling OVS
uses in default dump output; combining it with an explicit non-IPv4 base (`ipv6: true`,
`dl_type: vlan`, …) is a plan error rather than a silently different match, and IPv6 L4 shorthand
(`tcp6`/`icmp6`) is not modelled (§13).

### 3.4 `l3_ports[]`

| Field | Type | Required | Semantics |
| :-- | :-- | :-- | :-- |
| `name` | string | yes | OVS port created with `type=internal`; becomes a host interface. |
| `ipv4` / `ipv6` | CIDR | one of them | Host address on the internal interface (`10.90.1.1/24`, not `10.90.1.0/24`). |
| `routes[]` | list | no | `to` (CIDR) + `via` (gateway IP). Installed as `ip route replace <to> via <via> dev <port>`. **Device-scoped**: the route belongs to this OVS port and is only ever replaced; a live route on the port that is not declared is warned about and **never deleted** (§6.4). Host-scoped static routes (no owning port, proto-tagged) are a different plane — `host_routes:`, ROUTES-SPEC §4 — and are not expressible here. |

Declaring a name that already exists as a **non-internal** port is a hard error: lxm refuses to
hijack a foreign port (§6.4).

### 3.5 `mirrors[]`

| Field | Type | Required | Semantics |
| :-- | :-- | :-- | :-- |
| `name` | string | yes | OVSDB Mirror row name. |
| `select_all` | bool | one selector | Mirror all traffic. Mutually exclusive with the port selectors. |
| `select_src_port` / `select_dst_port` | port name | one selector | Mirror traffic to/from one port. |
| `output_port` | port name | yes | Where mirrored traffic goes. Must be attached to the bridge or be a declared `l3_ports[]` name (resolved to its OVSDB UUID at apply time). |

### 3.6 `qos[]`

| Field | Type | Required | Semantics |
| :-- | :-- | :-- | :-- |
| `port` | string | yes | Port on the bridge (physical or a declared L3 internal port). |
| `ingress_policing_rate` | int > 0 | yes | kbps. |
| `ingress_policing_burst` | int ≥ 0 | no | kbits. Removing the declaration while it is configured clears it to `0`. |

### 3.7 `netflow` / `sflow`

| Field | Type | Required | Semantics |
| :-- | :-- | :-- | :-- |
| `netflow.targets` | list of `<ip>:<port>` | yes | One or more collectors. |
| `netflow.active_timeout` | int | no | OVSDB `active_timeout` (seconds). |
| `sflow.targets` | list of `<ip>:<port>` | yes | One or more collectors. |
| `sflow.sampling` | int > 0 | no | Packet sampling rate. |
| `sflow.polling` | int > 0 | no | Polling interval (seconds). |

The sFlow OVSDB row requires an `agent` column; lxm sets it to the bridge name. There is at most one
NetFlow and one sFlow configuration per bridge.

---

## 4. Flow identity & cookie layout

OpenFlow flows have no name, so the schema gives them a **stable declared `id`** and compiles that
id into the OpenFlow cookie. This is the one genuinely new modelling problem in the feature
(design doc §3, option C) and it is settled by the prototype.

```
cookie = (cookie_prefix << 48) | crc32_ieee(flow_id)

0xPPPP 0000 IIIIIIII
  │     │     └──────── crc32(id), 32 bits
  │     └────────────── reserved, 16 zero bits
  └──────────────────── 16-bit provider prefix (cookie_prefix)
```

* `crc32` is IEEE (the same polynomial as Python's `zlib.crc32` and Go's `crc32.ChecksumIEEE`), so
  the prototype's cookies reproduce exactly: `deny-ssh` → `0x6c7800006da59c4b`,
  `default-normal` → `0x6c780000bd23a2b5`.
* **A flow is ours iff** `cookie != 0 && cookie >> 48 == cookie_prefix`.
* **Cookie 0 is the datapath's implicit table-miss flow** — not a controller flow. It is never
  classified as foreign, never counted, never deleted (prototype finding #2).
* **Foreign** = any other cookie value (e.g. `0xdeadbeef…` from another controller). Foreign flows
  are reported in the plan and are never touched, in any operation.
* **Orphaned** = an ours-cookie flow present in the datapath but not declared. It is deleted **by
  cookie** (`ovs-ofctl del-flows <bridge> cookie=0x…/-1`), which can never affect a foreign flow.
* **Collision** = two declared ids on one bridge with the same crc32. This is a hard plan error
  (`2^32` space, but collisions are trivial to construct); the operator renames one id or changes
  `cookie_prefix`.

Identity drives reconciliation: an action or match change under the same `id` keeps its cookie and
is applied as *delete by cookie + add* (an update), never as an unrelated add plus a later orphan
delete. Removing the declaration deletes exactly that flow. This is OVS's own vocabulary for the
promise lxm already makes about managed vs unmanaged networks.

---

## 5. Canonicalisation

### 5.1 The canonical form

Drift detection compares **config only**, never raw `dump-flows` lines. Both the declared flow and
the installed line are reduced to:

```
cookie=0x<16 hex digits>|table=<N if non-zero>|priority=<N>|<sorted match tokens>|actions=<normalised>
```

Rules applied to both sides:

1. Strip volatile state: `duration`, `n_packets`, `n_bytes`, `idle_age`, `hard_age`, `packets`,
   `bytes`. Tolerate the line header (`NXST_FLOW reply …`).
2. Drop `table=0`; keep `table=<N>` for every other table.
3. Normalise the cookie to 16 lower-case hex digits.
4. Match tokens are order-independent: lower-case keys, canonical IP/CIDR spelling, MACs
   lower-cased, prefixes masked, `tcp_src`/`udp_src` → `tp_src`, `tcp_dst`/`udp_dst` → `tp_dst`,
   numeric EtherTypes → keywords (`0x0800` → `ip`), numeric `nw_proto` → `tcp`/`udp`/`icmp` where
   OVS prints the shorthand, and the bare `ip` token dropped when a protocol keyword implies it.
5. `in_port` is compared as a **port name**: dump-flows prints the OpenFlow port number, the
   manifest may name the port. The live interface table maps `ofport` ↔ name (the number is
   resolved again at apply time).
6. Actions are upper-cased with spaces removed (`normal` → `NORMAL`, `output:3` → `OUTPUT:3`),
   preserving action order.
7. Required match prerequisites are implied where OVS would require them: `nw_src`/`nw_dst`
   without an L3 base gets `ip` (or `ipv6` for IPv6 values), `vlan_vid` without a base gets the
   802.1Q EtherType (`vlan`), and TCP/UDP port fields without an `ip_proto` get `tcp`/`udp`.
8. An action/match change is a **drift**, not a new flow; the plan reports `update=N`.

### 5.2 The four prototype findings (required for correctness)

Quoted from `ovs-prototype/README.md` (OVS 3.7.1, live bridge):

| # | Finding | Consequence |
| :-- | :-- | :-- |
| 1 | **`ovs-ofctl` takes the bridge before other arguments** (`cmd BRIDGE args`) | The command builder never reorders: `ovs-ofctl dump-flows <bridge> --no-stats`, `ovs-ofctl add-flow <bridge> <spec>`, `ovs-ofctl del-flows <bridge> <cookie>`. |
| 2 | **cookie 0 is the implicit table-miss flow**, not a controller flow | Never classify as foreign; ignore it completely. |
| 3 | **`dump-flows` returns volatile state** (`duration`, `n_packets`, `n_bytes`, `idle_age`) | Whole-line comparison always reports drift; compare config only (§5.1 rules 1–2). |
| 4 | **OVS normalises on install** — `ip,nw_proto=6` → `tcp`, and `table=0` is not printed | The declared form must normalise identically or every plan shows phantom changes — finding 4 is why §5.1 exists at all. |

The prototype's measured matrix (re-apply identical → `add=0 orphaned=0 changed=0`; change an action
→ `changed=1`; remove from manifest → `orphaned=1`; foreign flow untouched in every operation) is
the acceptance target for the Go reconciler and is covered by unit tests.

---

## 6. Reconciliation semantics

`internal/ovs` is split into a **pure reconciler** (desired + observed → steps) and an
**executor** (steps → commands). The reconciler never executes anything; the executor re-observes
live state and only runs steps that are still required (§7.3). This is what makes every rule below
testable without a datapath.

### 6.1 `bridges[]` — identity: name

| Live | Desired | Action |
| :-- | :-- | :-- |
| missing | present | `create_bridge`: `ovs-vsctl add-br <name>` + `fail-mode`/`other-config:datapath-id` when declared + `other-config:lxm-managed=true` (§2.2). |
| exists, `fail_mode` or `datapath_id` differs | pinned value declared | **Hard plan error** (`ConfigError` → exit 3). These attributes are immutable after create; the message tells the operator to recreate the bridge out of band. |
| exists, unmarked | present | Warning `bridge "<name>" exists and is not marked lxm-managed; it may be owned by Incus — verify before applying` (observational step, §7.2). |
| exists, lxm-managed | absent from manifests | Warning `bridge "<name>" is lxm-managed but no longer declared; left in place` as an observational `delete_bridge` step. **Nothing is deleted** (§6.3). |

### 6.2 `flows[]` — identity: `id` → cookie

| Situation | Action |
| :-- | :-- |
| declared cookie missing | `add-flow` with `cookie=0x…,priority=…[,table=…],<match>,actions=<actions>` |
| declared cookie installed but canonical form differs (match or action) | delete by cookie (`del-flows <bridge> cookie=0x…/-1`) **then** `add-flow` — an update, never add+delete |
| ours-cookie flow not declared | delete by cookie (orphaned) |
| foreign cookie | report in plan (`N foreign flow(s) … left untouched`); never modified |
| cookie 0 | ignored entirely |
| raw actions used | warning `flow <id> uses raw actions; modelled actions are preferred` |

`in_port` names are resolved to OpenFlow port numbers immediately before `add-flow`, because the
number is assigned when the port is attached. The step summary is
`add=N update=N orphaned=N foreign=N`.

### 6.3 Unmanaged by omission — what lxm never deletes

This MVP deliberately mirrors the network reconciler's oldest promise: **if lxm cannot attribute an
object to itself, it does not delete it**, and for bridges it does not delete *anything*, even an
attributed object that is no longer declared. The config model has no `status: absent` for OVS
bridges, so there is no way for a manifest to ask for deletion.

Never deleted (warned about instead):

* an lxm-managed bridge no longer declared (`delete_bridge` **observation**, `Changed=false`);
* a declared bridge that has foreign ports — lxm never issues `del-br` at all in this MVP;
* undeclared internal ports on an lxm bridge;
* undeclared routes on an lxm L3 port;
* undeclared mirrors attached to a declared bridge;
* ingress policing configured on an undeclared port;
* NetFlow/sFlow configuration no longer declared;
* **every foreign flow, always.**

Deletion only ever happens through an identity lxm owns: orphaned lxm cookies (by cookie), drifted
mirrors (the old OVSDB Mirror row), replaced telemetry rows (non-root table garbage collection),
and addresses of a declared L3 port in a declared address family.

**Scope note on routes.** The never-delete promise above is about **device-scoped** L3-port routes:
they have no lxm ownership tag and are only authoritative while their port is declared. The
host-scoped `host_routes:` plane (ROUTES-SPEC §4) is different: its routes **are** enumerable by a
kernel RTPROT tag, so that plane *does* delete orphaned managed routes — but only inside its
declared member scope and only routes carrying its own protocol tag. An OVS L3-port route carries
no such tag and is foreign to that plane; it is never adopted or deleted by the *automatic* paths
(orphan cleanup, managed update). Only an explicit `override: true` declaration on the same
destination may replace it — do not declare both.

### 6.4 `l3_ports[]` — identity: name

| Situation | Action |
| :-- | :-- |
| port missing | `ovs-vsctl add-port <bridge> <port> -- set Interface <port> type=internal`, then `ip link set <port> up` |
| declared address missing/different | `ip addr replace <cidr> dev <port>`; live addresses in a **declared family** that are no longer declared are removed with `ip addr del` (an address change is a replace) |
| declared route missing/different | `ip route replace <to> via <via> dev <port>` (IPv6: `ip -6 route replace …`) |
| live route on the port not declared | warned/left in place — never deleted |
| port exists but is not `type=internal` | **hard plan error**: refusing to hijack a foreign port |
| declared port name equals the bridge name | address/route-only for the bridge's **own local port**: no `add-port` is emitted (OVS creates the local port with the bridge; `add-port <br> <br>` is rejected, issue #41), only `ip link set <br> up` + address/route reconciliation |
| internal port on a declared lxm bridge not declared | warning `internal port "<port>" on bridge "<bridge>" is not declared; left in place`. The bridge's **own local port** (OVS always creates it with the bridge's name and `type=internal`) is switch infrastructure, not user state, and is excluded — otherwise every lxm-owned bridge would warn on every plan |

Addresses are compared as host CIDRs (`10.90.1.1/24` keeps its host bits); route destinations are
compared as masked prefixes. Only address families the declaration mentions are reconciled, so an
operator-added IPv6 address on a v4-only L3 port is untouched.

**VLAN fake bridges.** An OVS *fake bridge* (`ovs-vsctl add-br fake0 <parent> <vlan>`) is a
user-created Port on the parent bridge with `fake_bridge=true`, not a Bridge row. lxm does not model
fake bridges, so such a port appears as an undeclared internal port and is reported (warning, left in
place) under the same rule as any other undeclared port — it is not confused with the bridge's own
local port. Declare the fake bridge out of band or ignore the warning; lxm never deletes it.

### 6.5 `mirrors[]` — identity: name

* Create: `ovs-vsctl --id=@mirror create Mirror name=<n> select_all=…|select_src_port=<uuid>|select_dst_port=<uuid> output_port=<uuid> -- add Bridge <b> mirrors @mirror`.
* The referenced ports must exist on the bridge **or** be declared `l3_ports[]` (created earlier in
  the same apply). Missing references are a hard plan error.
* Drift (selector or output port changed) → detach the old UUID (`remove Bridge <b> mirrors <uuid>`),
  destroy the old row (`destroy Mirror <uuid>`), create the new one.
* `add`/`remove` are used rather than `set Bridge mirrors=…` so **foreign mirrors attached to the
  same bridge are preserved**; undeclared mirrors are warned about and left attached.

### 6.6 `qos[]` — identity: port

* Drift or first application: `ovs-vsctl set Interface <port> ingress_policing_rate=<kbps> [ingress_policing_burst=<kbits>]`.
* `ingress_policing_burst` removed from the declaration while configured → set to `0` (cleared).
* The port must be attached or be a declared L3 port; otherwise a hard plan error.
* Policing configured on an undeclared port is warned about and left in place (only on a bridge lxm
  owns; unmarked bridges are not accused).

### 6.7 `netflow` / `sflow` — one per bridge

* Create: `ovs-vsctl --id=@netflow create NetFlow targets=["<host>:<port>", …] [active_timeout=N] -- set Bridge <b> netflow=@netflow`
  (sFlow adds `agent=<bridge>` and `sampling`/`polling`). Collector targets are the canonical
  `host:port` form, and the OVS CLI value parser reserves `:` for map key/value separation: the
  `targets` argument must therefore be a quoted, bracketed set — a bare
  `targets=10.0.0.5:2055` is rejected with `unexpected ":" parsing set of 1 or more strings`
  (issue #41). `Bridge.netflow`/`Bridge.sflow` reference non-root tables, so replacing the reference
  garbage-collects the previous row.
* Drift = target set changed (order-insensitive) or a **declared** timeout/sampling/polling changed.
  Undeclared optional fields are not compared (`active_timeout` is left alone if the manifest does
  not declare it).
* Configuration no longer declared is warned about and left in place.

### 6.8 Reconciliation matrix (summary)

| Object | Identity | Create | Update | Delete |
| :-- | :-- | :-- | :-- | :-- |
| `bridges[]` | name | `add-br` + immutable attrs + marker | immutable fields → exit 3 | **never** (warn: unmanaged by omission) |
| `flows[]` | `id` → cookie | `add-flow` | `del-flows cookie=<ours>/-1` + `add-flow` | orphaned ours-cookie flows only |
| `l3_ports[]` | name | `add-port type=internal` + address | `ip addr replace` / `ip route replace` (+ stale declared-family address delete) | **never** an undeclared port |
| `mirrors[]` | name | `create Mirror` + `add Bridge mirrors` | detach/destroy + recreate | **never** an undeclared mirror |
| `qos[]` | port | `set Interface ingress_policing_*` | `set Interface` (clear burst → `0`) | **never** undeclared policing |
| `netflow`/`sflow` | bridge | `create NetFlow/sFlow` + `set Bridge` | recreate on drift | **never** undeclared telemetry |

---

## 7. Plan & execution model

### 7.1 Live-state observation

`Client.FetchState` reads state with deterministic commands through the transport (§8):

| Command | Purpose |
| :-- | :-- |
| `ovs-vsctl --format=json --columns=name,fail_mode,datapath_id,other_config,ports,mirrors,netflow,sflow list Bridge` | bridge inventory, ownership marker, attachment references |
| `ovs-vsctl --format=json --columns=name,_uuid list Port` | port UUID ↔ name |
| `ovs-vsctl --format=json --columns=name,_uuid,type,ingress_policing_rate,ingress_policing_burst,ofport list Interface` | internal-port classification, QoS, OpenFlow port numbers |
| `ovs-vsctl --format=json --columns=_uuid,name,select_all,select_src_port,select_dst_port,output_port list Mirror` | attached mirrors |
| `ovs-vsctl --format=json --columns=_uuid,targets,active_timeout list NetFlow` | NetFlow exporters |
| `ovs-vsctl --format=json --columns=_uuid,agent,targets,sampling,polling list sFlow` | sFlow exporters |
| `ovs-ofctl dump-flows <bridge> --no-stats` | flow table of each declared bridge |
| `ip -j addr show dev <port>` | addresses of each declared existing internal port |
| `ip -j route show dev <port>` (+ `ip -j -6 route show dev <port>` only when an IPv6 route is declared) | gateway routes of that port |

Hosts used by declared bridges are **strict**: an unreachable host or a missing `ovs-vsctl` fails
the plan (exit 4). Additional `ovs.hosts` entries that declare no bridge are probed **best effort**
purely to discover lxm-managed bridges no longer declared; their failure never fails a plan.

**Column-name invariant.** `ovs-vsctl --columns` accepts either spelling of a multi-word column —
`db-ctl-base.c` normalises `-` to `_` when matching — but `list` emits each JSON heading as the OVSDB
**schema column name** (`list_make_table` uses `column->name`; verified in the OVS 1.10/2.5/3.7
sources and in the issue #38 live 3.7.1 capture). Schema identifiers cannot contain `-` (RFC 7047
§3.1), so real headings are underscore-based (`other_config`, `fail_mode`, `datapath_id`, …).
`parseOvsdbTable` canonicalises every heading to the schema spelling (defensive; a no-op for genuine
`ovs-vsctl` output) and every row lookup uses that name. Mixing the CLI alias spelling
(`other-config`) into a lookup silently returns nil: that is how the
`other_config:lxm-managed` ownership marker went unread in 1.9.0 (issue #38), leaving owned bridges
permanently "unmanaged" in plan and status. Regression tests in
`internal/ovs/ownership_test.go` pin the parser/FetchState/plan invariants (including the read
command's canonical column spelling) and `internal/ovs/status_test.go` pins the `Status` ownership
consequence.

### 7.2 Step schema and execution order

Steps are `plan.OVSStep` values, ordered by `plan.OVSStepKindOrder`:

| Order | Kind | Meaning |
| :--: | :-- | :-- |
| 0 | `create_bridge` | `add-br` + immutable attributes + ownership marker |
| 1 | `update_bridge` | observational: ownership / no-op verification (never executable) |
| 2 | `reconcile_l3` | internal ports, addresses, routes |
| 3 | `reconcile_flows` | add/update/orphan flow reconciliation |
| 4 | `reconcile_mirrors` | SPAN mirrors (resolved after L3 ports exist) |
| 5 | `reconcile_qos` | `set Interface` policing |
| 6 | `reconcile_netflow`, `reconcile_sflow` | telemetry exporters |
| 7 | `delete_bridge` | observational: undeclared lxm-managed bridge left in place |

Within a kind, steps sort by `(host, bridge)` so output is deterministic. **`Changed=false` steps
are observations**: they exist only to carry warnings (foreign flows, ownership, unmanaged-by-
omission findings) and are never executed. This is how the plan surfaces findings without inventing
new plan-schema fields.

### 7.3 Apply semantics and idempotency

`Executor.Apply(ctx, steps, desired)`:

1. Re-observes live state (§7.1) and recomputes the actions.
2. Executes only steps that are still `Changed=true` **and** whose fresh action is still changed;
   everything else is reported as `skipped`. Applying a stale plan therefore cannot double-delete an
   orphan or recreate an existing bridge.
3. Runs the action's commands inside the ordered step sequence, so a bridge exists before its ports
   and flows, L3 ports exist before mirrors reference their UUIDs, and telemetry is configured last.
4. Resolves deferred lookups immediately before the command that needs them:
   `@@ofport:NAME@@` → `ovs-vsctl get Interface NAME ofport`, `@@portuuid:NAME@@` →
   `ovs-vsctl get Port NAME _uuid` (port UUIDs cannot be known before the port is created).
5. **Stops at the first failing command.** The error carries the host, the rendered command and the
   command's stderr; the step result records every command executed. A failed apply is reported as
   exit 4; a declaration problem found before execution is exit 3.

Re-applying a reconciled plan emits **no mutating command at all** — the executor's fresh
observation shows no drift, so every step is skipped.

### 7.4 Integration with `lxm plan` / `lxm apply`

The integration contract is `plan.OVSSteps` (struct `plan.OVSStep`, ordered by
`plan.OVSStepKindOrder`) inside the `lxm/plan/v1` document. Raw-OVS steps execute **first in
`lxm apply`**: the command layer applies them through the OVS manager before handing the plan to
the executor, i.e. before the executor's image-fetch, storage-volume, network, host-route and
instance phases; a failure aborts the apply before any instance mutation. In the result envelope
(`lxm/result/v1`) they appear as `plan.ovs_steps`. The audit surface is executable today via
`lxm ovs plan` (§9); `lxm apply` execution is wired into the apply pipeline alongside this provider.

**Exit codes** (standard lxm catalogue, `docs/reference/results-and-exit-codes.md`):

| Code | Meaning for raw OVS |
| :--: | :-- |
| 0 | success |
| 2 | usage (bad flag, malformed `--hosts`, bad `--format`) |
| 3 | config/plan error: union conflict, ownership invariant, cookie collision, immutable drift, dangling mirror/QoS reference, invalid match |
| 4 | provider/runner error: missing binary, non-zero OVS command, unreachable ssh host |
| 5 | target not found (manifest path) |

---

## 8. Transport

### 8.1 Local and ssh execution contract

The transport is **owned by `internal/hostexec`** and shared with the host-route provider
(ROUTES-SPEC §3); `internal/ovs/runner.go` keeps thin type aliases (`Runner`, `NewRunner`,
`LocalHost`, `CommandLine`) so every OVS call site is unchanged. The contract is identical for both
features:

All command execution goes through the injectable interface

```go
type Runner interface {
    Run(ctx context.Context, host string, argv []string) (stdout, stderr string, err error)
}
```

`host` is a key in the fleet's **merged transport view** (below); the empty string and `local` mean
this machine. `ssh://[user@]host[:port]`
targets execute exactly:

```
ssh -o BatchMode=yes -o ConnectTimeout=10 [-p PORT] [USER@]HOST -- 'BINARY' 'ARG'...
```

The final ssh argument is one POSIX-shell-quoted command string (see the second bullet), not the raw
argv array.

* `BatchMode=yes` means a missing key or a host-key prompt fails instead of hanging a plan.
* The local host runs the argv array directly through `exec`. An ssh invocation joins its command
  arguments with spaces and hands the result to the **remote login shell**, so the ssh transport
  sends one POSIX-shell-quoted command string instead: every argv element (including the binary) is
  single-quoted, with `'` spliced as `'\''`. That preserves OVS set values such as
  `targets=["10.0.0.5:2055"]` and means declared strings cannot inject shell syntax on either
  transport (issue #41: ssh used to strip the quotes, breaking NetFlow/sFlow over ssh).
* The default (no `member`, or a member resolving to `local`) runs the binary directly on the
  local host.
* **Merged transport view.** OVS bridge resolution uses the union of `ovs.hosts` and the
  fleet-scoped top-level `hosts:` registry (`config.EffectiveHostTransports`): a bridge `member:`
  may be declared in either **in the include tree that declares the bridge** (config validation
  resolves the member against that tree; the fleet union supplies the runtime map), so an existing
  raw-OVS fleet does not have to duplicate its transports and a mixed OVS/routes fleet declares
  each host once. A key declared with two different targets
  (within one manifest or across the fleet union) is `CONFIG_ERROR` — a transport key must have
  exactly one target. `hosts:` is the general registry; `ovs.hosts` remains the OVS-local form
  (and the form raw-OVS-only fleets have always used).

### 8.2 Host prerequisites

Each target host needs the Open vSwitch CLI tools on `PATH`: `ovs-vsctl` and `ovs-dpctl` come from
`openvswitch-switch`, `ovs-ofctl` and `ovs-appctl` from `openvswitch-common` (the official packages
depend on each other, so installing `openvswitch-switch` provides all four), together with
`iproute2` (`ip`), and the invoking user needs permission to talk to
the OVSDB socket, the `ovs-vswitchd` control socket and to manage interfaces. lxm does not insert
`sudo`: run it with the required privilege or grant it.
For ssh targets: key-based authentication that works with `BatchMode=yes`.

### 8.3 OVSDB is out of scope for this MVP

The provider shells out to the OVS CLI tools. OVSDB-native transport (JSON-RPC over the management
socket, with or without TLS) is deliberately deferred: on a local host it needs the same privileges
and offers no behavioural gain, and on a remote host it needs a new protocol implementation plus
TLS configuration. The `Runner` interface is the seam where such a transport would slot in; the
reconciler and executor do not change.

---

## 9. CLI surface, plan schema & exit codes

Both commands are inspection-only and never connect to the Incus/LXD provider.

### 9.1 `lxm ovs status`

```
lxm ovs status [--format text|json] [--hosts NAME=TARGET ...]
```

Probes the local host by default, or each `--hosts` target. Reports per host: `ovs-vsctl --version`,
datapaths (`ovs-dpctl show`), datapath types (`ovs-vsctl get Open_vSwitch . datapath_types`),
datapath capability keys when an external monitoring application has populated the optional
`Datapath` rows (`ovs-vsctl --format=json --columns=capabilities list Datapath`; conntrack support
is `Datapath.capabilities:ct_state=true`), conntrack support otherwise probed functionally
(`ovs-appctl dpctl/show` + `ovs-appctl dpctl/ct-stats-show <datapath>` — a datapath that can dump
its conntrack table supports conntrack), and every bridge classified as `lxm-managed`
(marker present) or `unmanaged` (ownership unknown from OVS alone; note says it may be
Incus-managed). Exits 4 when no host is reachable. See §10.

### 9.2 `lxm ovs plan`

```
lxm ovs plan <file|dir> [--format text|json] [--hosts NAME=TARGET ...]
```

Loads manifests exactly like other commands (`discoverYAMLFiles` → `config.LoadConfig` →
`Validate`), unions the fleet's `ovs:` blocks with `config.CollectOvs` (which enforces the §2.1
ownership invariant), observes live state over the manifest's transport, and prints the
reconciliation steps. It never mutates live state; the global `--dry-run` flag is accepted as a
no-op. Text output (illustrative — see §14 for what was verified):

```
Raw OVS plan: 6 change(s), 6 step(s)
  * reconcile_l3 lxm-lab0 (member lab): ports=+2 ~0 addrs=2 routes=1
  * reconcile_flows lxm-lab0 (member lab): add=3 update=0 orphaned=0 foreign=0
  * reconcile_mirrors lxm-lab0 (member lab): create=1 update=0 foreign=0
  * reconcile_qos lxm-lab0 (member lab): set=1
  * reconcile_netflow lxm-lab0 (member lab): create targets=10.0.0.5:2055
  * reconcile_sflow lxm-lab0 (member lab): create targets=10.0.0.5:6343
```

`--hosts NAME=TARGET` overrides the target of a host declared in `ovs.hosts` (the same logical
NAME key used by `lxm ovs status`), so a lab manifest can be pointed at a reachable node without
editing it. Manifest validation still requires `bridges[].member` to name a declared host.

`--format json` emits the standard `lxm/result/v1` envelope with the steps in `plan.ovs_steps`.
Observational steps appear with `"changed": false` and their `warnings`; consumers must not execute
them.

**Error hints.** Transport failures are reported with an actionable hint when recognizable: a
`Permission denied` from the OVS database socket suggests running with sufficient privileges,
granting socket access, or declaring a privileged `ovs.hosts` transport; a missing `ovs-vsctl`
explains that the bridge defaults to the local host and how to declare `bridges[].member` /
`ovs.hosts` for a remote node. The raw command, host, and daemon stderr are always included.

Exit codes: §7.4.

### 9.3 Status JSON

`lxm ovs status --format json` projects the report onto the standard envelope as
`plan.checks` entries with `"kind": "ovs"`: one entry per host (`ovs:<host>`, status `ok` or `skip`
with the transport error) and one per bridge (`ovs:<host>/<bridge>`, message contains
`ownership=lxm-managed|unmanaged`, `fail_mode=…`, `datapath_id=…`, and the unmanaged ownership
note).

---

## 10. Doctor / status surface

`Status` (`internal/ovs`) answers the doctor questions from issue #26:

| Question | Source | Field |
| :-- | :-- | :-- |
| Which OVS version/schema? | `ovs-vsctl --version` | `HostStatus.Version` |
| Which datapath? | `ovs-dpctl show` | `HostStatus.Datapaths` |
| Which datapath types are available? | `Open_vSwitch.datapath_types` | `HostStatus.DatapathTypes` |
| Which datapath capability keys are advertised? | optional `Datapath.capabilities` rows (see below) | `HostStatus.DatapathCapabilities` |
| Is conntrack available (stateful ACLs)? | `Datapath.capabilities:ct_state=true` when capability rows exist; otherwise the functional `ovs-appctl dpctl/ct-stats-show` probe | `HostStatus.Conntrack` |
| Is a bridge Incus-managed or lxm-managed? | `other-config:lxm-managed` marker | `BridgeStatus.Ownership` + `Note` |
| Per-host failures | transport/CLI errors | `HostStatus.Error`/`Warnings` |

**Why conntrack needs a functional probe.** Stock `ovs-vswitchd` does **not** create `Datapath`
rows: it only fills `capabilities` into rows that already exist (`vswitchd/bridge.c`
`datapath_reconfigure`), which is why OVS documents the rows as a monitoring-application
integration point. On a normal host the table is empty, so the status command probes the datapath
instead: `ovs-appctl dpctl/show` lists the datapaths and `ovs-appctl dpctl/ct-stats-show <dp>`
(documented as read-only) succeeds exactly when that datapath implements conntrack. Every
OVS CLI query the status/doctor probe issues (`ovs-vsctl`, `ovs-dpctl`, `ovs-appctl`) is bounded by
`--timeout=5`, because all of them otherwise wait indefinitely for a wedged `ovsdb-server` or
`ovs-vswitchd` and would hang `lxm ovs status`/`lxm doctor`. The Datapath
rows are used when present because they also expose the other capability keys, and take precedence
over the probe. Conntrack is reported true when **any** datapath supports it; lxm bridges use the
default datapath, so mixed-datapath hosts are the only place this can over-report. The `Datapath`
table exists since OVS 2.13; on older OVS the row read fails silently and only the functional probe
is used (an OVS that also lacks the ct dump command reports conntrack unsupported without a
warning). The probe needs `ovs-vswitchd` and `ovs-appctl` (from `openvswitch-switch` and
`openvswitch-common` respectively); when the control channel is unusable (vswitchd down, binary missing, permission denied) conntrack is
reported unsupported **with a warning**, because in that case the capability is merely unknown; a
per-datapath dump that hits the `--timeout` bound is likewise reported as unknown with a warning
rather than as unsupported, and a host with no datapath yet (vswitchd up, no bridge created) reports
conntrack as unknown with a warning instead of "unsupported". A configured `Datapath` row only
counts when it actually advertises `ct_state` — rows that are empty or carry only unrelated keys
(a monitoring application created them for datapaths this host does not run) are ignored and the
functional probe is used.

The doctor rule: **only the marker distinguishes ownership.** OVS has no notion of Incus; a bridge
without the marker is reported unmanaged/unknown, never assumed to be either.

**Upgrade note (1.9.1, issue #38).** Before 1.9.1 the marker was unread, so every warning and
observation gated on `LiveBridge.Managed` was silently suppressed. After upgrading, an already
reconciled lxm-managed bridge is classified correctly: `plan` no longer emits the spurious
`update_bridge`, `status` reports `lxm-managed`, and `lxm doctor` reports the lxm-managed bridge
count per host. Previously suppressed **informational** observations can now appear — undeclared
internal ports other than the bridge's own local port (including OVS VLAN fake-bridge ports, which
lxm does not model), QoS or telemetry on an lxm-owned bridge, and lxm-managed bridges no longer
declared. The observations themselves add no commands and are never
executed on their own; when the same bridge also has declared drift, the warning is attached to that
changed step, which executes only the declared change. The never-delete/foreign-object safety rules
are unchanged (§2.2, §6.3).

---

## 11. Security note

**Raw OVS bypasses Incus policy.** Incus ACLs on an OVS bridge are compiled but not enforced
(measured, issue #26 §2). A bridge managed through `ovs:` therefore has **no** Incus-provided
enforcement: policy must be declared as OpenFlow flows in the manifest, or the segment must stay on
a native bridge where Incus ACLs do enforce. lxm does not pretend otherwise; this is precisely why
the feature exists.

Operational consequences:

1. **Ownership is a human invariant, not just a check.** The union conflict (§2.1) catches a
   declared dual claim, not a hand-created bridge that Incus also happens to drive. The plan warning
   on unmarked bridges exists for that case; do not ignore it on a bridge that Incus created.
2. **Foreign flows are inviolate.** Only cookies inside the configured prefix are ever deleted. A
   second controller can safely share the datapath if it uses a different cookie tag and a different
   `cookie_prefix` per lxm instance is configured.
3. **No shell injection.** Local commands are argv arrays through `exec`; ssh commands are one
   POSIX-shell-quoted string handed to ssh with `BatchMode=yes` (§8.1), so declared strings never
   reach a shell unquoted. The one place text is interpreted is the OpenFlow specification handed to
   `ovs-ofctl`, which is the intended interface; raw actions are warned about by plan.
4. **Least authority.** No `sudo` is injected; lxm needs exactly the privilege of talking to the
   OVSDB socket and configuring interfaces on the target host.
5. **No secrets.** The transport does not read or copy credentials; ssh must already be key-based.

---

## 12. Worked example

A complete, compile-gated fleet lives in [`docs/examples/ovs/`](docs/examples/ovs/):
`_base.yaml` (declared below) and one leaf instance manifest that includes it.

```yaml
schema: lxm/config/v2
base: true
user: ubuntu

ovs:
  cookie_prefix: "0x6c78"
  hosts:
    lab: local # or: ssh://ops@ovs-lab.example:22

  bridges:
    - name: lxm-lab0
      member: lab
      fail_mode: secure
      datapath_id: "00000000000000a1"

      flows:
        - id: drop-icmp
          priority: 100
          match: { icmp: true }
          actions: [ drop ]
        - id: deny-ssh
          priority: 95
          match: { ip_proto: 6, tcp_dst: 22 }
          actions: [ drop ]
        - id: default-normal
          priority: 10
          match: {}
          actions: [ normal ]

      l3_ports:
        - name: r1
          ipv4: 10.90.1.1/24
          routes:
            - to: 10.90.2.0/24
              via: 10.90.1.2
        - name: r2
          ipv4: 10.90.2.1/24

      mirrors:
        - name: span0
          select_all: true
          output_port: r2

      qos:
        - port: r1
          ingress_policing_rate: 1000
          ingress_policing_burst: 100

      netflow:
        targets: ["10.0.0.5:2055"]
        active_timeout: 60
      sflow:
        targets: ["10.0.0.5:6343"]
        sampling: 400
        polling: 60
```

This declaration creates one lxm-owned bridge, installs three flows under lxm cookies, turns
`r1`/`r2` into routed interfaces with one route, mirrors all traffic to `r2`, polices `r1` ingress,
and exports NetFlow/sFlow to one collector. Foreign flows on `lxm-lab0` are reported and untouched;
if the bridge already exists without the lxm marker, plan warns before touching it.

---

## 13. Non-goals & deferred work

1. **Instance-NIC attachment is deferred** — the most important follow-up. Today `lxm` does not
   move a container/VM veth onto an lxm-managed OVS bridge. The reserved markers on the **instance**
   (where `user.*` keys are legal, unlike member-specific network config — issue #20) are:

   ```yaml
   # instance manifest
   config:
     user.lxm.ovs.bridge: lxm-lab0
     user.lxm.ovs.port: lxm-<instance>-eth0
   ```

   A NIC on an lxm bridge without those markers will be treated as unmanaged (warn), consistent
   with every other lxm ownership rule. Until this lands, the raw-OVS provider owns the bridge and
   its policy while Incus still attaches instance NICs to Incus-managed networks.
2. **No OVSDB-native transport** (§8.3); CLI shelling with an injectable runner is the MVP.
3. **No bridge deletion.** The schema has no `status: absent` for OVS bridges; lxm never issues
   `del-br`. `lxm ovs plan` warns about lxm-managed bridges no longer declared (§6.3).
4. **No BGP/EVPN integration** and no routing-daemon management (separate feature area, issue #27).
   **Host-scoped static routes are also out of scope here**: `host_routes:` owns proto-tagged FIB
   entries (issue #46, ROUTES-SPEC), while this provider only owns device-scoped routes on its own
   L3 internal ports. The two planes do not reconcile each other's routes (§2.2, §6.3).
5. **No flow-table optimisation** (flow aggregation, table design hints).
6. **No OVN.** That is a separate control plane managed by Incus (`type: ovn`), not by this
   provider.
7. **No conntrack flushing** after flow tightening; `ct_state` matches are declarable, but the
   conntrack lifecycle question (NETWORK-SPEC §9) is not addressed here.
8. **No IPv6 L4 protocol matching.** `ipv6: true` matches IPv6 frames, but the
   `tcp`/`udp`/`icmp` shorthand (which OVS prints for IPv4 in default dump syntax) cannot be
   combined with it; IPv6 `tcp6`/`udp6`/`icmp6` match forms are not modelled. Declaring the
   combination is a plan error, never a silently wrong flow.
9. **No VLAN abstraction beyond match fields**: `vlan_vid` matches and `mod_vlan_vid` raw actions
   are expressible, but there is no trunk/tag model.

---

## 14. Verification

### 14.1 Verified

* **Cookie derivation** reproduces the prototype's live-measured cookies exactly (`deny-ssh` →
  `0x6c7800006da59c4b`, `default-normal` → `0x6c780000bd23a2b5`, `drop-icmp` →
  `0x6c780000ca9721b5`, `allow-rest` → `0x6c7800006e64d470`) — OVS 3.7.1, prototype README.
* **Reconciliation semantics** are the prototype's measured behaviour, ported: idempotent re-apply,
  action change = update, orphan removal by cookie, foreign flows never touched, cookie 0 ignored.
  Unit tests replay the prototype's fixtures and sequence.
* **Canonicalisation** is tested against the real `dump-flows` lines quoted in the prototype README
  (`priority=100,tcp,tp_dst=22 actions=drop`, `priority=10 actions=NORMAL`, `priority=100,icmp
  actions=drop`) and against volatile-field churn.
* **Command emission** is unit-tested with an injectable runner for every object kind (create flows,
  delete-by-cookie, updates, L3 ports/addresses/routes, mirror create/recreate, QoS set/clear,
  NetFlow/sFlow create/update), including the exact `ssh` wrapper argv.
* **`lxm ovs plan` / `lxm ovs status`** were exercised end to end against scripted stand-ins for
  `ovs-vsctl`/`ovs-ofctl`/`ovs-dpctl` placed on `PATH`, proving manifest loading, fleet union, the
  ownership invariant, step ordering, text/JSON rendering and exit-code mapping.
* **Shared transport extraction** is verified: `internal/hostexec` is a behaviour-preserving move
  of the OVS runner, its moved test suite and the unchanged OVS tests pin the ssh invocation
  (`BatchMode=yes`, `ConnectTimeout=10`, `-p`, `[user@]host`), the one-POSIX-quoted-command-string
  rule, exact-`local` semantics (a `localhost` value is a config error, never a silent local
  execution) and the unknown-host error. The same transport is exercised against a real kernel by
  the host-routes E2E gate (`make -C simulation test-host-routes`, ROUTES-SPEC §13.2) for both the
  local and the ssh transport path.

### 14.2 Not verified (no OVS daemon on the development host)

This change was developed on a machine without OVS. The following must be confirmed on a host with
`openvswitch-switch` before the feature is treated as production-verified:

1. **Argument acceptance** of the emitted commands, especially: `ovs-ofctl dump-flows <bridge>
   --no-stats` option position; `ovs-vsctl --id=@m create Mirror … -- add Bridge <b> mirrors @m`;
   `agent=<bridge>` on `sFlow`; `ingress_policing_burst=0` clearing. The NetFlow/sFlow
   `targets=["<host>:<port>", …]` quoted set is verified against a real `ovs-vsctl` 3.7.1 for
   single, multiple and IPv6 targets, locally and through the ssh transport's remote-shell
   encoding (§6.7, §8.1).
2. **`--format=json` output shape** for OVS versions other than 3.7.1. The Bridge/Port/Interface/
   Mirror/NetFlow/sFlow column sets and heading spelling used by this provider are now confirmed
   against a live OVS 3.7.1 `ovs-vsctl` (issue #38 capture plus an independent real-daemon run, and
   OVS 1.10/2.5/3.7 sources); other versions remain source-inspected only, and the parser stays
   defensive about set/map/UUID encodings.
3. **OpenFlow port-number resolution**: whether `ovs-ofctl` accepts port names in `in_port=` at all
   (the executor resolves names to `ofport` numbers precisely to avoid depending on it).
4. **Canonical forms for less-common matches** (`vlan_vid`, `ipv6`, `icmp6`, `ct_state`) — only the
   tcp/udp/icmp fixtures above are pinned to real install/dump parity.
5. **Conntrack detection on a live datapath**: the authoritative `Datapath.capabilities` rows are
   optional and normally absent, so the status command primarily uses the functional
   `ovs-appctl dpctl/ct-stats-show` probe. The probe was verified against a real OVS 3.7.1
   `ovs-vswitchd` sandbox: it reports conntrack on a ct-capable datapath with an empty `Datapath`
   table, and the configured-row path is covered by real-shaped JSON fixtures. A kernel datapath
   without the conntrack feature could not be exercised in this environment (the probe then fails
   on the daemon side and conntrack is reported unsupported).
6. **Behaviour across OVS versions** other than the prototype's 3.7.1; the tooling is deliberately
   conservative (OF1.0-style dump syntax, `tp_*` ports), but this is unexercised.

A lab verification plan exists in the issue-#26 assessment: two network namespaces joined by veths
on a dedicated bridge, then apply the worked example and verify ping/TCP enforcement, `dump-flows`
cookies, mirror attachment, policing and exporter configuration.

---

## 15. Implementation map

| File | Responsibility |
| :-- | :-- |
| `internal/config/ovs.go` | schema model, defaults/normalisation/validation, `CollectOvs` fleet union + ownership invariant, `CopyOvs` |
| `internal/plan/ovs.go` | `plan.OVSStep` schema and `OVSStepKindOrder` (owned by the plan layer) |
| `internal/ovs/cookie.go` | cookie compilation/parsing; `0xPPPP0000IIIIIIII` layout |
| `internal/ovs/canonical.go` | declared ↔ installed canonicalisation; `ovs-ofctl` flow specification |
| `internal/hostexec/runner.go` | **shared** injectable `Runner`; local and ssh transport, POSIX command quoting (contract in §8.1) |
| `internal/ovs/runner.go` | thin type aliases (`Runner`, `NewRunner`, `LocalHost`, `CommandLine`) over `internal/hostexec` |
| `internal/ovs/client.go` | live-state observation (OVSDB JSON, `dump-flows`, `ip -j`) |
| `internal/ovs/reconcile.go` | pure reconciler: desired + live → ordered steps (+ commands) |
| `internal/ovs/execute.go` | executor: re-observe, resolve lookups, run commands, fail fast |
| `internal/ovs/manager.go` | `Plan`/`Apply`/`Status` façade used by the CLI |
| `internal/ovs/status.go` | doctor report and ownership classification |
| `cmd/lxm/ovs.go` | `lxm ovs status`, `lxm ovs plan` |
| `docs/examples/ovs/` | compile-gated example fleet |
| `docs/howto/manage-raw-ovs.md` | operator guide |

Tests (`internal/ovs/*_test.go`) inject a scripted `Runner`; **no test requires a real OVS daemon**.
