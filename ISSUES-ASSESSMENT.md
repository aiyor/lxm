# Open-Issue Assessment & Implementation Record

**Date:** 2026-12-05
**Scope:** all open issues on [`aiyor/lxm`](https://github.com/aiyor/lxm) at v1.8.0 (`ab5f2eb`)
**Inputs:** the 15 open issues plus the lab artifacts from the LXM/Incus/OVS/BGP network testing
(OVS capability assessment, raw-OVS schema design, BGP fabric test plan and summary, lab stack
design, adoption findings).

This document records the *assessment* of each issue — what the real gap is, what was decided, and
what shipped. The behaviour itself is specified in the project specs
([`SPEC_MANIFEST.md`](SPEC_MANIFEST.md), [`NETWORK-SPEC.md`](NETWORK-SPEC.md),
[`IMAGE-SPEC.md`](IMAGE-SPEC.md), [`ROUTING-SPEC.md`](ROUTING-SPEC.md),
[`OVS-SPEC.md`](OVS-SPEC.md)) and the user guide under [`docs/`](docs/).

---

## 0. How the issues were grouped

The 15 issues fall into six implementation tracks. Four are bug/UX fixes; two are new feature areas
that the lab testing proved are missing, and that the artifacts (issue #32 and
`LXM-OVS-SCHEMA-DESIGN.md`) already decompose well.

| Track | Issues | Nature |
|---|---|---|
| A. Cluster network staging | #20, #23 | Provider bug + missing plan surface |
| B. Adoption & post-create semantics | #33, #34 | Idempotence bugs + misleading result |
| C. CLI / doctor / manifest ergonomics | #22, #24, #25 | Diagnostics and discoverability |
| D. Provider-local (airgapped) images | #21 | Feature gap |
| E. Routing / data-plane assertions | #27, #28, #29, #30, #31, #32 | New feature area (one thesis) |
| F. Raw OVS provider | #26 | New feature area (architectural) |

Cross-cutting principle applied throughout: **lxm never deletes or reconfigures what it did not
create**, and every new check is *assertion and drift reporting* — the tool does not generate
routing or flow configuration for objects it does not own.

---

## A. Cluster network staging (#20, #23)

**Assessment.** #20 is a genuine bug: `provider/incus.Driver.CreateNetwork` stages the network on
every cluster member with the *full* config. Incus refuses cluster-wide keys (`bridge.driver`,
`ipv4.address`, `ipv4.nat`, …) and any `user.*` key in a member-specific (`--target`) request, so an
`openvswitch` vswitch can never be created on a cluster even though `lxm plan` is correct. The
correct Incus sequence is two-phase: stage *pending* on every member with member-specific keys only,
then commit the cluster-wide keys once (targetless). #23 asks for the same model to be visible in
`plan` and documented.

**Decision.** Fix the provider staging split (not just for `driver` — for every cluster-wide key),
and surface the two phases in `plan`/`apply` output as informational lines under the vswitch step.
Keep the plan action kind `create_vswitch` (adding new top-level step kinds would break the stable
plan schema); the two phases appear as `stage`/`commit` detail on that step and in `--format json`.

**Shipped.**
- `internal/provider/incus` and `internal/provider/lxd`: `CreateNetwork` stages each member with the
  member-specific subset only, then commits the complete config without a target. The key split is
  explicit: cluster-wide keys (`bridge.driver`, `ipv4.*`, `ipv6.*`, `dns.*`, `bridge.*` except
  member-only keys, and all `user.*`) are held back from staging.
- `plan` gains `NetworkStep.StageMembers` / `NetworkStep.ClusterWide` and renders
  `stage_vswitch <name> on <members>` / `commit_vswitch <name> (key=value …)`; the same data is in
  the JSON plan.
- [`NETWORK-SPEC.md`](NETWORK-SPEC.md) gains a "Clustered network staging" section with the key
  table and the verified Incus commands; [`SPEC_MANIFEST.md`](SPEC_MANIFEST.md) §3.6 records which
  vswitch fields are cluster-wide vs member-specific.

---

## B. Adoption & post-create semantics (#33, #34)

**Assessment.** #33 is three findings with one root cause each:
1. `user` is defaulted to `ubuntu` *before* presence is recorded, so a manifest that omits `user`
   diffs against an adopted container whose `user.lxm.user` is unset — a permanent phantom update.
   Adopted instances can never reach `0 noop`.
2. An adopted bridge reports `ipv4.address: none`; the immutability guard treats `none → 10.30.4.1/24`
   as a subnet renumbering and refuses. But adopting addressing where none was managed is safe —
   nothing is attached to a subnet that does not exist.
3. lxm synthesises image identity from `image.os` + `image.release` when the instance predates lxm
   (no `user.lxm.image`); this is correct but undocumented.

#34 is a result-semantics bug: a failed post-create wait reports failure even though the object was
created, left running and managed. The next action the operator takes is wrong either way.

**Decision.**
- `user:` is now *presence-aware*: **absent in the manifest means "leave the live value alone"** on
  update; creation still defaults to `ubuntu`, so non-adopted manifests behave exactly as before.
  An explicit empty string is still rejected by the schema (setting a user to nothing is not a
  meaningful request).
- Advisory subnet adoption: `live=none/absent → desired=<subnet>` plans an in-place `update_vswitch`
  instead of erroring. A real renumbering (`10.30.4.0/24 → 10.30.5.0/24`) still refuses, with a
  message that now says the two possible intents (adopt vs migrate).
- Post-create failures now carry the object state: a failed wait reports
  `container "x" was created and is running; the cloud-init wait failed: …` and the step is recorded
  as `created` with a warning rather than an opaque error. Rollback is not attempted (lxm does not
  roll back creates; this is unchanged) — the message now says so.
- Image-identity derivation is documented in [`IMAGE-SPEC.md`](IMAGE-SPEC.md) and the
  adoption how-to, including the rule "for adoption, use the image string `lxm list` reports".

**Shipped.** Provider-agnostic changes in `internal/config` (presence), `internal/plan`
(diff/update payload) and `internal/apply` (result/wait reporting); docs in
[`IMAGE-SPEC.md`](IMAGE-SPEC.md) and [`docs/howto/author-manifests.md`](docs/howto/author-manifests.md).

---

## C. CLI / doctor / manifest ergonomics (#22, #24, #25)

### #22 — doctor diagnostics report the wrong cause

**Assessment.** Both warnings are correct in *effect* but wrong in *cause*.
- The OVN probe runs whenever the daemon *build* has OVN support; it then fails on a host where
  `ovn-controller` is not running, surfacing an uplink-route error as the cause. The extension check
  is also worded so `[OK]` reads as "OVN works".
- The KVM check treats `open()` failure as one condition, so "device missing" and "user not in the
  `kvm` group" (the common case) produce the same message.

**Decision.** Distinguish capability from liveness for OVN, and split the KVM outcomes three ways
with an actionable `usermod` hint. The OVN probe runs only when there is positive evidence a chassis
exists (an OVN network exists, or a local `ovn-controller` is active); otherwise it reports
`[SKIP]` and says how to enable it. Bridge-ACL/OVN probes still never leave state behind.

### #24 — base-manifest discoverability

**Assessment.** The rules are self-consistent but the errors do not teach them, and the tool warns
about the *correct* state on every command, which trains operators to ignore warnings.

**Decision.**
- A `_`-prefixed file that parses as a valid base (`base: true`) and is not included is now a
  `DEBUG` message, not a `WARN`. The `WARN` remains for `_`-prefixed files that look like instances.
- `image must be specified when status is 'present'` detects the network-only-manifest shape and
  appends the actionable hint: mark it `base: true` and include it from a leaf.
- A "Base manifests" section is added to [`SPEC_MANIFEST.md`](SPEC_MANIFEST.md) and
  [`docs/reference/manifest.md`](docs/reference/manifest.md) with the three-requirement table.

### #25 — non-interactive `apply`

**Assessment.** The issue states that `apply` prompts for confirmation. In the shipped code it does
**not** — there has never been an approval prompt (checked back through v1.5): `apply` is
non-interactive by design. So the reported blocker ("automation needs TTY gymnastics") does not
exist today. There is still a real gap: nothing protects interactive users from an accidental
destructive apply, and there is no explicit way for a script to assert "yes, I reviewed this plan".

**Decision.** Do not invent a prompt for every apply (it would break existing automation, including
this project's own CI). Instead:
- add explicit `-y`/`--yes` and `--auto-approve` flags plus `LXM_AUTO_APPROVE=1`, which assert
  review and suppress the *only* interactive gate lxm has; and
- add that gate for **destructive plans only** (`delete` and `recreate` steps), and only when stdin
  is a terminal. Non-interactive invocations never block, exactly as before.
`--dry-run` never prompts. This keeps a human in the loop for the dangerous subset while leaving
scripted use unchanged.

**Shipped.** `cmd/lxm` changes only, plus docs:
[`docs/reference/cli.md`](docs/reference/cli.md),
[`docs/howto/automate-ci.md`](docs/howto/automate-ci.md),
[`docs/reference/environment-variables.md`](docs/reference/environment-variables.md).

---

## D. Provider-local images for airgapped clusters (#21)

**Assessment.** lxm already supports the *working* form: a bare fingerprint is local-only and never
fetched (`IMAGE-SPEC` §4). The issue's confusion is real though: the spec is written around
`image_remotes` and simplestreams, and there is no *named* way to say "use the provider's local
store", nor any way to seed a cluster deliberately (`lxm image import`). `lab:<fingerprint>` reads
like a provider-qualified image but resolves as a simplestreams remote — a trap, since an Incus
server is not a simplestreams server.

**Decision.** Make the local path explicit and first-class:
- add the `local:<fingerprint|alias>` image reference. It is *always* provider-local: never
  resolved through `image_remotes`, never fetched, never mistaken for a remote. (`local` becomes a
  reserved remote name in `image_remotes`.)
- add `lxm image list` (provider-local images with fingerprints, aliases, type, OS/release) and
  `lxm image import <remote:alias> [--alias <name>]` (pull once from a simplestreams remote into the
  provider's store) so an airgapped cluster can be seeded from a connected host.
- document the complete reference-form matrix in [`IMAGE-SPEC.md`](IMAGE-SPEC.md) and a new
  airgapped how-to.

**Shipped.** `internal/config` (ref parsing/local resolution), `internal/plan` (no-fetch
resolution), `cmd/lxm` (new `image` command group), [`IMAGE-SPEC.md`](IMAGE-SPEC.md),
[`docs/howto/airgapped-images.md`](docs/howto/airgapped-images.md).

---

## E. Routing / data-plane assertions (#27, #28, #29, #30, #31, #32)

**Assessment.** #32 is right: the five routing issues share one thesis —
*lxm sees declared intent and topology but not whether the data plane honours them*. Several of the
individual asks are only meaningful once lxm has a routing declaration to reason about, which it did
not have. Generating FRR configuration is explicitly out of scope (the issues themselves say so), and
routing daemon lifecycle belongs to systemd/configuration management.

**Decision.** Implement one coherent feature area in two layers, following #32's sequencing:

1. **`routing:` — declarative routing intent** (per-instance, since each manifest is one instance):
   daemon (`frr`), role (`speaker`/`reflector`), local AS, router id, peer list (address, remote AS,
   role annotation, `next_hop_self`), and originated prefixes. This is an *observation model*: lxm
   never writes FRR config from it.
2. **`assertions:` — fleet-scoped checks**, static and live:
   - static (evaluated in `plan`, published as plan warnings/checks): single-reflector SPOF (#30),
     prefix overlap / hijack risk (#29), next-hop reachability topology (#28), mixed-MTU paths
     (#31), assertion sanity (references resolve, MTU matches declarations);
   - live (evaluated after `apply`, and on demand with `lxm verify`): BGP peer established with
     `min_prefixes` (#27), prefix actually originated (#27), route installed / RIB-failure (#28),
     path count / diversity (#29), reachability (#28), and path-MTU payload probes (#31).

Live probes run *inside the declared instances* through the provider exec API, so they work with
both local and remote providers and need no agent on the provider host. FRR checks speak
`vtysh … json`; payload probes use `ping` with DF and the declared payload size. A check that
cannot run (missing `vtysh`, missing image tooling) is reported as `skip` with the reason, never as
a pass.

**Scope boundary recorded here:** lxm does not generate FRR configuration, does not manage the
routing daemon, and does not implement BGP itself. `routing:` is an assertion model.

**Shipped.** New `internal/assert` package (static rules + live probes); `routing:`/`assertions:` in
the v2 schema; plan-time static checks in `lxm plan`; post-apply live checks in `lxm apply`;
[`ROUTING-SPEC.md`](ROUTING-SPEC.md); `lxm verify` (read-only, `--static-only`/`--skip-static`);
`docs/howto/verify-data-plane.md`; `docs/examples/routing/`. Exit `8` (`ASSERTION_FAILED`) added to
the result catalogue.

---

## F. Raw OVS provider (#26)

**Assessment.** The OVS capability assessment proves the gap is Incus *exposure*, not OVS
capability: OpenFlow ACLs enforce correctly when driven directly, while Incus compiles ACLs onto an
OVS bridge without enforcing them. lxm is the right orchestrator because it already owns
plan/apply/drift and has the "never touch foreign resources" discipline. The schema design
(`LXM-OVS-SCHEMA-DESIGN.md`) and a working Python prototype settle the hard modelling questions:
flows are identified by a stable `id` hashed into an lxm-owned cookie, state comparison is
configuration-only (dump-flows carries volatile counters), and OVS normalisation must be mirrored or
every plan reports phantom drift.

**Decision.** Implement the provider with the prototype's reconciliation model and the design's MVP
boundary:
1. `ovs.bridges[]` + `flows[]` (the enforcement gap; #26's whole point),
2. `l3_ports[]` (raw OVS routing),
3. `mirrors[]`, `qos[]`, `netflow`, `sflow` (no Incus surface at all),
4. `doctor` ownership reporting (Incus-managed vs lxm-managed vs unmanaged).

Ownership invariant enforced as a plan error: a bridge may be Incus-managed (`vswitches[]`,
`driver: openvswitch`) **or** lxm-managed (`ovs.bridges[]`), never both. Flows are reconciled by
`id → cookie`: lxm only deletes flows inside its cookie prefix, foreign flows are reported and left
untouched; cookie 0 (implicit table-miss) is never foreign. Instance-NIC attachment to an
lxm-managed bridge is explicitly deferred — it requires host/namespace veth plumbing that is a
separate design problem; the manifest and plan already reserve the instance-side markers, and the
docs say so.

Transport: OVS is a host-local daemon, so the provider shells out to `ovs-vsctl`/`ovs-ofctl` through
a pluggable command runner — `local` by default, `ssh://user@host` per `ovs.hosts`/`member` entry for
remote nodes. This matches the lab topology (lxm on the management host, OVS on the cluster nodes)
without requiring an OVSDB listener to be exposed. OVSDB-native transport is deliberately out of
scope, matching the design.

**Shipped.** New `internal/ovs` package (command runner, state reader, reconciler); `ovs:` in the v2
schema; plan/apply integration; `lxm ovs` inspection commands; doctor checks;
[`OVS-SPEC.md`](OVS-SPEC.md); `docs/howto/manage-raw-ovs.md`.

---

## G. Implementation notes / compatibility

- **Additive only.** No existing manifest field changes meaning. New top-level keys (`ovs:`,
  `routing:`, `assertions:`) are optional; new image syntax is additive. `lxm/config/v2` remains the
  schema version.
- **Presence-aware `user:`** is the one semantic change for existing manifests: omitting `user:`
  on an *adopted* instance no longer forces `ubuntu`. Manifests that were created by lxm already
  record `user.lxm.user: ubuntu`, so they remain no-op.
- **Plan JSON** gains `checks` and `ovs_steps` arrays and `network_steps[].stage_members` /
  `commit_config`; existing fields are unchanged.
- **Exit codes** gain one additive class: **8** (`ASSERTION_FAILED`) for a failed data-plane
  assertion (verify drift, or an apply whose mutation succeeded but whose post-apply assertion
  failed). `1` remains "internal error", so automation can distinguish the two. Every other exit
  code is unchanged.
- **No silent degradation**: live probes that cannot run (`vtysh`/`ping` missing, no FRR daemon)
  report `skip` with the reason; they are never reported as a pass.

---

## H. Verification performed for this batch

Nothing in this section is aspirational — it records what was actually executed in this repository
after the implementation landed.

| Gate | Result |
|---|---|
| `gofmt -s -l .` (CI gate) | clean |
| `go build ./...` | pass |
| `go vet ./...` | pass |
| `go test ./...` | all 19 packages pass |
| `go test -race ./...` | pass (CI parity) |
| CLI reference conformance (the docs CI `usage`-line check) | pass |
| `lxm compile` for every manifest-bearing `docs/examples/` directory (CI gate, zero `CONFIG_WARN`) | pass |
| `lxm plan docs/examples/dev-station.yaml` / `sockets-demo.yaml` (CI gate) | pass |
| `lxm doctor --skip-remote docs/examples/` (CI gate) | pass |
| `mkdocs build --strict` (docs CI gate) | pass |
| `markdown-link-check` over all `docs/**/*.md` (docs CI gate) | pass |
| `lxm plan docs/examples/routing/` (real LXD) | `Checks: 1 static` + the intentional single-reflector warning; JSON `plan.checks[]` |
| `lxm verify docs/examples/routing/ --static-only` | pass (warn-only) |
| `lxm doctor` on this host | OVN now `[INFO]` + `[SKIP]` (no chassis) with no throwaway probe; KVM `[WARN] (permission denied)` + `usermod -aG kvm` hint |
| `lxm apply` post-create failure behaviour | unit-tested: a created object is reported as created-and-managed; missing cloud-init is a soft skip (real LXD image case) |
| `lxm image import/list`, `lxm ovs plan/status` | fake-driver/fake-runner covered; real single-node `plan`/`verify`/`doctor` paths exercised against the local LXD daemon |

**Not verifiable in this environment (recorded in the specs' "verified vs unverified" sections):**
a live multi-node Incus/LXD cluster for the two-phase network staging (the member-specific rejection
is reproduced by the mock — the sequence itself is the one verified in issue #20); a live OVS
datapath for the raw-OVS provider (CLI argv is asserted through the fake runner; OVS-SPEC §14 lists
the exact command shapes still to confirm on a real bridge); and a live FRR fabric for the BGP live
probes (JSON shapes are fixture-tested; reachability/path-MTU exec paths were exercised on a real
LXD container). Each gap is registered in [`TESTING.md`](TESTING.md) §2.1 with the gate that closes
it.

---

## I. Post-review follow-ups (PR #35 review by @tze-dev)

The PR review verified the branch against the live lab and raised four findings (F1–F4) "not
blocking merge". Each was reproduced and assessed independently rather than adopted as written;
three are fixed in the PR, one was partially rejected with a corrected design.

### F3 — static peer resolution can silently pass (accepted; fix differs from the suggestion)

**Reproduced.** A fabric whose manifests declare no addresses (`networks:` without `ipv4`, no
`router_id`) but whose peers are addressed by hand-configured fabric IPs produces **no checks at
all** — a real single-reflector SPOF goes unreported. Confirmed with a 3-node fixture before the fix.

**Assessment.** The *finding* is correct and important: a check that passes because it cannot
resolve a peer is worse than no check. The *suggested fix* ("also index `routing.peers[].address`
into `ipToName`") is not: a peer address belongs to the **remote** router, so indexing it under the
declaring instance would attribute the neighbour's address to the wrong node and corrupt every
topology rule that uses the map. It would also be circular — the mapping we need is exactly the
thing that is missing.

**Fixed differently:**
- new optional `routing.address` field: the instance's own peer-visible IPv4, used only for
  resolution (`routing.address` > `networks[].ipv4` > `routing.router_id`), never configured;
- a new static check `routing/unresolved-peer` warns for every unresolved **iBGP** peer, naming the
  address, the declaring instances, and the fix — so an unresolvable fabric can never pass
  silently (eBGP off-fleet peers are excluded by design);
- annotated reflectors (`role: reflector`) now participate in the single-reflector check under an
  opaque address identity when no instance declares them, so the SPOF is still reported; the
  partial-redundancy rule deliberately still requires resolved instance identities (it must name the
  missing reflector).

The reviewer's lab fabric can now be analysed either by adding `routing.address` to each instance or
by reading the new warning that says exactly that.

### F1 — OVS permission error lacked an operator hint (accepted)

Reproduced with a stand-in `ovs-vsctl` returning the daemon's `Permission denied`. The raw error was
correct but actionless. `RunnerError` now appends a hint for permission failures: run with
sufficient privileges, grant the user access to the OVS DB socket, or declare a privileged
`ovs.hosts` transport. Covered by unit tests; verified end-to-end with a fake `ovs-vsctl`.

### F2 — `ovs status` accepts `--hosts`, `ovs plan` did not (accepted)

Verified: `status` had the flag, `plan` read only `ovs.hosts` from manifests. `lxm ovs plan` now
accepts `--hosts NAME=TARGET` as an override of a declared host for one run (same NAME-key concept
as `status`), with malformed overrides exiting 2. The remaining asymmetry is intentional: `plan`
needs the manifest for the desired state, while `status` can run with no manifest at all. Both are
documented. Covered by a command integration test that asserts the override reaches the manager.

### F4 — `ovs.bridges[].member` "required in practice but not obvious" (partially accepted)

**Not accepted as stated:** `member` is not required. Omitting it targets the local host, which is
the correct and documented behaviour when lxm runs on the OVS node itself; making it required would
break that single-host shape. Marking it "required" in the field table would be wrong.

**Accepted part:** the documentation did not call out *when* it matters, and the resulting error
("ovs-vsctl not found on host local") did not say how to fix it. Fixed both:
- `OVS-SPEC.md` §3.2, `SPEC_MANIFEST.md` §3.15 and the manifest reference now state that `member`
  selects the owning node and that omission targets the machine lxm runs on, which is only correct
  on the OVS node;
- the missing-binary error now explains the local-host default and the `member`/`ovs.hosts` fix
  (local variant differs from the remote-host variant);
- the how-to shows the `lab: local` versus remote-node shapes and the `--hosts` override.

Neither the reviewer's live-lab verification nor the fixes changed the pre-existing assessment:
the raw-OVS apply path remains live-unverified in this environment (registered in TESTING.md §2.1).

---

# Batch 2 — issues #45–#48 (v1.9.2 → next release)

**Date:** 2026-12-10
**Scope:** all four issues filed against v1.9.2 (`35291fb`): #45 per-node vswitch scope, #46 host-route
management, #47 output correctness, #48 recipe/readiness visibility.
**Inputs:** the issue texts, an independent investigation pass per issue (findings reproduced with
unit/CLI probes and, where necessary, the Incus v7.3.0 daemon source), and the executable
kernel/iproute2 semantics experiments recorded below. This batch deliberately **challenges the
premises** of two issues before implementing anything; when a proposed mechanism is not
implementable, the record says so and ships the achievable equivalent.

Cross-cutting rule (unchanged): lxm only mutates state it can attribute to itself, and every new
check is an *assertion or a reported step* — never a silent success. A second rule added in this
batch: **no silent no-op**. If a declared object cannot be produced, plan/apply must say so
(exit 3/4) instead of reporting success.

---

## J. Issue #45 — cluster-wide vswitches make L3 segments unrepresentable

### J1. The reported problem is real; the proposed mechanism is not.

The reporter's diagnosis of the *failure mode* is correct and reproduced: `vswitches[]` are unioned
fleet-wide, staged as pending definitions on every cluster member, and committed with one targetless
create (`internal/provider/incus/driver.go`; `internal/plan/network.go`; documented in NETWORK-SPEC
§8.6). Every member therefore configures `ipv4.address` for every subnet and installs a connected
route; a member that owns no VM on a remote subnet still claims it locally, so cross-host traffic is
dropped while `apply` exits 0.

The proposed fix — `scope: member`, "created on the named member only" — is **not implementable**.
`incus network create <name> --target <member>` does not create a member-local network; it stages a
*pending definition* that accepts only member-specific keys (`parent`, `bridge.external_interfaces`,
`bgp.*.nexthop`, `tunnel.*`), and the network only becomes usable after a targetless create that
instantiates it on **every** member. A pending network cannot be attached to an instance, and
`ipv4.address` itself is a cluster-wide key, so a per-member gateway cannot be expressed through the
managed-network API at all. Evidence: Incus v7.3.0 `cmd/incusd/networks.go` (`networksPost` /
`networksPostCluster`: member-targeted POST only calls `CreatePendingNetwork`; the targetless path
notifies every node), Incus docs *How to create a network in a cluster*, and the repo's own mock
daemon (`internal/provider/incus/driver_test.go` encodes "Network not defined on nodes: <member>").
The issue's help transcript for #47 D3 is likewise not reproducible at HEAD.

### J2. What was shipped instead — a *home member* for a segment.

`vswitches[]` gains one optional field, exactly the authoring surface the issue asked for:

```yaml
vswitches:
  - name: l3-a
    ipv4: 10.99.11.1/24
    member: lab          # the segment is homed on cluster member "lab"
```

Because the Incus network object stays cluster-wide (daemon contract), lxm gives the segment a
**routing home**: on every *other* cluster member it installs a managed host route
`<subnet> via <home-member-underlay-address>` that replaces that member's connected route. The home
member keeps its connected route. This is precisely the reporter's manual
`ip route replace 10.99.13.0/24 via 10.30.1.107` fix, derived declaratively from the manifest, and it
removes the black hole (no member believes a remote segment is local any more).

- Home-address resolution: explicit `hosts[member]` ssh target, else the cluster member URL host
  (`https://10.30.1.107:8443` → `10.30.1.107`). Unresolvable → exit 3 with the explicit-route hint.
- The derived routes are ordinary managed route steps (`route_steps`, visible in plan/apply, with
  `derived: vswitch:<name>`), so they inherit the #46 drift/removal/ownership machinery — with the
  bound that removal cleanup requires the route plane to remain enabled for the affected members
  (see J3).
- Plan warns when a live instance on another member attaches a NIC to a member-homed segment.
- All other vswitch fields (policy, NAT, OVS driver, OVN type) keep their cluster-wide semantics; the
  new field only declares where the subnet's L3 home is. The duplicated gateway on non-home members
  is documented as an Incus-side artefact (the address exists but its route points home); instances
  must not be attached there, and plan warns if one is.
- The mechanism requires a clustered provider and the same host transport as #46; on non-clustered
  providers `member:` is rejected at plan time.

**Why not "declaration only" or a host-managed bridge.** A declaration-only field would not fix the
black hole (the issue's actual impact) and would make `vswitches:` lie about what lxm provisions;
host-managed bridges would have to replace the Incus network entirely (losing DHCP/ACLs and
duplicating half of Incus). The home-route model fixes the reported failure with the smallest
surface and reuses the #46 transport that is needed anyway.

### J3. Verification and interactions.

- Config/CUE/union: `member` is part of `vswitchEqual` (conflicting declarations cite both files);
  subnet-overlap rules are unchanged (two homes declaring the same CIDR remain an error — that is an
  L3 collision, not a per-host repeat).
- Plan: `NetworkStep.Member` is informational; the create/update/delete calls stay cluster-wide. The
  derived route steps run in the new route phase after the network phase, before instances.
- Removal: removing the vswitch declaration leaves the Incus network (unmanaged-by-omission, never
  deleted). Its derived managed routes become orphans and are removed by the orphan-route path
  **only while the route plane is enabled for the members that carry them**: every declared
  member-homed vswitch's **home member is part of the route-plane observation scope**, so the home
  side is observable even when `members:` is omitted (an explicit `members:` list that omits a home
  is exit 3), but if the last route source disappears (the
  whole `host_routes:` block removed, or the last member-homed vswitch removed with no block) the
  plane is disabled and the routes are left in place (unmanage-by-omission). Retiring them requires
  a plane-enabled declaration for one apply (`host_routes: {members: [...]}`); a removed *explicit*
  entry's cleanup likewise requires an explicit `members:` scope because the auto-scope shrinks with
  the declaration. See ROUTES-SPEC §4.5/§8.3.
- Deleting or replacing a derived override does **not** restore the connected route the kernel
  destroyed when the override was installed. A removed/re-homed segment therefore needs its Incus
  network re-created (or the route restored manually); removal is warned about, not silently
  repaired. Changing `member:` on an existing vswitch is detected as a stale-override transition
  and **fails the plan** with remediation instead of looping traffic.
- Not claimed: lxm does not make `incus network list` show the segment on one member only (it cannot),
  and it does not prevent an operator from attaching an instance on the wrong member (plan warns).
  It also does not restore destroyed connected routes, and it cannot distinguish two lxm fleets
  sharing one `proto` tag (see K2).

---

## K. Issue #46 — host-route management

### K1. Assessment.

Correct and unambiguous: without FIB entries the rebuilt topology cannot talk, and `apply` currently
has no way to install them. lxm *does* carry one route model today
(`ovs.bridges[].l3_ports[].routes[]`), but it is device-scoped (routes installed on an OVS internal
port) and therefore cannot express "remote subnet via the other host's underlay address"; it also
requires the OVS block and raw-OVS prerequisites. The issue's note is accepted: this is not a request
for a routing daemon, and the observation-only `routing:`/`assertions:` model is untouched.

### K2. Decision.

New fleet-scoped `host_routes:` block, with an explicit transport registry (`hosts:`), installed and
reconciled over the same local/ssh `Runner` contract as raw OVS (extracted to `internal/hostexec`
so both features share one implementation instead of copying it):

```yaml
hosts:
  lab: local
  node2: ssh://root@10.30.1.149
host_routes:
  proto: 88                  # reserved RTPROT tag marking lxm-owned routes (default 88)
  entries:
    - {member: lab,   destination: 10.99.13.0/24, via: 10.30.1.107}
    - {member: node2, destination: 10.99.11.0/24, via: 10.30.1.149}
```

**Ownership marker.** Kernel routes carry no `user.*` metadata. The FIB-native analogue is the
`rtm_protocol` tag: lxm reserves `proto 88` (configurable, fixed-meaning values rejected), enumerates
its own routes with `ip -j route show proto 88`, and never touches a route it cannot attribute.
Verified locally (iproute2 6.19.0): the numeric selector filters server-side, `proto` survives
`ip route replace`, and `ip route replace` replaces a connected `proto kernel` route for the same
prefix (the property #45 relies on). A foreign route on a declared destination is never overwritten:
identical intent ⇒ observation + warning; different intent ⇒ exit 3 unless the declaration sets
`override: true`, in which case the route is replaced by a **FIB-key-safe sequence** and the plan
says so: the managed route is added first when its `(destination, metric)` key does not collide with
an observed foreign route, and the foreign/connected route(s) are then deleted exactly, with
recorded rollback commands that re-add them if a later command fails; when the declared metric
collides with an observed FIB key, the action is exact delete-then-add with the same rollback.
(`ip route replace` alone is insufficient when metrics differ, and a blind `replace` would either
leave the foreign route winning or — after a failed add — destroy the working route first; both
were fixed in review, see N.1.)

**Plan/apply.** Additive `route_steps` on `lxm/plan/v1` (`create_route` / `update_route` /
`delete_route` / `check_route`), folded into the plan summary counts and rendered as a
`Host routes:` section. Apply executes the route phase after network steps and before instance
steps; a route failure aborts before any instance mutation (exit 3 config, exit 4 transport, with
actionable hints for permission/ssh/iproute2 failures). `ApplyReport` gains `route_results`; the
result envelope gains the additive `route_results` array. A plan containing route steps must never be
silently skipped by an executor that has no applier wired.

**Not claimed / limitations.** The transport is privileged (root locally or an ssh user that can run
`ip route`); lxm never injects `sudo` and never prompts (BatchMode). Routes are runtime FIB state:
they survive until reboot and are restored by the next `apply`, not written to networkd/netplan.
Default routes, multicast, policy tables and forwarding sysctl management are out of scope. The plan
now **probes and warns about** disabled forwarding: `net.ipv4.ip_forward` on every member with
routing work plus `/proc/sys/net/ipv6/conf/all/forwarding` for IPv6 work, including the home member
of a member-homed segment; unreadable `/proc` warns instead of failing. It never configures
sysctls or host firewalls, so a host with forwarding off still black-holes while `apply` exits 0 —
the warning is advisory, not a guarantee. **Single-fleet-per-proto-per-host:** the RTPROT tag has no
per-fleet identity, so two lxm fleets sharing one `proto` on a member delete each other's
undeclared routes; use a distinct tag per fleet (ROUTES-SPEC §4.4). Transport targets are explicit
`hosts:` entries, the provider's local-member identity (only for a local Unix-socket, untargeted
endpoint), `ovs.hosts`, or an ssh alias/hostname fallback — never derived from the Incus API URL,
which is an HTTPS endpoint. (The #45 home-underlay next hop may fall back to the member URL host
because it is a *routing* address, not a transport target, and `vswitches[].via` pins it when that
is wrong.) Whole-block removal unmanages the plane instead of deleting routes; destroyed connected
routes are not restored (see J3).

**Spec home:** new `ROUTES-SPEC.md` owns the feature; SPEC_MANIFEST gets the schema section,
ROUTING-SPEC gets an explicit carve-out (FIB routes ≠ routing intent), NETWORK-SPEC/OvsSPEC get
cross-references, SPEC_RESULT documents the additive envelope fields.

---

## L. Issue #47 — output correctness

### L1. Assessment.

All four defects were reproduced at HEAD, with one correction to the report: **`--target` exists**
(`cmd/lxm/root.go`, since v1.4.0) and is printed by `plan --help`. The reporter's three-line excerpt is
`grep 'Target'` (case-sensitive) rather than `grep -i target`; the flag's absence is a
misobservation. The *underlying* D3 complaint is still valid: the conflict error suggests `--target`
as the remedy for a fleet that legitimately spans members, but the flag is an invocation-wide
override — passing it would place every instance on one member. The message named a fix that does not
fix the problem (and, for a mixed fleet, is actively wrong), so it is reworded to state the
one-target-per-invocation constraint and the real workarounds (one directory per target, one
manifest at a time, or the deliberate override).

### L2. Decisions.

- **D1 (VM wording).** Human-facing shared messages now say **instance(s)**, matching VM-SPEC's
  unified instance model; type-aware wording is used only where the live type is fetched (readiness
  warnings say "virtual machine"/"container"). JSON keys remain `container` for v1 compatibility;
  additive `type` is emitted on list/status result items, and the status header prints
  `Instance:`/`Type:`. Rationale: neutral wording can never be wrong, type-aware wording cannot be
  wrong where the type is live, and neither risks lying about a dead-reckoned manifest default.
- **D2 (summary counts).** The headline counters now fold every executable plane (instances +
  network + raw OVS, and the new route plane). `to start`/`to stop` clauses appear only when
  non-zero so existing transcripts stay valid. The JSON envelope keeps the same seven summary keys
  (with corrected values) and gains additive `plan.summary_details` per-plane breakdowns. The OVS
  detail header reports `N change(s), M step(s)` so observations are not counted as changes. The
  apply headline becomes `Applied N change(s) across M instance(s); K unchanged`, never claims to
  have applied anything in a dry run, and counts distinct instances rather than manifests.
- **D3 (`--target`).** A typed fleet-conflict error replaces string-matching message checks; all
  four planes (target/remote/provider/project) get the same accurate message, and the conflict is
  uniformly `CONFIG_ERROR` (exit 3) in `plan`/`apply`/`diff`/`verify`.
- **D4 (warnings).** New persistent `--quiet-warnings` suppresses text-mode `Warning:` lines only
  (JSON `warnings` and exit codes are unchanged), and the never-delete warnings now name their real
  remedies: re-declare to re-adopt, `lxm vswitch gc` for orphaned managed ACLs, manual deletion for
  networks/OVS objects, or the quiet flag. Plan warnings are emitted in a deterministic sorted
  order; **apply** warnings are appended from concurrently executed instance steps in completion
  order and are **not** guaranteed byte-identical between runs, so the determinism guarantee is
  documented for the plan path only (review P2-8). Acknowledgment state/adopt-forget commands were
  considered and deferred:
  state on the control host would break fresh-clone reproducibility, and an unmanaged-object
  adoption command needs a separate ownership design.
- Nearby defects fixed in the same pass: dry-run "Applied" line, noop steps counted as applied,
  hidden `start`/`stop` in the headline, `lxm list --format json` dropping `TYPE`, deterministic
  plan-warning order (apply warnings are completion-ordered, see P2-8 above), duplicate OVS
  warnings in text output, manifest-count instead of instance-count in the apply line.

---

## M. Issue #48 — recipes invisible to plan, readiness gate

### M1. Assessment — the mechanism claim is wrong, the *experience* is right.

Reproduced before changing anything: content-hash state already exists
(`user.lxm.recipe.*.hash`, written by apply after each run). A second apply with unchanged scripts
executes **zero** recipes; R2's mechanism ("not in state, re-runs every apply") is false at HEAD.
What the reporter experienced is explainable and still a defect:

1. adding `recipes:` to an existing instance creates the first hash → the recipe legitimately runs on
   an otherwise `2 noop` apply, while the plan says nothing and the output line is unconditional;
2. R1 is true: plan never compares recipe digests, so adding/changing a recipe is invisible to
   `plan`/`diff`;
3. several real state defects made the model feel nonexistent: any one changed recipe re-runs **all**
   recipes of the instance; `recreate`/rebuild silently skips recipes even though plan says they must
   re-run (the rebuild preserves `user.*`); recipe order, group-level `run_as`, and removal are not
   tracked; stale hash keys are never pruned although the docs claim they are;
4. R3: readiness gates exist, but the cloud-init-missing branch returned early and skipped the
   exec/network fallback; the VM agent gate accepted `systemctl is-system-running` exit 1
   ("starting") as ready; `required: true` did not fail when nothing could actually be waited on;
5. R4 (inline recipes) is true but was explicitly marked minor — deferred (see M4).

### M2. Decisions — visibility and state model.

- Recipe digests are computed **at plan time** from the manifest + live instance config (the
  reconciler already reads manifest-relative files for cloud-init and recipe metadata, so this is
  consistent). `RecipeStep` becomes an explicit action (`run_recipe`/`noop_recipe`/
  `reorder_recipes`/`forget_recipe`) with `reason`, desired/stored digest and `changed`. The instance
  `Step.Action` is **not** changed for recipe-only drift (that would cause a spurious config PUT and
  misreport updates); the plan gets a separate `Recipes:` section and `summary_details.recipes_to_run`
  for CI. Plan fails (exit 3) on a missing/unreadable recipe file instead of silently diverging from
  apply.
- Apply remains hash-authoritative (it re-checks the live digest) but is now **per recipe**: only
  changed/new recipes run, order changes run all in the new order, recreate runs all regardless of
  stored digests (fixing the rebuild bug), stopped instances skip execution with a warning, and
  stale `user.lxm.recipe.*.hash` keys are deleted. A versioned digest (effective run-as included)
  keeps the legacy digest accepted during migration, so upgrading does not mass re-run recipes; the
  new digest is upgraded opportunistically without executing.
- Order is tracked as a separate `user.lxm.recipe.order` key; a missing key is "unknown baseline"
  (no reorder drift, no re-run on upgrade). Only a change in the **relative order of the keys
  present in both** the stored and declared sequences is reorder drift (a relative-order change
  re-runs every declared recipe in the new order); adding or removing a recipe is not, so it runs
  only the new recipe / forgets only the removed key and never re-runs survivors. The order key is
  written only when the reorder is **settled** — not after a stop-skip, interruption or failure —
  so a deferred reorder retries on the next apply.
- Retry semantics: a recipe selected to run but not completed (failure, interruption, deferred
  stopped-recreate skip) has its stored digest **cleared**, so the next plan sees `stored==""` and
  retries it as `run_recipe/new` without `--force`; completed recipes keep their v2 digests. A
  stopped instance skips execution with a warning and writes neither digest nor order key (the
  planned-stop wording is `… is not running after the planned stop; skipping N recipe(s)`).
- `rerun: always` (group-level, default `on_change`) is the explicit opt-out for genuinely imperative
  scripts; it re-runs on every apply and is visible as such in the plan.

### M3. Decisions — readiness.

The gate order is made explicit and fall-through: a missing cloud-init no longer returns early; it
warns (`cloud-init not installed on <type> %q; falling back to exec readiness`) and continues to the
exec and/or network gates. The fall-through does **not** re-enable an *implicit* `wait.network`: the
network gate is the default `60s` policy, but after a missing cloud-init it only runs when
`wait.network` was explicitly declared or `wait.exec` is declared — otherwise the create succeeds
with `no readiness gate available on <type> %q (no cloud-init; declare wait.exec to fail closed)`.
That is how issue #34 is preserved (an image without cloud-init must not fail an otherwise
successful create) while an explicit gate can still fail closed. A new `wait.exec` duration adds an
explicit exec-reachability poll that can fail closed (`required: true` ⇒ exit 7 when it times out).
The VM agent gate now requires boot completion (only `running`/`degraded`, not `starting`) instead
of mere agent reachability. A cloud-init **exec error** (the daemon could not run the probe, as
opposed to a missing binary) is `PROVIDER_ERROR`/exit 4 for both `required` values — `required`
governs gate timeouts, not provider exec failures. The whole wait gate is skipped on a pure no-op
step with no recipe work, so a converged apply is quiet; gates only probe a running guest.

### M4. Deferred: inline recipes (R4).

Inline `run:` bodies need coordinated changes to the strict authoring+resolved CUE schemas, the
migrator transforms, `remove:` matching (which is documented to match metadata names but currently
does not — a pre-existing defect), and a new hash identity for unnamed bodies. The issue itself marks
R4 minor and it interacts with the state model that is still settling in this batch, so it is
deferred to a follow-up; this record and the updated specs note the omission explicitly instead of
leaving it implicit.

---

## N. Verification record for batch 2

- Investigation reproduced every defect claim (and falsified two mechanisms) with executable probes
  before changes; the probes and reasoning are recorded in the report files referenced by the issue
  sections above.
- Kernel/iproute2 semantics used by #45/#46 were verified in an isolated network namespace on the
  analysis host (iproute2 6.19.0): numeric `proto` selectors, `ip route replace` replacing a
  connected `proto kernel` route, and the JSON shape of filtered route dumps.
- Incus network semantics were verified against the v7.3.0 daemon source and upstream cluster docs,
  and against the repo's own cluster mock (`internal/provider/incus/driver_test.go`).
- Unit/integration tests: `go test ./...` (including the new suite) is the gate for each change set;
  formatting/vet/lint are run in CI. Live two-member-cluster verification of the host-route phase is
  recorded as a manual pre-release gate (TESTING.md) because CI has no privileged multi-host
  cluster; the local-transport path is covered by a root-network-namespace E2E script.
- Documentation: every affected spec and docs page was updated in the same change set (schema,
  behaviour, outputs, examples) and the docs site build/compile gates are part of the acceptance
  evidence. Where a limitation cannot be removed (member-local networks; runtime FIB routes; no
  inline recipes yet), it is stated in the owning spec rather than left implicit.

### N.1 Independent review & correction log

Two independent adversarial reviewers ran four verification passes against the batch-2
implementation before it was accepted (artifacts: `.scratch/review/routes-review.md` for #45/#46 and
`.scratch/review/output-review.md` for #47/#48: initial review plus three re-verification rounds).
Each finding below was reproduced by the reviewer (CLI probes and/or a real kernel network
namespace) and then fixed with regression tests; the reviews also falsified several **claims made
in the original assessment**, which is why J2/J3/K2/L2/M2/M3 above were corrected.

A final verification round closed two residual gaps found while reviewing the fixes: the route-plane
observation scope now always includes the **home member of every declared member-homed vswitch**
(so re-home detection works without an explicit `members:` list, and an explicit list that omits a
home is exit 3), and **rollback failures are surfaced** in the returned apply error and in
`route_results[].error` instead of being dropped.

**P0/P1 classes found and fixed.**

| Class | Review finding | Resolution |
| :-- | :-- | :-- |
| IPv6/metric idempotency | An IPv6 destination never converged: the kernel assigns metric `1024` while the reconciler compared against `0`, so every plan reported drift and every apply flapped the route; IPv6 `override` was a silent no-op. | `metric` is an optional pin (family defaults accepted); `metric: 0` on IPv6 is rejected at config validation; IPv6 command forms and connected-route override tested (real kernel). |
| Override + metric silent success | `ip route replace` only replaces the same `(destination, metric)` FIB key, so an override with a different metric left the connected route winning while plan/apply reported success. | FIB-key-safe override: add-first at a non-colliding metric where possible, exact delete-then-add with rollback when the declared metric collides; post-apply verification fails (exit 4) if a foreign route survives. |
| Non-atomic override | The fix for the row above made a failed add destroy the pre-existing connected route with no rollback. | Multi-command actions carry rollback commands executed in reverse order on failure; a failed add now leaves the working route in place or restores it. |
| Orphan cleanup scope | Managed routes were only observed for members/families that still declared something, so removing the last declaration (or `member:`/a whole block) leaked routes while `apply` exited 0; re-homing could create a routing loop. | Observation is bounded but independent of the new declaration (both families; explicit `members:` or the declared/derived auto-scope incl. member-homed home members); `entries: []`/proto-only blocks enable cleanup; re-home is detected and fails the plan with remediation. |
| Local-identity provenance | The daemon's `ServerName` was assumed to be "the machine lxm runs on" even for remote endpoints and `--target`, which could install routes on the wrong host. | Provider exposes `IsLocalEndpoint`/`TargetNode`; local execution is only inferred for a local Unix-socket, untargeted endpoint (plus tight hostname fallbacks), otherwise an explicit transport is required. |
| Cluster-probe failure silently skipped derived routes | An online apply with member-homed vswitches could apply instance state while routing was absent. | Online plan/apply now hard-fails (exit 4) when cluster state cannot be read; only the offline (provider-less) preview degrades to a warning. |
| Forwarding precondition | No code checked forwarding although the assessment claimed a warning existed. | Plan probes `/proc/sys/net/ipv4/ip_forward` and IPv6 `conf/all/forwarding` on affected members and the home member of a homed segment; advisory warnings only. |
| Destructive gate / shared proto tag | `delete_route` bypassed the interactive confirmation gate, and cross-fleet tag sharing had no warning. | Route deletes join the destructive gate; orphan deletes warn that another lxm fleet using the same proto/host would be affected; the single-fleet-per-proto invariant is specified (ROUTES-SPEC §4.4). |
| Member-name grammar | Transport/route keys rejected real FQDN-style cluster member names (31 chars, no dots, letter start). | Key grammar widened to the cluster-member shape (`≤64`, dots, digit start); `ovs.hosts` keeps its legacy grammar. |
| Recipe add/reorder re-runs | Adding or removing one recipe re-ran every declared recipe (relative-order bug), a failed/interrupted recipe kept its old digest and was never retried, and the order key was written even when the reorder had not completed. | Relative-order-only reorder rule shared by plan and apply; selected-but-uncompleted recipes lose their digest (detached-context flush on interrupt); the order key is written only when settled and never on a stop-skip/failure. Add/remove runs/forgets only the affected recipe. |
| Readiness contract | The missing-cloud-init fall-through exposed images to the default network gate (weakening issue #34); the network gate missed the daemon's missing-binary exec-error form; the spec claimed a cloud-init exec error was governed by `required`. | Missing cloud-init skips the implicit network gate unless `wait.network`/`wait.exec` is declared (with the `no readiness gate available …` warning); missing `hostname` is detected in both forms and skips the gate; the cloud-init exec-error/exit-4 contract is documented. |

**Regression tests added** (all green, full suite race-clean): IPv6 create/update/override and metric
pin/collision (`internal/routes/*_test.go`); non-destructive failed override and rollback
(`execute_test.go`); bounded scope, home-member scope, orphan cleanup and re-home rejection
(`cmd/lxm/host_routes_integration_test.go`, `member_segments_test.go`); local-identity provenance and
exit-code/hint classification (`resolve_test.go`, command tests); forwarding warnings; relative-
order/add/remove/retry/order-settled/dry-run recipe semantics (`internal/apply/recipes_test.go`,
`readiness_test.go`, `internal/plan/recipes_test.go`); plus the real-kernel E2E gate
(`simulation/scripts/test-host-routes-e2e.sh`, stages documented in TESTING.md Pillar 10).

**Documented remaining limitations (explicitly not fixed).**

1. **Whole-block unmanage** — deleting the entire `host_routes:` block (or the last member-homed
   vswitch with no block) leaves managed routes in the FIB; retiring them needs a plane-enabled
   declaration for one apply (ROUTES-SPEC §4.5). This is deliberate (no hidden state).
2. **Destroyed connected routes are not restored** — deleting/replacing an override does not bring
   back the connected route the kernel destroyed; a re-home fails the plan with remediation, and a
   removed segment needs its network re-created (ROUTES-SPEC §8.3).
3. **Forwarding is advisory** — lxm warns about disabled forwarding and host firewalls; it never
   configures sysctls, so a misconfigured host can still black-hole while `apply` exits 0.
4. **Single fleet per proto per host** — the RTPROT tag has no fleet identity; two fleets sharing a
   tag on one member delete each other's undeclared routes (ROUTES-SPEC §4.4).
5. **No live multi-host cluster gate for derived `member:` routes** — derivation/re-home logic is
   covered by tests, the route plane by a real-kernel single-host gate, but crossing real members is
   a manual pre-release gate (TESTING.md §2.1). This record does **not** claim live cluster
   verification of that path.


---

## O. Post-PR verification follow-up

### #51 — `hosts: {member: local}` silently targeted the wrong host

Found by the reporter while exercising PR #49 on a live two-member cluster from a non-member host.
`local` is a *transport primitive* ("run on the machine lxm is running on"), not a cluster
identity, so declaring `hosts: {lab: local}` on a workstation silently observed and would have
mutated the workstation FIB while reporting member `lab`. The feature permits running lxm from any
machine (all transports `ssh://`), so this was easy to hit with the shipped examples.

**Fix.** Explicitly declared `local` transports are now identity-checked before observation:
the provider endpoint must be a host-local Unix socket, no `--target` may be set, and (when
clustered) `LocalMemberName()` must equal the declared member. Failures are `CONFIG_ERROR` (exit 3)
naming both identities and the `ssh://` remedy; the same check covers a `local` target coming from
`ovs.hosts:`. A provider-less offline plan cannot verify identity, so it warns that `apply` will
verify (it cannot mutate anything); apply always has a provider. Regression tests cover remote
endpoints, `--target`, wrong-member, unknown local identity, standalone local daemons, offline
plans, and the exact issue-#51 CLI scenario (`cmd/lxm/hosts_local_identity_test.go`,
`internal/routes/resolve_test.go`). ROUTES-SPEC §3.4, SPEC_MANIFEST §3.17.1,
`docs/reference/manifest.md`, the host-routes how-to/troubleshooting and the l3-segments example
were updated. Verified with `go test ./...`, `go test -race ./...` and the full lint/vet/docs gates;
live-cluster verification remains the reporter's manual gate.

---

## P. Open-issue assessment — #53, #54 (2026-12-15)

**Status: implemented in branch `fix/open-issues-53-54` (PR pending). The assessment below is the
record that drove the implementation; see §P.6 for the shipped decisions and deviations.**
**Scope:** the full tracker at v1.10.0 (`8d70f07`): 29 issues total, **two open** (`#53`, `#54`),
everything else closed. `#50` was re-checked: the reporter closed it after live verification that
1.10.0 now completes create and override host-route work in a single apply. No other open issue
needs triage.

### P.1 Cross-cutting finding

Both open issues are the same class: **a surface assumes the lxm process is co-located with the
substrate member.** 1.10.0 removed that assumption for host routes only (general `hosts:` transport
registry + verified `local` identity, #46/#51). Mount-source validation (#53) and the result
envelope's missing addresses (#54) are the next two instances. A useful design principle for the
next batch — and a line worth adding to ARCHITECTURE/README — is:

> Anything that depends on a member host must be resolved through the provider, through a declared
> `hosts:` transport, or explicitly marked *unverified* in plan output; it must never be silently
> validated against the machine running lxm.

### P.2 #53 — mount source is validated on the host running lxm

**Verdict: confirmed, real, high priority (P1).** Reproduced at 1.10.0 with a manifest that declares
`target: lab` and a mount source that exists on member `lab` but not locally: `plan` exits 3 with
`mount 0: source path ... does not exist on host` before any provider call. This matches the
reporter's experience from a non-member controller.

**Root cause.** `Config.Validate` performs `os.Stat` on every mount source
(`internal/config/config.go:723`, existence check at `:739-751`), and every command calls it at
manifest-load time — i.e. *before* `resolveFleetService` decides which daemon/member the invocation
targets (`cmd/lxm/commands.go:88` apply, `:366` plan, `:580` diff, `:919` script; also
`ovs.go:285`, `verify.go:66`). The check therefore tests the lxm machine, not the member whose
filesystem the mount source is on.

**Why it matters.** `target:` (and `--target`) is an invocation-wide provider/member selector, not
per-instance placement (`SPEC_MANIFEST.md` §3.5; `docs/reference/cli.md#fleet-targeting-is-one-target-per-invocation`),
so a mount `source:` is member-relative for that invocation. A central controller/CI driver is never
co-located with the substrate; today any mount-bearing manifest is unusable there. The workaround
(run lxm on the member that holds the source) defeats cluster-wide orchestration and breaks when the
source is on another member. The documentation currently says only "the host"
(`docs/reference/manifest.md:406`, `docs/howto/mount-host-dirs.md:114-119`), which hides the
ambiguity. It also matters for lxm running on one member with `target:` set to another: the local
path check may pass against the wrong machine.

**Options and assessment.**

| Option | What it does | Assessment |
| :-- | :-- | :-- |
| **A. Placement-aware validation (recommended first step)** | Move host-path existence out of `Config.Validate` into a post-provider-resolution validation pass. Validate locally only when placement is *provably* local: provider endpoint is a host-local Unix socket, and the invocation is untargeted or its target equals `LocalMemberName()`. Otherwise skip the stat and emit a plan warning naming the member/placement and the unverified mount. Structural rules (absolute path, clean destination, duplicate paths) stay in `Config.Validate`; `lxm compile` remains structural/offline. | Unblocks every remote/cluster user immediately, keeps strict checks for local deployments, no new required configuration. Medium change, low risk. Needs careful command-by-command behavior (plan/apply/diff/script; offline vs online) and test updates. |
| **B. Optional member-side preflight over `hosts:`** | When the target member is explicit and a transport exists (`hosts[target]` or `ovs.hosts` fallback), run `test -e`/`stat` through `internal/hostexec` before planning, like the route plane runs `ip route`; otherwise fall back to A's warning. | Makes remote errors precise for clusters that already declare transports, and reuses proven machinery. Medium effort; adds an external command to plan, requires key auth and perms; must remain **optional** (mounts must not start requiring `hosts:`). Better as a follow-up, not the unblocking fix. |
| **C. Member-qualified source syntax** (`source: lab:/path`, `mounts[].member`) | Encodes the member in the mount declaration. | Rejected/deferred: conflicts with the invocation-wide target model, does not help scheduler-chosen placement (see below), and is schema churn for a problem the provider/transport already knows how to answer. |
| **D. Message-only fix** | Keep the local stat, explain in the error that it is checked on the lxm machine. | Insufficient: the reporter is still blocked; only acceptable as a stopgap alongside A. |

**Critical edge case to decide in A.** On a clustered provider with **no target** (`target:` omitted
and no `--target`), placement is chosen by the Incus scheduler at create time; lxm cannot know the
member in advance. The only honest behavior is to skip the local existence check and warn that the
path cannot be pre-validated for a scheduler-placed instance (the provider still validates on create
and lxm must surface that error). This is also why option C does not solve the general case.

Other details the implementation must settle:

* `~` expansion currently expands against the **lxm host's** home (`validateCommon`); for a
  member-relative source this is wrong off-member. Either expand against the member (requires B) or
  reject `~`/warn when placement is not provably local; document the rule.
* Keep the same check for local deployments: a local daemon, untargeted invocation must still fail
  early for a missing path (this is a useful safety property and protects existing users).
* Offline `plan` (no provider) cannot know placement: skip with a warning; `apply` always has a
  provider and must verify.
* If validation is skipped and the provider later rejects the mount, the create error should name
  the mount, source path and target member (wrap/annotate the provider error) — otherwise the
  operator gets a raw daemon message, which is the failure the issue is about.
* `Config.Validate` is used by tests and internal callers that expect the existence error; those
  tests must move to the new validation phase. `lxm compile` should not require source paths from
  the current machine (it is a manifest-format tool).

**Acceptance criteria for #53.** From a non-member host with a remote provider and `target: lab`,
`plan` succeeds for a manifest whose mount source exists on `lab` (and prints an "unverified mount"
warning only when it cannot be checked); from a local untargeted daemon the strict early failure is
preserved; `~` semantics are documented and consistent; docs/spec (`SPEC_MANIFEST` §4,
`docs/reference/manifest.md`, the mount how-to) state exactly which machine is checked.

**Effort/risk:** A ≈ ½–1 day with tests; B ≈ +½–1 day. Main risk is weakening local validation or
misclassifying placement; the provider identity methods (`IsLocalEndpoint`, `TargetNode`,
`LocalMemberName`, `internal/provider/driver.go:75-110`) now make the classification reliable.

### P.3 #54 — addresses are missing from the list/describe result envelope

**Verdict: confirmed; valid, small, additive feature (P2).** Reproduced at 1.10.0: the text
`lxm list` shows an `IP` column (`10.208.0.10`, multiple addresses comma-joined), while
`lxm list --format json` result objects carry only `container/type/action/changed/ok` (+
ports/sockets when present). `lxm status --format json` also lacks addresses; its text output uses a
single `GetIP` value.

**Root cause.** The inventory already has the data and throws most of it away: `GetInventory` reads
`full.State.Network` from `ListInstances` (full recursion) but flattens each address to an IPv4
string in `fleet.InstanceStatus.IPs`, discarding the interface (the map key), netmask, scope and all
IPv6 entries (`internal/fleet/inventory.go:119-127`). The result-envelope `ResultItem` has no address
field (`internal/output/envelope.go`), and the list/status commands never copy addresses into it
(`cmd/lxm/commands.go:684-691`, `:758-766`). `status` cannot reuse the inventory: `GetInstance`
does not fetch runtime state (`incus/driver.go:136-142`); its text path calls `GetIP`, which returns
the first global IPv4 in **map-iteration order** (`common.ExtractIPv4`), so even the single address
is nondeterministic with multiple NICs.

**Design assessment.** The proposal is right and cheap. Recommended shape:

* Add an additive `addresses` array to `ResultItem` (`lxm/result/v1`; no schema bump),
  element `{family, address, prefix, interface, scope}` (optionally `netmask` raw; not needed — the
  API contract can expose `prefix` only). Keep field names stable and document them in
  `SPEC_RESULT.md`.
* Populate for **list** from `InstanceStatus` (extend `InstanceStatus` with a structured address
  list; derive the existing text IP column from it so text/JSON cannot disagree).
* Populate for **status** either by adding a provider `GetInstanceAddresses(ctx, name)` that uses
  `GetInstanceState` (cleanest; small interface extension, fake updated) or by a one-off
  `ListInstances` lookup (wasteful, avoid). This also gives `status --format json` parity.
* Include non-loopback `inet` and `inet6` addresses with their scope; keep link-local entries but
  mark `scope: link` so consumers can filter (the issue's example does this). Omit loopback
  (`lo`, `127.0.0.0/8`, `::1`). Preserve empty/omitted when an instance is stopped or has no state.
* Deterministic ordering: interface, family (`inet` before `inet6`), scope rank (global before
  site/link/host), then address. This also fixes the current nondeterministic status IP.
* Text behavior: derive the existing `IP` column/first address from the same list. Prefer global
  IPv4 for the single-value `status` line (the current `GetIP` intent); list keeps showing the
  IPv4 set, with IPv6 available in JSON. Document the text filter so "same source" does not imply the
  text must print every address.
* Scope: list + status only (the issue's create → address → act path); do not add addresses to
  apply results in this change (they may be stale, and other consumers do not need it).

**Acceptance criteria.** `lxm list --format json` and `lxm status <name> --format json` contain the
array; a multi-NIC instance exposes interface/scope/family/prefix correctly; IPv6 and link-local are
represented and filterable; text list/status keep working and derive from the same data; empty state
omits the field; deterministic output; `go test ./...`, CLI JSON tests and docs/spec gates pass.

**Effort/risk:** small (≈ ½ day with tests). Risk is limited to the provider-interface extension
(status) and prefix conversion from the daemon's netmask strings; both are testable with the fake
driver.

### P.4 Prioritisation and suggested sequencing

1. **#53 first** — it is a functional blocker for the normal control-plane deployment shape
   (P1); option A is the unblocking fix, option B a valuable enhancement.
2. **#54 second** — small, additive, unblocks the `describe`/`exec` consumer path (P2); independent
   of #53 but naturally batched with it as "remote-control-plane" ergonomics.
3. Both need spec/doc updates (`SPEC_MANIFEST` §4 mounts; `SPEC_RESULT`/CLI list-status; mount
   how-to; results reference) and regression tests. Neither requires a config schema break; both are
   additive/behavioural fixes suitable for a 1.11.0 release (feat/fix mix).

### P.5 Open questions to lock before implementing

* For untargeted clustered placements, is a plan warning/skip acceptable, or should lxm fail with
  "cannot verify mount source; add target: or run locally"? (Recommend warning + provider error
  propagation; failing would preserve old co-location assumption.)
* Should mount-source verification use the general `hosts:` transport (B) by default when declared,
  or only opt-in? (Recommend automatic when the target is explicit and a transport exists, with a
  warning fallback; never require it.)
* `~` semantics for member-relative mounts (expand on member vs reject off-member).
* Address output: include IPv6 link-local by default (filterable by scope) — yes; include
  `netmask` raw in addition to `prefix` — no; include loopback — no.
* Whether to add `addresses` to `apply` results later (deferred).

### P.6 Implementation record (branch `fix/open-issues-53-54`)

**#53 — placement-aware mount validation.**
- `Config.Validate` no longer stats mount sources; it keeps the structural rules (absolute source,
  clean destination, required fields). A new `Config.ValidateMountSources(check)` applies the
  existence check only to a caller-chosen placement host.
- `cmd/lxm/mount_validation.go` decides placement once per invocation: validate locally for a
  host-local daemon that is standalone/untargeted, or for a **targeted** invocation whose target
  equals the local daemon's own member identity (asked through an untargeted `UseTarget("")` probe
  — never from the targeted connection's member name, the #46/#51 provenance trap). Remote endpoints,
  a target on another member, a clustered scheduler-placed invocation, and offline plans skip the
  stat with an explicit warning. The placement probe runs only when a selected manifest actually has
  mounts.
- `plan`/`apply`/`diff` validate the **selected** instance manifests after provider resolution and
  add unverified-mount warnings to plan/report/envelope warnings; apply failure paths print the
  deferred warnings before the error, and create/update/recreate failures on a step carrying
  `mount<N>` host mounts are annotated with the member-relative contract and source paths.
  `status: absent` instances skip the check (deletion must work from anywhere); `lxm compile`,
  `verify` and `ovs` perform structural validation only. A local missing source remains
  `CONFIG_ERROR` exit 3 with the message
  `mount N: source path ... does not exist on the placement host`.
- Tilde (`~`) expansion is unchanged at load time (documented), but a `SourceTilde` marker turns the
  remote-placement warning into a specific "expanded on the machine running lxm; use a
  member-absolute path" hint.

**#54 — structured addresses in the result envelope.**
- `provider.InstanceService` gains `GetInstanceAddresses(ctx, name)`; Incus/LXD implement it from
  `GetInstanceState` and the fake driver from its enriched state.
- New `provider.InstanceAddress` (`family`, `address`, `prefix?`, `interface?`, `scope?`);
  `common.ExtractAddresses` flattens daemon network state deterministically (interface, family,
  global-before-link scope, address), filters loopback and derives the prefix from the reported
  netmask. `common.PrimaryIPv4` is the single-value text helper used by status (global first,
  then any IPv4); `ExtractIPv4` keeps its historical global-only contract for SSH/run targets.
- `fleet.InstanceStatus` carries the structured list and derives the legacy `IPs` from it;
  `list`/`status` map it to the additive `results[].addresses[]` field (`lxm/result/v1`, no schema
  bump). The list `IP` column remains IPv4-only; the status `IP Address:` line is the primary IPv4
  from the same list. A status state-read failure is a warning and leaves the array empty instead of
  failing the whole status command.
- Specs/docs updated: `SPEC_MANIFEST` §4.2, `SPEC_RESULT`, `SPEC_CLI`, `docs/reference/manifest.md`,
  `cli.md`, `results-and-exit-codes.md`, the mount how-to, and troubleshooting.

**Independent review.** Both changes were reviewed by fresh, independent adversarial reviewers over
three rounds (initial review, fix verification, final verification). Round-1 P0/P1 findings were
fixed with regression tests: the Incus/LXD netmask field is a decimal CIDR prefix (not a dotted
mask), status address-read failures must not fabricate a plan, `ExtractIPv4`'s global-only contract,
targeted-driver identity provenance, deferred warnings on apply failure, and error annotations for
provider-rejected mounts. Final round: **both reviewers returned SHIP/consensus with no remaining
P0/P1/P2** (only cosmetic P3s, fixed). Evidence: `.scratch/review-53-54/{mount,address}-review.md`.

---

## Q. Open-issue assessment — #59, #60 (2026-12-20)

Both issues are feature requests from the same operator and are verified against **1.11.0**
(`7c538a2`). They are independent but share the mount/device surface: #59 asks for a manifest
surface lxm lacks, #60 asks lxm to use the surface it has as a security boundary.

**#59 — device passthrough (`unix-char`).** Reproduced by inspection: `Config` has `config:`,
`mounts:`, `limits:`, `networks:`, `disks:`, `ports:`, `sockets:` but no `devices:`; the v2 CUE
authoring schema rejects `devices:` as an unknown key. `config.raw.lxc` is not a workaround because
a bind-mounted device node carries host-root ownership and is unusable in an unprivileged
container; only the provider's `unix-char` device performs the ownership shift. `/dev/kvm` is the
motivating case (Android build unit); `/dev/fuse` and serial devices are the same shape.

**#60 — mount scope.** Reproduced on 1.11.0: `groups: [acme]` plus
`mounts: [{source: /srv/clients/beta/secrets, ...}]` plans cleanly; the only warning is #53's
unrelated "source not validated" notice. Two instances mounting the same source read-write also
plan silently. lxm sees the whole mount graph but does not use it as an admission boundary.

### Q.1 #59 — design options

| Option | Assessment |
| :-- | :-- |
| A. Fully generic `devices:` map pass-through (any provider type, arbitrary config map) | Maximum future coverage, but lxm would own an open-ended provider vocabulary, be unable to offer a closed schema, and make plan diff/ownership rules type-agnostic and under-specified. |
| B. Typed `devices:` list for the two Unix device types (`unix-char`, `unix-block`) with the provider's documented fields | **Recommended.** Covers the actual gap (`/dev/kvm`, `/dev/fuse`, serial); closed schema; common shape; the same machinery can grow `gpu`/`pci`/`usb` later under explicit types. |
| C. Document `raw.lxc` only | Rejected by the issue's evidence (ownership/permission failure); not a fix. |
| D. A host-device registry with scopes | Over-engineered for this issue; no provider object to reconcile beyond the instance device map. |

**Shipped design (B).**

```yaml
devices:
  - name: kvm                 # required, stable identity, max 31 [a-z0-9-]
    type: unix-char           # unix-char | unix-block
    path: /dev/kvm            # required container path
    source: /dev/kvm          # optional host path; defaults to path
    mode: "0666"              # optional provider mode string
    uid: 0                    # optional
    gid: 0                    # optional
    required: true            # optional
```

* **Ownership.** Provider device keys are `device-<name>`. The prefix is reserved for lxm (the
  same discipline as `mount*`, `disk-*`, `proxy-*`, `socket-*`), so remove/retire is safe and
  idempotent; a foreign device using the reserved prefix is documented as unsupported. Desired
  devices are rebuilt from the manifest on create and update; foreign non-`device-` devices are
  preserved verbatim.
* **Lifecycle.** Devices diff in place (`devices[<name>]`) and an update is a normal PUT, never a
  recreate. Removing a device from the manifest removes the `device-<name>` key from the PUT,
  which is how Incus/LXD deletes it. A test pins the update-not-recreate behaviour.
* **Validation split.** Local checks are structural only (name, type enum, absolute non-root
  `path`/`source`, mode/uid/gid shape). Whether the host node exists, is the right kind, and can be
  passed through is provider/member state; the provider rejects it at create/update, matching
  #53's placement rule. No `os.Stat` is performed.
* **Inheritance.** Name-identity merge within an include chain (including `replace.devices` and
  `remove.devices`), mirroring `disks:`/`ports:`/`sockets:`.
* **Out of scope (documented).** `gpu`, `pci`, `usb`, `unix-hotplug`, `proxy`, and `disk` as raw
  device types; `proxy`/port publishing already has `ports:`, data disks have `disks:`. Future
  types require a schema addition rather than an escape hatch.

### Q.2 #60 — design options

| Option | Assessment |
| :-- | :-- |
| A. Fleet-scoped `volumes:` registry with `scope:` and instance `mounts: [{volume: ..., path: ...}]` | **Recommended.** Implements the issue's main proposal; removes copy-paste, attaches policy once, and gives a natural place for future owner/mode constraints. |
| B. `mount_root:` prefix only | Simpler, but a single root cannot express several tenants; it also breaks existing absolute-source manifests unless declared, and does not name the policy. Could be a follow-up convenience, not the primary fix. |
| C. Hard-code `/srv/clients/<group>` | Too opinionated for a general tool; rejected. |
| D. Require every mount to use a volume reference | Breaks all existing manifests and the literal-source examples; not required to close the leak for registered tenant roots. |

**Shipped design (A), with the literal-source guard and shared-writable warning.**

```yaml
volumes:                         # fleet-scoped (typically in an included _base.yaml)
  acme-secrets:
    source: /srv/clients/acme/secrets
    readonly: true
    scope: acme                  # optional; empty = shared/unrestricted
  acme-work:
    source: /srv/clients/acme/workspace
    shift: true
    scope: acme

# instance
groups: [acme]
mounts:
  - {volume: acme-secrets, path: /run/secrets}
  - {volume: acme-work,    path: /work}
```

* **Resolution.** A volume mount object is `{volume, path}` only; source/readonly/recursive/shift
  come from the registry (policy attaches once). The loader resolves it into the ordinary resolved
  `Mount` after merge, so the rest of plan/apply/diff/standalone behavior is unchanged. `volume:`
  and `source:` are mutually exclusive.
* **Scope rule.** An instance may use a scoped volume only when its `groups:` contains the
  volume's `scope`; otherwise config validation fails (exit 3) with an error naming the instance,
  its groups, the volume and the scope. Unscoped volumes are shared. Scope does not imply OS
  isolation — it is an admission constraint on lxm's mount graph.
* **Literal-mount guard.** For registered scoped volumes, a literal `source:` equal to or under a
  scoped volume's source is also checked against the instance's groups. This closes the exact
  cross-tenant typo in the report even if an operator keeps a literal mount, instead of requiring
  a flag day. Literal mounts outside all registered scoped roots remain allowed (backward
  compatible, documented limitation).
* **Inheritance.** Volumes merge key-wise within an include chain (overlay wins) and support
  `remove.volumes`; mounts keep their existing concat/replace/remove semantics. Fleet-wide
  duplicate definitions with the same name but different policy are rejected (`ValidateFleetVolumes`).
* **Shared writable source warning.** Across the selected instance manifests, a source mounted
  read-write by two or more distinct instances produces a deterministic plan/apply warning
  (`instances a, b mount "…" read-write; concurrent writes are not coordinated by the
  filesystem`). Read-only sharing is deliberately not warned. This is advisory, never an error.
* **Out of scope.** Filesystem-level isolation/quota, ownership (`uid/gid`) policy, per-volume
  `mode`, and dynamic volume creation. The registry is policy metadata only; lxm still treats the
  source as a member-local host path (#53 rules apply).

### Q.3 Implementation file map and acceptance criteria

| Area | Change |
| :-- | :-- |
| Schema | `internal/config/schemas/v2.cue`: authoring/resolved `devices`, `volumes`, `config`, volume-mount union, `remove`/`replace` entries, device/volume grammar. |
| Config | `internal/config/config.go`: `Config.Devices`/`Volumes`/`Config` (passthrough), `Mount.Volume`, merge/remove/replace, validation/resolution; new `internal/config/{devices,volumes,instance_config}.go`; `ValidatePostMerge` volume resolution + scope; `validateCommon` device/volume/config structural checks; tilde expansion for volume sources; `SourceTilde` propagation. |
| Plan | `internal/plan/devices.go` + `internal/plan/instance_config.go`: desired device/config build, live scan, ownership prefix/marker, equality/diff; hook into `buildInstancesPost`/`buildInstancePut`/`computeDiffs`. |
| Commands | plan/apply append `SharedWritableMountWarnings(selectedConfigs)` and fleet volume conflict validation; selector/filter semantics respected. |
| Docs/specs | `SPEC_MANIFEST.md` §3.18/§3.19/§3.20, `docs/reference/manifest.md`, `SPEC_CLI.md` + `docs/reference/cli.md` plan/apply/diff, mount how-to, troubleshooting, new docs examples, `README`, `TESTING.md`; assessment implementation record. |
| Tests | Device create/update/retire/in-place/idempotence/foreign preservation/prefix collision/inheritance/schema; volume resolution/scope pass+fail/unknown/mutual-exclusion/literal-root guard/shared-writable warning/readonly no-warning/inheritance/compile; CLI plan/apply JSON+text warnings and exit codes; docs CI gates. |

Acceptance criteria:
1. The #59 manifest (`devices: [{name: kvm, type: unix-char, path: /dev/kvm}]`) creates the device
   on create, updates it in place on change, and removes it when deleted; re-plan is idempotent;
   a second apply makes no change; existing foreign devices survive.
2. The #60 repro fails at config validation when `groups: [acme]` mounts a source under a
   volume scoped to `beta`; a matching `acme` volume resolves and applies; unknown volume names,
   scope mismatches, both source+volume, and shared writable sources behave as specified.
3. No `/dev/kvm` or host-path stat happens on the lxm machine (#53 rule); provider remains the
   authority for device existence/type.
4. Docs describe exactly what is and is not enforced (including literal mounts outside registered
   scoped roots), with examples and exit codes.
5. All local gates pass: gofmt, vet, golangci-lint, `go test ./...`, `go test -race ./...`, docs
   usage/compile/plan/doctor, `mkdocs --strict`, link check.
6. Independent adversarial reviewers reach consensus after the fix loop; implementation record in
   §Q.5.

### Q.4 Open questions resolved before implementation

* **Premise correction:** the issue's `config: {security.nesting: "true"}` line is *not* actually
  expressible in the v2 schema today (CUE rejects the unknown `config` key). Because the motivating
  Android/KVM workload depends on it, this batch also ships a minimal, ownership-marked `config:`
  provider-config passthrough: declared keys are diffed as `config[<key>]`, tracked in
  `user.lxm.config.keys`, and lxm-managed/reserved keys (`user.lxm.*`, `volatile.*`, `image.*`,
  limits/boot/cloud-init keys) are rejected exit 3. This also corrects the issue's environment
  claim without broadening to arbitrary provider device types.
* Device name prefix: `device-<name>` (reserved); manifest `name` is logical identity.
* Device types in scope: `unix-char`, `unix-block`; anything else is a schema error.
* Volume `scope:` is a single group name; multiple groups on the instance are allowed and any match
  satisfies it. Empty scope = shared.
* Volume mount objects may not override `readonly`/`shift`/`recursive`; policy attaches once.
  (Future additive fields can relax this deliberately.)
* Volume registry is resolved within the manifest's include tree (the established fleet-scoped
  inheritance pattern); a volume declared in an unrelated sibling file is not visible. Docs show
  the base-include idiom.
* Shared-writable warning uses the **selected** manifests (respects `--name`/group filters);
  fleet-wide volume conflicts use the full loaded set, like ports/sockets.
* `lxm compile` keeps structural CUE validation and may preserve volume references/includes; the
  loader resolves them on the next load (documented, same as include behavior).

### Q.5 Implementation and review record (branch `feat/issues-59-60`)

**Shipped surface.**

* `devices:` (`unix-char`/`unix-block`) with name/type/path/source/mode/uid/gid/required,
  `device-<name>` provider keys, in-place create/update/remove, `remove.devices`,
  `replace.devices`, name-identity include merging, plan `devices[<name>]` diffs, and
  idempotence on the provider's `required` default (true). VM instances and duplicate
  device paths / device-vs-mount destination collisions are rejected locally; host-node
  existence/type stays provider/member state.
* `config:` explicit provider-config passthrough (the #59 enabler): ownership marker
  `user.lxm.config.keys`, `config[<key>]` diffs, adoption claim (`config[<key>].owned`),
  reserved lxm/provider keys (including VM boot keys) and empty values rejected, safe
  removal only of marker-listed keys, and a non-v2 fail-closed migration hint.
* `volumes:` fleet-scoped registry (source/readonly/recursive/shift/scope), volume-reference
  mounts `{volume, path}`, scope-vs-`groups:` admission with exit 3, literal-source guard
  (include tree + loaded-fleet scoped roots), ambiguous same-source/different-scope rejection,
  fleet-name conflict detection, deterministic shared read-write warning, key-wise inheritance
  + `remove.volumes`, and `status: absent` deletion bypass (like #53).
* Specs/docs/examples/tests: `SPEC_MANIFEST` §3.8/§3.18/§3.19/§3.20, `SPEC_CLI`, reference
  manifest/CLI pages, troubleshooting, README, TESTING matrix, new examples
  (`devices-demo.yaml`, `_volumes-base.yaml`/`volumes-demo.yaml`) and the docs CI base-compile
  gate.

**Review loop.**

* Round 1 (two independent reviewers): P1s — `required` default was false; include-time volume
  scope enforcement broke base/leaf inheritance; volume resolution was non-idempotent; v1
  manifests silently dropped `volumes:`/`devices:`/`config:`; literal guard was include-tree-only.
  Also P2s around empty config values, VM boot keys, config adoption, text/JSON device diffs,
  VM/device-path validation, root-path containment, and deterministic ordering.
* Round 2: all P1s closed and independently re-probed; remaining P2s (pointer/JSON rendering,
  device/mount path collision, ambiguous source scopes, `status: absent` blocked by scope)
  fixed with regression tests; docs updated for registry visibility, trust boundary and deletion.
* Round 3: both reviewers confirm the fixes; final verdict **SHIP/CONSENSUS, no remaining
  P0/P1**. Reviewer evidence includes a live LXD 5.21.11 run of the exact #59 manifest:
  create with `/dev/kvm` and ownership shift, `required` toggles, config adoption, in-place
  add/change/remove with a constant PID, and no-drift re-plans; throwaway instance deleted.
* Local gates: `gofmt`, `go vet`, golangci-lint v2.13.2, `go test ./...`, `go test -race ./...`,
  docs CLI-usage/compile/plan/doctor gates, `mkdocs --strict`, markdown link check.

**Known limitations / follow-ups.**

* Scope enforcement requires a declared scoped `volumes:` registry. A fleet with no scoped
  volume has no tenant-root information; literal mounts outside registered roots remain allowed
  (documented, not silent). `_`-prefixed bases are visible to a leaf only through `include:`;
  the loaded-fleet union covers non-`_` manifests. Registry definitions are trust anchors: a
  leaf can declare a differently named volume for an arbitrary member path, so manifest
  authorship must be trusted.
* No live Incus guest or VM `/dev/kvm` gate and no committed device E2E script in this
  environment; unit/fake plan/apply plus the reviewer's live LXD container run cover the
  create/update/remove semantics. `lxm compile` preserves volume references/includes; the
  loader resolves them on the next load.

---

## R. Issue #63 — shadowed mount destinations under container-managed tmpfs (2026-12-20)

**Report.** A mount at a natural credential path such as `/run/secrets` is configured correctly by lxm
(`incus config show` shows the device, the source exists, readonly/shift intact), `apply` exits 0, the
container starts — but the container init later mounts a fresh `tmpfs` on `/run`, shadowing the bind
mount. `/proc/mounts` still lists the bind mount, so every diagnostic surface looks healthy while the
path is gone. The reporter saw silent credential loss with `/run/secrets`; switching to `/opt/secrets`
fixed it.

**Root cause.** lxm sees the container path at plan time but treats it only as a path; it has no
model of directories container images/init commonly mount as tmpfs. Incus placed the device exactly
where asked; this is a footgun lxm can flag, not a provider bug.

### R.1 Options

| Option | Assessment |
| :-- | :-- |
| A. Static plan-time warning over a small, documented set of well-known tmpfs prefixes (`/run`, `/var/run`, `/var/lock`, `/run/lock`, `/dev`, `/dev/shm`, `/dev/pts`, `/proc`, `/sys`, `/tmp`), matching exact/descendant paths | **Recommended.** Catches the reported case before apply, zero provider calls, deterministic, cheap, and consistent with other advisory plan warnings (ports/sockets/profile-shadow). |
| B. Runtime post-start inspection of `/proc/mounts` on the member | Detects the actual image's mounts (more accurate than a heuristic) but requires exec after start, member/transport-specific code, cannot prevent the first failed apply, and still has to correlate shadowed paths. Out of scope; useful future `verify` enhancement. |
| C. Error on the prefixes | Too strict: `/tmp` mounts often work and are a legitimate choice; `/opt`-style recommendations are not universal. Would break existing valid manifests. Warning is the reported ask. |
| D. Image metadata/allowlist | Images are opaque refs; no reliable manifest signal for init tmpfs policy. | 

**Shipped design (A), containers only.** A per-mount warning when a container `path` is equal to or
under a well-known init-managed tmpfs prefix; VM shares are mounted by the guest `lxd-agent` after
boot and are excluded. One warning per mount, most-specific prefix wins, deterministic order.
`/tmp` is included deliberately as a heuristic (it usually works today, which is exactly why the
lesson is easy to miss); docs spell out the false-positive possibility. `/dev`, `/proc`, `/sys`
subpaths are already rejected by the v2 CUE mount-path gate; the warning code still covers them for
legacy/defense-in-depth paths that reach the plan (e.g. v1 manifests). `status: absent` instances are
skipped (deletion does not use the mount). The warning appears in `plan`/`apply` (text and JSON) and
in JSON `diff`; it is advisory only, never changes the exit code, and can be suppressed with
`--quiet-warnings` like other plan warnings.

Message shape:

```
mount path "/run/secrets" of instance "dev-tze-aiyor" is under "/run", which the container's init
commonly mounts as tmpfs; the mount may be shadowed and unreachable — use a path outside
container-managed tmpfs (for example /opt/secrets or /etc/lxm/secrets)
```

### R.2 File map and acceptance criteria

| Area | Change |
| :-- | :-- |
| Plan | New `internal/plan/mount_warnings.go` (prefix table, path containment, warning renderer); call from `appendManifestWarnings`; text-diff warning output made consistent. |
| Tests | Unit matrix: `/run/secrets`, exact `/run`, `/var/run`, `/run/lock`, `/tmp/x`, `/dev/shm` (legacy path), `/proc`, non-prefix `/runny`, `/srv`, empty/cleaned paths, status absent, volume-resolved mount, multiple mounts/deterministic; CLI plan text/JSON + apply/diff warning propagation; docs gates. |
| Docs | `SPEC_MANIFEST` §4 mount security rules, `docs/reference/manifest.md`, `SPEC_CLI`/`docs/reference/cli.md` plan warning list, mount how-to, troubleshooting, `TESTING.md` matrix; assessment record. |

Acceptance:
1. A manifest with `mounts: [{path: /run/secrets, ...}]` produces the warning at `plan` (text + JSON)
   and in `apply` warnings; exit code stays 0; `/srv/secrets` does not warn.
2. `/tmp/x` warns (documented heuristic); exact prefix and descendants warn; sibling prefixes such
   as `/runny` do not.
3. `status: absent` does not warn; warning order is deterministic across mounts.
4. Docs explain the failure mode, the heuristic/list, recommended replacement paths, and the
   `--quiet-warnings`/no-escalation limitation.
5. All local gates pass (gofmt/vet/lint/tests/race/docs), independent reviewers reach consensus.

### R.3 Open questions resolved

* Warning vs error: **warning**, per report; no project-level escalation switch in this increment
  (a fleet-level `mount_shadow: error` could be a follow-up).
* `/tmp`: included, explicitly marked heuristic.
* `/dev`, `/proc`, `/sys`: v2 authoring already rejects mount destinations there; include for legacy
  paths that reach plan, not as a new v2 allowance.
* Scope: mounts only, not device nodes (`devices:` passthrough intentionally targets `/dev/*`).
* Instance types: **containers only**. VM host paths are virtiofs-mounted by the guest `lxd-agent`
  after boot (VM-SPEC §111 / STORAGE-SPEC), so the pre-init shadowing mechanism does not apply; the
  review caught this and the implementation/tests/docs now type-gate VMs out.
* Escalation: advisory only; no per-project error switch in this increment. Documented explicitly.

### R.4 Implementation and review record

* Code: `internal/plan/mount_warnings.go` (container-only prefix table including `/var/lock`,
  exact/descendant matching after `path.Clean`, most-specific prefix, advisory message), wired via
  `appendManifestWarnings` so all plan/apply paths carry it; text `diff` prints the aggregate plan
  warnings JSON already carried.
* Tests: unit prefix matrix/ordering/cleaned paths/VM/absent/internal most-specific+absent guard;
  CLI plan text+JSON, apply text+JSON, diff text+JSON, exactly-one-warning multiplicity, quiet text
  vs JSON, safe path, absent, volume-resolved mount, devices unaffected.
* Docs: SPEC_MANIFEST §4.3, SPEC_CLI, reference manifest/CLI, mount how-to, troubleshooting,
  README, TESTING; canonical examples use `/etc/lxm/secrets` rather than the warned path.
* Review loop: two independent adversarial reviewers, two rounds. Round-1 findings (VM false
  positive, canonical examples teaching the warned path, vacuous prefix test, absent-guard
  coverage, multiplicity/quiet tests, diff aggregate-warning docs, assessment overclaims) were
  fixed in `d457696`; both reviewers then returned **SHIP with no remaining P0/P1**. Independent
  live LXD reproduction: one warning, exit 0, no container mutation; VM and non-prefix controls
  silent.
* Remaining limitations: heuristic list/false-positive possibility (`/tmp`, odd init systems), no
  per-project escalation switch, and no live VM/host-image matrix.

---

## S. Open-issue assessment — #66–#75 (2026-12-31, v1.14.0)

**Scope:** the ten open issues on [`aiyor/lxm`](https://github.com/aiyor/lxm) at v1.13.0
(`e06436d`): #66 image publish, #67 file push/pull, #68 script/run bugs, #69 restart-required
config, #70 remote list JSON, #71 plan fail-open/digest, #72 container filesystem disks, #73 doctor
provider awareness/AppArmor, #74 remote trust hardening, #75 egress_allow.
**Environment:** Go 1.27.1; live LXD 5.21.11 on Ubuntu 26.04 / kernel 7.0 with AppArmor enabled;
no Incus daemon, no KVM access, no OVN/OVS daemon (verification limits recorded in S.6).
**Method:** every issue claim was independently reproduced or refuted against code and a live
daemon before design; the remediation plan was reviewed by two independent adversarial reviewers
(security/compatibility and correctness/evidence); the implementation was then reviewed again
(S.4). Issue premises that were wrong are recorded explicitly and the shipped behaviour follows the
evidence, not the issue text.

### S.0 Cross-cutting decisions

1. **Additive-only machine interface.** Every new JSON surface is optional (`omitempty`/`omitzero`)
   on `lxm/result/v1`: `plan.sha256`/`plan.offline`, `plan.targeting`, `results[].stdout|stderr|
   command_exit_code|path|size|power_transition`, `remotes`/`default_remote`, `remote_certificates`,
   `checks`, and richer `images[]`. Existing commands emit byte-identical JSON (except the two
   documented single-document fixes) — see `SPEC_RESULT.md` §"Additive Fields for Issues #66–#75".
2. **Provider-agnostic capabilities.** New driver methods (`ExecInstanceWithInput`,
   `WriteInstanceFile`, `ReadInstanceFile`, `PublishImage`, `SetImageAlias`, `DeleteImage`,
   `GetServerInfo`) use provider-owned types only; LXD, Incus and the fake driver implement them,
   with the fake recording call order for ordering tests.
3. **No silent failure.** Plan/diff fail closed (exit 4) on live-state read errors and only preview
   without a daemon through the explicit `--offline` flag; certificate trust in non-interactive
   mode fails closed; image publish ordering never leaves an alias pointing at a failed image.
4. **Truthfulness over convenience.** Where the issue's premise contradicted provider behaviour
   (`raw.apparmor` hot-apply, image description fields, silent TOFU, stdin script delivery), the
   shipped behaviour and documentation follow the verified provider behaviour.

### S.1 #66 — image publishing and deletion

**Assessment.** The gap is real (`ImageService` had only get/copy; `lxm image` had list/import).
The safety hazard is real too: `lxm` and the provider CLIs keep separate remote registries, and
LXD creates the image **before** inserting aliases, so passing `Aliases` in the publish request can
create an orphan image and then fail on an alias collision (live-verified). Premise correction:
neither LXD nor Incus images have a `Description` field — description is a property/alias field.

**Decision/shipped.** `lxm image publish <instance>` publishes by fingerprint first (aliases never
in the publish request; fingerprint read from the operation metadata), then creates/repoints aliases
(sorted, `--replace-alias` required for an existing alias, description preserved unless given,
idempotent re-publish reports `changed:false`). Running instances are refused with exit 2 unless
`--stop`/`--force-stop` is passed (the provider rejects running publishes server-side; the instance
is left stopped). `--description` maps to `Properties["description"]` and alias description;
`--property` is repeatable; `--compression` is allowlisted and gated on
`image_compression_algorithm`. An alias-write failure exits 4 but reports the published fingerprint
and never auto-deletes it. `lxm image delete` resolves full fingerprint/unique prefix/alias/`local:`;
images with aliases or used as an instance base image require `--force`, and the daemon's alias
cascade is reported. Verified live read-only paths (list/dry-run/refusals) plus unit ordering and
failure-preservation tests; a live publish/delete **mutation** gate remains for a disposable store
because the shared lab store was deliberately not mutated beyond a probe image that was restored.

### S.2 #67 — file push / pull

**Assessment.** Confirmed: the driver had `CreateInstanceFile`/`DeleteInstanceFile` but no read
method and no CLI surface. The SDK `GetInstanceFile` returns UID/GID/Mode/Type (no size), and the
provider file write is **not atomic** (truncate+copy) and ignores mode/uid/gid on overwrite unless
LXD's `instances_files_modify_permissions` flags are set (Incus has neither the client fields nor
the server extension). `--create-dirs` via exec `mkdir -p` is unnecessary: the directory API is
idempotent and mode-honouring on both providers.

**Decision/shipped.** `lxm file push|pull` through the provider file API (live-verified on LXD
5.21.11): binary round trip, mode/uid/gid on create, modify-existing path when the extension is
present with an explicit warning otherwise, `-p` via the directory API, stdin spooled to a 0600 host
temp file (bounded memory), pull-to-file via temp+rename with guest mode for new files, directory
and symlink pulls refused (a symlink "content" is its target path — silently materialising it was
the key review finding), `-` streams raw bytes and conflicts with `--format json` (exit 2 before any
provider read). Exit codes: 2 usage/local, 4 provider/missing guest file, 5 instance not found.

### S.3 #68 — script/run bugs

**Assessment — all three claims reproduced live.** `--env` was `StringSliceVar` (CSV-split: comma
values errored or silently injected extra variables); `--format json` returned `results: []` and
dropped stdout/stderr; the script body was passed as `/bin/bash -l -c <body>` (200 KiB script failed
with E2BIG and the whole body appeared in the guest `/proc/<pid>/cmdline`).

**Decision/shipped.** `--env` is a repeatable `StringArrayVar` (commas preserved). Both commands
populate one `results[]` entry per instance with additive `stdout`/`stderr`/`command_exit_code`
(including failures). Scripts are delivered out of argv: the body is pushed as a mode-0700 temporary
file owned by the target uid and run as `/bin/bash -l <file>`, removed on every path. **Review
correction:** an intermediate stdin (`bash -s`) design changed the script's own stdin semantics
(`read` consumed script text) — rejected; the temp-file design keeps stdin at EOF exactly as `-c`
did (live: `read=[]`, 210 KiB script runs, `ps` shows only the temp path, no leftover files).

### S.4 #69 — restart-required container config

**Assessment — the issue's blanket list is partly wrong.** Live LXD 5.21.11 and provider source
show `raw.apparmor` **is** hot-applied (the profile is reloaded inside the live-update loop; a new
deny rule took effect immediately), while `raw.lxc`, `raw.idmap`, `security.privileged`,
`security.idmap.*`, `security.syscalls.*`/`security.seccomp`/`raw.seccomp`, `security.nesting`,
`environment.*`, `limits.kernel.*` and `linux.sysctl.*` are accepted on a running container but only
applied at the next start (live: `volatile.idmap.next` pending and `/proc/self/uid_map` unchanged
before restart, identity-mapped after). `linux.kernel_modules` is live-loaded by both providers and
is not restart-required.

**Decision/shipped.** Option A with the verified classification: a changed restart-required key on a
running container sets `power_transition: "restart"`, plan text prints a `Transitions:` block and a
warning naming the keys, and apply performs stop → PUT → start (existing executor path). Hot keys
(`raw.apparmor`, `limits.*`, `boot.*`, `user.*`, …) never restart; unclassified `raw.`/`security.`/
`linux.` keys get an advisory (“may require restart”) but never a guessed restart. A daemon-recorded
pending idmap change on a config-converged instance warns instead of restarting an otherwise noop
step. Verified live: `security.privileged` change → restart → effective; isolated `raw.apparmor`
change → no restart and the rule is effective.

### S.5 #70 — remote list JSON

**Assessment.** Reproduced exactly: `remote list --format json` wrote the config document directly
and `runWithContext` then appended the envelope, producing two concatenated documents. The issue’s
audit requirement was also correct and initially missed: `remote add/remove/set-default/set-project`
wrote human text to stdout in JSON mode, and the interactive prompt went to stdout.

**Decision/shipped.** The registry rides in additive envelope fields
`remotes{name:{address,provider,project,protocol,default,server_fingerprint}}` + `default_remote`
(one document, `command: "list"`); prompts go to stderr; mutations emit a `results[]` entry instead
of text in JSON mode. A regression test drives `run()` (not `rootCmd.Execute`) and asserts one
document followed by `io.EOF`; a second test covers every remote verb.

### S.6 #71 — plan fail-open and plan/apply binding

**Assessment.** Confirmed: `fetchLiveSnapshots` and `fetchImageAliases` errors were discarded, so a
reached-but-failing provider planned every instance as create with exit 0; the offline fallback was
also triggered by implicit targeting (`LXM_REMOTE`, `LXM_PROVIDER`, a non-local `default_remote`),
so the fail-open survived documented inputs (verified). The issue permits either a fail-closed
default or an unambiguous offline distinction; review consensus favoured fail-closed.

**Decision/shipped.** Plan/diff fail closed with `PROVIDER_ERROR` (exit 4) when a provider is
reached but live state (instances, image aliases, referenced storage pools, ETags) cannot be read,
and when no provider is reachable without declared targeting; `--offline` is the explicit,
unambiguous opt-in (`plan.offline: true` + deterministic warning + text banner). Plan digest:
SHA-256 over the canonical executable plan (`lxm/plan-digest/v1`) including `plan.targeting` and
excluding volatile fields; `plan`/`diff` print it and expose `plan.sha256`, and
`apply --expect-plan-sha256` aborts (exit 4, no mutation) on mismatch and (exit 2) on malformed
input. Live-verified: deterministic digests, mismatch aborts before creation, manifest drift changes
the digest, correct digest applies. Per-pool volume and ETag read errors now propagate.

### S.7 #72 — container filesystem disks

**Assessment — confirmed live.** LXD attaches `content_type: filesystem` custom volumes to
containers (write/read, online grow, readonly second attach, detach/reattach persistence), while
block custom volumes are rejected (`Custom block volumes cannot be used on containers`); lxm rejected
all container disks at validation. `shift` is not a usable knob for custom volumes on the provider.

**Decision/shipped.** Container disks accept filesystem custom volumes (`path` required, `bus`
forbidden; managed `<inst>-<name>` with `size`/`pool` or external `source`); block mode stays VM-only
with an actionable error. Managed volumes are `content_type=filesystem`; devices carry no `io.bus`;
disk paths join the container tmpfs-shadow advisory; plan/apply create, grow and detach as for VMs.
Review-driven data-safety fix: `status: absent` (and removal) **detaches only** — reconcile paths
never delete a storage volume (STORAGE-SPEC §7.5), and an orphan advisory points at `lxm disk gc`;
this also fixed a pre-existing contradiction where the planner emitted a delete volume op.
Live-verified: create, noop, online grow, detach keeping the volume, and recreate (image change)
preserving data. The live gate also exposed and fixed a pre-existing recreate bug: in-place rebuild
now stops a running instance first (providers require a stopped instance) and starts it per the
plan’s transition.

### S.8 #73 — doctor provider awareness and AppArmor advisory

**Assessment.** Confirmed the hardcoded LXD wording and the LXD-only group check; AppArmor is not
reported by either provider’s server environment. This host is Linux 7.0 + AppArmor enabled but
LXD 5.21.11, and a live probe did **not** reproduce the intra-container signal/`/proc` EACCES, so the
advisory is gated narrowly (Incus 6.0.x only) to avoid false positives.

**Decision/shipped.** Provider-aware socket line (`[OK] Incus/LXD socket reachable`) and group
check (`incus-admin` on Incus, `lxd` on LXD, honest SKIP for remote/unknown). Incus 6.0.x + Linux
`>= 7.0` + AppArmor-enabled emits `[WARN]` with the scoped `config.raw.apparmor` mitigation
(`signal peer=@{profile_name}//&unconfined`, `ptrace (read) peer=@{profile_name}//&unconfined`) and
counts container manifests lacking `raw.apparmor`; remote endpoints report `[INFO]` (AppArmor
unknowable); LXD, older kernels, fixed Incus versions and disabled AppArmor are silent.
`--format json` now emits `checks[]` and `warnings[]`; exit stays 0.

### S.9 #74 — remote trust and credentials

**Assessment.** Confirmed: non-interactive `remote add` silently TOFU-trusted the discovered
certificate; one shared 10-year client pair was used for every remote; `RemoteEntry` already had
`client_certificate`/`client_key` fields but the resolver ignored them; no pinning, expiry or
rotation surface existed. Security review additionally found: a blanket non-TTY fail-closed would
break scripted UNIX-socket remotes (scoped to HTTPS), `--insecure` was accepted together with
`--token` (token capture by a MITM), and per-remote certificate generation had to happen *before*
token enrollment; name-to-path use needed traversal validation.

**Decision/shipped.** HTTPS `remote add` fails closed in non-interactive mode without an explicit
trust decision (`--server-fingerprint` pin, `--accept-certificate`, or `--insecure`); a fingerprint
mismatch exits 4 before anything is saved; `--insecure` is mutually exclusive with pinning/accepting
and with `--token`. Per-remote ECDSA P-384 pairs (`--per-remote-cert`, 0600, validated names,
`--cert-validity` 1–3650 days, explicit `--client-cert/--client-key`) are honored by the resolver,
which also refuses group/other-readable keys; `remote cert-status` reports expiry (advisory, JSON
`remote_certificates[]`), and `remote rotate-cert` performs **two-phase online re-enrollment with
the still-trusted old pair**, copying `restricted`/`projects`/`name` so a restricted credential
cannot silently become full-admin, swapping the local pair only after server acceptance with `.bak`
backups. Rotating the shared pair is deliberately refused (it would break every remote at once);
re-adding with `--per-remote-cert` is the supported migration. Covered by httptest mTLS enrollment
tests (restricted/projects preserved); a live remote-node gate remains for an environment with a
second daemon.

### S.10 #75 — network_policy.egress_allow

**Assessment.** Confirmed absent. Live bridge-ACL experiment showed LXD bridge ACLs are stateful
(the generated chain starts with `ct state established,related accept`; OVN maps allow to
allow-related), so one egress allow rule suffices — no ingress counterpart. Security review added
two validation requirements: reject wildcard/over-broad destinations (a `/1` pair would bypass a
`/0`-only check) and warn when the link-local/cloud-metadata range is admitted.

**Decision/shipped.** `network_policy.egress_allow` mirrors `ingress_allow`: `from` group,
explicit IPv4 `destination`, optional `protocol` (tcp/udp, default tcp) and `ports`; canonicalization
and dedupe, deterministic ordering, inheritance/merge. Validation rejects unknown groups, wildcards
and prefixes shorter than `/8`, overlaps with managed vswitch subnets, and duplicates; warns for
link-local/metadata destinations, destinations inside the internal CIDR set, and rules aimed at
`internet: true` vswitches (ineffective because the internal rejects outrank the allow). Compilation
emits one egress allow per `internet: false` vswitch of the group; removal flips `tightened: true`.
Live-verified: allowed port reachable (HTTP 200), other port and `8.8.8.8` refused, removal revokes,
idempotent re-plan noop. OVN path is source-verified (no OVN chassis here).

### S.11 Review record and disposition

Two independent adversarial reviews were run on the remediation plan; every P0/P1 was adjudicated
and the accepted items are implemented (rejected alternatives are noted).

| Review finding | Severity | Disposition |
|---|---|---|
| #68 stdin delivery let scripts consume their own stdin (P0) | P0 | Accepted — replaced with an in-guest 0700 temp file; live-verified |
| #74 fail-closed must be HTTPS-only (scripted UNIX remotes) | P1 | Accepted — scoped |
| #74 rotation must re-enroll online and copy restricted/projects; refuse shared rotation | P1 | Accepted — implemented as two-phase re-enrollment, shared refused |
| #74 `--insecure` + `--token` must be refused | P1 | Accepted |
| #70 audit: other remote verbs wrote text before the envelope | P1 | Accepted — JSON mutations now structured, prompts on stderr |
| #71 implicit targeting (`LXM_REMOTE`, default remote) survived the fail-open | P1 | Accepted — targeting predicate fixed, then superseded by fail-closed default |
| #71 digest must include targeting / not drop security-relevant fields | P1 | Accepted — `plan.targeting` included; only volatile fields excluded |
| #71 `--wait`/`--force` made plan and apply digests incomparable | P1 | Accepted — wait/recipe-preview annotations excluded; tests added |
| #69 classification was missing start-only families (`environment.*`, `limits.kernel.*`, `linux.sysctl.*`, seccomp) | P1 | Accepted — classification extended; unknown keys advisory-only |
| #74 per-remote certs must be generated before token enrollment | P1 | Accepted |
| #74 remote name used as cert path without validation | P1 | Accepted — validated |
| #71 per-pool volume/ETag errors still swallowed | P1 | Accepted — now fatal |
| #72 `status: absent` deleted managed volumes (contradicts STORAGE-SPEC §7.5) | P1 | Accepted — detach-only + orphan advisory; spec already said never-delete |
| #67 symlink file read lacked type info (silent target materialization) | P1 | Accepted — `FileInfo.Type` + refuse symlink/directory pulls |
| #69 restart blast radius needs release notes | P1 | Accepted — release notes record the new restart semantics |
| #75 `/1` pair bypasses wildcard rejection; metadata range | P2 | Accepted — prefix `< /8` rejected, link-local warning |
| #66 use atomic `ImagesPost.Aliases` | P2 | Rejected — live evidence: aliases in the publish request create an orphan image on collision; publish-then-alias is the safe order |
| #71 keep lenient alias-probe behaviour | — | Accepted session: alias probe failure is non-fatal (documented) but now warns instead of being silent; instance inventory is fatal |
| #74 resolve-time key-mode fail-closed | P2 | Accepted at add/rotate time and resolve time (clear error) |
| #67 `--create-dirs` via exec mkdir | P2 | Rejected — provider directory API is idempotent, mode-honouring and provider-agnostic |

### S.12 Verification performed and limits

**Performed.** `gofmt -l`, `go vet ./...`, full `go test ./...` (green), race tests on touched
packages, docs-example compile gate, offline plan gates, `mkdocs build --strict`, and live LXD
5.21.11 gates for: file round trip; script delivery (210 KiB, stdin EOF, no argv leakage); restart
semantics (`security.privileged`, `raw.apparmor`, pending idmap); container disk lifecycle; egress
allow/deny/revocation/idempotence; plan digest determinism and apply binding; remote list single
document; doctor provider/group/JSON surfaces and the negative AppArmor case. Earlier the same
session exercised the egress ACL and container-volume premises directly against the daemon.
**Not performed / limits.** No Incus daemon (Incus-specific behaviour is source-verified against
the pinned SDK and fetched `lxc/incus` sources); no KVM (VM paths unit/fake only); no OVN/OVS daemon
(OVN rule shape source-verified); no second remote node (rotation covered by an httptest mTLS
server, not a live Incus/LXD remote); no live `image publish`/`image delete` mutation on the shared
lab store (dry-run/refusal paths only). These gaps are recorded rather than claimed as verified.

### S.13 Behaviour changes and release notes (v1.14.0)

* **Restarts are now part of apply:** changing a restart-required container `config:` key on a
  running container schedules a stop/start. Review the `Transitions:` block before applying.
* **Plan/diff fail closed:** a plan without a reachable provider (and without `--offline`) exits 4;
  pass `--offline` for daemon-less authoring previews. CI/docs gates were updated accordingly.
* **Non-interactive `remote add` fails closed** for HTTPS endpoints unless
  `--server-fingerprint`/`--accept-certificate`/`--insecure` is passed. Scripted UNIX-socket adds are
  unchanged.
* **`--env` is no longer CSV-split** in `lxm script`/`lxm run`; repeat the flag for multiple values
  (a value such as `--env OPTS=a=1,b=2` now stays one variable).
* **`status: absent` disks detach only** — storage volumes are never deleted by reconcile paths; use
  `lxm disk gc` to reclaim orphans.
* **Image publish requires a stopped instance** unless `--stop`/`--force-stop` is passed; the
  instance is left stopped (retained behaviour of the provider publish).
* **Root-equivalent guest file mutations:** `lxm file push|pull` write/read arbitrary paths inside
  an instance as root through the provider file API. They are imperative commands (not reconciled by
  plan/apply) and must be treated as privileged operations; `pull` refuses directories/symlinks and
  writes locally via temp+rename, and a guest file mode is applied to newly created local files.
  Incus emits a create-only-attributes warning because it lacks the modify-permissions extension.
* **Script delivery needs a writable guest `/tmp`:** `lxm script`/`lxm run`/recipes push the body to a
  mode-0700 temporary file under `/tmp` (owner = target uid) and remove it on every path. Guests with
  a read-only `/tmp` cannot execute scripts; output is not truncated on either stream.
* **Image publish exposes the instance:** publishing copies the instance's entire root filesystem
  into the provider image store (readable to image-store consumers), and the instance is left
  stopped unless it already was. Delete gates (`--force`) are the only protection against removing a
  shared/golden image.
* **Rotation is not revocation / insecure visibility:** `lxm remote rotate-cert` enrolls the new
  certificate but does not revoke the old one server-side (the old fingerprint is printed for manual
  removal), `lxm remote remove` leaves local certificate/key files in place, and an `insecure: true`
  remote is recorded in `remotes.yaml` without a connect-time warning in this release.
* **New commands/flags:** `lxm file push|pull`, `lxm image publish|delete`,
  `lxm remote cert-status|rotate-cert`, `lxm remote add --server-fingerprint/--per-remote-cert/
  --client-cert/--client-key/--cert-validity`, `lxm plan|diff --offline`,
  `lxm apply --expect-plan-sha256`.
