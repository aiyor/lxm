# Troubleshooting

This page is the map from "lxm did something I did not expect" to "here is what happened and what to do". Start with the exit code — every command prints one — then find your failure signature below. Every entry here was reproduced against the shipped binary while writing this page; transcripts are verbatim.

The exit-code catalog itself lives in [Results & Exit Codes](reference/results-and-exit-codes.md). This page is the operational counterpart: cause, diagnosis, fix.

## Start with doctor

When in doubt, run `lxm doctor`. It checks the environment lxm depends on — the LXD socket, your group membership, and kernel support for idmapped mounts — and warns about manifests that are not yet on the v2 schema:

```text
$ lxm doctor
Running lxm doctor diagnostic checks...
[OK] LXD socket reachable
[OK] lxd group membership
[OK] Kernel idmapped mounts support
$ echo $?
0
```

```text
$ lxm doctor --skip-remote docs/examples/
Running lxm doctor diagnostic checks...
[SKIP] Remote provider socket check skipped
[SKIP] Provider group membership (provider type unknown)
[OK] Kernel idmapped mounts support
[WARN] KVM hardware virtualization (permission denied)
[OK] All discovered configs migrated to lxm/config/v2
Warning: /dev/kvm is present but not accessible — add your user to the kvm group: sudo usermod -aG kvm $USER (then log in again)
```

Warnings do not change the exit code. Reading the lines:

