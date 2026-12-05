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
