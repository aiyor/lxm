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
[SKIP] Remote LXD socket check skipped
[OK] lxd group membership
[OK] Kernel idmapped mounts support
[OK] All discovered configs migrated to lxm/config/v2
```

Warnings do not change the exit code. Reading the lines:

| Line | Meaning | If it fails |
|---|---|---|
| `[OK] LXD socket reachable` | lxm can talk to the LXD daemon | LXD is not running or `LXD_SOCKET` points at the wrong socket (see [LXD unreachable](#lxd-unreachable)) |
| `[OK] lxd group membership` | your user can talk to the daemon | add yourself to the `lxd` group (`sudo usermod -aG lxd "$USER"`) and log out/in |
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
| **3** | Config error | Unknown manifest key; unbound `{{ .Env.X }}` template variable; invalid value (bad mount path, bad IP); duplicate listener or host-side socket path. | Fix the manifest. `lxm compile` reports the exact file and field. See [Unbound template variable](#unbound-template-variable) and [Socket proxy fails validation](#socket-proxy-fails-validation-sockets). |
| **4** | LXD error | LXD socket unreachable; image alias not resolvable; the container was modified outside lxm (drift); a socket's parent directory is missing; the daemon lacks a proxy capability. | Depends on the message — see [LXD unreachable](#lxd-unreachable), [Image not found](#image-alias-not-found), [Drift](#drift-container-modified-outside-lxm), and [Socket proxy is unreachable](#socket-proxy-is-unreachable-or-clients-fail). |
| **5** | Target not found | Selector matches no containers; target file does not exist. | For selectors: nothing to do — treat as "no-op" in pipelines. For files: check the path. See [Selector matches nothing](#selector-matches-nothing). |
| **6** | Execution failed | Recipe script exits non-zero; `run`/`script` command fails; `ssh`/`shell` cannot reach or authenticate to the container. | Check the script's output, or the ssh errors in [Host key problems](#host-key-problems). |
| **7** | Wait timeout | Cloud-init or network readiness did not complete within the configured wait. | See [Wait timeout](#wait-timeout). |
| **8** | Assertion failed | A declared `assertions:` check (or a post-apply data-plane probe) reports drift with `severity: error`; the mutation itself succeeded. | Run `lxm verify <target>` for the full check report, then fix the topology/config the check names. See [Verifying the Data Plane](howto/verify-data-plane.md). |

## Common failure signatures

### Drift: container modified outside lxm

**Symptoms.** `apply` fails with a message about the configuration having changed since the operation began:

```text
$ lxm apply dup/
Error: ETag does not match: 97c66a57b26926ecdf0bbc74f97170f96b782e6e6ba4570ff8ac52d808011c70 vs 11e05802de2a480b425c25c2d2d4136a75f765427be5641bc9c953995b46b8d5. The configuration has been modified since this change began. Please retrieve the updated configuration before proceeding.
$ echo $?
4
```

**Cause.** Something else changed the container **while lxm was working** — another `lxc`/`lxm` process or a script wrote to it between the moment lxm computed its plan and the moment it wrote its own change. lxm protects the apply with an optimistic check: if the live container no longer matches what the plan was computed against, the change is refused instead of overwriting the concurrent modification.

**Fix.** Re-run `plan`, review the (new) plan, and `apply` again — the fresh plan is computed against current state, so the conflict resolves itself. This error is classified as retryable, and the JSON output names the container and the flag so a pipeline can act on it:

```json
{
  "code": "PROVIDER_ERROR",
  "container": "ug5-etag3",
  "retryable": true
}
```

[Automating in CI](howto/automate-ci.md#3-read-the-summary-and-errors-with-jq) shows the pipeline pattern: detect the retryable error, re-plan, re-apply.

**Prevention.** If it keeps happening, something on your host is mutating containers behind lxm's back — find it. The error is a safety feature, not a bug: it exists so that two writers cannot silently clobber each other.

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

**Symptoms.** `plan --prune` lists containers you did not intend to delete.

**Cause.** Prune scope is **target directory ∩ selectors** — *every* lxm-managed container in scope that no manifest declares is a candidate, including containers belonging to other fleets sharing the same LXD host.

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
Error: cloud-init wait timed out after 3s on "ug5-wait"
$ echo $?
7
```

**Cause.** The container did not reach readiness inside `wait.cloud_init` (or `wait.network`). On a first apply this usually means the image is slow to boot and run cloud-init — not that anything is broken.

**Fix.** Check the container actually works (`lxm shell <name>`, `lxc list`) and then raise the timeout in the manifest — see [Best Practices: Tune wait policies](best-practices.md#tune-wait-policies-for-slow-images). If the container is genuinely stuck, `lxc exec <name> -- cloud-init status` shows where cloud-init stopped. `wait.required: false` downgrades the timeout to a warning while you tune the value; `LXM_WAIT_REQUIRED=true` re-arms fail-closed behavior for a single CI run.

### Selector matches nothing

**Symptoms.** A filter (`--group`, `--name`) or target matches zero containers:

```text
$ lxm list --name zzz-nomatch
Error: no containers found matching filter criteria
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

## Next steps

* [Best Practices](best-practices.md) — the operating habits that prevent most of these failures.
* [Results & Exit Codes](reference/results-and-exit-codes.md) — the exact machine contract for the codes above.
* [Configuring Networking](howto/configure-networking.md) — OVN and virtual switch guide.
* [Diagnosing with doctor](howto/diagnose-with-doctor.md) — the doctor output in full.
