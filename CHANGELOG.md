# Changelog

All notable changes to this project will be documented in this file.

## [1.14.0](https://github.com/aiyor/lxm/compare/v1.13.0...v1.14.0) (2026-12-31)


### Features

* resolve open issues [#66](https://github.com/aiyor/lxm/issues/66)–[#75](https://github.com/aiyor/lxm/issues/75) (v1.14.0) ([6b6b9e8](https://github.com/aiyor/lxm/commit/6b6b9e88f93db5f8406284fc02a6d7ee8683465b))

## [1.13.0](https://github.com/aiyor/lxm/compare/v1.12.0...v1.13.0) (2026-12-20)


### Features

* warn when a mount path is shadowed by container-managed tmpfs ([#63](https://github.com/aiyor/lxm/issues/63)) ([#64](https://github.com/aiyor/lxm/issues/64)) ([e5d2a2e](https://github.com/aiyor/lxm/commit/e5d2a2e71a24ad7ecd779eee6b1c89ed235e1c6d))

## [1.12.0](https://github.com/aiyor/lxm/compare/v1.11.0...v1.12.0) (2026-12-19)


### Features

* device passthrough, tenant-scoped mount volumes, explicit provider config ([#59](https://github.com/aiyor/lxm/issues/59), [#60](https://github.com/aiyor/lxm/issues/60)) ([#61](https://github.com/aiyor/lxm/issues/61)) ([8d0725c](https://github.com/aiyor/lxm/commit/8d0725ca75b1ee8bc24da959ea50a25c00e5ab5b))

## [1.11.0](https://github.com/aiyor/lxm/compare/v1.10.0...v1.11.0) (2026-12-15)


### Bug Fixes

* placement-aware mount validation and structured instance addresses ([#53](https://github.com/aiyor/lxm/issues/53), [#54](https://github.com/aiyor/lxm/issues/54)) ([#55](https://github.com/aiyor/lxm/issues/55)) ([5b0f244](https://github.com/aiyor/lxm/commit/5b0f244a88c44177e9a122e8d36a32c6957ece76))


### Documentation

* **releasing:** note how to correct an under-reported merge title ([474a375](https://github.com/aiyor/lxm/commit/474a37533a87e52c98014eb79df727e2ef08e16c))

## [1.10.0](https://github.com/aiyor/lxm/compare/v1.9.2...v1.10.0) (2026-12-10)


### Features

* resolve issues [#45](https://github.com/aiyor/lxm/issues/45)–[#48](https://github.com/aiyor/lxm/issues/48) (host routes, member-homed segments, output correctness, recipe drift) ([#49](https://github.com/aiyor/lxm/issues/49)) ([7083e09](https://github.com/aiyor/lxm/commit/7083e093d0f4c4ab443052d195f4e81b60f4d2be))

## [1.9.2](https://github.com/aiyor/lxm/compare/v1.9.1...v1.9.2) (2026-12-06)


### Bug Fixes

* clustered network staging and raw OVS follow-ups ([#43](https://github.com/aiyor/lxm/issues/43)) ([f70d38e](https://github.com/aiyor/lxm/commit/f70d38e32d20d8bba9ce20cf99f8cd7d7c6767b7))

## [1.9.1](https://github.com/aiyor/lxm/compare/v1.9.0...v1.9.1) (2026-12-05)


### Bug Fixes

* **ovs:** read ownership marker from schema column other_config ([#39](https://github.com/aiyor/lxm/issues/39)) ([a6b813f](https://github.com/aiyor/lxm/commit/a6b813f8a7b658266387c0c3fb26b264f06da06c))

## [1.9.0](https://github.com/aiyor/lxm/compare/v1.8.0...v1.9.0) (2026-12-05)


### Features

* resolve open issues [#20](https://github.com/aiyor/lxm/issues/20)–[#34](https://github.com/aiyor/lxm/issues/34) (network staging, adoption, images, routing assertions, raw OVS) ([#35](https://github.com/aiyor/lxm/issues/35)) ([e9dc590](https://github.com/aiyor/lxm/commit/e9dc59045b0e254d910da5b41634d7cfbef601b2))

## [1.8.0](https://github.com/aiyor/lxm/compare/v1.7.0...v1.8.0) (2026-11-08)


### Features

* **sockets:** declarative Unix-domain socket proxying ([#18](https://github.com/aiyor/lxm/issues/18)) ([1fb534f](https://github.com/aiyor/lxm/commit/1fb534f8baa99103ec1314a380e698b8ff83804e)), closes [#17](https://github.com/aiyor/lxm/issues/17)

## [1.7.0](https://github.com/aiyor/lxm/compare/v1.6.0...v1.7.0) (2026-11-07)


### Features

* **network:** host access and external ingress grants ([#15](https://github.com/aiyor/lxm/issues/15)) ([4b80b19](https://github.com/aiyor/lxm/commit/4b80b19ee93036cd8b8f692d3f287a48d4db49a3)), closes [#14](https://github.com/aiyor/lxm/issues/14)

## [Unreleased]

### Features
- **network**: host access and external ingress grants for default-deny ACL networks (#14)
  - Add `vswitches[].host_access` (bridge-only, default `false`) to emit an ingress allow from the
    vswitch gateway (`<ipv4>/32`) to its subnet, so the host is not blocked by the ACL default-reject.
    Requires a group; rejected with a clear error on `type: ovn`. Live-verified on LXD 6.10.1:
    default host block, restore after `host_access`, tailnet-source `ingress_allow` (TCP/22),
    revocation after removal, and idempotent re-plan.
  - Add fleet-scoped `network_policy.ingress_allow` entries (`to`, explicit IPv4 `source`,
    optional `protocol` tcp/udp and `ports`) compiled to per-vswitch ingress allows. Canonicalizes
    CIDRs with `net/netip`, normalizes/dedupes LXD port syntax, rejects malformed sources/ports and
    duplicate rules, rejects sources overlapping the target subnet, and warns on wildcard
    `0.0.0.0/0` or sources overlapping another managed vswitch subnet.
  - Add additive rule-level ACL plan diffs (`ingress.added`/`ingress.removed`/
    `egress.added`/`egress.removed`) so grant changes are visible without diffing raw payloads.
  - Keep existing manifests compatible: omitted fields compile no additional ACL rules; plan
    JSON for existing ACL updates gains additive rule-level diffs and more accurate tightened
    detection (protocol/port-aware).
  - Enforce `host_access` and `ingress_allow` validation/canonicalization on the `lxm compile`
    path as well as plan/apply, so invalid sources, protocols, ports, or OVN/ungrouped
    `host_access` cannot pass the compile gate.
- **sockets**: declarative Unix-domain socket proxying (`sockets:`) for containers (#17)
  - Compile manifest `sockets:` entries to native LXD/Incus `proxy` devices (`socket-<name>`),
    supporting both directions: `bind: host` (host listener → instance service) and
    `bind: instance` (instance listener → host-owned socket, the per-instance host-IPC case).
  - Expose the daemons' listening-socket ownership options `uid`/`gid`/`mode` (mode canonicalized
    to quoted octal `0000`–`0777`; not `security.uid`/`security.gid`) with defaults documented.
  - Validate Unix endpoints (`unix:<absolute clean path>`, 107-byte `sun_path` limit, no abstract
    sockets or TCP/UDP), reject `sockets:` on virtual machines (proxy VMs are NAT-only), and
    enforce host-side path uniqueness fleet-wide plus instance-side listen uniqueness per instance.
  - Partition the shared `proxy` device type with a namespace marker (`user.lxm.kind=socket` on
    top of `user.lxm.managed=true`), so ports and sockets never claim each other's devices; no
    device adoption; malformed managed devices repaired/removed; non-canonical representations
    rewritten with a warning.
  - Surface sockets in plan/diff (`sockets[<name>]` and `.listen|.connect|.bind|.uid|.gid|.mode`),
    `lxm list` (`SOCKETS` column), `lxm status` (`Unix Sockets:` block), and the additive
    `published_sockets` `lxm/result/v1` field — no envelope version bump.
  - Gate on the daemon `proxy_unix` / `proxy_unix_dac_properties` extensions (exit 4) and keep
    socket-only changes hotpluggable (no restart); `bind: host` emits a host-exposure warning.
  - Validate and canonicalize `sockets:` entries on the `lxm compile` path too (endpoints, `bind`,
    quoted octal `mode`, decimal `uid`/`gid`), and reject unknown socket fields in legacy
    schema-less/v1 manifests, so a compiled manifest is never one that plan/apply would reject.
  - Recorded daemon limitation: removing a `bind: instance` device retires the relay but leaves the
    instance-side socket file behind (both daemons); the stale file is harmless and is replaced on
    the next device start. The live gate pins this documented behaviour.
  - Live-verified on LXD 6.10.1 LTS via `simulation/scripts/test-sockets-e2e.sh` (11/11 scenarios
    PASS: forwarding with DAC ownership, access control, broker absence/reconnect, idempotency,
    output surfaces, per-instance isolation, `bind: host`, missing-parent error, validation matrix,
    ownership collision, removal/noop). Incus coverage pending (daemon not reachable in the
    verification environment).

### Documentation
- **network**: document host access, external ingress grants, the IPv4/port validation matrix,
  the bridge-only OVN restriction, rule-level plan diffs, and a worked lab-behind-a-subnet-router
  example (`docs/examples/lab-ingress/lab-ingress-demo.yaml`).
- **sockets**: add `SOCKETS-SPEC.md`, `docs/howto/proxy-unix-sockets.md`, a compile-clean
  `docs/examples/sockets-demo.yaml`, manifest/CLI/result reference sections (including the
  `published_sockets` field and `SOCKETS`/`Unix Sockets:` output), troubleshooting and
  best-practice security guidance, architecture/package and testing-matrix updates, and the
  provider-parameterized `test-sockets-e2e.sh` live gate.

### Maintenance
- **release**: automate the release PR, changelog update, and tag via release-please
  (`release-please.yml`, `release-please-config.json`, `.release-please-manifest.json`);
  the existing tag-triggered GoReleaser workflow still builds artifacts. Add `RELEASING.md`.
  Uses a short-lived GitHub App installation token (`RELEASE_APP_ID` variable +
  `RELEASE_APP_PRIVATE_KEY` environment secret), not a long-lived PAT.

## [1.6.0] - 2026-11-07

### Features
- **ports**: declarative port publishing (`ports:`) for containers and VMs (#11)
  - Compile manifest `ports:` entries to native LXD/Incus `proxy` devices (`proxy-<name>`,
    `user.lxm.managed: "true"`), with add/change/remove diffing, idempotent reconciliation and
    marker-based ownership (no device adoption; unmarked collisions are plan-time errors).
  - Support DNAT `nat: true` for virtual machines: IPv4-only, explicit non-loopback host listen,
    explicit static-IPv4 `connect`; reject the runtime-broken loopback+NAT combination.
  - Enforce fleet-wide listener uniqueness with dual-stack wildcard semantics and per-instance
    checks (same-instance duplicates, NIC device-name collisions, wildcard `connect`, malformed
    endpoint grammar via `net/netip`).
  - Add listener-handoff plan warnings (apply-phase ordering remains future work), non-loopback
    exposure warnings, and profile-shadow warnings.
  - Surface published ports in `lxm list` (PORTS column), `lxm status` (`Published Ports:` block),
    `lxm diff`/`lxm plan` field diffs, and the additive `published_ports` `lxm/result/v1` field.
  - Report the effective proxy set (local + profile-provided devices) and repair non-canonical
    managed-device representations so repeated applies converge.
  - Reject `nat: true` on non-bridged/routed NICs (OVN, macvlan, physical, sriov) in the network layer.

### Documentation
- **ports**: add `PORTS-SPEC.md`, manifest/CLI/result spec sections, a publishing-ports how-to guide,
  troubleshooting entries, a warning-free example, and the `test-ports-e2e.sh` live gate.

### Maintenance
- **release**: v1.6.0

---

## [1.5.0] - 2026-08-20

### Features
- **network**: support OVN virtual switches and multi-node cluster overlays (#7)
  - Add first-class support for Open Virtual Network (OVN) distributed virtual switches and ACL microsegmentation across LXD and Incus providers.
  - Manifest & Config: add `type: ovn`, `parent` uplink, and `mtu` settings with strict CUE/Go validation and provider capability gating (`network_ovn`).
  - ACL Compiler: generate G0 intra-switch rules for default-reject OVN networks, multi-source DNS resolver derivation, G9 host gateway port guards, and isolated network DNS leak-sealing while preserving in-network resolvers.
  - Driver & Clustering: implement fail-closed network creation polling, robust two-phase cluster member staging with probe-based idempotency, and fail-closed cluster topology detection across LXD and Incus drivers.
  - Diagnostics: add unique, leak-free OVN capability probe to `lxm doctor`.
  - Testing & Docs: add 10 stateful mock cluster daemon unit tests, a 14-gate live OVN E2E simulation suite, and full architecture specs in NETWORK-SPEC.md.

### Documentation
- **network**: document OVN virtual switches, multi-node overlays, and CLI diagnostics (#8)
  - Comprehensively document Open Virtual Network (OVN) support across architecture, specifications, how-to guides, reference manuals, and troubleshooting:
  - ARCHITECTURE.md: add internal/network to package topology and document Section 4.6 (OVN Virtual Switching & Distributed Datapath Architecture). Clarify 4-step IPv4 DNS resolver derivation, G8 RFC1918 carveout scope, member staging for Linux bridge clusters vs fail-closed pending polling for OVN, and provider mapping of reject (400) > allow (300) > baseline (200) on OVN.
  - NETWORK-SPEC.md, SPEC_MANIFEST.md & docs/reference/manifest.md: align parent field rule to required/immutable on type: ovn and optional/ignored on type: bridge. Document nat: false + internet: true warning and DNS leak-sealing.
  - docs/howto/configure-networking.md: document OVN distributed virtual switches, Geneve MTU sizing (1442/8942), explicit uplink parent bridge prerequisites (active IPv4 address and NAT), G0 intra-switch rules, G8 DNS resolver derivation, and nat: false caveat.
  - docs/howto/diagnose-with-doctor.md & cli.md: document provider capability checks and conditional leak-free throwaway OVN switch probe (when IPv4 uplink bridge is present). Update command reference for lxm disk, vswitch, and remote.
  - docs/troubleshooting.md: add entry for provider lacking network_ovn_acl when applying grouped OVN virtual switches.
  - docs/examples/ovn-network-demo.yaml & README.md: provide verified, warning-free multi-group network policy example.

### Maintenance
- **release**: v1.5.0

---

## [1.4.0] - 2026-08-19

### Refactoring
- Unified Multi-Provider Architecture (Add Incus support) (#6)
  - Abstract LXD and Incus SDKs behind unified `provider.Driver` interface
  - Add Incus 7.x native client driver and in-memory mock test driver
  - Add `lxm remote` CLI subcommands with TLS client auth and TOFU verification
  - Add `--provider`, `--remote`, and `--target` CLI flags for cluster targeting
  - Implement full storage disk lifecycle: dynamic hotplug, detach, and volume deletion
  - Implement host directory mount shifting and dynamic in-place mutation
  - Implement two-phase clustered bridge network creation protocol
  - Add comprehensive multi-provider test strategy and automated E2E test suites (TESTING.md)

---

## [1.3.2] - 2026-08-16

### Features
- declarative resource deletion & lifecycle management
  - Adds status: absent on disks:/vswitches: for explicit detach-and-delete, an orthogonal attach: false axis, post-instance delete phases, and marker-based fail-closed lxm disk/vswitch gc.
  - Deletion is gated on the user.lxm.managed ownership marker so external/foreign resources are never destroyed; omission remains detach-only.
  - Verified race-clean and lint-clean across config/plan/apply/CLI.
  - Includes ARCHITECTURE.md §1.10/§4.5.

---

## [1.3.1] - 2026-08-16

### Features
- resolve and fetch uncached cloud images via image_remotes (#4)
  - Automatic remote simplestreams image resolution and fetch for the image: remote:alias form (ubuntu:22.04, images:debian/12, custom image_remotes: declarations).
  - Features type-qualified canonical local aliases (<remote>/<alias>[/vm]) complying with LXD's UNIQUE(project_id, name) constraint, plan-time ImageOp fetch decision with offline probe, Phase -1 deduplicated execution before volume/network/instance phases, URL canonicalization with conflict detection, and user.lxm.image metadata recording to prevent perpetual recreate loops across multi-OS remotes.
  - Local aliases and fingerprints remain local-only (fingerprint mapping to Source.Fingerprint fixes latent alias resolution bug).
  - Includes IMAGE-SPEC.md, SPEC_MANIFEST.md §3.10

---

## [1.3.0] - 2026-08-16

### Features
- declarative VM data disks via disks: section (#3)
  - Adds additional storage volumes to virtual machines in filesystem (guest mount) or block (raw device) mode, each managed by lxm or referencing an external custom volume.
  - Managed volumes are provisioned via a new LXD StorageService (Phase-0 VolumeOps), grown online, and never deleted on removal; shrink and mode switches are rejected at plan time.
  - LXD-correct device encoding (source on every device, size only on the volume, default io.bus omitted) and getLiveMounts prefix partitioning fix the pre-existing conflation of non-root disk devices with mounts.
  - Includes STORAGE-SPEC.md, SPEC_MANIFEST.md §3.9

---

## [1.2.0] - 2026-08-15

### Features
- managed virtual switches and network segmentation (#2)
  - Declarative vswitches:/network_policy: compiled to LXD network ACLs - G1-G8 generator matrix with CIDR decomposition, fleet-scoped union with base-file dedup, ACL->vswitch->instance ordering with phase-abort, NIC integrity checks, doctor bridge-ACL probe, and NETWORK-SPEC.md.
  - Verified on LXD 6.9 (T1(a)/T1(c) pass; T2 pre-NAT ACL matching confirmed; conntrack lifecycle empirically verified).
  - Additive; no change for existing fleets.

---

## [1.1.0] - 2026-08-14

### Features
- add native support for LXD virtual machines and hardware limits (#1)
  - Add `type: virtual-machine` with QEMU/KVM execution and CUE schema validation
  - Add `limits` (cpu, memory, disk) and `vm` (boot_mode, hugepages, raw_qemu) configs
  - Implement guest `lxd-agent` readiness polling loop and timeout handling
  - Support mount `shift: true/false` across containers and VMs
  - Add `TYPE` column to `lxm list` and `/dev/kvm` diagnostic check to `lxm doctor`
  - Update manifest specifications and documentation

---

## [1.0.0] - 2026-08-09

### Initial Release
- Initial GA release of LXM declarative container orchestrator
  - Declarative container management for LXD with CUE schema validation
  - Deterministic plan/apply reconciliation workflow
  - Interactive shell, command execution, snapshot and rollback support

---
