# ROUTES-SPEC — Fleet Host Routes & Member-Homed L3 Segments

**Feature**: the fleet-scoped `hosts:` transport registry and the `host_routes:` static kernel-route
plane (issue #46), plus the **routing half** of member-homed virtual-switch segments —
`vswitches[].member` and `vswitches[].via` (issue #45).

**Status**: IMPLEMENTED. The reconciler, executor and CLI surface are covered by unit and
command-level integration tests; the local-transport path is exercised against a **real kernel FIB**
in a network namespace by the manual pre-release gate
(`simulation/scripts/test-host-routes-e2e.sh`, `make -C simulation test-host-routes`). The derived
`member:` routes have no live multi-host cluster gate yet (see §13).

**Schema**: `lxm/config/v2` (`hosts:` and `host_routes:` are fleet-scoped; `vswitches[].member` /
`vswitches[].via` are fleet-scoped fields of a vswitch).

**Companion user documentation**: [`docs/howto/manage-host-routes.md`](docs/howto/manage-host-routes.md)
(task guide), [`docs/reference/manifest.md`](docs/reference/manifest.md) (field reference) and
[`docs/reference/cli.md`](docs/reference/cli.md) (plan/apply surface).

**Companions**: the manifest-schema tables are mirrored in
[`SPEC_MANIFEST.md`](SPEC_MANIFEST.md) §3.17 (`hosts:`/`host_routes:`) and §3.6
(`vswitches[].member`/`via`). The Incus network-object half of issue #45 is specified in
[`NETWORK-SPEC.md`](NETWORK-SPEC.md) §8.7; the host transport contract is specified once in
[`OVS-SPEC.md`](OVS-SPEC.md) §8; the routing-intent observation model and its carve-out are in
[`ROUTING-SPEC.md`](ROUTING-SPEC.md) §2. Additive plan/apply envelope fields are documented in
[`SPEC_RESULT.md`](SPEC_RESULT.md), the command surface in [`SPEC_CLI.md`](SPEC_CLI.md).

---

## 1. Overview & status

`lxm` can create a topology it cannot route. Two issue reports describe the same failure class:

* **#46** — there was no way to declare static routes on fleet hosts, so a rebuilt topology
  reproduces the reporter's manual `ip route add/replace` by hand or not at all;
* **#45** — every `vswitches[]` entry is a **cluster-wide** Incus network, so every cluster member
  configures every subnet and installs a connected route, even on members that should send that
  subnet's traffic to another member. The result is a silent black hole while `lxm apply` exits 0.

This spec owns the two mechanisms that close the gap:

| Plane | Manifest surface | What lxm owns | Where specified |
| :-- | :-- | :-- | :-- |
| **Host transport** | `hosts:` (fleet-scoped map) | which execution target a logical member name means | §3 (contract: OVS-SPEC §8) |
| **Host routes** | `host_routes:` (fleet-scoped block) | kernel FIB entries tagged with a reserved RTPROT protocol (`proto`, default `88`) in the **main** table | §4–§8 |
| **Member-homed segment routing** | `vswitches[].member` / `.via` (derived) | the override routes that point a segment's subnet at its home member on every other member | §8 (network object: NETWORK-SPEC §8.7) |

**Status of the #45 mechanism.** Incus/LXD cannot create a member-local managed network (verified
constraint C6, §2). `member:` therefore does **not** change what the provider creates: the Incus
network object stays cluster-wide. It declares the segment's **routing home**, and lxm derives
managed override routes on every other cluster member so they forward to the home member instead of
claiming the subnet locally. That is exactly the reporter's manual fix, expressed declaratively.

**Design rules (locked).**

1. **No silent skip.** Every member in the declared route-plane scope resolves to a transport and is
   observed; a member that cannot be reached, or a declaration that cannot be realised, is an
   exit-3/exit-4 error. The route phase may never be skipped because a provider probe failed.
2. **Ownership is a kernel-native tag, not a name.** lxm mutates only routes returned by
   `ip route show proto <p>` (plus, with `override: true`, the exact foreign route on a declared
   destination). Everything else — including multipath and gateway-less managed shapes — is
   observed and never deleted.
3. **Add before delete whenever the FIB key allows it.** Override/update actions install the new
   route first and remove the old form afterwards, so a failed add cannot first destroy a working
   connected route; when the declared metric collides with an existing FIB key the action is an
   exact delete-then-add with recorded rollback commands.
4. **The block's presence is the ownership declaration.** Deleting the whole `host_routes:` block
   (or the last member-homed vswitch) *unmanages* the plane; it does not delete routes. Retiring
   routes requires a plane-enabled declaration (§4.5).
5. **Routes are runtime FIB state.** They are not written to netplan/systemd/networkd; they are
   restored by the next `apply` after a reboot (§11).

---

## 2. Verified constraints

These drive the design. They were verified on iproute2 6.19.0 in an isolated network namespace
during development, against the Incus v7.3.0 daemon source/docs, and against lxm's own mock daemon
tests. The repeated-leftover review rounds (ISSUES-ASSESSMENT §N.1) turned several of them into
regression tests.

| # | Constraint | Consequence / where it shows |
| :- | :-- | :-- |
| C1 | Kernel routes carry no `user.*` metadata. The only FIB-native ownership signal is the 8-bit RTPROT tag (`rtm_protocol`). | Ownership is `proto <p>` (§4.4). There is no per-route marker that survives a `user.*`-style round-trip. |
| C2 | `ip route show proto <n>` filters server-side, prints only the **main** table by default, and suppresses the `protocol` field in the filtered output (ownership is implied by the query). | Enumeration command `ip [-6] -j route show proto <p>`; the parser treats selector results as lxm-owned (§4.4). |
| C3 | The kernel's FIB key in the main table is **(destination, metric)**. `ip route replace` replaces a route only when the key matches; otherwise it **adds** a parallel route and leaves the original in place. | An override with a different metric must delete the exact old route; `replace` alone is not sufficient (§6.3). |
| C4 | Metric defaults are family-specific: IPv4 static/connected `0`; IPv6 static `1024`; IPv6 connected `256`. An explicit IPv6 `metric 0` is coerced to `1024` by the kernel. | `metric` is an optional **pin**; an unpinned declaration is compared without the metric, and `metric: 0` on an IPv6 destination is rejected at config validation (§4.2). |
| C5 | `ip route replace` of a connected `proto kernel` route with the same key destroys the connected route (the kernel does not recreate it when the replacement is later deleted). | `override: true` is the declarative form of the reporter's fix; deleting the override does **not** restore the connected route (§6.4, §8.3). |
| C6 | A member-local Incus/LXD managed network is impossible. `incus network create <name> --target <member>` only stages a **pending definition** accepting member-specific keys only; the network becomes usable only after a **targetless** create that instantiates it on **every** member. A pending network has no usable bridge and cannot carry instance NICs. Incus documents that all cluster members must define identical networks and that a missed member makes the commit fail; the daemon source (`cmd/incusd/networks.go`, v7.3.0) implements exactly this (`CreatePendingNetwork` for member-targeted POST, per-node notification for the targetless path). | Issue #45's literal mechanism is not implementable; lxm declares a routing home instead (§8). NETWORK-SPEC constraint C10 and §8.6/§8.7 carry the network-object side. |
| C7 | `ip -j` (JSON output), `ip route show exact <prefix>` and the `proto` filter are modern-iproute2 features. An older remote fails with `Option "-j" is unknown`. | Host prerequisite (§3.5); the error is classified with an install-a-modern-iproute2 hint (§7.8). |
| C8 | Kernel routes are runtime state: a reboot clears them; the provider daemon's network configuration re-creates only *connected* routes, not lxm-managed ones. | Persistence is "next apply restores" (§11). |
| C9 | A route delete is exact-match: if the route changed between observation and execution the kernel rejects the delete instead of removing a different route. | Deletions always carry the observed attributes; a concurrent change aborts with exit 4 (§6.7). |
| C10 | The Incus/LXD API has no host-exec endpoint; `ClusterMember.URL` is the HTTPS API endpoint, not an ssh target. | Host commands use local exec or `ssh://` with `BatchMode=yes`; the transport must be declared (§3). |
| C11 | `88` is unassigned in the iproute2 `rt_protos` database and `linux/rtnetlink.h`; other values have fixed meanings reserved by lxm. | Default `proto: 88`; reserved values are rejected at config validation (§4.2). |
| C12 | `server.Environment.ServerName` names the cluster member of the daemon that answered the API call. | It is *not* always "the machine lxm runs on": only a local Unix-socket, untargeted endpoint makes local execution safe (§3.4). |

---

## 3. Fleet transport registry (`hosts:`)

### 3.1 Schema

`hosts:` maps a **logical fleet member name** to the transport lxm uses to run privileged host
commands on it. It is the general registry shared by every host-executing provider feature; raw OVS
continues to support its own `ovs.hosts` form (§3.3).

```yaml
hosts:
  lab: local                          # lxm itself runs on this cluster member / host
  node2: ssh://root@10.30.1.107       # key-based ssh, no sudo injection
  node3: ssh://ops@10.30.1.108:2222   # optional user and port
```

| Field | Type | Rules |
| :-- | :-- | :-- |
| key | map key (`#HostKey`) | `^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$` — 1–64 characters, may start with a digit, dots/underscores/hyphens allowed. This is the shape of a real Incus/LXD cluster member name (FQDN-style names must be expressible); it is deliberately wider than the legacy `ovs.hosts` key grammar and narrower than Incus's fully generic API-name validator (no spaces, `@`, `$`, `/`, …). |
| value | `#HostTarget` | Exactly `local`, or `ssh://[user@]host[:port]`. Rejected at config load: any other scheme/prefix (`localhost`, `ssh:host`, bare hostnames), a password (`ssh://user:pass@host`), an empty user (`ssh://@host` → use `ssh://host`), a path/query/fragment, and a numeric port outside `1–65535`. |

Notes.

* The key is a **logical fleet name**, not necessarily an Incus member name. When the name matches
  a cluster member it also participates in cluster-member resolution (§3.4); otherwise it is a
  plain transport alias used by `host_routes.entries[].member` / `members:`.
* `local` means "run the command on the machine executing lxm", not "the daemon's local member".
  It never implies privilege: kernel route changes need `CAP_NET_ADMIN` (§3.5).
* Repeating a key with identical targets is harmless; with different targets it is a conflict
  (§3.2).

### 3.2 Merge & inheritance

* **Within an include tree** `hosts:` is a whole-object **presence-wins** field: a leaf that
  declares `hosts:` replaces the base's map wholesale (it does not merge key-by-key). Declare the
  complete registry in the layer that needs it.
* **Across the fleet** (sibling manifests / directory target) the maps are **unioned** by
  `config.CollectHosts`: identical duplicates dedupe; the same key with two different targets is a
  `CONFIG_ERROR` (exit 3) citing both manifest files.
* `hosts:` may also be declared in a `_base.yaml` and inherited; like other fleet-scoped state it
  is only applied when a leaf instance manifest includes that base (SPEC_MANIFEST §3).
* Compile, merge and fleet-union are all validated: `lxm compile` emits the map unchanged after
  grammar validation (`knownTopLevelKeys` includes `hosts`).

### 3.3 Relationship to `ovs.hosts`

`ovs.hosts` remains supported and unchanged (OVS-SPEC §3.1): it is the **OVS-local** form, with its
own narrower key grammar (`^[a-zA-Z][a-zA-Z0-9_-]{0,30}$`) and the same `local`/`ssh://` target
values. The two registries relate as follows.

| Context | Lookup rule |
| :-- | :-- |
| Raw-OVS bridge `member:` resolution (runtime) | The fleet's merged view: top-level `hosts:` keys **and** `ovs.hosts` keys are unioned (`config.EffectiveHostTransports`), so a bridge may be addressed through either; each key must resolve to exactly one target. Declaration-time validation requires `bridges[].member` to be declared in the bridge's own include tree (`ovs.hosts` or `hosts:`), so declare the transport in the layer that declares the bridge. |
| `host_routes` member resolution | `hosts[member]` is the explicit highest-priority transport; `ovs.hosts[member]` is a **fallback** for fleets that already declare OVS transports (§3.4). |
| Same key declared in both maps | Identical target: allowed (dedup). Different target: exit 3 — both within one manifest (`host %q is declared as %q under hosts: but as %q under ovs.hosts:; a transport key must have exactly one target`) and across the fleet union (`host %q is declared with conflicting transports (... under ... vs ... under ovs.hosts in ...)`). |

### 3.4 Member → transport resolution order

Only the **route-plane member scope** is resolved (explicit `host_routes.members:`, else the union
of the members named by explicit and derived entries, in both cases plus every declared
member-homed home member — §4.3). Unrelated `hosts:`/`ovs.hosts:` keys and unrelated cluster
members are never contacted and never become route/orphan scope. There is no silent skip: every
member either resolves or the command fails.

| Step | Rule | Result |
| :--: | :-- | :-- |
| 1 | **Explicit** `hosts[member]` | that transport (highest priority; a `local` target is identity-checked — see below) |
| 2 | Member equals the provider's **local member identity**, when the endpoint is a **local Unix socket** and **no `--target`** is set | `local` |
| 3 | `ovs.hosts[member]` (legacy fallback) | that transport |
| 4 | No provider at all (offline plan), or a standalone local Unix-socket daemon (untargeted, not clustered, empty `ServerName`) and `member == os.Hostname()` | `local` |
| 5 | Provider is clustered and `member` is a known cluster member | implicit `ssh://<member>` — the member name must be a working ssh alias/DNS name with key auth; `BatchMode=yes` fails fast (never prompts) and the failure is exit 4, not a skip |
| 6 | Otherwise | `CONFIG_ERROR` (exit 3) naming the member and the fixes: declare `hosts:`, or run against the right cluster |

Resolution guards and errors (exact shapes):

* **`local` is verified, not assumed (issue #51).** A declared `local` transport means "the machine
  lxm runs on", not "the cluster member with this name". Before using it, the resolver checks the
  provider identity: the endpoint must be a host-local Unix socket, no `--target` may be set, and —
  when the provider is clustered — `LocalMemberName()` must equal the declared member. A mismatch is
  a `CONFIG_ERROR` naming both identities (`hosts: "lab" is declared local, but this machine is
  cluster member "node2"; declare lab: ssh://<address> to run host commands remotely`); a remote
  endpoint reports that the local machine cannot be the member, and a targeted driver reports that
  `--target` hides the local identity. The same validation applies to a `local` target coming from
  `ovs.hosts:`. A provider-less **offline plan** cannot verify identity: it is allowed (it cannot
  mutate anything) and emits a warning that `apply` will verify the declaration. Apply always has a
  provider and therefore always verifies.
* **Local-identity provenance.** Step 2 is refused when it would be ambiguous: a provider reached
  over a remote HTTPS endpoint means the daemon's `ServerName` is a *remote* member, and a
  `--target` driver speaks to a specific member, neither of which is "the machine lxm runs on". The
  error asks for an explicit transport and suggests `member: local` when lxm does run there.
  A declared `ovs.hosts` entry is authoritative in these cases.
* **Standalone hostname fallback.** A standalone local daemon has an empty `ServerName`; when the
  member name equals the local hostname the identity is unambiguous and resolves to `local`.
* **Clustered provider, unknown member:** `member %q is not a member of the cluster (members: %v);
  fix the member name, or declare its transport under hosts:`.
* **Cluster state unavailable:** `cannot resolve host-route member %q: the provider cluster state
  could not be read; declare the transport under hosts: ...`.
* **Two members on one transport:** `members %q and %q both resolve to transport %q; each route
  member must address a distinct host (declare distinct hosts: entries)` — otherwise two members'
  route sets would be installed on one machine under two identities.
* **Unresolved name with no provider:** `cannot decide whether host-route member %q is this host:
  connect to a provider so lxm can read the cluster/local member name, or declare the transport
  under hosts: ...`.
* **Missing target on a declared key** (reachable only if the resolver was bypassed):
  `host %q has no declared transport; declare it under hosts: or ovs.hosts` (exit 4 at execution).

### 3.5 Execution contract, privilege & prerequisites

The transport contract is **owned by `internal/hostexec`** and specified once in OVS-SPEC §8.1;
this plane uses the same `Runner`:

* local: the argv array is executed directly (no shell);
* ssh: `ssh -o BatchMode=yes -o ConnectTimeout=10 [-p PORT] [USER@]HOST -- '<POSIX-quoted command>'`
  — one shell-quoted command string, so declared strings cannot inject shell syntax;
* **no `sudo` injection.** Privilege is the operator's business: run lxm privileged (root or
  `CAP_NET_ADMIN`) or declare an `ssh://` transport whose user may run `ip route`;
* ssh never prompts (no password, no host-key question). Configure key auth and `known_hosts` for
  the member, or the command fails with exit 4 and the corresponding hint (§7.8).

Host prerequisites for every routed member:

* `ip` from **iproute2** on `PATH`, with **JSON output** (`ip -j`), `ip route show exact` and the
  `proto` selector. Old iproute2 fails `Option "-j" is unknown`;
* permission to change kernel routes on the member (`CAP_NET_ADMIN`);
* forwarding enabled if the member routes between its bridges and the underlay (§9 — advisory).

### 3.6 `lxm compile` canonicalisation

`lxm compile` validates `hosts:` with the same grammar as load-time validation and emits the map
unchanged (keys and targets are already canonical: exact `local` or an `ssh://` URL). It never
synthesises a transport for a member and never rewrites `ovs.hosts`.

---

## 4. Host route plane (`host_routes:`)

### 4.1 Schema

```yaml
host_routes:
  proto: 88                     # optional; kernel RTPROT tag reserved for lxm routes (default 88)
  members: [lab, node2]         # optional; explicit ownership/observation scope (§4.3)
  entries:                      # optional; may be empty while the block stays plane-enabled
    - member: lab               # route-plane member (hosts: key or cluster member name)
      destination: 10.99.13.0/24  # canonical masked CIDR, IPv4 or IPv6, never a default route
      via: 10.30.1.107          # gateway, same address family as destination
      metric: 100               # optional pin; omit to accept the kernel's family default
      device: eno1              # optional device pin (1-15 chars)
      override: true            # explicit permission to replace a foreign/connected route
```

| Field | Type | Default | Rules |
| :-- | :-- | :-- | :-- |
| `proto` | int | `88` | Kernel RTPROT tag, `1–255`; reserved values with fixed meanings are rejected (see §4.2). One fleet = one tag (conflicts across manifests exit 3). |
| `members` | []string | — | **Explicit route-plane ownership scope.** When present (including `members: []`) it bounds observation and orphan cleanup to exactly these members, both address families, plus every declared member-homed home member (§4.3). Every entry member (explicit or derived) must be listed (`ValidateHostRoutesMembers`, exit 3) and every member-homed home member must be listed (CLI validation, exit 3). Duplicates dedupe; the resolved form is sorted. |
| `entries[]` | list | — | Declared routes. Empty/omitted is valid: the block's presence enables the plane (§4.5). |
| `entries[].member` | string | — | `#HostKey`. Identity is `(member, destination)`; duplicates within one manifest are exit 3. |
| `entries[].destination` | string | — | IPv4/IPv6 CIDR, canonicalised to the masked prefix. Rejected: default routes (`/0`), multicast, the IPv4 broadcast address, unparsable prefixes. |
| `entries[].via` | string | — | IP literal (no hostnames, no interface names, no IPv6 zone, not unspecified/multicast); must be the same family as the destination. |
| `entries[].metric` | int | — | Optional **metric pin**, `0–4294967295`. Omitted = unpinned: the kernel's family default (IPv4 `0`, IPv6 `1024`; connected `0`/`256`) is accepted and never reported as drift. An explicit `metric: 0` on an **IPv6** destination is rejected: the kernel coerces it to `1024`, so it could never be observed again. |
| `entries[].device` | string | — | Optional device pin (`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,14}$`, 1–15 chars). When declared, the observed route's device must match. |
| `entries[].override` | bool | `false` | Explicit permission to replace a **foreign** (unmanaged or connected) route on the destination (§6.3). Without it a conflicting foreign route is exit 3. |
| `entries[].derived` | — | — | **Not an authoring key.** Internal marker for routes generated from another declaration (issue #45: `vswitch:<name>`). Serialised in plan/apply output only. An explicit entry always wins over a derived route for the same `(member, destination)`. |

`lxm compile` canonicalises and validates the block exactly like load-time validation: masked
destinations, canonical gateways, sorted `members:`, default proto, reserved-proto rejection,
duplicate-identity rejection. It preserves an explicitly empty `entries:` list and an explicit
`members:` list (both carry semantics).

### 4.2 Validation (all exit 3, before any observation)

* **Proto:** `1–255`; reserved values are rejected — `0–4` (`unspec`, `redirect`, `kernel`,
  `boot`, `static`), `8–18` (`gated`, `ra`, `mrt`, `zebra`, `bird`, `dnroute`, `xorp`, `ntk`,
  `dhcp`, `mrouted`, `keepalived`), `42`, `84` (OVN), `99`, `192`, `186–189` (`bgp`, `isis`, `ospf`,
  `rip`). Message: `host_routes.proto: N is reserved for a known routing protocol; choose an
  unassigned value such as 88`. Two manifests declaring different protos in one fleet are exit 3
  (`one fleet must use one lxm route-protocol tag`).
* **Destination:** parseable CIDR; masked; not `/0`, not multicast, not `255.255.255.255`.
* **Via:** IP literal; no IPv6 zone; not unspecified; not multicast; same family as the destination.
* **Metric:** `0–4294967295`; `0` on IPv6 is rejected with the family-default explanation.
* **Device:** 1–15 characters from the device grammar.
* **Identity:** duplicate `(member, destination)` entries within one manifest are exit 3; identical
  declarations across manifests dedupe; conflicting attribute sets for one identity are exit 3
  citing both files.
* **Scope:** an entry (explicit or derived) whose member is outside an explicit `members:` list is
  exit 3 (`every declared route member must be in the explicit ownership scope`; for derived
  routes the message names the deriving vswitch).

### 4.3 Ownership & observation scope

The **scope** is the set of members whose FIB this fleet owns:

| Declaration | Scope |
| :-- | :-- |
| `members:` present (even `[]`) | exactly that list (deduped, sorted) **∪ the home member of every declared member-homed vswitch**. An explicit list that omits a home member is exit 3: lxm must observe the home to detect a stale override left by a previous home (re-home) and to clean up derived routes for a removed vswitch. |
| `members:` omitted, entries present | the union of the entry members (explicit + derived) **∪ every declared member-homed home member**, sorted |
| `members:` omitted, no entries (proto-only block), no member-homed vswitch | empty — the plane is enabled but observes nothing; plan warns that orphaned routes cannot be cleaned up |

Home members are **topology members** of the route plane: they carry no derived override route of
their own, but their FIB must still be observed because (a) a re-home leaves a stale override on the
new home that only observation can reveal, and (b) a removed member-homed vswitch's derived route is
cleaned on any member that remains in scope — which includes every home member of every other
declared member-homed segment, even when no `host_routes:` block is present. A former non-home
member that is not a home of another segment and is not listed under `members:` is no longer
observed after the declaration is removed, so its orphaned route is left in place: cleanup of a
removed **explicit** entry therefore still requires an explicit `members:` scope.

Every member in the scope is observed, **both address families**, regardless of whether it still
declares a route for a given family or destination. Members outside the scope are never contacted
and can never lose routes. This is what makes removal cleanup work for a member that remains in scope:
dropping the last entry for a member listed under `members:` (or a member-homed home), and dropping
the last IPv6 entry on any observed member, still plans the orphaned managed route's deletion
(§4.5).

An explicit `members:` list is the cleanup-only form: `members: [lab, node2]` with no `entries`
declares "lxm owns the route plane on lab and node2 and should delete every managed route there
that is no longer declared". It is also the *required* form when the last route declaration is
being removed, because the block's presence is what enables the plane.

### 4.4 Ownership marker & enumeration

* Ownership is the kernel **RTPROT tag** (`proto`, default `88`), never a name and never `user.*`
  (C1). `lxm` never writes `user.*` into the FIB — kernel routes have no such metadata.
* Enumeration is per member, both families: `ip -j route show proto <p>` and
  `ip -6 -j route show proto <p>`. Only the **main** table is managed; a managed route observed in
  another table (possible only in malformed dumps) is warned about and left alone.
* Foreign-route detection adds one exact probe per declared destination:
  `ip -j route show exact <dst>` (both families as required). The probe runs **even when a managed
  route exists**, so a coexisting foreign route is observable instead of being silently ignored.
* Parsed fields: `dst`, scalar `gateway`, `dev`, `metric`, `protocol` display label, `prefsrc`,
  `scope`, `type`, and `nexthops` (multipath marker). Multipath and gateway-less managed routes are
  **unmodelled**: reported, never deleted, and they block a competing `create_route` for that
  destination (lxm does not add a second route while it cannot reason about the live one).
* A managed route whose destination is no longer declared for that member is an **orphan** and is
  planned for deletion with the exact observed attributes (§4.5).

**Single-fleet-per-proto-per-host invariant.** The tag carries no per-fleet identity. On a given
member, exactly **one** lxm fleet may use a given `proto` value: every apply of a fleet treats every
route with its configured tag as lxm-owned and deletes the ones it does not declare. Two manifests
(staging vs. production checkout, another admin, a second cluster) sharing a default-`88` member
will delete each other's routes. Use a distinct `proto:` per fleet or per host group. Deletion of an
orphan is counted by the interactive destructive gate and carries a warning that another lxm fleet
using the same proto/host would be affected.

**Proto-change migration.** Changing `proto:` does not migrate existing routes: the old-tag routes
are no longer enumerated, so they surface later either as "already satisfied by an unmanaged route"
(same intent) or as an exit-3 foreign conflict (different intent). To retire the old tag safely:

1. keep the **old** proto with a cleanup-only plane (`entries: []` plus an explicit `members:`
   scope) and apply once, which deletes every old-tag route in that scope;
2. then change `proto:` and apply normally.

Never run two fleets with the same tag on the same member; never lower `proto` to a reserved value.

### 4.5 Unmanage by omission & retiring a plane

The presence of `host_routes:` (or of a member-homed vswitch that derives routes) enables the
plane. Deleting the block — or removing the last member-homed vswitch and having no block — makes
`Config.HostRoutes == nil`, the manager is not constructed, and **no route is observed or deleted**.

| Transition | What happens | How to retire routes |
| :-- | :-- | :-- |
| Remove the last entry of a member, keep a block **with an explicit `members:` scope** | `entries` becomes empty (or loses that member); the block still enables the plane over its scope → orphan `delete_route` steps (§4.3). A block without `members:` whose last entry was removed auto-derives an empty scope and cleans nothing. | Normal apply. |
| Remove the whole `host_routes:` block | Plane disabled; managed routes stay in the FIB. This is **unmanage-by-omission**, the same rule as networks/OVS bridges. | Keep a cleanup-only block for one apply: `host_routes: {members: [<member>, …]}` (entries empty, and every declared member-homed home member listed), then remove it. |
| Remove a member-homed vswitch | Its derived routes are cleaned on every member that remains in the route-plane scope (the vswitch's own home and every other declared member-homed home, plus explicit `members:`); a former non-home member with no other route-plane role is no longer observed, so its override is left in place. If it was the **last** route source, the plane is disabled and every derived route stays in the FIB. | Keep an explicit cleanup-only `host_routes:` block covering the former derived-route members for one apply (and keep it while the segment's connected routes need restoring — §8.3). |
| Drop a member from an explicit `members:` scope | That member is no longer observed; its orphaned routes are left in place. A declared member-homed **home** member cannot be dropped — exit 3 until the vswitch's `member:` is removed. | Apply the cleanup while the member is still in scope, then narrow the scope. |
| Change `proto:` | Old-tag routes are invisible forever (see migration above). | Cleanup-only plane on the old proto, then change. |

Because cleanup requires a targeted apply, deleting a member-homed segment is a two-step operation:
(first) remove it from `vswitches:` but keep a cleanup-only `host_routes:` scope covering every
member that carried its derived routes; (second) apply, then remove the cleanup block. A `delete_route`
of a still-declared member-homed segment's subnet is additionally intercepted as a re-home
transition (§8.3).

---

## 5. Plan model

### 5.1 Live state

```go
type LiveHostRoute struct {
    Member      string
    Destination string // canonical masked CIDR
    Via         string // scalar gateway; empty for connected/direct routes
    Device      string
    Metric      int
    Prefsrc     string // observed preferred source (used to rebuild a deleted connected route)
    Scope       string // "link" for connected routes
    Protocol    string // display label ("kernel", "dhcp", decimal custom tag, "boot" if omitted)
    Managed     bool
    Multipath   bool
    Unmodelled  bool
    Connected   bool
}
type LiveMember struct { Member string; Managed, Foreign []LiveHostRoute; Warnings []string }
type LiveState   struct { Members map[string]*LiveMember }
```

`Managed` routes are those returned by the proto selector; `Foreign` routes are routes observed by
the exact-destination probe whose numeric protocol tag is not ours. Both lists are sorted by
destination, metric, gateway, device.

### 5.2 Step schema

`Plan.RouteSteps []RouteStep` serialises as `route_steps` (omitted entirely on plans without host
routes — additive to `lxm/plan/v1`):

```go
type RouteStep struct {
    Kind        string      // create_route | update_route | delete_route | check_route
    Member      string
    Destination string
    Via         string
    Device      string
    Metric      *int        // nil = unpinned
    Override    bool
    Derived     string      // "vswitch:<name>" for issue #45 derived routes
    Changed     bool        // false = observation only (never executed)
    Summary     string
    Diff        []FieldDiff // via / device / metric deltas
    Warnings    []string
}
```

Execution order is `RouteStepKindOrder`: **create_route (0) → update_route (1) → delete_route (2) →
check_route (3)**, then member, destination, via, device, metric. Observations (`check_route`, or
any `Changed=false` step) are never executed.

### 5.3 Summary folding

The route plane folds into the shared plan summary (`plan.Summarize`, additive
`summary_details.routes`):

| Route kind | Folded counter |
| :-- | :-- |
| `create_route` | `create` |
| `update_route` | `update` |
| `delete_route` | `delete` |
| `check_route` (and every `Changed=false` step) | `noop` (an observation is not a change) |

`summary_details.routes` is emitted whenever the plan has at least one route step (including a plan
with only observations). Recipe work is counted separately as `recipes_to_run`; envelope field
documentation is SPEC_RESULT.md.

### 5.4 Text output

`lxm plan` prints a deterministic section; `*` marks a changed step, `-` an observation:

```text
Host routes: 2 step(s) on members lab, node2
  * create_route 10.99.13.0/24 on lab via 10.30.1.107
  * update_route 10.99.11.0/24 on node2 via 10.30.1.107 (derived from vswitch:l3-a)
      via: 10.30.1.106 -> 10.30.1.107
      warning: route 10.99.11.0/24 on member "node2" overrides an unmanaged route (proto kernel, dev l3-a (no gateway)); …
  - check_route 10.99.12.0/24 on node2 — already routed by an unmanaged route (proto 4 via 10.30.1.9) — left alone
      warning: route 10.99.12.0/24 on member "node2" is already satisfied by an unmanaged route (…); …
```

* The header always names the observation scope: `Host routes: N step(s) on members a, b`; an
  enabled plane with an empty scope renders `on members (none)` and warns (§4.3). A disabled plane
  with no steps prints nothing.
* Warnings attached to a step are printed inline under it (and are removed from the aggregate
  `Warning:` block so nothing is printed twice). `--quiet-warnings` suppresses text warnings while
  JSON warnings and exit codes are unchanged.
* `lxm apply` does not reprint the step list; it reports the headline suffix
  `; N host-route step(s)` and populates `route_results` in JSON (§7.6).

---

## 6. Reconciliation & drift table

The reconciler is pure. It diffs the declaration against one `LiveState` snapshot; every command
lives in the executor.

### 6.1 The drift table (per declared `(member, destination)`)

| Live state | Declaration | Plan step |
| :-- | :-- | :-- |
| nothing managed, no foreign route | any | `create_route` (add) |
| one managed route, via/device match, metric matches when pinned | any | none — converged |
| managed route(s), attributes differ | any | `update_route`: converge on exactly one route with the declared attributes (add-first or exact delete-then-add, §6.2) |
| extra managed routes for the same destination | any | `delete_route` per extra (`duplicate managed route removed`) |
| managed route with an unmodelled shape (no scalar gateway or multipath) | any | `check_route` observation: warned, never deleted, no competing route added |
| **foreign route(s)** whose intent already equals the declaration (exactly one route, same via, same device when pinned, same metric when pinned) | `override: false` | `check_route` observation: "already routed by an unmanaged route — left alone"; lxm never adopts or touches it |
| foreign route(s), different intent | `override: false` | **exit 3** (`refusing to hijack a foreign route — remove it, or set override: true on the host_routes entry`) |
| foreign route(s), different intent, all exactly deletable | `override: true` | `update_route` + warning: the override replaces the unmanaged/connected route(s); executed with the FIB-key-safe sequence (§6.3) |
| foreign route(s) not exactly deletable (multipath, weird shape, connected without a device) | `override: true` | **exit 3** (`… which lxm cannot reproduce as an exact delete; remove that route manually, then apply`) |
| managed route matches, but an unmanaged route for the destination also exists | `override: false` | `check_route` observation: the kernel may prefer the unmanaged route; never touched |
| managed route matches, but an unmanaged route for the destination also exists | `override: true` | `update_route`: clear the foreign route(s) so the managed route owns the destination (exact deletes only, with rollback) |
| managed route no longer declared for an observed member | — | `delete_route` (orphan), exact observed attributes, warning that another fleet sharing the tag would be affected and a destroyed connected route is not restored |
| managed orphan with an unmodelled shape | — | `check_route` observation: warned, never deleted |

Observations (`check_route`) are informational steps: `Changed=false`, never executed, they exist so
plan output and the warning surface can say what lxm sees and refuses to touch.

### 6.2 Metric semantics (optional pin)

`metric` is part of the declaration only when pinned:

* **unpinned** (omitted): the reconciler compares via/device and never reports metric drift; the
  add command omits `metric`, so the kernel applies its family default (`0` IPv4, `1024` IPv6
  static). The executor's verification likewise accepts the family default.
* **pinned**: compared exactly; an observed route with a different metric is drift, and the add
  command carries the metric.
* **`metric: 0` on IPv6** is rejected at config validation because the kernel coerces it to `1024`
  (C4) — accepting it would make every plan report drift forever.

### 6.3 Foreign-route override (FIB-key safety)

`ip route replace` only replaces a route with the **same FIB key (destination, metric)** (C3).
The override action therefore picks a sequence from the observed FIB state:

1. **Add-first, no collision** (the common case, e.g. replacing a connected route at metric 0 with
   an unpinned managed route):
   * add the managed route at a non-colliding metric — a pinned metric that does not collide, else
     `max(observed foreign metric)+1` with a floor of `1` for IPv4 and `1024` for IPv6;
   * delete each observed foreign route exactly (destination, via when present, device, metric,
     protocol label; a connected route is identified by destination + device + metric +
     `proto kernel`);
   * if a pinned declared metric differs from the temporary pre-add metric, normalise with one
     `ip route replace … metric <declared> proto <p>`.
   A failed add leaves the existing working route in place (nothing was deleted yet).
2. **Pinned-metric collision** (the declared metric equals an observed foreign route's metric, or a
   connected route occupies it): exact delete the foreign route(s) first, then add the managed
   route; every delete carries a rollback command that re-adds the exact foreign route (including
   `scope link` and the observed `prefsrc` for a connected route).

**Rollback.** Multi-command actions carry ordered rollback commands. On the first command failure
the executor runs the rollback for the commands that already succeeded, in reverse order, best
effort; the primary error is preserved and a rollback failure is appended. This is what makes a
failed override non-destructive instead of leaving a hole where a connected route used to be.

### 6.4 Connected-route override

A connected (`proto kernel`, no gateway) route on a declared destination is foreign. `override:
false` means exit 3; `override: true` means replace it. A connected route is exactly deletable by
`ip route del <dst> [dev <dev>] [metric <m>] proto kernel`; its rollback re-adds it with
`scope link` and the observed `src`. **Deleting the replacement later does not restore the
connected route** (C5): that is irreversible-by-`apply` state and is called out in warnings
(§6.1 orphan row, §8.3).

### 6.5 Managed + foreign coexistence

A managed route can satisfy the declaration while a foreign route for the same destination exists
(possible with different metrics, or after another feature/admin installs one). Without `override`,
lxm must not touch the foreign route, but the kernel may prefer it, so the step is an observation
carrying an explicit warning. Always probing the exact destination (even when a managed route is
found) is what makes this class observable; review round 1 found it invisible (P0-2/P2-2).

### 6.6 Plan → apply drift

Apply is not authoritative over a stale plan: the executor re-observes the live state and recomputes
the actions before executing. Planned steps are matched to fresh actions by
`(kind, member, destination)` positionally (duplicate deletes stay stable); if the drift **class
changed** between plan and apply, the executable fresh action for the same `(member, destination)`
is executed instead (e.g. a planned `create_route` that became an `update_route` because a foreign
route appeared, with `override: true`). If the drift vanished, the step is reported skipped. If the
fresh state now makes the declaration illegal (a foreign conflict without override, an undeletable
foreign route), apply fails with exit 3 **before** mutating that destination.

### 6.7 Deletion exactness

Deletes never use a name/prefix-only match: they carry the observed via, device, metric (when
non-zero) and protocol label, and for connected routes the device/scope. If the live route changed
between observation and execution the kernel rejects the delete; the executor aborts with exit 4
instead of removing a different route. Orphan deletion only ever targets routes returned by the
configured proto selector.

---

## 7. Execution

### 7.1 Phase order

The route phase runs inside `lxm apply` **after the pre-instance network phase and before any
instance mutation** (apply executor Phase 1.5):

```
Phase -1  remote-image fetch
Phase 0   storage volume create/grow
Phase 1   pre-instance network steps (ACLs, vswitches)
Phase 1.5 host routes               ← this spec
Phase 2   instance steps (create/update/recreate/start/stop, recipes, readiness)
Phase 3   post-instance storage volume deletions
Phase 4   post-instance network deletions (delete_vswitch)
```

Rationale: a route's next hop may be an address on a network created in Phase 1, and an instance
must not start before the routes it needs exist. A route failure aborts the apply **before the
instance phase**. A plan that contains route steps but reaches an executor with no route applier
wired is an internal error (exit 1, "refusing to skip them") — never a silent skip. Raw OVS steps
are applied by the command layer before the executor starts (OVS-SPEC §7.4).

Dry runs execute nothing: the route phase is skipped entirely (`--dry-run` never calls the applier).
The plan-time observation still happens, so the dry-run headline folds the pending route changes
(`Dry-run: N change(s) would apply … ; M host-route step(s)`).

### 7.2 Idempotent re-observation

Before executing, the executor fetches a fresh `LiveState` for the resolvable scope, recomputes the
actions and executes only changed steps whose fresh action still exists. Re-applying a converged
plan emits no command. Applying a stale plan cannot double-delete an orphan or recreate an existing
route.

### 7.3 Command forms

| Step | Commands |
| :-- | :-- |
| `create_route` | `ip [-6] route add <dst> via <gw> [dev D] [metric M] proto P` (metric omitted when unpinned; rollback: exact delete of the installed form) |
| `update_route` (managed) | FIB-key-safe sequence from §6.3: add new form at a non-colliding metric then delete old form(s), or exact delete old form(s) then add; rollback restores every deleted form |
| `update_route` (override) | §6.3 sequence against the foreign routes; rollback re-adds them exactly |
| `delete_route` | `ip [-6] route del <dst> via <gw> [dev D] [metric M] proto P` using the observed attributes; rollback re-adds the managed form |
| `check_route` | no command (observation only) |

### 7.4 Abort & rollback semantics

* The first command failure aborts the route phase. Results gathered so far are returned; the
  failure maps to exit 3 (`ConfigError`) or exit 4 (`RunnerError`).
* Commands that already succeeded inside the failing action are rolled back (reverse order, best
  effort). A **rollback failure is never dropped**: it is appended to the returned apply error
  (`… (rollback failed: …)`) and to that step's `route_results[].error`, so an operator never sees
  only the primary failure and can tell that the FIB may be half-restored. Executed earlier actions
  are **not** rolled back on a single-command failure (the earlier reconciled steps are valid
  changes); the failure stops the rest.
* After all planned steps executed, the executor re-observes only the **members that executed a
  change** and verifies the declared state (§7.5). Verification failure rolls back every executed
  action that carries rollback commands, in reverse order (best effort), marks the executed
  `route_results[].ok=false` and returns exit 4. A transient outage of a member that was never
  touched cannot fail the apply (review R2-P2-4).
* A failure never rolls back the **instance** phase, because the route phase runs before it.

### 7.5 Post-apply verification

For every executed action:

* `create_route` / `update_route`: exactly **one** managed route matching the declared
  via/device/pinned metric must exist; if the action was an override, **no** foreign route for the
  destination may survive. Failures: `observed N managed route(s) matching the declared route
  (want exactly 1); the route was not applied as declared` and `an unmanaged route for the destination
  still exists after apply (…); the override did not take effect`.
* `delete_route`: no managed route matching the deleted form may remain (`the managed route is
  still present after apply (…)`).

Verification failures are `RunnerError` → exit 4. This is the mechanism that makes "apply OK while
routing is absent" (the #46 report) unrepresentable.

### 7.6 `route_results[]` (apply report / envelope)

One entry per planned step, in execution order, additive to `lxm/result/v1`
(`ApplyReport.RouteResults` → envelope `route_results`; the array is omitted when there are no route
steps and on `--dry-run`, where nothing executes):

| Field | Meaning |
| :-- | :-- |
| `kind` | `create_route` / `update_route` / `delete_route` / `check_route` (the fresh action's kind after re-observation) |
| `member`, `destination` | route identity |
| `changed` | whether the step mutated the FIB |
| `ok` | `false` when the command failed **or post-apply verification failed**; the executed steps of a failed apply are never reported `ok: true` |
| `duration_ms` | execution time |
| `error` | failure text when `ok=false`; includes the rollback failure appended to the primary error (`… (rollback failed: …)`), so a half-restored FIB is machine-visible |
| `commands` | exact argv lines executed (apply report only; the envelope projection omits them) |

Observations and vanished-drift steps appear as `changed:false`, `ok:true`. Envelope-level field
documentation is owned by SPEC_RESULT.md.

On a post-apply verification failure every executed step is reported `ok:false` with the same
verification error text (plus any rollback failure appended to it) and the apply exits 4 — a route
apply never reports success for a step whose intent was not observed to be reached.

### 7.7 Exit codes

| Code | Meaning |
| :--: | :-- |
| 0 | success (including a converged plan with observations only) |
| 3 | `CONFIG_ERROR`: invalid/conflicting declaration, unresolvable member, reserved proto, foreign-route conflict without `override`, re-home transition, undeletable foreign route, scope violation (including an explicit `members:` list that omits a member-homed home member) |
| 4 | `PROVIDER_ERROR`: transport/`ip`/ssh failure, unparsable JSON, post-apply verification failure |
| 1 | internal error: planned route steps reached an executor without a route applier |

### 7.8 Failure hints

`RunnerError` appends an actionable `hint:` line when the failure is recognisable:

| Failure | Hint |
| :-- | :-- |
| `Permission denied` / `Operation not permitted` on `ip` | kernel route changes need `CAP_NET_ADMIN`: run lxm as root (or with that capability), or declare a privileged transport under `hosts:` |
| `ip` missing | install iproute2 (local / remote variant) |
| `Option "-j" is unknown` | iproute2 too old for JSON route tables; install a modern build |
| ssh host-key / publickey failure | BatchMode never prompts: configure key auth and a known_hosts entry, or fix the transport |
| ssh connection refused / no route / timeout | check sshd and the address/port in `hosts:` |
| exit 255 | ssh failed before the remote command ran; check `ssh -o BatchMode=yes <target> true` |
| `File exists` from rtnetlink | the FIB changed since the plan; refresh, or remove the conflict and use `override: true` |

---

## 8. Issue #45 — member-homed L3 segments (routing half)

### 8.1 Why member-local networks are not implementable

The issue proposed "create the Incus network on the named member only". Verified constraint C6
(§2) shows that is not what the API does:

* `incus network create <name> --target <member>` creates a **pending definition** for one member
  with member-specific keys only (`parent`, `bridge.external_interfaces`, `bgp.*.nexthop`,
  `tunnel.*`); `ipv4.address` is cluster-wide and illegal there. A pending network has no usable
  bridge on the member, so instances cannot attach.
* A targetless `network create` then instantiates the network on **every** cluster member; if any
  member was not staged, the commit fails (`Network not defined on nodes: <member>`).
* Incus documents that all cluster members must define identical networks — there is no
  member-local managed network state (Incus docs, *cluster configuration — networks*:
  <https://linuxcontainers.org/incus/docs/main/howto/cluster_config_networks>; verified against
  the v7.3.0 daemon source and lxm's mock daemon).

The *need* is still real: a cluster-wide subnet makes every member claim the segment locally.
`member:` therefore declares the segment's **routing home** and lxm reconciles the FIB so remote
members forward to that home.

### 8.2 Semantics

```yaml
vswitches:
  - name: l3-a
    ipv4: 10.99.11.1/24
    member: lab              # segment is homed on cluster member "lab"
  - name: l3-c
    ipv4: 10.99.13.1/24
    member: node2
    via: 10.30.1.149         # optional explicit IPv4 underlay address of the home member
hosts:
  lab: local
  node2: ssh://root@10.30.1.149
host_routes:
  members: [lab, node2]      # optional; derived routes already enable the plane
```

* **The network object is unchanged and cluster-wide.** `member:`/`via:` are informational on the
  provider step (`NetworkStep.Member`, additive JSON `member`); they are never sent to the provider
  config and never change the two-phase staging/commit sequence (NETWORK-SPEC §8.6/§8.7).
* **Routing home.** On every **other** cluster member lxm derives a managed override route
  `<subnet> via <home-underlay>` with `override: true`, replacing that member's connected route so
  its traffic is forwarded to the home member instead of being black-holed locally. The home member
  keeps its connected route. This reproduces the reporter's manual `ip route replace` (C5).
* **Home underlay address resolution**, in order:
  1. explicit `vswitches[].via` (a usable unicast IPv4 address — not unspecified, multicast or
     loopback — and requires `member:`);
  2. the host of an explicit `hosts[<home>]` ssh target;
  3. the host of the cluster member's API URL (`https://10.30.1.107:8443` → `10.30.1.107`).
  If none resolves to an IPv4 literal, plan exits 3 with the remediation (`set via:`, declare an
  `ssh://` transport, or declare explicit `host_routes` entries). `via` exists precisely for the
  cases where the home member is local (no ssh target to read an address from) or its API URL is
  not the routing underlay.
* **Single-member cluster.** No derived route is needed (the only member already holds the connected
  route) and no underlay address has to resolve; plan emits the network step and nothing else.
* **Derived routes are ordinary entries.** They carry `derived: "vswitch:<name>"` in plan/apply
  output, obey every rule in §4–§7, and are observed/cleaned up through the same scope machinery.
  The derived plane is enabled by the member-homed vswitch itself; an explicit `host_routes:` block
  is not required for the derived routes to work. Every declared member-homed **home** member is
  always part of the observation scope (§4.3), so the home side is observed even when no
  `host_routes:` block and no `members:` list is present.
* **Explicit precedence.** An explicit `host_routes` entry for the same `(member, destination)`
  wins over the derived route and the shadowed derivation is reported as a warning
  (`explicit host_routes entry for <dst> on member <m> takes precedence over the route derived from
  vswitch:<name>`). This is how a fleet overrides the derived next hop per member.
* **Provider requirements.** `member:` requires a clustered provider. A standalone provider is
  exit 3 (`requires a clustered provider …`), `type: ovn` is exit 3 (OVN routes are the fabric's
  job), an unknown member is exit 3, and `ipv4` is required. An online plan/apply whose provider
  cluster state cannot be read is exit 4 (the derived routes cannot be planned; silently skipping
  them would be the #45/#46 failure class). An **offline** plan (no provider at all) degrades to a
  warning and previews no derived routes; if the same manifest also declares explicit
  `host_routes` entries, those still follow the normal scope/transport rules (§3.4, §4.3) and can
  therefore fail offline when a member — including an auto-added member-homed home — has no
  declared transport.
* **Placement rules.** The segment's gateway address exists on every member by daemon contract, but
  only the home member routes it locally; instances attaching to the segment must be placed on the
  home member (`target:` / live `location`). lxm warns when a live instance's NIC (`network:` or
  `parent:` key, profile-expanded devices included) attaches to a member-homed vswitch on another
  member, and when a leaf manifest declares `target:` on a non-home member before the instance
  exists. Placement is a provider scheduling property: lxm warns, it never moves instances.
* **Duplicate-gateway caveat.** Non-home members still hold the same bridge + `ipv4.address` (the
  Incus contract). The derived override route is what makes them forward; until the routes exist
  (first apply, or after a reboot before the next apply — §11) the non-home member can claim and
  black-hole the subnet locally. Treat the derived routes as part of applying a member-homed
  segment, not as an optional add-on.

### 8.3 Removal, re-home & connected-route restoration

* **Removing the vswitch declaration.** The Incus network is unmanaged-by-omission (never deleted —
  NETWORK-SPEC §8.2); the derived managed routes become orphans and are deleted **only while the
  route plane is enabled for their members**. Because every declared member-homed home member is
  part of the scope (§4.3), a removed segment's derived route is cleaned on the members that remain
  in scope (other segments' homes, explicitly listed members); a former non-home member with no
  other route-plane role is no longer observed. If the last member-homed vswitch is removed and no
  `host_routes:` block remains, the plane is disabled and the override routes stay in the FIB
  (unmanage-by-omission, §4.5). Keep a cleanup-only `host_routes: {members: […]}` block for the
  apply that retires the segment when its former non-home members must be cleaned too.
* **A removal/re-home deletes an override but does not restore the connected route it replaced.**
  The kernel does not recreate the connected route when the override is deleted (C5); the member
  then has no route for the subnet until the Incus network re-creates it (delete + create) or an
  operator restores it. Orphan deletions warn exactly this
  (`… and a removed connected route is not restored automatically`).
* **Re-home (`member:` changed on an existing vswitch).** The old non-home member's override is now
  what the **new** home member holds as a stale managed route, and the plan would delete it on the
  new home while that member has no connected route for its own segment. This transition cannot be
  applied safely, so plan **detects it and fails with exit 3**, naming the vswitch, the member and
  the remediation (`incus network delete <net> && incus network create <net> …`, or remove the
  stale override manually). It is not auto-repaired. Detection is based on the observed stale
  managed route; home members are always in the observation scope (§4.3), so this works even when
  `host_routes.members:` is omitted. If the stale route has already disappeared (e.g. every host
  was rebooted and the provider re-created the connected routes) there is no transition to repair
  and the plan proceeds.
* **Removing `member:`** (going back to a plain cluster-wide segment) deletes the derived overrides
  as orphans and is warned about, but it also does not restore the destroyed connected routes; the
  segment needs its network re-created before traffic works normally on the former non-home
  members. Do not remove `member:` as a "no-op cleanup".

### 8.4 Relationship to NETWORK-SPEC

This section owns the **routing** semantics. The network object (two-phase cluster staging, plan
step, duplicate-gateway artefact, verification) is specified in NETWORK-SPEC §8.6/§8.7 and
constraint C10. Spec changes to `member:`/`via:` must be mirrored in both files.

---

## 9. Forwarding preconditions (advisory)

A routed segment only works if the member forwards packets between the interfaces involved. lxm
**checks but never configures** forwarding (sysctl management is a non-goal, §12):

* the plan probes `/proc/sys/net/ipv4/ip_forward` on every member that has routing work (a changed
  route step, or a derived route even when converged), and
  `/proc/sys/net/ipv6/conf/all/forwarding` on members with IPv6 route work;
* the **home member** of a member-homed segment is probed too (IPv4): it carries no derived override
  route but must forward underlay→bridge traffic. Its transport is resolved for the probe only; it
  never becomes route/orphan scope;
* `0` produces a warning (`member "…" does not forward IPv4 packets (net.ipv4.ip_forward=0); routed
  segments will be black-holed until forwarding is enabled`), an unreadable `/proc` produces a
  softer warning (`could not read member "…"'s IPv4 forwarding state …; verify forwarding is
  enabled — routed segments may be black-holed`);
* warnings never change the exit code and never fail the apply. Firewall policy that blocks
  bridge↔underlay forwarding (Incus ACLs or a host firewall) is likewise outside lxm's model; the
  warning is the only signal.

An operator warning is not a guarantee: a host with forwarding disabled still black-holes every
routed segment while `apply` exits 0. This limitation is stated in §11.

---

## 10. Persistence, idempotency & operational notes

* **Runtime-only state.** lxm writes the main-table FIB on each member. It does not write
  netplan/systemd/networkd/iproute2 config files, and it does not survive a reboot: after a reboot
  the managed routes are gone and the **next `apply` re-creates them** (the member's connected
  routes are restored by the provider regardless). A fleet that must survive reboot without a
  control-host apply needs an operator-level persistence mechanism (out of scope).
* **Idempotency.** A converged plan has no changed route steps and apply emits no command; route
  state is re-observed from the kernel on every plan/apply, not cached.
* **No hidden state.** lxm keeps no database: the ownership declaration (`host_routes:)` + the
  kernel tag is all the state there is, which is why whole-block removal unmanages (§4.5).
* **Determinism.** Steps and warnings are sorted; repeating a plan/apply against unchanged state
  produces the same steps in the same order. Per-member observation command count: 2 proto
  selectors + one exact probe per declared destination for that member.

## 11. Limitations (documented, not hidden)

1. **Whole-block removal unmanages** — deleting `host_routes:` (or the last member-homed vswitch
   with no block) leaves managed routes in place; cleanup needs a plane-enabled declaration (§4.5).
2. **Destroyed connected routes are not restored** — deleting/replacing an override does not bring
   back a connected route the kernel destroyed; re-create the network or restore the route manually
   (§8.3).
3. **Forwarding is advisory** — lxm warns about disabled forwarding; it never configures sysctls or
   host firewalls (§9).
4. **Single fleet per proto per host** — the RTPROT tag has no fleet identity; two fleets sharing a
   tag on one member delete each other's routes (§4.4).
5. **`member:` re-home is detected, not repaired** — plan fails with remediation instructions
   (§8.3).
6. **Main table only** — policy tables/rules, multicast routing, default routes and dynamic routing
   protocols are out of scope (§12).
7. **Transport must be reachable** — every scope member is contacted on every plan/apply; a
   transiently unreachable member aborts the command (exit 4) rather than being silently skipped
   (that is the deliberate trade-off for "no silent success").
8. **Linux/iproute2 only** — no BSD/macOS hosts.

## 12. Non-goals

* **No routing daemon / dynamic protocols.** lxm does not run or configure FRR/BIRD/BGP/OSPF/EVPN;
  it installs static FIB entries. The `routing:`/`assertions:` observation model is untouched
  (ROUTING-SPEC §2 carve-out).
* **No default routes.** `/0` declarations are rejected; lxm will not take over a member's default
  path.
* **No policy routing / additional tables.** Only the main table is managed; routes in other tables
  are out of scope and never touched.
* **No sysctl management.** Forwarding (`net.ipv4.ip_forward`, `net.ipv6.conf.all.forwarding`) is
  probed and warned about, never written; host firewalls are not managed.
* **No address/interface management.** lxm does not add IP addresses or create interfaces; those
  belong to the provider network (and, for member-homed segments, to the network object).
* **No NAT, no conntrack management, no route redistribution.**
* **No persistence daemon.** Runtime FIB only; the next apply restores (§10).

## 13. Verification & test plan

### 13.1 Unit / integration (CI)

| Area | Tests |
| :-- | :-- |
| Route parsing / observation | `internal/routes/client_test.go`: managed/foreign dumps, IPv6, metric/device/foreign/nexthop shapes, malformed JSON, non-main-table warning, both-families observation, per-member transports, command shape/order, transport error classification |
| Drift table & argv | `internal/routes/reconcile_test.go`: full create/update/delete/observation matrix, IPv6 command forms, unpinned-vs-pinned metric, override add-before-delete, connected-route override, pinned-metric collision fallback, managed+foreign coexistence, unmodelled never-deleted, derived marker, deterministic ordering |
| Executor / transport safety | `internal/routes/execute_test.go`: create→converge, update, orphan delete keeps unrelated routes, override, vanilla/verification failure, first-failure abort, drift-class change, rollback of a failed override/update (add-first and collision paths), verification re-observes only executed members, forwarding warnings |
| Member resolution | `internal/routes/resolve_test.go`: full resolution-order table, duplicate-transport rejection, local-identity provenance (remote endpoint / `--target`), exit-code and hint classification |
| Config | `internal/config/host_routes_test.go`, `hosts_test.go`, vswitch member/via tests: grammar, canonicalisation, reserved proto, IPv6 metric-0 rejection, scope validation, union conflicts, CUE authoring+resolved, migrator/compile round-trip |
| Plan/apply surface | `internal/plan/host_routes_test.go`: route-step JSON/kind order, summary folding; `internal/apply/route_phase_test.go`: phase order (after network, before instances), abort-before-instances, exit-3 mapping, dry-run executes nothing, missing-applier internal error |
| CLI | `cmd/lxm/host_routes_integration_test.go`, `member_segments_test.go`: plan text/JSON, apply report, exit 3/4, `--target` does not filter route members, cleanup-only plane, bounded scope, **home-member auto-scope** (explicit `members:` without a home is exit 3; re-home detection works without `members:`), re-home rejection, home-member forwarding probe, rollback error surfaced in `route_results[].error`, verification failure marks `ok=false`; `internal/network/fleet_test.go` (member/via union identity) |
| Transport | `internal/hostexec/runner_test.go` (moved from OVS): ssh shape, quoting, exact `local`, unknown host |

### 13.2 Manual pre-release gate (Tier 2, real kernel)

`sudo make -C simulation test-host-routes` (or
`simulation/scripts/test-host-routes-e2e.sh`) requires root, iproute2 6.x and a reachable LXD/Incus
daemon (for the instance phases of `lxm apply`; the route phase itself needs no provider call for
explicit entries). It runs the local transport in a dedicated network namespace and covers:

1. create + converge; update via; unrelated routes untouched;
2. **IPv6** create/update/delete (kernel metric `1024` accepted as the family default — the round-1
   P0-1 regression);
3. foreign-route conflict (exit 3) and `override: true` replacement;
4. **override + pinned metric** (the connected route must be gone, P0-2) and a **failed override
   add** (exit 4, connected route intact, R2-P1-2);
5. removal of the last declaration and of the last IPv6 declaration (orphan delete);
6. **plane-only cleanup** (`entries`-less block with an explicit `members:` scope deletes orphans,
   P0-3); unrelated `ovs.hosts` keys are not observation scope (R2-P1-1);
7. permission error classification (CAP_NET_ADMIN hint);
8. `ssh://` transport stage (skipped gracefully without a usable sshd/key).

**Not yet live-verified:** derived `member:` routes on a real multi-host cluster (the gate above is
single-host; the derivation logic is covered by command-level tests with fake cluster state). Treat
multi-host member-homed segments as release-gated by a live cluster run; see TESTING.md §2.1.

## 14. Implementation map

| File | Responsibility |
| :-- | :-- |
| `internal/config/hosts.go` | `hosts:`/`ovs.hosts` validation, fleet union, merged transport view, conflict attribution |
| `internal/config/host_routes.go` | `host_routes:` schema model, defaults/canonicalisation/validation, fleet union, scope computation, entry grouping |
| `internal/config/vswitch.go` | `vswitches[].member`/`via` validation (member input, IPv4 unicast `via`) |
| `internal/hostexec/runner.go` | shared local/ssh transport (`Runner`, POSIX quoting, BatchMode) — contract in OVS-SPEC §8 |
| `internal/routes/live.go` | live-state types and deterministic ordering |
| `internal/routes/client.go` | observation commands and JSON parsing (proto selectors, exact probes) |
| `internal/routes/reconcile.go` | pure reconciler, drift table, command/rollback construction |
| `internal/routes/execute.go` | executor: re-observe, execute, rollback, verify, results |
| `internal/routes/resolve.go` | member → transport resolution with provenance guards |
| `internal/routes/errors.go` | `ConfigError` (exit 3) / `RunnerError` (exit 4) and failure hints |
| `internal/routes/manager.go` | `Plan`/`Apply` façade, forwarding preconditions |
| `internal/plan/host_routes.go` | `plan.RouteStep` schema and kind order |
| `internal/plan/summary.go` | route-plane summary folding |
| `internal/apply/apply.go` | Phase 1.5 wiring, `RouteApplier`, `route_results`, exit-code mapping |
| `cmd/lxm/host_routes_integration.go` | plan/apply wiring, derivation merge, re-home guard, text rendering |
| `cmd/lxm/member_segments.go` | placement warnings and home-member forwarding probe set |
| `simulation/scripts/test-host-routes-e2e.sh` | manual Tier-2 real-kernel gate |
