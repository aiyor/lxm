# Best Practices

This page collects the operating habits that keep a fleet reproducible, safe to change, and cheap to maintain: versioning your fleet like code, structuring manifests so defaults stay in one place, keeping provisioning scripts re-runnable, and knowing when the safety rails are meant to be lifted.

The rules here are not lxm features — they are ways to use the features you have already seen in the guides. Each section links the guide that shows the mechanics.

## Keep your fleet in git

Your manifests and their scripts are the source of truth for your machines. Treat them like source code: commit them, review changes, and only apply what has been reviewed.

A practical workflow:

1. **Keep everything in the repo.** The manifests, the recipe scripts, and the cloud-init files all live together, so a checkout contains a complete description of the fleet. lxm resolves script and include paths relative to the manifest, which makes a repo layout the natural one.
2. **Validate before you merge.** `lxm compile` validates every manifest in the directory against the schema and fails the whole run if any file has a schema error or a migration conflict. It also tells you when a manifest relies on a v2 default you probably did not intend:

```text
$ lxm compile no-flips.yaml
Warning: CONFIG_WARN_DEFAULT_FLIP: v2 default for sudo is false (opt-in); set 'sudo: true' to preserve legacy passwordless sudo
Warning: CONFIG_WARN_DEFAULT_FLIP: v2 default for inject_ssh_keys is false (opt-in); set 'inject_ssh_keys: true' to enable auto host-key injection
Successfully compiled 1 manifest(s):
  - .lxm/compiled/no-flips.yaml
```

