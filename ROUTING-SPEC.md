# ROUTING-SPEC — Declarative Routing Intent & Data-Plane Assertions

**Feature**: `routing:` and `assertions:` — per-instance routing intent plus fleet-scoped static and
live data-plane assertions, evaluated by `lxm plan`/`lxm apply` (statically) and `lxm verify` (live).

**Status**: IMPLEMENTED (issues #27–#32). The static layer and the live probe engine are pinned to
the FRR `vtysh … json` output shapes documented in §5.8; the probe commands were chosen to work with
FRR 8.x as shipped by Debian/Ubuntu.

**Schema**: `lxm/config/v2`. Companion user documentation:
[`docs/howto/verify-data-plane.md`](docs/howto/verify-data-plane.md). Companion architecture
summary: [`ISSUES-ASSESSMENT.md`](ISSUES-ASSESSMENT.md) §E.

---

## 1. Overview & Goals

`lxm` already sees the declared fleet: instances, NICs, vswitches, ports, sockets. It cannot see
whether the **data plane** honours that declaration — whether the BGP sessions are up, the prefixes
are originated, the reflected next-hop is reachable, or a packet with the declared MTU survives the
path. The routing feature closes that gap with one coherent model instead of one-off checks.

**Thesis (issue #32).** *lxm sees declared intent/topology but cannot see whether the data plane
honours it.* The feature has two layers:

| Layer | When it runs | What it needs | Package |
| :-- | :-- | :-- | :-- |
| **A. Static checks** | `plan`, `apply` (before mutation), `verify` | manifests only — pure analysis | `internal/assert.StaticChecks` |
| **B. Live probes** | after `apply` (declared intent), on demand `lxm verify` | provider exec API into the declared instances | `internal/assert.Run` |

Both layers emit the same flat result type, [`plan.CheckResult`](internal/plan/checks.go), so plan
output, JSON envelopes and verify output agree on statuses (`ok|drift|warn|skip`), severities and
messages.

### 1.1 Issue map

| Issue | Gap | Shipped as |
| :-- | :-- | :-- |
| **#27** | BGP session state and originated prefixes are invisible | live `bgp-peer` (state, PfxRcd, remote AS) and `bgp-originate` (RIB preflight + BGP table) |
| **#28** | Reflected next-hop / RIB-failure is invisible until traffic breaks | static `topology/next-hop`; live `bgp-rib-failure`; live reachability |
| **#29** | Policy-test topologies can be degenerate or hijack address space | static `routing/prefix-overlap`, `routing/degenerate-topology`; live `path-diversity` |
| **#30** | A single route reflector is an invisible control-plane SPOF | static `routing/single-reflector`, `routing/reflector-redundancy` |
| **#31** | Mixed-MTU paths silently drop packets | static `mtu/mixed-path`; live `path-mtu` payload probes |
| **#32** | Seven one-off checks were proposed; the feature should be one assertion model | this uniform `assertions:` schema + `internal/assert` + `lxm verify` |

> **Not this feature.** Static FIB routes declared under `host_routes:` (and the routing half of
> member-homed vswitch segments, `vswitches[].member`) are a **separate managed-state feature**
> owned by [`ROUTES-SPEC.md`](ROUTES-SPEC.md) (issues #45/#46). They do not extend this observation
> model; §2 records the carve-out explicitly.

### 1.2 Locked design principles

1. **Observation, never generation.** lxm does not write FRR configuration, does not start, stop or
   reload the routing daemon, and does not implement BGP. `routing:` is an assertion model
   (§2). Static kernel routes declared under `host_routes:` are **not** generated from `routing:`;
   they are an explicitly declared, separately owned managed plane (carve-out in §2).
2. **Declared intent is the source of truth.** A check compares the manifest to the live instance;
   if the operator configures FRR differently, lxm reports drift rather than repairing it.
3. **A check that cannot run is a skip.** Missing `vtysh`, missing `ping`, an unreachable instance,
   unparsable JSON — all produce `skip` with the reason. Never a false `ok`, never a false `drift`.
4. **Static checks never fail a plan.** They are advisory (`warn`) findings; only live assertions
   with `severity: error` fail a command.
5. **Deterministic.** Static checks are sorted by name and deduplicated; live results preserve the
   declaration order. The same manifests produce the same output.

## 2. Explicit Non-Goals

- **No FRR configuration generation.** lxm does not render `frr.conf`, `bgpd.conf`, route-maps,
  prefix-lists or `network` statements. Configuration management stays with the operator/Ansible/
  cloud-init.
- **No daemon lifecycle.** No install, start, reload, `vtysh -c write memory`, or package
  management.
- **No BGP implementation.** lxm never speaks BGP; it only parses FRR's JSON instrumentation.
- **No automatic remediation.** Drift is reported, not fixed; routing is not reconciled like
  mounts or ACLs.
- **FRR only.** The live probes are FRR-specific (`vtysh … json`). A `daemon:` other than `frr` is
  rejected at validation rather than silently skipped.
- **No topology discovery.** The static layer only reasons about instances declared in the loaded
  manifests; off-fleet routers are not modelled.
- **No agent on the provider host.** Probes run through the provider exec API inside the target
  instance, so local and remote providers work identically.

### 2.1 Carve-out — host routes are a different plane

The claim "routing is not reconciled" above is deliberately scoped to **this feature**. It does not
contradict the `host_routes:` plane:

| Declared state | Model | Reconciled? |
| :-- | :-- | :-- |
| `routing:` / `assertions:` | declarative **intent + assertions** about a routing fabric that an external daemon (FRR) owns | **No** — static checks are advisory, live probes are observations, `lxm` never configures FRR and never repairs its FIB |
| `host_routes:` | explicitly declared **static kernel FIB entries** in the main table, tagged with an lxm-owned kernel protocol (`proto`) | **Yes** — create/update/delete are planned and applied (ROUTES-SPEC §4–§7); lxm owns exactly the routes carrying its tag |
| `vswitches[].member` | routing **home** of a member-homed segment | **Yes** — lxm derives and reconciles managed override routes on the other cluster members (ROUTES-SPEC §8, NETWORK-SPEC §8.7) |

The distinction is ownership, not vocabulary: lxm reconciles FIB entries it can attribute to itself
via the RTPROT tag and never manages a routing daemon, a dynamic protocol, a policy table or a
default route (ROUTES-SPEC §12). `routing:`/`assertions:` remain observation-only even when
`host_routes:` is declared.

## 3. Manifest Schema

`routing:` is **per-instance** (one manifest is one instance). `assertions:` is **fleet-scoped** and
usually lives in a base manifest that instances include.

> **Schema authority.** The canonical manifest reference is
> [`SPEC_MANIFEST.md`](SPEC_MANIFEST.md); the CUE definitions are `#RoutingObj` /
> `#AssertionObj` in [`internal/config/schemas/v2.cue`](internal/config/schemas/v2.cue). The tables
> here are the feature-level contract and must stay in sync.

### 3.1 `routing:` — per-instance routing intent

```yaml
routing:
  daemon: frr                 # optional; only "frr" is modelled (default)
  role: reflector             # speaker (default) | reflector
  local_as: 65000             # required when any peer/originate is declared
  router_id: 10.80.0.2        # optional; IPv4 only (FRR identity)
  address: 10.80.0.2          # optional; own peer-visible IPv4 for topology checks
  peers:
    - address: 10.81.0.3      # neighbour IP (required)
      remote_as: 65000        # required; 1–4294967295
      role: client            # reflector | client | peer (session annotation)
      next_hop_self: true     # optional; next-hop-self on this session
  originate:
    - 10.255.0.1/32           # canonicalised CIDR
```

| Field | Type | Default | Validation |
| :-- | :-- | :-- | :-- |
| `daemon` | `"frr"` | `frr` | anything else is a config error (exit 3) |
| `role` | `speaker \| reflector` | `speaker` | rejected otherwise |
| `local_as` | integer | — | required when `peers` or `originate` is non-empty; range 1–4294967295 |
| `router_id` | IPv4 string | — | must parse as an IPv4 address (FRR router-id identity) |
| `address` | IPv4 string | — | own peer-visible address, used **only** by the static topology checks to resolve peers; canonicalised to dotted-quad. Never configured by lxm. |
| `peers[].address` | IP string | — | unique per instance; must parse as IPv4 or IPv6 |
| `peers[].remote_as` | integer | — | required; range 1–4294967295 |
| `peers[].role` | `reflector \| client \| peer` | — | free annotation used by the static topology rules |
| `peers[].next_hop_self` | bool | `false` | used by `topology/next-hop` |
| `originate[]` | CIDR string | — | `net.ParseCIDR`; canonicalised; duplicates rejected |

`peers[].role` is an **annotation for the far side**, not a second declaration of the local role.
A session between an `rr` and a `speaker` is declared on both sides: the reflector annotates
`role: client`, the speaker annotates `role: reflector`. Annotating only one side is enough for the
static rules, but both sides are expected — that is the FRR configuration shape too.

`routing:` declares *intent*; it does not compile to devices, pods, or config files. It is stored in
the resolved manifest (`Config.Routing`) and read by the checks only.

#### 3.1.1 Peer resolution (never silently unanalysable)

Every static topology rule works by resolving a declared peer address to the fleet instance that
owns it. An instance's addresses come from, in this order:

1. `routing.address` — the explicit peer-visible address;
2. `networks[].ipv4` — the declared NIC address;
3. `routing.router_id` — the FRR identity used as a fallback convention.

The first declaration wins, matching fleet-union order. A fabric whose BGP sessions use interface
addresses that are none of those (for example containers configured by hand outside the manifest)
cannot be analysed, and silently passing would be worse than no check at all (review finding F3).
Two guarantees prevent that:

* **`routing/unresolved-peer`** warns for every unresolved **iBGP** peer (same `remote_as` as the
  local AS), naming the peer address, the declaring instance(s), and the fix (`routing.address` on
  the owning instance, or a declared `networks[].ipv4`/`router_id`). eBGP peers are excluded: an
  off-fleet eBGP neighbour is a normal topology, not a declaration gap.
* **Annotated reflectors stay analysable without names.** When a peer is annotated
  `role: reflector` but its address resolves to no instance, the reflector still participates in
  `R1` (single-reflector SPOF) under its raw address identity. `R2` (partial redundancy) needs
  per-instance identity to name the missing reflector, so it only uses resolved reflectors.

### 3.2 `assertions:` — fleet-scoped checks

```yaml
assertions:
  - name: bgp-session-rr          # required; [A-Za-z0-9][A-Za-z0-9_.-]{0,62}
    type: bgp-peer                # optional; inferred from fields (§3.3)
    from: speaker-01              # instance name (or an IP where documented)
    peer: 10.80.0.2               # neighbour address to inspect
    remote_as: 65000              # optional expected AS
    min_prefixes: 2               # optional PfxRcd floor
    severity: error               # error (default) | warn
    timeout: 10s                  # optional per-assertion probe timeout
```

| Field | Type | Used by | Meaning |
| :-- | :-- | :-- | :-- |
| `name` | string | all | unique fleet-wide check name; duplicates with different specs are config errors |
| `type` | enum | all | `reachability`, `path-mtu`, `bgp-peer`, `bgp-originate`, `bgp-rib-failure`, `path-diversity`; inferred when omitted |
| `from` | string | all | the instance the probe executes inside (must be an instance, not an IP) |
| `to` | string | `reachability`, `path-mtu` | target instance name (resolved to its first declared IPv4) or literal IP |
| `protocol` | `icmp \| tcp` | `reachability` | default `icmp`; `tcp` requires `port` |
| `port` | 1–65535 | `reachability` (tcp) | target TCP port |
| `mtu` | 68–65535 | `path-mtu` | declared path MTU; payload = `mtu - 28` unless `size` is set |
| `size` | 0–65535 | `path-mtu` | explicit ICMP payload bytes; mutually exclusive with `mtu` |
| `peer` | IP string | `bgp-peer` | neighbour address to look up in the BGP summary |
| `remote_as` | integer | `bgp-peer` | expected remote AS (checked when FRR reports it) |
| `min_prefixes` | integer ≥ 0 | `bgp-peer` | minimum `PfxRcd` for an established session |
| `prefix` | CIDR | `bgp-originate`, `bgp-rib-failure`, `path-diversity` | canonicalised CIDR to inspect |
| `min_paths` | integer ≥ 2 | `path-diversity` | required path count (default 2) |
| `severity` | `error \| warn` | all | default `error`; `warn` reports without failing the command |
| `timeout` | duration string | all | default `10s`; bounds one probe via `context.WithTimeout` |

**Instance shorthand.** For the FRR-check types (`bgp-peer`, `bgp-originate`, `bgp-rib-failure`,
`path-diversity`) the instance may be given in `to:` instead of `from:`; validation materialises
`from` accordingly. `reachability`/`path-mtu` always need both.

### 3.3 Type inference rules

When `type:` is omitted, the loader derives it from the fields present, mirroring issue #32's
shapes. Ambiguous shapes are rejected with a message asking for an explicit `type:`.

| Fields present (in precedence order) | Inferred type |
| :-- | :-- |
| `peer` | `bgp-peer` |
| `prefix` and `min_paths > 0` | `path-diversity` |
| `prefix` | `bgp-originate` |
| `from`, `to`, and (`mtu > 0` or `size > 0`) | `path-mtu` |
| `from`, `to` | `reachability` |

`bgp-rib-failure` has the same field shape as `bgp-originate` (`from` + `prefix`), so it **must** be
declared explicitly. This is deliberate: "the prefix is originated" and "the prefix was learned and
is usable" are different assertions and should not be guessed from one another.

### 3.4 Inheritance and fleet union

- `routing:` is per-instance and **presence-wins** within an include chain: a leaf that declares its
  own `routing:` replaces the base's block; a leaf that omits it inherits the base's.
- `assertions:` is fleet-scoped. Lists are concatenated within an include chain and unioned across
  the loaded manifests; entries with the same `name` deduplicate when their resolved specs are
  identical, and fail with exit 3 (naming both files) when they conflict.
- `lxm verify <dir>` loads the manifests exactly as `plan` does: `_`-prefixed base files are
  skipped by discovery and enter through `include:`; the instance index is built from the loaded
  leaf manifests (`Config.Name`).

## 4. Static Checks

`assert.StaticChecks(configs []*config.Config) []plan.CheckResult` is a pure function: no provider,
no exec, no I/O. It is total — a malformed declaration produces no result rather than an error —
and returns **`warn`-status, `static: true`** findings sorted by name and deduplicated. An empty
fleet, a fleet with no routing intent, or a fully healthy fabric return an empty slice.

| ID | Check name | Kind | Issue | What it catches |
| :-- | :-- | :-- | :-- | :-- |
| R1 | `routing/single-reflector` | routing | #30 | the fabric's reflected routes depend on one reflector |
| R2 | `routing/reflector-redundancy` | routing | #30 | a client peers with only some declared reflectors |
| R3 | `routing/prefix-overlap` | routing | #29 | two instances originate equal/nested prefixes |
| R4 | `routing/degenerate-topology` | routing | #29 | a vantage both originates and peers with an overlapping origin |
| R5 | `topology/next-hop` | topology | #28 | RR and client on different segments without `next_hop_self` |
| R6 | `mtu/mixed-path` | mtu | #31 | the path spans vswitches declared with different MTUs |
| R7 | `assertion/<name>`, `assertion/invalid` | rt-assertion | #32 | an assertion that cannot be evaluated as declared |

### R1 — single route reflector SPOF (#30)

**Detects.** Build the fleet's IP→instance map from `routing.address`, `networks[].ipv4` and each
`routing.router_id` (§3.1.1), resolve every declared peer address to a known instance (or to an
opaque annotated-reflector address), and classify reflectors: an instance whose
own `routing.role` is `reflector`, or any instance targeted by a peer entry annotated
`role: reflector`. A client that peers with **exactly one** distinct reflector, in a fabric with
**≥ 3** routing-participating instances, is dependent on that reflector. The check aggregates clients
per reflector and emits one warning per such reflector.

**Measured failure.** Losing the reflector withdraws every reflected route from every client: the
control plane fails even though the data plane is intact. Two speakers plus a reflector is enough to
reproduce it.

**Warning.**

```text
single route reflector <name> is a control-plane SPOF for <n> client(s); at 3–4 nodes prefer
full-mesh iBGP or eBGP to every border, at larger sizes run at least two reflectors with the same
cluster-id
```

**Remediation.** At 3–4 nodes, prefer a full mesh or eBGP to every border; above that, run at least
two reflectors and peer every client with every reflector (R2).

### R2 — partial reflector redundancy (fabric finding B2)

**Detects.** With **≥ 2** distinct reflectors declared, a non-reflector instance that peers with
some but not all of them.

**Measured failure.** Full redundancy requires dual-peering every client to every reflector. A
client missing one reflector still loses that reflector's reflected routes when it fails, so the
redundancy the topology appears to have does not exist.

**Warning.**

```text
client <c> peers with <k> of <m> reflectors (<missing list> missing); every client must peer with
EVERY reflector or a reflector failure still withdraws its routes
```

A client that peers with no reflector at all is an eBGP/full-mesh topology, not partial redundancy,
and is not reported here.

### R2b — unresolved iBGP peers (false-negative guard)

**Detects.** An iBGP peer (`remote_as == local_as`) whose address does not resolve to any fleet
instance using the §3.1.1 address sources.

**Why.** A topology rule that cannot resolve a peer silently produces no finding. On a fabric whose
containers were addressed outside the manifest, the single-reflector check can therefore pass while
describing a real SPOF — exactly the false confidence review finding F3 reproduced. Reporting the
declaration gap makes the limitation visible instead of assuming health.

**Message.** `iBGP peer <addr> (declared by <instances>) cannot be resolved to a declared instance;
declare that address on the owning instance via routing.address (or networks[].ipv4 /
routing.router_id), otherwise the topology checks cannot analyse this fabric`.

**Not a warning for eBGP.** Off-fleet eBGP neighbours are expected; unresolved eBGP addresses are not
reported.

### R3 — originated-prefix overlap (#29, prefix-hijack finding G3)

**Detects.** Two different instances whose `originate` prefixes overlap: equal, or one nested inside
the other, IPv4 or IPv6. One warning per unordered instance pair, naming the first overlapping
prefix pair in sorted order.

**Measured failure.** Overlapping origination silently hijacks or blackholes address space; best-path
selection then depends on BGP tie-breaking (router-id, peer address) instead of declared intent.
The classic lab accident is re-advertising a supernet that also contains another speaker's loopback.

**Warning.**

```text
instances <a> and <b> originate overlapping prefixes (<pa> ⊂ <pb>); overlapping origination can
silently hijack or blackhole address space and creates ambiguous best-path selection
```

`⊂` marks containment (`10.0.0.0/24 ⊂ 10.0.0.0/16`); `≈` marks equality.

### R4 — degenerate policy-test topology (#29)

**Detects.** A vantage instance `V` that both originates a prefix and peers with an instance `X`
whose own `originate` list overlaps `V`'s.

**Measured failure.** BGP advertises only the best path. If `V` learns `X`'s path before its own
origination wins, `V` never advertises its local path, so a linear/chain topology cannot exercise the
path-selection behaviour the policy test was meant to verify — the test passes or fails for the wrong
reason.

**Warning.**

```text
instance <V> both originates <P> and peers with <X> which originates overlapping <P>; if <V>
learns a path before its own origination it never advertises its local path (BGP advertises only
the best path), so a linear/chain topology cannot exercise path selection — add an independent
origin or use a path-diversity assertion
```

**Remediation.** Add an independent origin, or assert the behaviour with `path-diversity` instead of
expecting local-vs-learned best-path selection from a chain.

### R5 — next-hop topology (#28)

**Detects.** For every reflector `R`, every peer entry on `R` that denotes a reflector→client
session (entry `role: client`, or the far side is a speaker whose own peer entry is
`role: reflector` and points back at `R`). Determine each side's L2 segment from the parent of its
first declared NIC (an omitted parent means `lxdbr0`). If both segments are known, differ, and the
peer entry does **not** set `next_hop_self: true`, warn.

**Measured failure.** Reflected iBGP routes keep the origin next-hop. If `R` and the client are on
different segments, that next-hop may be unreachable from the client: the route is accepted into the
BGP table but flagged unusable (RIB failure, §5.6), and traffic blackholes.

**Warning.**

```text
reflector <R> and client <C> are on different segments (<parentR> vs <parentC>): reflected routes
keep the origin next-hop, which may be unreachable from <C>; set next_hop_self: true on the RR
client sessions or attach both to a shared segment
```

### R6 — mixed-MTU paths (#31)

**Detects.** A fleet vswitch name→MTU map is built from every loaded manifest's `vswitches:` (MTU 0
or absent = 1500; `status: absent` ignored; conflicting redeclarations keep the first, matching
fleet-union order). Two findings share the `mtu/mixed-path` name:

- an instance with **≥ 2** NICs whose parents map to declared vswitches with different MTUs;
- two **routing peers** (declared session endpoints) attached to declared vswitches with different
  MTUs, named in sorted instance order.

**Measured failure.** LXD/Incus does not repair path MTU for forwarded traffic; a full-size packet
crossing into the smaller segment is silently dropped. This is the signature failure behind
"BGP is up but large requests hang" reports.

**Warning (instance span).**

```text
instance <i> spans vswitches <a> (mtu <x>) and <b> (mtu <y>); cross-segment traffic caps at
<min> and larger packets are silently dropped
```

**Warning (peer pair).**

```text
routing peers <a> (vswitch <pa>, mtu <x>) and <b> (vswitch <pb>, mtu <y>) sit on segments with
different MTUs; cross-segment BGP traffic caps at <min> and larger packets are silently dropped
```

**Remediation.** Align the MTUs, or declare the smaller MTU in the manifests and use a `path-mtu`
assertion to prove the usable payload size.

### R7 — assertion sanity statics

**Detects.** Three classes of declaration error that would otherwise turn every `verify` run into a
skip or a false result:

1. a `from`/`to` that names an undeclared instance (literal IPs and CIDRs are valid targets and are
   not reported);
2. a `path-mtu` assertion whose declared `mtu` exceeds the smallest declared segment MTU among the
   endpoint instances (both endpoint parents must be declared vswitches);
3. a `bgp-peer`, `bgp-originate`, `bgp-rib-failure` or `path-diversity` assertion whose referenced
   instance has no `routing:` declaration.

**Warnings.**

```text
assertion <name>: from/to <inst> is not a declared instance
assertion <name>: declared path MTU <n> exceeds the minimum declared segment MTU <m> on the
<from>–<to> path; the payload probe cannot pass
assertion <name>: instance <i> has no routing: declaration (daemon state is unknown)
```

If the assertions block itself cannot be collected (a conflicting duplicate name, an invalid spec
that bypassed validation), static checks stay total and emit a single
`assertion/invalid` warning carrying the loader's message.

## 5. Live Probes

### 5.1 Execution model

`assert.Run(ctx, driver, assertions, instances) []plan.CheckResult` executes each assertion inside
its target instance through the provider exec API:

```go
driver.ExecInstance(ctx, instance, []string{...}, 0 /* root */, nil)
```

- Probes run as **root** (`uid 0`) because `vtysh` and raw-ICMP `ping` may require it.
- Every probe is wrapped in `context.WithTimeout(ctx, assertion.EffectiveTimeout())`
  (default 10 s).
- `from` must resolve to a declared instance; `to` is resolved with
  `config.ResolveAssertionTarget` (instance name → its first declared IPv4, literal IP passes
  through).
- A failed probe is `drift`; its `Severity` is the declared severity (`error` default, `warn`
  advisory). `plan.CheckResult.Failed()` is true only for `drift` with `severity != warn`.
- Every "cannot run" outcome is `skip` **with a reason**. The engine never errors.
- `assert.DaemonReachable(ctx, driver, instance)` is the optional preflight
  (`vtysh -c "show version"`); it is exposed for callers that want to short-circuit a whole run when
  FRR is absent.

Results preserve the declaration order of `assertions:`.

### 5.2 `reachability` (#28)

| Protocol | Command (inside `from`) | OK | Drift | Skip |
| :-- | :-- | :-- | :-- | :-- |
| `icmp` (default) | `ping -c 2 -W <ceil(timeout-1)s> <to>` | exit 0 | last diagnostic line | `ping` missing, exec failure |
| `tcp` | `timeout <t> bash -c '</dev/tcp/<to>/<port>'`; fallback `bash -c …` (context timeout bounds it); fallback `nc -z -w <t> <to> <port>` | exit 0 | last diagnostic line | neither `bash` nor `nc` available |

A missing command is detected from exit code 127 or a `not found`-class message; the tool-fallback
chain makes the probe work on minimal images. Tool absence is a skip, not a drift: the image does not
provide a way to probe.

### 5.3 `path-mtu` (#31)

Command: `ping -c 2 -W <ceil(timeout-1)s> -M do -s <payload> <to>`.

`payload = size` when declared, else `mtu - 28` (IPv4 + ICMP headers). Exit 0 means a packet of
exactly the declared size traversed the path — the assertion behind "MTU 1500 works end to end".

- OK: `MTU/payload end-to-end usable`
- Drift: `payload probe failed: path MTU is below the declared value (payload <N> bytes)`
- Skip: `ping` missing, exec failure.

### 5.4 `bgp-peer` (#27)

Commands, in order (the second is the documented fallback):

1. `vtysh -c "show bgp summary json"`
2. `vtysh -c "show bgp ipv4 unicast summary json"`

The JSON parser tolerates both FRR shapes — the FRR 8.x address-family envelope
(`{"ipv4Unicast": {"peers": {…}}}`) and the flat form (`{"peers": {…}}`). Peer addresses are
matched after IP normalisation; `pfxRcd` and `remoteAs` may be JSON numbers or numeric strings
(FRR mixes both across releases). State comparison is case-insensitive against `Established`.

| Outcome | Result |
| :-- | :-- |
| `vtysh` missing | skip — `vtysh is not available inside <inst> (install FRR in the image)` |
| either command exits non-zero | drift — `routing daemon not reachable inside <inst> (is FRR running?): <output>` |
| both commands exit zero but emit unparsable JSON | skip — `cannot interpret the BGP summary JSON inside <inst>` |
| peer absent from `peers` | drift — `peer <addr> not found in the BGP summary at <inst> (session not configured?)` |
| state ≠ Established | drift — `peer <addr> is <state> (expected Established)` |
| `remote_as` declared and mismatched | drift — `peer <addr> is Established but the remote AS is <x> (expected <y>)` |
| `min_prefixes > 0` and `pfxRcd < min_prefixes` | drift — `session Established but PfxRcd=<n> (expected >= <m>) — policy may be rejecting routes` |
| otherwise | ok — `peer <addr> Established (PfxRcd=<n>)` |

### 5.5 `bgp-originate` (#27)

An FRR `network` statement only originates a prefix that is present in the local RIB. The probe is a
two-stage preflight so the two failure modes are distinguishable:

1. `vtysh -c "show ip route <prefix> json"` — local RIB.
2. `vtysh -c "show bgp ipv4 unicast <prefix> json"` — BGP table.

| Outcome | Result |
| :-- | :-- |
| missing from RIB | drift — `declared for origination but absent from the local RIB — FRR only originates prefixes present in the RIB, so it will not be advertised` |
| in RIB, missing from BGP table | drift — `present in RIB but not in the BGP table (network statement missing or not effective?)` |
| both present | ok |

`vtysh` missing / exec failure / daemon unreachable / unparsable JSON are skips or the daemon drift
as in §5.4; a valid `{}` document means "route absent".

### 5.6 `bgp-rib-failure` (#28)

Command: `vtysh -c "show bgp ipv4 unicast <prefix> json"`.

The JSON walker locates path objects tolerantly (the route may be keyed by prefix, wrapped in
`paths:`, or returned under `routes:`) and prefers the best path(s) when FRR marks one
(`bestpath: true`, or the older `{"overall": true}` object shape). Non-best invalid paths are normal
(policy rejects, loop prevention) and are not reported while a best path exists.

| Outcome | Result |
| :-- | :-- |
| route absent | drift — `no BGP route for <prefix> learned at <inst>` |
| best path `valid: false`, or `inaccessible: true` | drift — `route accepted into the BGP table but not usable: next-hop unreachable or RIB failure (consider next-hop-self on the reflector or a shared segment)` |
| best path `installed: false` | same drift |
| usable path | ok |
| unparsable output | skip with reason |

This is the live complement of R5: a reflected route whose next-hop is unreachable is accepted into
the BGP table but never usable.

### 5.7 `path-diversity` (#29)

Command: `vtysh -c "show bgp ipv4 unicast <prefix> json"` at the vantage instance; count the path
objects. `min_paths` defaults to 2 (a diversity check with a threshold of 1 is meaningless and is
rejected at validation).

- ok: `<n> path(s) available for <prefix> (expected >= <m>)`
- drift: `only <n> path(s) available (expected >= <m>); the topology cannot exercise path selection
  or a path was withdrawn`

A route absent from the table counts as zero paths and therefore drifts (the topology cannot exercise
path selection).

### 5.8 FRR JSON shapes handled

Summary (FRR 8.x envelope shown; the flat form omits the `ipv4Unicast` wrapper):

```json
{
  "ipv4Unicast": {
    "peers": {
      "10.0.0.3": {"remoteAs": 65000, "localAs": 65000, "state": "Established", "pfxRcd": 3}
    }
  }
}
```

BGP table for one prefix:

```json
{
  "prefix": "10.255.0.3/32",
  "paths": [
    {"valid": true, "bestpath": true, "installed": true,
     "nexthops": [{"ip": "10.81.0.4", "reachable": true}]}
  ]
}
```

Local RIB for one prefix:

```json
{"10.255.0.1/32": [{"prefix": "10.255.0.1/32", "prefixLen": 32, "installed": true}]}
```

An empty route is `{}`. JSON is parsed with `encoding/json` into `any` and walked with tolerant type
assertions; output that does not parse is a skip (the probe cannot interpret it), never a drift.

## 6. Severity, Exit Codes and Determinism

| Result | `status` | `severity` | Fails `lxm verify`? |
| :-- | :-- | :-- | :-- |
| static finding | `warn` | — (advisory) | no |
| live probe passed | `ok` | declared (`error`/`warn`) | no |
| live probe failed, severity `error` (default) | `drift` | `error` | **yes — exit 8 (`ASSERTION_FAILED`)** |
| live probe failed, `severity: warn` | `drift` | `warn` | no |
| cannot run | `skip` | declared | no |

- `plan.CheckResult.Failed()` is exactly `status == "drift" && severity != "warn"`; `lxm verify`
  exits **8** (`ASSERTION_FAILED`) iff at least one result reports `Failed()`. The failure is a
  distinct automation signal from exit 1 (internal error) and exit 4 (provider error): the
  observation completed, the declared invariant does not hold.
- `lxm verify` also uses the command-wide exit codes: `2` usage error (conflicting flags, bad
  `--format`), `3` config/validation error, `4` provider error when explicit targeting cannot be
  resolved, `5` target not found, `8` assertion drift.
- **Determinism.** Static results are sorted by `(name, kind, message)` and deduplicated. Live
  results follow declaration order. Check names are stable: `routing/single-reflector`,
  `routing/reflector-redundancy`, `routing/prefix-overlap`, `routing/degenerate-topology`,
  `topology/next-hop`, `mtu/mixed-path`, `assertion/<assertion name>`, `assertion/invalid`.
- **JSON.** With `--format json`, verify sets the same `lastComputedPlan` surface as other commands,
  so results appear as `plan.checks[]` in the `lxm/result/v1` envelope; each item carries `name`,
  `kind`, `status`, `message`, `static` and `severity`.

## 7. `lxm verify` Command

```text
lxm verify <file|dir> [--static-only] [--skip-static] [--dry-run] [--format text|json]
```

| Flag | Effect |
| :-- | :-- |
| `--static-only` | Evaluate §4 checks only; skip all live probes |
| `--skip-static` | Skip §4 checks; run only the declared live assertions |
| `--dry-run` | Run static checks only and say so (persistent flag; no probes) |
| `--format json` | Emit results in the `lxm/result/v1` envelope under `plan.checks` |
| `--group`, `--exclude-group`, `--name` | Not applied by verify; it evaluates the whole loaded fleet |

Human output: one summary line, then one `plan.FormatCheck` line per result.

```text
Running 6 data-plane check(s) against live fleet...
WARN [routing] routing/single-reflector: single route reflector rr-01 is a control-plane SPOF …
OK   [rt-assertion] assertion/fabric-icmp: ICMP reachable from speaker-01 to 10.81.0.4
SKIP [rt-assertion] assertion/bgp-session-rr: vtysh is not available inside speaker-01 (install FRR in the image)
```

With no declared assertions the command prints
`No assertions declared (add an assertions: block to a base manifest) — running static topology
checks only` and still runs the static checks.

### 7.1 `lxm plan` (static layer)

`plan` runs `StaticChecks(loaded)` over the whole loaded fleet and attaches the findings to the
plan (`plan.checks` in JSON). Text mode prints a `Checks: <n> static` header followed by one
`plan.FormatCheck` line per finding. Static checks are advisory: they never change the plan's step
count and never change the exit code.

### 7.2 `lxm apply` (static + live layer)

`apply` attaches the same static findings to its plan, prints them after the apply summary
(`Checks:`), and then — after a successful, non-dry-run apply — executes the declared live
assertions once for the converged fleet (`Data-plane checks:`). An error-severity drift fails the
command with exit 8 (`ASSERTION_FAILED`) and the summary
`<n> data-plane assertion(s) failed (run lxm verify for the full report)` while leaving the applied
state in place and never rolling the mutation back; a `warn`-severity drift or a skip does not
fail, and `--dry-run` makes no probes. The probes are the same ones `lxm verify` runs; verify
re-executes them read-only at any time.

## 8. Package API

```go
package assert

// StaticChecks evaluates §4 and returns advisory warnings, sorted and deduplicated.
func StaticChecks(configs []*config.Config) []plan.CheckResult

// Run executes the declared live assertions; a check that cannot run is a skip.
func Run(ctx context.Context, driver provider.Driver, assertions []config.AssertionConfig,
    instances map[string]*config.Config) []plan.CheckResult

// DaemonReachable is the optional per-instance FRR preflight.
func DaemonReachable(ctx context.Context, driver provider.Driver, instance string) plan.CheckResult
```

The package depends only on `internal/config`, `internal/plan` and `internal/provider`; it has no
external dependencies and no global state.

## 9. Worked Example

The complete, compile-gated example lives in [`docs/examples/routing/`](docs/examples/routing/):
`_base.yaml` declares the vswitches and the fleet assertions; `rr-01.yaml`, `speaker-01.yaml` and
`speaker-02.yaml` declare the three routing participants.

`_base.yaml` (abridged):

```yaml
schema: lxm/config/v2
base: true
vswitches:
  - name: transit
    ipv4: 10.80.0.1/24
  - name: compute
    ipv4: 10.81.0.1/24
assertions:
  - name: bgp-session-rr
    type: bgp-peer
    from: speaker-01
    peer: 10.80.0.2
    remote_as: 65000
    min_prefixes: 2
  - name: speaker-learns-peer-loopback
    type: bgp-rib-failure
    from: speaker-01
    prefix: 10.255.0.3/32
  - name: rr-to-speaker-mtu
    type: path-mtu
    from: rr-01
    to: speaker-01
    mtu: 1500
```

`rr-01.yaml` (abridged):

```yaml
schema: lxm/config/v2
include:
  - _base.yaml
name: rr-01
image: ubuntu:22.04
routing:
  daemon: frr
  role: reflector
  local_as: 65000
  router_id: 10.80.0.2
  peers:
    - address: 10.81.0.3
      remote_as: 65000
      role: client
      next_hop_self: true
  originate:
    - 10.255.0.1/32
networks:
  - name: eth0
    ipv4: 10.80.0.2
    parent: transit
```

Against this example the static layer reports exactly one finding — the single-reflector SPOF the
fabric really has:

```text
WARN [routing] routing/single-reflector: single route reflector rr-01 is a control-plane SPOF for
2 client(s); at 3–4 nodes prefer full-mesh iBGP or eBGP to every border, at larger sizes run at
least two reflectors with the same cluster-id
```

The `path-diversity` assertion in the example is deliberately `severity: warn`: a single-reflector
fabric reflects exactly one path, so the topology cannot meet the diversity bar, and the warning
records that without failing verification.

## 10. Verification & Test Plan

`internal/assert` is covered by table-driven unit tests that construct `*config.Config` values
directly (no YAML dependency):

- **Static rules** — one test per rule with a positive fixture and the negative variants:
  single-reflector threshold and aggregation, role-annotation classification, partial/complete
  reflector peering, nested/equal/IPv6/disjoint prefix overlap, degenerate vs disjoint origin
  topology, cross-segment/same-segment/`next_hop_self` next-hop, mixed/same-MTU instance spans and
  peer pairs, assertion reference/MTU/routing-declaration sanity, invalid-assertion totality,
  determinism + sorting + deduplication, empty fleet.
- **Live probes** — a scripted `provider.Driver` (the repository fake) with FRR JSON fixtures for
  both summary shapes, both BGP table shapes and the RIB shape; each probe's ok/drift/skip branch,
  severity mapping, `Failed()` semantics, instance-address resolution (`routing.address` /
  `networks[].ipv4` / `router_id`), unresolved-iBGP reporting and opaque annotated-reflector
  identities, unresolved-assertion skips,
  and `DaemonReachable`.

Commands used in CI/review:

```sh
gofmt -s -l internal/assert cmd/lxm/verify.go
go vet ./internal/assert ./cmd/lxm
go test ./internal/assert ./cmd/lxm
go build ./...
go run ./cmd/lxm compile docs/examples/routing/   # zero CONFIG_WARN
go run ./cmd/lxm verify --static-only docs/examples/routing/
```

## 11. Limitations & Open Questions

- **FRR only.** Other daemons (BIRD, GoBGP) are out of scope; `daemon:` rejects them explicitly.
- **FRR JSON is not a stable API.** The parsers are tolerant by design (shallowest `peers` object,
  numeric-or-string values, bestpath scalar-or-object), but a future FRR rewrite of these commands
  may require fixture updates. Unparsable output degrades to `skip`, which keeps verify honest.
- **Probes run as root.** `vtysh` and raw ICMP may need `CAP_NET_RAW`; on images without the
  capability or with `ping` restricted (`net.ipv4.ping_group_range`), the path-MTU probe skips.
- **Static topology is the declared topology.** Addresses resolve from `routing.address`,
  `networks[].ipv4` and `routing.router_id` (§3.1.1); an instance whose address is only known live
  cannot be classified, so declare the peer-visible address. Unresolved **iBGP** peers are reported
  (`R2b`) rather than silently ignored; off-fleet eBGP peers are ignored by design.
- **Path-MTU statics are an endpoint bound.** Only the endpoint segments' declared MTUs are known;
  an intermediate routing hop with a smaller MTU is detected only by the live payload probe.
- **No AS-path/community policy modelling.** `min_prefixes` and `path-diversity` infer policy
  effects from BGP state; they do not read route-maps or prefix-lists.
- **Live probes are not a readiness gate.** `apply` runs them once after convergence, but they are
  observations: a failing assertion leaves the fleet as applied and never triggers a rollback or a
  retry. `lxm verify` re-runs them on demand without touching anything.
- **This feature does not reconcile the fabric.** Routes that lxm *does* own are the explicitly
  declared static entries of `host_routes:` (ROUTES-SPEC); the routing daemon's RIB/FIB, BGP
  policy, `routing:` intent and `assertions:` remain observation-only and are never repaired.
