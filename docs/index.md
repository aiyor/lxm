# lxm — Declarative LXD & Incus Fleet Manager

`lxm` is a command-line tool for **declarative, reproducible management of LXD and Incus container and VM fleets**. You describe the containers and virtual machines you want in YAML manifests — their image, users, mounts, networks, published ports, Unix-socket proxies, and provisioning scripts — and `lxm` reconciles your live LXD or Incus host (locally over a UNIX socket, or remotely over HTTPS mTLS, across clusters and projects) to match.

Every mutation is **previewed first** as a pure, deterministic diff (`lxm plan`), then applied only when you say so (`lxm apply`). Reconcile as often as you like — `apply` only performs the steps your fleet actually needs to match what you declared.

## Why use lxm?

* **Plan-first, never blind.** Every change — create, update, rebuild, delete, start, stop — is a previewable, machine-readable diff before it touches LXD or Incus.
* **Dual-provider, one interface.** Drive Canonical LXD and Incus through a unified, provider-agnostic abstraction — the same manifests work against either backend.
* **Remote, cluster & project ready.** mTLS-authenticated HTTPS endpoints, trust-token enrollment, cluster member targeting, and multi-tenant projects via `lxm remote` and `--remote/--target/--project`. Targeting is invocation-wide: all manifests in one run must agree on their targeting hints, and CLI flags override every manifest.
* **Idempotent by design.** Reconcile as often as you like; `apply` only changes what drifted.
* **A whole fleet from one directory.** One base manifest + one small manifest per container. Teams share and version them like code.
* **Provisioning built in.** Recipes (shell scripts) run after the instance boots, guarded by configurable readiness gates, snapshotted before they run, and safe to roll back. Recipe drift is plan-visible (`Recipes:` section, `summary_details.recipes_to_run`) and idempotency is per recipe — only scripts whose resolved inputs changed re-run, and `rerun: always`/`--force` are the explicit opt-outs.
* **Safe by default.** Snapshot-before-mutation, host-key-verified SSH, opt-in sudo and key injection, and scoped orphan pruning.
* **Default-deny networks you can still reach.** Group ACLs reject by default; `host_access` keeps the host connected and `ingress_allow` grants specific external clients the exact ports they need.
* **Cross-host L3 segments under version control.** Declare `host_routes:` (or a member-homed `vswitches[].member` segment) and lxm installs the kernel routes it owns — tagged with a reserved route protocol — on the members you name, idempotently and with foreign-route protection. Route drift is plan-visible (`Host routes:` section, `plan.route_steps`).
* **Port publishing under control.** Declare `ports:` host → instance mappings; lxm manages the native `proxy` devices idempotently, validates listeners fleet-wide, and supports VM DNAT.
* **Host IPC under control.** Declare `sockets:` Unix-domain socket bridges between the host and containers — including the reverse direction (`bind: instance`) with socket `uid`/`gid`/`mode` ownership — reconciled as native `proxy` devices instead of hand-added drift.
* **Storage that survives reconciliation.** Attach managed or pre-existing pool volumes to containers and VMs with `disks:` — container filesystem volumes, VM block devices, online growth, and volumes that are detached (never deleted) when you remove a disk.
* **Golden images on the target daemon.** `lxm image publish` turns a stopped instance into a provider-local image by fingerprint first and only then repoints aliases, so a failed publish never damages the previous golden image; `lxm image delete` removes a superseded image with explicit `--force` gates for aliases and instance base images.
* **Files in and out without the provider CLI.** `lxm file push` / `lxm file pull` stream single files over the provider file API — stdin/stdout, explicit guest `--mode`/`--uid`/`--gid`, `--create-dirs`, atomic local writes, and the standard JSON envelope.
* **Hardened remote trust.** Pin the server certificate with `--server-fingerprint` (non-interactive adds fail closed without an explicit trust choice), give each remote its own client certificate, inspect expiry with `lxm remote cert-status`, and rotate per-remote credentials safely with `lxm remote rotate-cert`.
* **Scoped egress, not blanket internet.** `network_policy.egress_allow` opens specific external IPv4 CIDRs and ports for `internet: false` groups, compiled into the same default-reject ACLs as your other grants.
* **Reviewable plans, not just previews.** `lxm plan` prints a deterministic `Plan SHA-256`, `lxm apply --expect-plan-sha256` refuses to mutate unless the fresh plan matches the digest you reviewed, and `lxm plan --offline` gives daemon-less authoring previews while live plans fail closed instead of pretending the fleet is empty.
* **Automation-ready.** Every command emits structured JSON and categorized exit codes, and honors `LXM_*` environment variables.

## Where do you want to start?

=== "I want a container running now"

    Start here if you have LXD or Incus installed and want to see lxm work end-to-end in a few minutes.

    [**Get Started →**](getting-started/quickstart.md)

    Or read the [Installation](getting-started/installation.md) guide first.

=== "I want to understand how it works"

    Read a plain-language explanation of what declarative reconciliation means for your fleet, before you write anything.

    [**Read the Concepts →**](getting-started/concepts.md)

=== "I'm automating lxm in CI or scripts"

    Jump straight to the automation surface: structured JSON output, exit codes, and environment variables.

    [**Automating in CI →**](howto/automate-ci.md)
    [**Results & Exit Codes →**](reference/results-and-exit-codes.md)

=== "I want to build something real"

    Follow a complete, worked tutorial that takes a real use case from nothing to a running, configured fleet.

    [**Browse the Tutorials →**](tutorials/index.md)

## Guide structure

The guide is organized by how you work:

| Section | For | Start with |
|---|---|---|
| [**Getting Started**](getting-started/index.md) | Learning, step by step | [Quick Start](getting-started/quickstart.md) |
| [**Tutorials**](tutorials/index.md) | Building real fleets end-to-end | [Your First Dev Container](tutorials/first-dev-container.md) |
| [**How-To Guides**](howto/index.md) | Accomplishing a specific task | [Authoring Manifests](howto/author-manifests.md) |
| [**Reference**](reference/index.md) | Looking up exact facts | [CLI Reference](reference/cli.md) |
| [**Best Practices**](best-practices.md) | Doing things well | [Best Practices](best-practices.md) |
| [**Troubleshooting**](troubleshooting.md) | Fixing what's broken | [Troubleshooting](troubleshooting.md) |

!!! note

    These docs are for **users** of lxm. For the internal architecture, schema mechanics, and the developer contract, see the technical documents in the repository: `ARCHITECTURE.md`, `SPEC_CLI.md`, `SPEC_MANIFEST.md`, and `SPEC_RESULT.md`.