The compile gate in [Automating in CI](howto/automate-ci.md) runs this in your pipeline, so a broken manifest stops a merge instead of a deployment. Two things the gate does and one it does not: it **expands** `{{ .Env.* }}`, `{{ .Vars.* }}`, and `{{ .Name }}` templates and fails the run if a referenced environment variable is unset (exit 3, same as `plan`/`apply` — see [Troubleshooting](troubleshooting.md#unbound-template-variable)); it does **not** resolve `include:` chains, which are still resolved when `plan`/`apply` load the manifests. Set the environment variables your templates reference before running the gate, and see [Environment Variables](reference/environment-variables.md) for the template rules.
3. **Plan in review, apply in CI.** The diff between "what the fleet is" and "what the manifests declare" is exactly the plan. Reviewing the plan output for a pull request is the cheapest review your containers will ever get: it costs nothing and shows precisely what would change.
4. **Roll back manifests, not containers.** A bad change is reverted in git and re-applied. Because `apply` only closes the difference between manifests and live state, the second run repairs the drift without you scripting the undo.

## Structure a fleet with a base manifest

A fleet of several containers should have one small file per container and one shared base. The base holds the defaults that every container inherits; each container file declares only what differs.

* `_base.yaml` with `base: true` — shared user, wait timeouts, and opt-in security settings. A base file must not set `name` or `image`, which are per-container facts.
* One file per container in `config/`, each pulling in the base with `include:`.

The [Authoring Manifests](howto/author-manifests.md) guide works through this pattern. Two rules from it matter most when you grow a fleet:

* **Scalar fields: an explicit value wins.** An explicitly set field in the container file overrides the base — even an explicit empty value. If a container is not inheriting what you expect, look for an explicit override.
* **Lists merge predictably.** Inherited `mounts`, `networks`, and `recipes` concatenate base-first, then leaf; `disks` and `ports` merge by name (a same-named leaf entry replaces the base entry wholesale). Use `remove:` to drop a specific inherited entry and `replace:` to discard an inherited list entirely. A `remove` that matches nothing is a compile error — a deliberate signal that the fleet no longer contains what you thought it did.

When a container stops matching its manifest (a mount no longer exists on the host, a network address moved), fix the manifest — that is the file your teammates will read next year.

## Write recipes that survive re-runs

lxm runs a recipe when its script content changes, and skips it when the stored content hash matches. That hash contract is what makes `apply` safe to run on a schedule, but it only protects you if your scripts are written to tolerate re-runs:

* **Guard one-shot steps.** "Add this line to `.bashrc` if absent", "install this package only if not installed", "create this user if missing" — idempotent forms fail cleanly when run a second time.
* **Prefer declarative installers.** A script that runs `apt-get install` is mostly idempotent on its own; one that appends to config files needs the guard. Where your tooling offers one (mise, pyenv, uv), use the installer's own "already present" behavior instead of writing your own.
* **Let the hash work for you.** A script change re-runs **that recipe only** on the next `apply` (idempotency is per recipe) — that is the mechanism, not a bug. The recipe's effective `run_as`, `sudo`, `snapshot`, `retries`, and `env` are part of the digest too, so changing them also re-runs it. When you want the new version to take effect, commit the change and `apply`; the instance converges.
* **Reordering is state; membership is not.** Only a change in the relative order of the declared recipes re-runs every declared recipe in the new order. Adding or removing a recipe does **not** re-run the survivors — adding runs only the new recipe (`new`), removing only forgets the stale key. Don't reorder for cosmetics.
* **`--force` is the deliberate escape hatch.** It re-runs every recipe regardless of stored hashes, and it is also the flag that permits a snapshot-destroying recreate. lxm says both when they apply:

```text
$ lxm apply --force bp-recipe.yaml
time=2026-08-09T13:52:40.213+10:00 level=INFO msg="Force mode enabled. Will re-run recipes even if hashes match."
Applied 1 change(s) across 1 instance(s); 0 unchanged; 1 recipe(s) run
```

Use it when you know the script is safe to re-run, or when the instance state is already broken and
you want the script to repair it. Preview exactly what it will do with `lxm plan --force`.

!!! warning

    `--force` re-executes every recipe even when its stored hash matches. Provisioning scripts are not always safe to run twice — installers, user creation, and config writes can fail or duplicate state on re-run. Prefer changing the script (which re-runs just that recipe) over forcing everything.

**Every recipe run is snapshot-protected by default.** Before the first recipe that actually runs,
lxm takes at most one `user.lxm.snap.*` snapshot (unless the recipe metadata sets
`snapshot: false`), and the hash trail shows you the stored digests:

```text
$ lxm status ug5-bp
Instance:      ug5-bp
Type:          container
Status:        Running (Code 103)
Architecture:  x86_64
IP Address:    10.171.13.208
Managed:       true
Groups:        ug5

Recipe Hash Trail:
  - hello_sh: v2:6322fe6f318f5558d5be063fa59c6fb818cb0bc0274a5f674e2607f186fa6361

$ lxm snapshot list ug5-bp
SNAPSHOT                                  STATEFUL  CREATED
user.lxm.snap.ug5-bp-1786247559939068917  false     2026-08-09T03:52:39Z
```

A failed provisioning run is therefore one `rollback` away — see [Snapshots & Rollback](howto/snapshots-and-rollback.md) for the undo flow.

## Set a snapshot retention and GC cadence

The automatic pre-recipe snapshots accumulate on every recipe change. They are cheap and they are your rollback safety net, but an unbounded pile costs disk and makes the meaningful rollback points hard to find. Give them a lifetime:

```text
$ lxm snapshot gc ug5-bp --older-than 7d --dry-run
time=2026-08-09T13:52:40.165+10:00 level=INFO msg="Dry-run mode enabled. No changes will be made."
[DRY-RUN] Would prune 0 snapshot(s) matching prefix "user.lxm.snap."
```

A workable cadence for a dev fleet:

* **Daily recipe churn:** `lxm snapshot gc --older-than 7d` weekly, so a week of pre-recipe snapshots survives each container.
* **Weekly recipe churn:** `--older-than 30d` monthly.
* **Always before a big change:** take a manual, named snapshot (`lxm snapshot create <name> before-upgrade`) in addition to the automatic ones — a manual snapshot has a name you will recognize, and survives even if you later drop recipe snapshots from the GC prefix.

`gc` without a container argument scans every instance on the host, so a scheduled job can prune the whole fleet in one command. Preview with `--dry-run` until the counts look right, then drop the flag.

!!! warning

    `snapshot gc` deletes snapshots permanently. The automatic recipe snapshots are your primary rollback point; pruning them removes that safety net for older containers. Preview with `--dry-run` first.

## Tune wait policies for slow images

`apply` waits for the instance to be ready before it runs recipes — VM boot completion, then
cloud-init, then an explicit `wait.exec`, then the network gate. The defaults are generous for most
images (a plan on a manifest without a `wait:` block shows them):

```text
$ lxm plan no-wait.yaml --format json | jq '.plan.steps[0].wait_policy'
{
  "Agent": "",
  "CloudInit": "10m",
  "Network": "60s",
  "Exec": "",
  "Poll": "5s",
  "Required": true
}
```

When you know an image is slow — a large base image, heavy `package_upgrade` in cloud-init, or a slow network on the host — raise the timeout in the **base manifest** so every container inherits it:

```yaml
# _base.yaml
schema: lxm/config/v2
base: true
wait:
  cloud_init: 20m
  network: 120s
```

The `required` field is the fail-closed switch: with `required: true` (the default) a timed-out wait
fails the apply with `exit 7`; with `required: false` the same timeout is a warning and provisioning
continues. For an interactive first bring-up, a soft wait plus a manual check is often nicer; for CI,
keep it required and let `LXM_WAIT_REQUIRED=true` force fail-closed readiness for a single run
without editing manifests (see [Environment Variables](reference/environment-variables.md)). If an
image has no cloud-init, lxm warns and falls through to the other gates instead of failing — declare
`wait.exec` (with `required: true`) when you want that case to fail closed.

A wait timeout is a signal, not just a failure: the container is taking longer than your policy expects. [Troubleshooting](troubleshooting.md#wait-timeout) walks through what to check when it fires.

## Security defaults: start strict, opt in deliberately

The v2 schema ships fail-safe defaults, and lxm tells you when a manifest silently relies on them (the compile warnings above):

* **`sudo` is opt-in.** A container gets no passwordless sudo unless the manifest says `sudo: true`.
* **`inject_ssh_keys` is opt-in.** lxm does not push your SSH keys into containers unless the manifest says so.
* **Host keys are verified on every `ssh`.** `lxm ssh` registers the container's host key on first use and connects with strict verification. If a container is recreated, lxm forgets the stale key as part of the reconcile; a key that changes without a reconcile surfaces as a verification failure rather than being silently accepted. Do not disable this with `--insecure` or `-o StrictHostKeyChecking=no` on containers you do not fully control — the flag exists for lab machines, not production fleets.
* **Deletes are scoped.** `--prune` only touches containers lxm itself marked as managed, inside the directory you targeted and the selectors you passed — but inside that scope it deletes everything unmanaged-by-manifest, including containers that belong to other fleets sharing the host. Preview with `plan --prune` and bound with `--group`/`--name` (see [Pruning Orphans](howto/prune-orphans.md)).
* **Recreate destroys snapshots.** When a manifest change requires rebuilding a container, lxm refuses to proceed if snapshots exist. Accepting the rebuild with `--force` destroys them — take a manual snapshot first if you might need to roll back.
* **Published ports are host exposure, not ACL-governed.** Keep `ports[].listen` on loopback unless remote access is intended; non-loopback and wildcard listens bypass `network_policy`, must be allowed in the host firewall, and produce a plan warning. VM NAT requires a bridged/routed connect NIC (OVN/macvlan/physical/sriov are rejected). See [Publishing Ports](howto/publish-ports.md).
* **Unix-socket proxies are host access too.** A `sockets:` entry is not a harmless file mount: `bind: instance` lets any process in the container (including root) that can open the socket reach the host service, `bind: host` exposes the container service to host-local processes, and neither path traverses `network_policy`. The listening socket's `uid`/`gid`/`mode` are the only access control — the daemon default is `root:root` `0644` — so declare them deliberately, protect the parent directory, authenticate inside the protocol, and do not share one host socket across containers unless that is the design. See [Proxying Unix Sockets](howto/proxy-unix-sockets.md).

The general rule: **every permission is a manifest line.** If a capability is important enough to grant, it is important enough to be in git, reviewed, and reproducible — that is what "declarative" buys you.

## Design virtual switches & network segmentation deliberately

Virtual switches (`vswitches:`) and traffic policies (`network_policy:`) give you declarative, software-defined microsegmentation for your fleet:

* **Choose the right switch type:**
  * Use **Linux Bridges (`type: bridge`)** for single-host environments where minimal overhead and direct host routing are preferred.
  * Use **OVN Overlay Switches (`type: ovn`)** when deploying across a multi-node cluster. OVN establishes distributed Geneve overlay tunnels so instances on different physical nodes communicate as if on the same local L2 switch.
* **Account for Geneve encapsulation MTU:**
  * On standard 1500 MTU physical networks, set `mtu: 1442` on OVN virtual switches to prevent packet fragmentation caused by Geneve's 58-byte tunnel header. On networks with jumbo frames (9000 MTU), set `mtu: 8942`.
* **Group by security boundary, not container name:**
  * Assign virtual switches to semantic groups (e.g. `frontend`, `api`, `databases`, `quarantine`). Inter-group traffic is denied by default (`reject`), which limits blast radius in multi-tier applications.
* **Seal host exposure with `internal_cidrs`:**
  * Default internal isolation covers RFC1918 space (`10/8`, `172.16/12`, `192.168/16`), `100.64/10`, and managed subnets. If your host has public or routable IP addresses exposed to the network, declare them under `network_policy.internal_cidrs` to block guest-to-host traffic.
* **Plan host access and external ingress explicitly:**
  * The ACL default-reject also blocks host→instance traffic. Set `host_access: true` on every grouped **bridge** the host must reach (reverse proxy, SSH jump host); OVN is not supported for this flag in v1.
  * Grant external clients with `network_policy.ingress_allow` scoped to the narrowest source CIDR, protocol, and port range. Avoid `0.0.0.0/0` (it warns), and remember that removing a grant only revokes new flows until conntrack expires.
* **Verify OVN health with doctor:**
  * Run `lxm doctor` before applying OVN manifests to verify that the provider daemon has `network_ovn` enabled and that OVS/OVN database connectivity is healthy.

### Cross-host L3 segments and host routes

When a subnet has to live behind one cluster member, prefer **declarative routing** over hand-typed
`ip route` commands:

* **Home the segment, then place workloads on it.** Declare `member:` on the bridge vswitch so lxm
  derives the override routes for every other member, and put instances that attach to that segment
  on the home member (`target:`). `plan` warns when the placement disagrees with the home.
* **Use the general `hosts:` registry, not per-feature copies.** Declare each member's transport
  once (`local` or `ssh://root@…`) in `_base.yaml`; raw OVS (`ovs.hosts:`) falls back to it, and host
  routes resolve through it.
* **Give each fleet its own `proto` tag.** Kernel routes have no metadata; the protocol tag is the
  only ownership marker. Two lxm fleets sharing hosts and a tag will own each other's routes.
* **Grant `override:` deliberately.** It is the explicit permission to replace a foreign/connected
  route; without it lxm refuses rather than silently leaving traffic wrong. Review overrides like
  any other destructive permission.
* **Keep routes under change control, not just installed once.** Routes are kernel state and do not
  survive a reboot — re-run `lxm apply` from your convergence automation. To retire routes, keep a
  cleanup-only `host_routes: {members: [...]}` block so orphan deletion is planned; deleting the
  whole block disables the plane and leaves routes behind.
* **Enable forwarding where segments are routed.** `net.ipv4.ip_forward=1` (and IPv6 forwarding for
  v6 routes) must be on for every forwarding member; lxm warns when it is off but never changes
  sysctls. Treat that warning as a blocker for routed segments.

## Next steps

* [Troubleshooting](troubleshooting.md) — exit-code matrix and failure signatures.
* [Authoring Manifests](howto/author-manifests.md) — the base-manifest mechanics in full.
* [Configuring Networking](howto/configure-networking.md) — virtual switch and network policy guide.
* [Managing host routes](howto/manage-host-routes.md) — cross-host L3 segments and host-route ownership.
* [Provisioning with Recipes](howto/provision-with-recipes.md) — recipe semantics and the `--force` gate.
* [Pruning Orphans](howto/prune-orphans.md) — the exact scope rules that keep `--prune` safe.