| Line | Meaning | If it fails |
|---|---|---|
| `[OK] LXD socket reachable` / `[OK] Incus socket reachable` | lxm can talk to the resolved provider daemon (issue #73 names it) | LXD/Incus is not running or `LXD_SOCKET`/`INCUS_SOCKET` points at the wrong socket (see [LXD unreachable](#lxd-unreachable)) |
| `[OK] lxd group membership` / `[OK] incus-admin group membership` | your user can talk to the daemon (the group follows the resolved provider) | add yourself to `lxd` or `incus-admin` (`sudo usermod -aG lxd "$USER"`) and log out/in |
| `[OK] Kernel idmapped mounts support` | host mounts can use idmapping | kernel too old (pre-5.12) for idmapped mounts; older kernels are affected |
| `[OK] All discovered configs migrated to lxm/config/v2` | every manifest in the target directory declares `schema: lxm/config/v2` | see [Un-migrated manifests](#un-migrated-manifests) below |

The full interpretation is in [Diagnosing with doctor](howto/diagnose-with-doctor.md).

## Exit-code → cause → fix matrix

Every `lxm` command exits with a categorized code from 0–8. The table maps each code to the causes reproduced while writing this guide; the signatures below give the transcripts and the step-by-step fix.

| Exit | Meaning | Reproduced causes | Fix |
|:---:|---|---|---|
| **0** | Success | Command completed with no errors. | — |
| **1** | Internal error | Not user-triggerable in normal operation; an interrupted wait can surface as "wait policy cancelled by user interrupt". | Re-run; if it persists, report it with the output. |
| **2** | Usage error | `--prune` on a single file; `--format json` on `shell`/`ssh`; an invalid `--format` value. | Read the error message; it names the flag. See [Prune rejected](#prune-rejected-on-a-single-file) and [Interactive commands reject the JSON format](#interactive-commands-reject-the-json-format). |
| **3** | Config error | Unknown manifest key; unbound `{{ .Env.X }}` template variable; invalid value (bad mount path, bad IP); duplicate listener or host-side socket path; manifests disagreeing on `target:`/`remote:`/`provider:`/`project:`; a declared recipe file missing/unreadable at plan time; a host-route declaration problem or a foreign route on a declared destination without `override: true`. | Fix the manifest (or remove the conflicting route). `lxm compile` reports the exact file and field. See [Unbound template variable](#unbound-template-variable), [Conflicting fleet targets](#conflicting-fleet-targets), [Recipe drift is plan-visible](#recipe-drift-is-plan-visible), [Foreign route blocks a host route](#foreign-route-blocks-a-host-route) and [Socket proxy fails validation](#socket-proxy-fails-validation-sockets). |
| **4** | Provider / host error | LXD socket unreachable; image alias not resolvable; the instance was modified outside lxm (drift); a socket's parent directory is missing; the daemon lacks a proxy capability; a host-route command failed (permission, missing `ip`, ssh BatchMode) or post-apply route verification failed. | Depends on the message — see [LXD unreachable](#lxd-unreachable), [Image not found](#image-alias-not-found), [Drift](#drift-instance-modified-outside-lxm), [Host-route command or permission failures](#host-route-command-or-permission-failures) and [Socket proxy is unreachable](#socket-proxy-is-unreachable-or-clients-fail). |
| **5** | Target not found | Selector matches no instances; target file does not exist. | For selectors: nothing to do — treat as "no-op" in pipelines. For files: check the path. See [Selector matches nothing](#selector-matches-nothing). |
| **6** | Execution failed | Recipe script exits non-zero; `run`/`script` command fails; `ssh`/`shell` cannot reach or authenticate to the container. | Check the script's output, or the ssh errors in [Host key problems](#host-key-problems). |
| **7** | Wait timeout | An enabled readiness gate (VM boot completion, cloud-init, `wait.exec`, or network) did not complete within the configured wait. | See [Wait timeout](#wait-timeout). |
| **8** | Assertion failed | A declared `assertions:` check (or a post-apply data-plane probe) reports drift with `severity: error`; the mutation itself succeeded. | Run `lxm verify <target>` for the full check report, then fix the topology/config the check names. See [Verifying the Data Plane](howto/verify-data-plane.md). |

## Common failure signatures

### Drift: instance modified outside lxm

**Symptoms.** `apply` fails with a message about the configuration having changed since the operation began:

```text
$ lxm apply dup/
Error: ETag does not match: 97c66a57b26926ecdf0bbc74f97170f96b782e6e6ba4570ff8ac52d808011c70 vs 11e05802de2a480b425c25c2d2d4136a75f765427be5641bc9c953995b46b8d5. The configuration has been modified since this change began. Please retrieve the updated configuration before proceeding.
$ echo $?
4
```

**Cause.** Something else changed the instance **while lxm was working** — another `lxc`/`lxm` process or a script wrote to it between the moment lxm computed its plan and the moment it wrote its own change. lxm protects the apply with an optimistic check: if the live instance no longer matches what the plan was computed against, the change is refused instead of overwriting the concurrent modification.

**Fix.** Re-run `plan`, review the (new) plan, and `apply` again — the fresh plan is computed against current state, so the conflict resolves itself. This error is classified as retryable, and the JSON output names the instance and the flag so a pipeline can act on it:

```json
{
  "code": "PROVIDER_ERROR",
  "container": "ug5-etag3",
  "retryable": true
}
```

[Automating in CI](howto/automate-ci.md#3-read-the-summary-and-errors-with-jq) shows the pipeline pattern: detect the retryable error, re-plan, re-apply.

**Prevention.** If it keeps happening, something on your host is mutating instances behind lxm's back — find it. The error is a safety feature, not a bug: it exists so that two writers cannot silently clobber each other.

### Prune rejected on a single file

**Symptoms.** `--prune` on a manifest file, not a directory:

```text
$ lxm plan config/dev.yaml --prune
Error: --prune is only allowed on directory targets
$ echo $?
2
```

**Cause.** Orphans are defined relative to a *directory* of manifests — there is no meaningful "missing from this file" scope. lxm refuses the combination rather than guess.

**Fix.** Point `--prune` at the fleet directory. See [Pruning Orphans](howto/prune-orphans.md) for scope rules and the `plan --prune` preview step.

### Prune proposes more than you expected

**Symptoms.** `plan --prune` lists instances you did not intend to delete.

**Cause.** Prune scope is **target directory ∩ selectors** — *every* lxm-managed instance in scope that no manifest declares is a candidate, including instances belonging to other fleets sharing the same LXD/Incus host.

**Fix.** This is a preview — nothing was deleted. Bound the scope with `--group`/`--name` and re-preview until the list matches your intent, then `apply --prune` with the same selector. The warning in [Pruning Orphans](howto/prune-orphans.md) explains the exact rule.

### Interactive commands reject the JSON format

**Symptoms.** `shell` or `ssh` with `--format json`:

```text
$ lxm shell dev-station --format json
Error: interactive command shell rejects --format json
$ echo $?
2
```

**Cause.** There is no meaningful machine-readable result for an interactive session. The rejection is by design so scripts cannot hang on a TTY.

**Fix.** Do not pass `--format` to `shell`/`ssh`. Use `script`/`run` for non-interactive work, or `--dry-run` on `ssh` to print the exact command it would run.

### Unbound template variable

**Symptoms.** A manifest uses `{{ .Env.X }}` and the variable is not set:

```text
$ lxm plan unbound-env.yaml
Error: loading manifest "unbound-env.yaml": template expansion in "unbound-env.yaml": unbound environment variable .Env.LXM_UG5_NOPE
$ echo $?
3
```

**Cause.** Manifest templating is **fail-closed**: referencing an environment variable that is not set is a hard error, so a typo in the variable name or a missing export cannot silently produce a wrong container definition.

**Fix.** Set the variable (`LXM_UG5_NOPE=... lxm plan unbound-env.yaml`), fix the name, or remove the template. Templates are documented in [Environment Variables](reference/environment-variables.md#compile-time-variables-manifest-templating).

### LXD unreachable

**Symptoms.** Every LXD-touching command fails with a connect error:

```text
$ LXD_SOCKET=/tmp/does-not-exist.sock lxm list
Error: Failed to connect to LXD: Get "http://unix.socket/1.0": dial unix /tmp/does-not-exist.sock: connect: no such file or directory
$ echo $?
4
```

**Cause.** The LXD daemon is not running, or `LXD_SOCKET` points at a socket that is not there. lxm uses the default local socket unless `LXD_SOCKET` overrides it.

**Fix.** Start LXD (`snap start lxd` on snap installs) and confirm the socket path. Unset a stale `LXD_SOCKET` if your shell exported one. `lxm doctor` (without `--skip-remote`) reports the same failure with a clearer intent.

### Image alias not found

**Symptoms.** `apply` fails at create time:

```text
$ lxm apply image-missing.yaml
Error: Image not provided for instance creation
$ echo $?
4
```

**Cause.** lxm passes the manifest `image` to the LXD daemon as a **local alias or fingerprint**. A fresh LXD host has no images; an alias you have not copied yet does not resolve.

**Fix.** Copy the image to the local daemon once, using the exact alias your manifest references:

```bash
lxc image copy ubuntu:22.04 local: --alias ubuntu:22.04
```

The [Quick Start](getting-started/quickstart.md) covers this one-time step; check your local aliases with `lxc image list` if you are unsure what name to use.

### Recipe or script fails

**Symptoms.** `apply` with a recipe, or `run`/`script`, fails with:

```text
$ lxm apply recipe-fail.yaml
Error: recipe script "fail.sh" failed with exit code 1 after 1 attempt(s)
$ echo $?
6
```

**Cause.** The script ran inside the container and exited non-zero. Recipes run via `/bin/bash -l -c`; any failing command in the script fails the step.

**Fix.** Look at the script's own output — lxm reports the exit code and attempt count. Run the script interactively (`lxm shell <name>` then execute it) to see stderr. The container is left running and the pre-recipe snapshot is in place, so you can also roll back and fix forward — see [Snapshots & Rollback](howto/snapshots-and-rollback.md).

### Wait timeout

**Symptoms.** `apply` fails after the configured wait deadline:

```text
$ lxm apply wait-timeout.yaml
Error: cloud-init wait timed out after 3s on container "ug5-wait"
$ echo $?
7
```

**Cause.** The container did not reach readiness inside `wait.cloud_init` (or `wait.network`). On a first apply this usually means the image is slow to boot and run cloud-init — not that anything is broken.

**Fix.** Check the instance actually works (`lxm shell <name>`, `lxc list`) and then raise the
timeout in the manifest — see [Best Practices: Tune wait policies](best-practices.md#tune-wait-policies-for-slow-images).
If the instance is genuinely stuck, `lxc exec <name> -- cloud-init status` shows where cloud-init
stopped. `wait.required: false` downgrades the timeout to a warning while you tune the value;
`LXM_WAIT_REQUIRED=true` re-arms fail-closed behavior for a single CI run.

### Image has no cloud-init (`cloud-init not installed … falling back`)

**Symptoms.** A successful create/update prints a warning instead of failing:

```text
Warning: cloud-init not installed on container "lab1"; falling back to exec readiness
Warning: waiting for exec on "lab1" (no cloud-init)
```

**Cause.** The image has no `cloud-init` binary. This is **not** a failure: a readiness timeout on
such an image must not fail an otherwise successful create (issue #34), so lxm warns and continues
to the remaining gates. Two consequences:

* The **implicit default** `wait.network` gate is suppressed after a missing cloud-init; it only
  runs when `wait.network` was explicitly declared or `wait.exec` is set.
* If neither fallback is declared, lxm also warns
  `no readiness gate available on <type> "<name>" (no cloud-init; declare wait.exec to fail closed)`
  and provisioning proceeds without a readiness check.

**Fix.** To fail closed on such an image, declare an exec gate — this is the opt-in, explicit
readiness check:

```yaml
wait:
  exec: 60s        # poll /bin/sh -c "exit 0"
  required: true   # a timeout exits 7 instead of warning
```

If the warning is expected and you want quiet logs, pass `--quiet-warnings` (text mode only; JSON
keeps the `warnings` array).

### Conflicting fleet targets

**Symptoms.** `plan`/`apply` fails before touching the daemon:

```text
$ lxm plan config/
Error: fleet contains conflicting cluster target nodes ("node1", "node2"); one lxm invocation resolves a single target — reconcile each target separately (one directory per target, or one manifest at a time), or pass --target to override every manifest for this run
$ echo $?
3
```

**Cause.** `target:` (and `remote:`/`provider:`/`project:`) select the daemon connection for the
**whole invocation**; they are not per-instance placement controls. Two manifests declaring
different values cannot be reconciled in one run. The message names the real remedies because
`--target` would place *every* instance on one member — not what a genuinely mixed fleet needs.

**Fix.** Split the fleet into one directory per target and run one invocation per directory, target
one manifest at a time for an ad-hoc operation, or pass `--target` deliberately when you do want the
whole invocation on one member. See [Fleet targeting](reference/cli.md#fleet-targeting-is-one-target-per-invocation).

### Recipe drift is plan-visible

**Symptoms.** You edited a recipe script and expect the next `apply` to re-run it; the terminal
output above the headline may not mention it, or a CI job reports "no changes".

**Cause.** Recipe execution is tracked separately from instance config. Recipe-only drift does
**not** change the instance's plan action (it stays `action: noop`), because a config rewrite would
be wrong. The drift is reported in the `Recipes:` section and in
`plan.summary_details.recipes_to_run`, not in the seven headline counters.

```text
$ lxm plan config/
Plan: 0 to create, 0 to update, 0 to recreate, 0 to delete, 1 noop across 1 manifest(s)
Recipes: 1 to run, 2 unchanged
  run_recipe hello on recipe-demo (changed 5c4874b9→9c191eb6)
```

**Fix.** Gate CI on the recipe fields instead of `summary.create/update`:

```bash
lxm plan config/ --format json \
  | jq -e '.plan.summary_details.recipes_to_run // 0 > 0'
```

Use `lxm diff config/dev.yaml <instance>` to inspect one instance. If the recipe keeps re-running
without a change, check its inputs outside the script body: effective `run_as`, `sudo`, `snapshot`,
`retries`, and `env` are all part of the digest, and a `rerun: always` group always runs.

Two state-machine details explain most "it re-ran anyway" surprises:

* **`(new)` can be a retry.** A recipe selected to run but not completed (failure, interrupt, or a
  deferral on a stopped/recreated guest) has its stored digest cleared. The next plan therefore says
  `run_recipe … (new)`, not `(changed)` — there is no baseline digest left to compare. Check the
  previous apply's exit code and warnings.
* **Reordering, adding and removing differ.** Only a change in the relative order of the recipes
  present before and after the edit re-runs every declared recipe (`reorder_recipes … (order)`).
  Adding one runs only the new recipe; removing one only forgets the stale key. A **planned stop**
  (`stop`/`state: stopped`/`--no-start`) defers recipes with
  `<type> "<name>" is not running after the planned stop; skipping N recipe(s)` — this is expected,
  not drift: start the instance and re-apply.

### Repeated "no longer declared" warnings

**Symptoms.** Every `plan`/`apply` prints warnings such as:

```text
Warning: vswitch "vmbr0" no longer declared; left unmanaged (lxm never deletes networks — re-declare it to manage it again, delete it manually, or pass --quiet-warnings)
Warning: network ACL "lxm-vmbr0" no longer declared; left unmanaged (plan/apply never delete ACLs — run 'lxm vswitch gc' to delete it, re-declare the vswitch to re-adopt it, or pass --quiet-warnings)
Warning: bridge "ovslab0" is lxm-managed but no longer declared; left in place (lxm never deletes OVS bridges — re-declare it to manage it again, delete it manually, or pass --quiet-warnings)
```

**Cause.** lxm only mutates objects it can attribute to itself, and it never deletes a managed
network, ACL, or OVS bridge merely because the declaration disappeared. The warning is the
no-silent-ownership contract: the object still exists and is still marked lxm-managed, but no
manifest declares it.

**Fix.** Pick the remedy named in the message:

* **Re-declare it** to resume managing the object (re-adopts it on the next apply).
* **`lxm vswitch gc`** deletes orphaned managed network ACLs (`lxm-<name>`); `lxm disk gc` deletes
  orphaned managed storage volumes.
* **Delete it manually** for networks, OVS bridges, and OVS telemetry — lxm never does.
* **`--quiet-warnings`** hides the recurring text lines without changing the JSON `warnings` array
  or any exit code.

`lxm plan` warning order is deterministic, so plan stderr can be compared between runs. `lxm apply`
runs instance steps concurrently, so the instance-phase warnings (readiness fallbacks, recipe skips)
may appear in a different order; the warning set is stable but do not compare apply stderr
byte-for-byte.

### Selector matches nothing

**Symptoms.** A filter (`--group`, `--name`) or target matches zero instances:

```text
$ lxm list --name zzz-nomatch
Error: no instances found matching filter criteria
$ echo $?
5
```

**Cause.** The selector is a legitimate no-op, not a failure — an empty fleet, a group that no longer exists, or a name pattern that matches nothing.

**Fix.** For pipelines, treat exit `5` as "nothing to do" (the standard no-op signal — see [Automating in CI](howto/automate-ci.md#2-branch-on-exit-codes)). Interactively, widen the selector or check `lxm list` for the actual names.

### Host key problems

**Symptoms.** `lxm ssh` fails with one of two messages:

```text
$ lxm ssh ug5-ssh 'hostname'
Error: host key registration failed for "ug5-ssh" (10.171.13.114): ssh-keyscan on ug5-ssh (10.171.13.114) failed: : exit status 1
$ echo $?
6
```

```text
Error: ssh session failed: exit status 255
```

**Cause.** `lxm ssh` verifies the container's host key before connecting (strict checking is on by default). The first message means no SSH server was reachable to register a key (no sshd inside the container, or it is not running yet). The second — ssh's `Host key verification failed` — means the key in `known_hosts` no longer matches the container: the container was recreated outside lxm, or its SSH host keys were regenerated inside it.

**Fix.**

* **No sshd:** the container needs an SSH server (or use `lxm shell`, which needs none — see [Interactive Shell & SSH](howto/interact-shell-ssh.md)).
* **Stale key:** when lxm itself recreates a container it purges the old key as part of the reconcile; if the key changed some other way, remove the stale entry and reconnect:

```bash
ssh-keygen -R <container-name> -f ~/.config/lxm/known_hosts
lxm ssh <container-name>
```

The known-hosts file lives at `~/.config/lxm/known_hosts` (override with `LXM_KNOWN_HOSTS_FILE`, e.g. per CI job).

!!! warning

    Do not reach for `--insecure` or `-o StrictHostKeyChecking=no` to silence these errors — they disable host-key verification entirely. Use them only on containers you fully control; the flag prints a loud warning precisely because it removes the protection.

### Un-migrated manifests

**Symptoms.** `lxm doctor` warns that a manifest is not on the v2 schema:

```text
Warning: Un-migrated config (missing schema: lxm/config/v2): /tmp/ug5-verify/v1dir/legacy.yaml
```

**Cause.** The file loads on the v1-compat surface but skips v2 validation — it predates the `schema: lxm/config/v2` field, or was written by an older tool.

**Fix.** Migrate it with `lxm compile` (add `--in-place` to rewrite the source files):

```bash
lxm compile config/ --in-place
```

See [Migrating from lxm v1](howto/migrate-v1.md) for what the migration changes and what to review after.

### Provider lacks OVN extension

**Symptoms.** `plan` or `apply` fails when declaring an OVN virtual switch:

```text
Error: server lacks the network_ovn extension; OVN virtual switches cannot be created
```

**Cause.** The target provider daemon (LXD or Incus) does not have OVN integration installed or enabled.

**Fix.** Install and configure Open vSwitch / OVN on the host or cluster nodes (`ovn-central`, `ovn-host`, `openvswitch-switch`), initialize OVN chassis integration in LXD/Incus, or switch to `type: bridge` for single-host deployments. Run `lxm doctor` to verify when OVN becomes active.

### Provider lacks network ACL extension

**Symptoms.** `plan` or `apply` fails when assigning a `group:` to a virtual switch:

```text
Error: server lacks the network_acl extension; grouped vswitches cannot be policy-managed (needs provider with network ACL support)
```

**Cause.** The target provider daemon does not support network ACLs.

**Fix.** Upgrade LXD (5.0+ LTS / 6.x) or Incus (6.x / 7.x) to a release that supports `network_acl`, or remove the `group:` field if traffic filtering is not required (ungrouped virtual switches remain managed for IP addressing and routing).

### Provider lacks OVN network ACL support (`network_ovn_acl`)

**Symptoms.** `lxm plan` succeeds, but `lxm apply` fails with a provider error when creating or updating a grouped OVN virtual switch:

```text
Error: Failed to update network "ovnbr0": Config key "security.acls" is not supported on network type "ovn"
```

**Cause.** `lxm plan` checks general OVN availability via `hasOVNSupport` (which accepts `network_ovn`, `network_ovn_nat`, or `network_ovn_acl`) and general ACLs via `network_acl`. However, attaching ACLs to an OVN virtual switch (`group:`) configures `security.acls`, which specifically requires the `network_ovn_acl` provider extension. A daemon with `network_ovn` but without `network_ovn_acl` passes initial plan gates but fails during apply.

**Fix.** Upgrade the provider daemon (LXD / Incus) to a release that supports `network_ovn_acl`, or remove the `group:` field from the OVN virtual switch to use it for addressing and overlay routing without ACL policies.

### Host cannot reach instances on a grouped bridge

**Symptom.** After enabling a group ACL, the LXD/Incus host can no longer SSH into or reverse-proxy
to instances, while instance→internet egress still works.

**Cause.** The ACL applies its `reject` default to host→instance traffic too; the host is not
implicitly trusted (verified on LXD 5.21.9).

**Fix.** Set `host_access: true` on the grouped bridge and re-apply. `lxm plan` shows the
`update_acl` step; `lxm plan --format json` shows its `ingress.added` rule from the gateway `/32`.
Inspect the applied rules with `lxc network acl show lxm-<vswitch>` (or
`incus network acl show lxm-<vswitch>`). This is bridge-only; OVN rejects the field with a clear
error.

### Ingress grant has no effect

**Symptom.** `network_policy.ingress_allow` is applied, but the selected client still cannot reach
the instance.

**Checks.**

* The ACL matches the **source before NAT**. If the client is routed/NATed by the subnet router,
  grant the address the destination sees (often the router's address), not the client's original
  tailnet IP.
* `to` must name the group of the vswitch carrying the instance NIC; `lxm plan` errors on an
  unknown group.
* The protocol/ports in the rule must match the service; omitted `ports` means all ports but the
  protocol still defaults to `TCP`.
* Removing a grant revokes only new flows; established connections persist until conntrack expiry
  (see [Conntrack lifecycle](reference/conntrack-lifecycle.md)).
* A source inside the target subnet is rejected at plan time because intra-switch traffic is not
  ACL-filtered.

### Port publishing fails validation (`ports:`)

**Symptoms.** `plan`/`apply` exits 3 before touching the daemon, with one of:

```text
Error: config validation "web.yaml": port "web" of instance "web-a": nat: true cannot listen on a loopback address (unusable on both daemons)
Error: config validation "vm.yaml": port "web" of instance "vm1": virtual machines require nat: true (daemon limitation)
Error: port tcp 127.0.0.1:8080 is published by both instance "a" (/cfg/a.yaml) and instance "b" (/cfg/b.yaml)
Error: device "proxy-web" for instance "web-a" exists but is not lxm-managed; remove it or rename the port
Error: port "https" of instance "vm1": nat: true cannot use connect address 10.80.0.5:443 on macvlan network "net0" (NAT requires a bridged/routed NIC)
```

**Cause.** One of the published-port rules was violated: endpoint grammar (`PORTS-SPEC.md` §3),
NAT policy (§7), fleet-wide listener uniqueness (§6), or ownership (an unmarked pre-existing proxy
device with the same name), or an unsupported NAT parent (only bridged/routed NICs support the
daemon's NAT path — OVN, macvlan, physical and sriov are rejected; an unknown parent type warns).
Wildcard listeners are dual-stack, so `0.0.0.0` and `::` also conflict with specific addresses of
either family.

**Fix.** Follow the message: use an explicit instance address for `connect`; use a non-loopback host
address with `nat: true`; give a NAT'ed VM a static `networks[].ipv4` and set `connect` to it; change
one listener's port/address in the duplicate case; remove the unmarked `proxy-<name>` device (inspect
with `lxm status` or `lxc config device show <instance>`) or rename the manifest port; for NAT, attach
the connect NIC to a bridged/routed network rather than an OVN/macvlan/physical/sriov one.

### Port is published but unreachable

**Symptoms.** The proxy device exists (`lxm status` shows it, or `lxc config device show` lists
`proxy-<name>`), but connecting to the host `listen` address times out or is refused.

**Cause.** Either `listen` is `127.0.0.1` and the client is remote (loopback is host-only), a host
firewall blocks the listen address, or the service inside the instance is not listening on the
`connect` address. The daemon's forkproxy connects from the host, so `connect` must be reachable
from the daemon (for containers usually a guest address, for NAT'ed VMs the static VM IP).

**Fix.** Bind a non-loopback `listen` deliberately and open the host firewall for it; verify with
`ss -ltnp` on the host and inside the guest. Remember that proxy traffic does not traverse
`network_policy` ACLs. For VMs, use `nat: true` and the VM's static address as `connect`.

### Socket proxy fails validation (`sockets:`)

**Symptoms.** `plan`/`apply` exits 3 before touching the daemon, or exits 4 on the capability gate:

```text
Error: loading manifest "a.yaml": socket "broker" of instance "lab1": invalid listen "unix:/run/broker.sock/": socket path "/run/broker.sock/" must be clean (no trailing slash, '.' or '..' segments, or duplicate separators)
Error: config validation "b.yaml": socket "broker" of instance "lab2": instance-side listen socket "/var/tmp/broker.sock" is already created by socket "agent"
Error: host-side unix socket path "/run/sshigit-broker/lab1.sock" is declared by socket "broker" of instance "lab1" (/cfg/a.yaml) and socket "broker" of instance "lab2" (/cfg/b.yaml)
Error: config validation "vm.yaml": sockets of instance "vm1": Unix-socket proxies are container-only (virtual machines require nat: true, which cannot proxy unix endpoints)
Error: device "socket-broker" for instance "lab1" exists but is not owned by the sockets namespace; remove it or rename the socket
Error: provider server lacks the proxy_unix extension; Unix-domain socket proxies cannot be created
```

**Cause.** One of the socket rules was violated (`SOCKETS-SPEC.md` §3–§6): an endpoint that is not
a clean absolute `unix:` path within the Linux `sun_path` limit; two sockets claiming the same
host-side path across the fleet (or the same instance-side listen path within one instance);
`sockets:` on a virtual machine (proxy devices on VMs need `nat: true`, which cannot proxy Unix
endpoints); an unmarked pre-existing `socket-<name>` device; or a daemon that lacks the
`proxy_unix` (or `proxy_unix_dac_properties`) extension, which is the one exit-4 case here.

**Fix.** Follow the message: make both endpoints `unix:/absolute/clean/path`; give each host-side
socket a distinct path (the `connect` path for `bind: instance`, the `listen` path for
`bind: host`); move the declaration to a container manifest; remove the unmarked device or rename
the socket; upgrade the daemon when the capability gate fires. A path over the 107-byte `sun_path`
limit must be shortened, not worked around.

### Socket proxy is unreachable or clients fail

**Symptoms.** `lxm status` lists the socket device, but a client gets `ECONNREFUSED`, an immediate
reset/EOF, or `permission denied`; or the instance-side socket file is missing.

**Cause.** The relay connects per connection, so a failure usually means the *other side* is not
listening: for `bind: instance` the host service on `connect`, for `bind: host` the container
service on `connect`. Other causes: the listening socket's parent directory did not exist at apply
(a 4 would have been raised, but check the daemon log), the instance-side path sits under a
directory the guest remounts during boot (for example systemd's `/tmp` tmpfs) and was shadowed, the
socket's `uid`/`gid`/`mode` exclude the client (the daemon default is `root:root` `0644`), or `bind`
points the wrong way.

**Fix.** Start the service on the other side — no re-apply is needed, the next client connection
reconnects; verify both ends with `lxm status <container>` (the `Unix Sockets:` block spells out
`bind=`, `uid=`, `gid=`, `mode=`) and `ss -xl | grep <path>` inside the container and on the host.
Place instance-side sockets under an early-stable directory (`/run/<dir>` created by
cloud-init/recipe, or `/var/tmp`). Declare `uid`/`gid`/`mode` matching the client. If the socket is
stale after a device removal, it is harmless — the next start unlinks and replaces it (Incus never
removes a `bind: host` host-side file; LXD removes it best-effort). Remember that root inside the
container can always connect regardless of `mode`.

On snap-packaged LXD, host-side non-abstract socket paths are transparently rewritten with the snap
host filesystem prefix (`/var/lib/snapd/hostfs/...`). The *effective* path can therefore exceed the
107-byte `sun_path` limit even though lxm accepted the path you declared; the daemon then fails to
bind and `apply` exits 4 with `Failed listening`/`invalid argument`. Shorten the host-side path in
that case.

### Cross-host traffic is black-holed

**Symptoms.** Instances on one member cannot reach a subnet (or the instances behind it) that exists
on another member, even though `apply` succeeds. `ip route get <address>` on the sending member
resolves to a local (bridge/connected) device instead of the next hop you expected.

**Cause.** One of the following:

* **No route at all** — a member-homed vswitch segment routes the subnet to its home member. Without
  `vswitches[].member` (or explicit `host_routes`), every member holds the bridge's connected
  address and black-holes the remote subnet. Declare the segment home or the route.
* **A connected route wins** — the segment is cluster-wide by daemon contract, so non-home members
  hold a connected `proto kernel` route for the subnet. lxm's derived override (`proto 88`)
  replaces it; if the override is missing (plan disabled or member out of scope), traffic stays
  local.
* **Forwarding is disabled** — the member that should forward has `net.ipv4.ip_forward=0` (or
  `net.ipv6.conf.all.forwarding=0`). lxm warns
  `member "<m>" does not forward IPv4 packets (net.ipv4.ip_forward=0); routed segments will be
  black-holed until forwarding is enabled` but never changes sysctls.
* **Instance on the wrong member** — a workload attached to a member-homed segment must run on its
  home member. `plan` warns
  `instance "<name>" is on cluster member "<a>" but its NIC … attaches to vswitch "<vs>", which is
  homed on member "<b>"`.

**Fix.** Run `lxm plan` and read the `Host routes:` section and warnings; verify on each member with
`ip route show proto 88`, `ip route get <address>` and `sysctl net.ipv4.ip_forward`. Enable
forwarding, place the instance on the home member (`target:`), and re-apply. See
[Managing host routes](howto/manage-host-routes.md).

### Foreign route blocks a host route

**Symptoms.** `lxm plan` exits `3` with `refusing to hijack a foreign route` (or the plan shows a
`- check_route … already routed by an unmanaged route` observation that never converges to a
managed route).

**Cause.** A destination in `host_routes.entries` already has a route lxm does not own (for example
an operator-added static route, a `proto boot`/`proto dhcp` route, or a connected route from the
bridge). Installing a competing route would either fail or silently leave traffic on the wrong
path, so lxm fails instead of claiming success. A foreign route that already **satisfies** the
declaration is reported as an observation and never adopted — it stays foreign, and the plan keeps
showing it.

**Fix.** Remove the foreign route yourself, or set `override: true` on that entry to let lxm
replace it (the plan prints an `override` warning, and the managed route is installed before the
foreign route is deleted so a failed add leaves the working path in place). After an override,
re-check `ip route get`. If the route is a connected route, note that the kernel does not restore it
automatically when the override is later removed.

### Host-route command or permission failures

**Symptoms.** `apply` exits `4` with `host-route command failed on member "<m>"` and one of the
hints:

* `kernel route changes need CAP_NET_ADMIN (permission denied)` — lxm or the ssh login user cannot
  change the FIB.
* `ssh could not authenticate non-interactively` / `ssh could not reach the member` /
  `ssh transport failed before the remote command ran (exit 255)` — BatchMode ssh has no usable key,
  known_hosts entry, or route.
* `the iproute2 package is not installed or 'ip' is not on PATH` — install iproute2 on the member.
* `iproute2 on this host is too old to print JSON route tables` — lxm parses `ip -j`; upgrade
  iproute2 (or route the member over a transport whose host has a modern one).
* `a route for this destination already exists with the same FIB key` — the live FIB changed after
  the plan was computed; re-plan (or set `override: true` after removing the conflict).

**Fix.** Follow the hint. lxm never injects sudo: run it as root/with `CAP_NET_ADMIN` on the local
transport, or declare `hosts[<member>]: ssh://root@<address>` for a privileged remote login. Test
the transport manually with `ssh -o BatchMode=yes <target> true`, then run
`ssh … ip -j route show proto 88`. If apply exits `4` *after* mutating, the post-apply verification
failed and lxm rolled the changes back best-effort; the step's `error` (and
`route_results[].error` in JSON) names the surviving conflict and any rollback failure.

### Mount source "does not exist on the placement host" (or an unverified-mount warning)

**Symptoms.** `plan`/`apply` exits `3` with `mount N: source path "..." does not exist on the
placement host`, or prints `mount source "..." ... was not validated` but continues.

**Cause.** A mount source is a path on the member that runs the instance. lxm validates it locally
only when placement is provably this machine (a standalone local untargeted daemon, or a target
that the local daemon confirms is its own member via an untargeted identity probe). For a remote
endpoint, a target on another member, or a scheduler-placed instance it cannot see the member's
filesystem, so it warns and leaves the provider to enforce the path; the apply error adds a
member-relative hint (issue #53). `status: absent` skips the check.

**Fix.** Create the source directory on the member that runs the instance (the provider rejects a
missing source at create), then re-run. For remote deployments use a member-absolute path rather
than `~/...`, which is expanded against the machine running lxm. There is no remote mount preflight:
lxm only validates locally when it can prove the placement is this machine.

### Cross-tenant mount rejected (`volumes:` scope) — issue #60

**Symptoms.** Config validation exits `3` with
`instance "acme-mobile" (groups: [acme]) mounts volume "beta-secrets" declared for scope "beta"` or
`mount N: source "..." is under volume "beta-secrets" declared for scope "beta"`.

**Cause.** A scoped `volumes:` entry may only be referenced by instances whose `groups:` contains
the volume's `scope`; a literal mount source equal to or under a registered scoped volume's source is
checked the same way. This is the intended tenant boundary, not a provider or placement problem.

**Fix.** Use the volume for the instance's own tenant, add the correct group to the instance, or
change the volume's `scope`. An unscoped volume is shared. Literal mounts outside every registered
scoped volume root remain allowed (documented limitation; declare a scoped volume for the root if
you want the boundary enforced). See
[Manifest reference — Volumes](reference/manifest.md#volumes-tenant-scoped-mount-sources).

### Shared read-write mount warning — issue #60

**Symptoms.** `plan`/`apply` warn
`instances a, b mount "/srv/shared" read-write; concurrent writes are not coordinated by the filesystem`.

**Cause.** Two or more selected instances mount the same source without `readonly: true`.

**Fix.** This is advisory: shared writable mounts are valid. If the workload needs a single writer,
set `readonly: true` on the volume (policy attaches to every reference) or on the literal mounts, or
change the shared source design. The warning does not change the exit code.

### Device passthrough rejected by the provider — issue #59

**Symptoms.** `plan` succeeds but `apply` fails on a manifest with `devices:` (for example
`Error: failed to start device "device-kvm": ...`), or a live device differs from the manifest.

**Cause.** lxm validates device structure only (name/type/absolute path); the provider validates
the host node on the member that runs the instance — existence, type (`unix-char`/`unix-block`) and
permissions. A missing `/dev/kvm` or unusable node is member state and is intentionally not stat'ed
by the controller.

**Fix.** Create/repair the device node on the placement member (for a cluster, target the member
that runs the instance), confirm the daemon can see it, then re-run `apply`. `devices[...]` diffs in
`plan` show the exact type/path/source/mode/uid/gid/required values lxm will PUT. Managed provider
keys are `device-<name>`; keys outside that prefix are preserved as foreign. See
[Manifest reference — Device passthrough](reference/manifest.md#device-passthrough-devices).

### Mount is configured but the path is missing inside the container — issue #63

**Symptoms.** `lxm apply` succeeds, `incus config show` shows the disk device with the right source,
the container runs, `/proc/mounts` lists the bind mount — but `ls <path>` says "No such file or
directory", or a credential file is missing.

**Cause.** The bind mount was installed before the container init mounted a fresh `tmpfs` over a
parent directory (`/run`, `/tmp`, …), shadowing everything beneath it. `plan`/`apply` (and
`diff`) warn when the destination is equal to or under a known container-managed tmpfs prefix.

**Fix.** Move the mount destination outside container-managed tmpfs (for example
`/opt/<service>/secrets`, `/etc/lxm/secrets`, or `/secrets`) and adjust cloud-init/recipes that
prepare the parent. The warning is advisory and does not change the exit code; `--quiet-warnings`
hides it in text mode. `devices:` paths under `/dev` are intentional and unaffected. See
[Manifest reference — Mounts](reference/manifest.md#mounts) and `SPEC_MANIFEST.md` §4.3.

### `config:` key is reserved or ignored — issue #59 enabler

**Symptoms.** Config validation exits `3` with
`config: key "limits.cpu" is managed by lxm and cannot be set through config:` (or `user.lxm.*`,
`volatile.*`, `image.*`, `boot.mode`, cloud-init/network-config keys).

**Cause.** `config:` is an explicit provider passthrough, but lxm owns a fixed set of instance-config
keys derived from typed fields. Letting both write the same key would make plan/apply fight itself.

**Fix.** Use the typed field (`limits.cpu`, `vm.boot_mode`, `cloud-init:`, `network-config:`), or
choose a provider key lxm does not manage (for example `security.nesting` or `raw.lxc`). Declared
keys are tracked in the internal `user.lxm.config.keys` marker; removing one from the manifest
removes only marker-listed keys, so adopted values are preserved.

### `hosts: "<member>" is declared local`, but lxm runs elsewhere (issue #51)

**Symptoms.** `plan`/`apply` exits `3` with `hosts: "lab" is declared local, but this machine is
cluster member "node2"` (or `... connected to a remote provider endpoint ...`, or `... this
invocation is targeted at cluster member ...`).

**Cause.** `local` is a *transport*, not a cluster identity: it means "run commands on this
machine". The declaration is only valid when lxm runs on the named member with an untargeted
host-local daemon. Reusing an example that ships `lab: local` on a workstation (or with
`--target`) used to write routes to the wrong kernel FIB while reporting success.

**Fix.** Run lxm on that member, or declare the transport as
`hosts[lab]: ssh://root@<lab-underlay-address>` (key auth, `BatchMode=yes`, user able to run
`ip route`). A provider-less offline plan cannot verify the identity and warns instead of failing;
`apply` always verifies.

### Managed host routes survive cleanup, or a re-home plan fails

**Symptoms.** Removing a `host_routes` entry (or a member-homed vswitch) leaves `proto 88` routes in
the FIB; or moving `vswitches[].member` from one member to another fails with exit `3` and
re-create instructions.

**Cause.** The route plane is enabled by a **declaration**, not by hidden state: deleting the whole
`host_routes:` block disables the plane, and a member dropped from an explicit `members:` list is
no longer observed. Both leave its routes in place by design. For a **re-home**, the previous
override destroyed the connected route on the new home, and the kernel does not recreate it — a
silent apply would leave a routing loop.

**Fix.** For cleanup, keep the block declared with an explicit scope and no entries
(`host_routes: {members: [<member>]}`) and apply; remove the block afterwards. Removed
member-homed vswitches are cleaned automatically while the route plane remains enabled (the home
member of a declared segment is always in the computed scope). For a re-home, follow the message:
re-create the Incus network on the new home (`incus network delete` then re-create), or remove the
stale override manually, then apply. See
[Retire routes without deleting the block](howto/manage-host-routes.md#5-retire-routes-without-deleting-the-block).

**Also:** routes are kernel state, not daemon state — a reboot clears them. Re-run `lxm apply` from
your normal convergence automation.

### Incus 6.0.x on Linux 7 AppArmor EACCES (issue #73)

**Symptoms.** On an Incus 6.0.x server running a Linux 7+ kernel with AppArmor enabled, processes
inside containers fail with `EACCES` on operations that check a peer's security label —
`signal(2)`/`kill(2)` between container processes, `ptrace(2)`/debuggers, some init systems, and
same-UID `/proc` inspection. The audit log shows AppArmor denials naming a **stacked** label such as
`@{profile_name}//&unconfined`.

**Cause.** Incus 6.0.x generates container profiles whose peer checks do not match the kernel 7
stacked-label format, so a legitimate in-container peer check is denied.

**Diagnose.** `lxm doctor` detects the provider/kernel/AppArmor combination and prints
`[WARN] Incus 6.0.x on Linux 7.0+ AppArmor label stacking` plus an advisory warning; the warning also
counts container manifests under the scanned directory that declare no `raw.apparmor`. On a remote
endpoint, where AppArmor cannot be inspected, the same combination prints
`[INFO] Incus 6.0.x on Linux 7.0+ may need scoped raw.apparmor rules (AppArmor state cannot be
verified on a remote endpoint)`.

**Fix.** Add the scoped peer rules to the affected container manifests (`raw.apparmor` is
hot-applied, so no restart is needed):

```yaml
config:
  raw.apparmor: "signal peer=@{profile_name}//&unconfined,\n    ptrace (read) peer=@{profile_name}//&unconfined,"
```

Apply the manifest change, then re-verify the failing workload and `lxm doctor`. The advisory is
exit-code-neutral (`0`); it never fires for LXD, kernels before 7.0, AppArmor-disabled hosts, or
Incus 6.1+.

### Config change needs a restart (issue #69)

**Symptoms.** You change a provider `config:` key such as `raw.idmap`, `security.nesting`,
`security.syscalls.*`, `environment.*`, `limits.kernel.*`, or `linux.sysctl.*` on a **running**
container. `apply` reports success, but the running container still behaves the old way (old idmap,
missing kernel limit, old environment) until it is restarted. `plan` may print a `Transitions:`
block and the warning
`instance "x": config <keys> requires a container restart to take effect; plan schedules a restart`.

**Cause.** These keys are accepted by the daemon but only applied when the container starts. Older
lxm versions updated the config and then planned `0 noop`, silently claiming convergence.

**Fix.** lxm now schedules the restart as part of the plan: `apply` **stops the running instance,
PUTs the update with a fresh ETag, then starts it**, and reports
`results[].power_transition: "restart"` in JSON. Re-plan afterwards — the plan is `noop` only when
the declared runtime configuration is genuinely in effect. If `plan` instead warns that the provider
reports a pending idmap change (`volatile.idmap.next` differs from `volatile.idmap.current`) on an
already config-converged container, lxm cannot restart it in place: restart it once with
`incus restart <name>` (or `lxc restart <name>`). An unknown `raw.*`/`security.*`/`linux.*` key that
lxm has not classified adds an advisory warning — if the provider applies it only at start, restart
the instance yourself. See
[Manifest reference — Provider config](reference/manifest.md#provider-config-passthrough-config).

### Plan digest mismatch (issue #71)

**Symptoms.** `lxm apply --expect-plan-sha256 <hex>` exits `4` with

```text
Error: plan digest mismatch: the reviewed plan is <reviewed> but the current state plans <current>; the fleet or manifests drifted since review — re-run 'lxm plan' and re-approve before applying
```

**Cause.** Something changed what `apply` would **do**: manifests were edited, live state drifted
into a different action, or the reviewed digest was produced with different targeting
(`--remote`/`--project`/`--target`/`--provider`) or different plan-changing flags (for example
`--prune`). The digest deliberately ignores volatile content — live ETags, warnings, `--wait`
policy, recipe preview annotations, offline marking — so harmless metadata drift does not trip it.

**Fix.** Re-run `lxm plan` with the **same targeting** as the apply, review the new preview and its
`Plan SHA-256: <hex>` line (JSON: `plan.sha256`), then apply with the new digest. A malformed digest
(wrong length/non-hex) is exit `2`; a digest that was never printed by `plan` will always mismatch.
If `plan`/`diff` instead exit `4` with `no provider is reachable … pass --offline`, the command
refused to plan an unreadable fleet: fix the connection (or pass `--offline` for an authoring
preview), then review a **live** plan before applying.

### File push warns about permissions or fails on a missing parent (issue #67)

**Symptoms.** A push prints a warning that the provider does not support changing the permissions of
an existing file (the `instances_files_modify_permissions` extension is absent), so
`--mode/--uid/--gid` apply only when the guest file is created, or exits `4` with
`writing <instance>:<path>: …; re-run with --create-dirs (-p) to create missing parent directories`.

**Cause.** Incus cannot change an existing guest file's mode/uid/gid through the file API (LXD 5.21+
advertises the `instances_files_modify_permissions` extension and can). The provider file API also
does not create missing parent directories implicitly, and push is an in-place write with no
temp+rename primitive.

**Fix.** For attributes on an existing file, delete/recreate the file (or push to a new path) so the
creation-time attributes apply, or use a provider that advertises the modify extension. For a missing
parent, re-run with `--create-dirs`/`-p` (it creates the chain through the provider directory API,
mode `0755`, never by exec'ing `mkdir` in the guest). `file pull` to stdout (`-`) rejects
`--format json` (exit `2`) because the raw bytes and the envelope cannot share stdout; directory and
symlink pulls are exit `2` — pull the individual regular file instead. See
[CLI reference — `lxm file`](reference/cli.md#lxm-file).

### Image publish refuses a running instance (issue #66)

**Symptoms.** `lxm image publish <instance>` exits `2` with
`instance "x" is running; pass --stop to stop it gracefully or --force-stop to force it before
publishing (the instance is left stopped)`.

**Cause.** A container/VM cannot be published while running. Both stop flags are explicit choices
because the instance is **left stopped** afterwards; they are mutually exclusive.

**Fix.** Preview with `--dry-run`, then re-run with `--stop` (graceful) or `--force-stop`. Publish is
ordered so a failure cannot corrupt the previous golden image: the image is written by fingerprint
first, and aliases are only written after the publish succeeds. An existing alias still requires
`--replace-alias` (exit `2` *before* the publish, naming the current target), and a publish that
succeeds but fails to set an alias exits `4` while reporting the published fingerprint for cleanup
(`lxm image delete <fingerprint> --force`). Images are cluster-wide in LXD/Incus, so `--target` does
not scope them — `--remote`/`--project` do.

### Non-interactive remote add fails closed (issue #74)

**Symptoms.** A scripted `lxm remote add <name> <https-url>` exits `2` with

```text
Error: refusing to trust an unverified server certificate in non-interactive mode; pass --server-fingerprint <sha256> to pin the expected certificate, --accept-certificate to explicitly trust the discovered one, or --insecure (not recommended)
```

**Cause.** stdin is not a terminal and no explicit trust decision was supplied. Silent
trust-on-first-use in CI is exactly how a man-in-the-middle certificate gets enrolled.

**Fix.** Pass `--server-fingerprint <sha256>` (recommended; plain or colon-separated hex, any case)
or `--accept-certificate`/`-y`. A fingerprint that does not match the served certificate exits `4`
with `server certificate fingerprint mismatch: expected …, got …` and saves nothing. `--insecure`
cannot be combined with `--server-fingerprint`, `--accept-certificate`, or `--token` (exit `2`).
See [Securing remote trust](howto/remote-trust.md).

## Next steps

* [Best Practices](best-practices.md) — the operating habits that prevent most of these failures.
* [Results & Exit Codes](reference/results-and-exit-codes.md) — the exact machine contract for the codes above.
* [Configuring Networking](howto/configure-networking.md) — OVN and virtual switch guide.
* [Managing host routes](howto/manage-host-routes.md) — cross-host L3 segments and explicit host routes.
* [Diagnosing with doctor](howto/diagnose-with-doctor.md) — the doctor output in full.
