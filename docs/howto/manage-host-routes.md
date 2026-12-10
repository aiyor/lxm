# Managing host routes and member-homed L3 segments

This guide shows you how to give your fleet persistent, lxm-managed kernel routes: cross-host L3
segments that survive reconciliation, per-node subnets homed on one cluster member, and explicit
`host_routes:` entries for next hops that are not on a local bridge.

Use it when instances on different hosts must reach a subnet that is only routed by one of them, or
when you need a static route installed (and kept) by lxm instead of by hand.

## Prerequisites

* lxm installed ([Installation](../getting-started/installation.md))
* Privileged access to every member whose FIB lxm will change: run lxm as root (or with
  `CAP_NET_ADMIN`), or declare an `ssh://root@…` transport for that member. **lxm never injects
  sudo** — an ssh transport must log in as a user that can run `ip route`.
* `iproute2` with JSON output on every member (`ip -j route show` must work).
* Key-based, non-interactive `ssh` with a usable `known_hosts` entry for every remote member
  (`BatchMode=yes` never prompts).
* For member-homed segments: a clustered Incus/LXD fleet (a standalone host has no members) and the
  [Manifest Reference](../reference/manifest.md#host-transports-hosts) section on `hosts:` / `host_routes:`.

## 1. Declare the host transports

Host routes execute on the machines that hold the FIB, not through the Incus/LXD API. Declare how
lxm reaches each member once, in `_base.yaml`:

```yaml
# _base.yaml
schema: lxm/config/v2
base: true

hosts:
  lab: local                    # lxm runs on this machine
  node2: ssh://root@10.30.1.107 # key-based ssh; BatchMode=yes; no sudo injection

host_routes:
  proto: 88                     # optional (default 88): kernel RTPROT tag lxm owns
  members: [lab, node2]         # optional explicit ownership/observation scope
  entries:
    - member: lab
      destination: 10.99.13.0/24
      via: 10.30.1.107
```

* **`hosts:`** is a fleet-scoped transport registry — the same one raw OVS uses (with
  `ovs.hosts:` kept as a legacy fallback). `local` runs on the lxm host; `ssh://[user@]host[:port]`
  runs through the system `ssh` client with `BatchMode=yes`.
* **`local` is verified.** `hosts: {lab: local}` means "run host commands on this machine", so lxm
  checks that this machine really is cluster member `lab` (host-local Unix socket, untargeted
  provider, `LocalMemberName() == lab`). Running lxm from another machine — including a
  non-member workstation connected to the cluster remotely — fails with exit `3` instead of
  silently writing routes to the wrong FIB. Declare `lab: ssh://root@<lab-address>` when lxm does
  not run on `lab`. A provider-less offline plan warns that the identity is unverified.
* **`members:`** bounds what lxm observes and can clean up. When you omit it, the scope is
  computed from what you declare (explicit entries, derived segment routes, and the home member of
  each member-homed vswitch). When you set it, every route member **and** every segment home must
  be listed.
* **`proto`** is the ownership tag. Kernel routes have no metadata, so lxm only mutates routes
  tagged with this protocol and enumerable with `ip route show proto 88`. One fleet must use one
  tag; give two lxm installations that share hosts different tags.

!!! note

    `hosts:` declares *how to reach* a member. It does not affect `target:` or place instances —
    see [Fleet targeting is one target per invocation](../reference/cli.md#fleet-targeting-is-one-target-per-invocation).

## 2. Preview the route plan

`lxm plan` folds host routes into the same summary counters as instances and networks, and prints a
`Host routes:` section with the observation scope:

```text
$ lxm plan config/
Plan: 1 to create, 0 to update, 0 to recreate, 0 to delete, 1 noop across 1 manifest(s)
Host routes: 1 step(s) on members lab
  * create_route 10.99.13.0/24 on lab via 10.30.1.107
```

*(The example's anchor instance is declared `status: absent`, so it shows up as `1 noop`; your own
instance steps add their own counts.)*

`*` marks a changed step; `-` marks an observation (`check_route`, never executed). Re-planning a
converged fleet shows `Host routes: 0 step(s) on members lab`. Changing `via` plans an update with a
diff:

```text
$ lxm plan config/
Plan: 0 to create, 1 to update, 0 to recreate, 0 to delete, 1 noop across 1 manifest(s)
Host routes: 1 step(s) on members lab
  * update_route 10.99.13.0/24 on lab via 10.30.1.108 — via 10.30.1.107 -> 10.30.1.108
      via: 10.30.1.107 -> 10.30.1.108
```

The machine-readable form is `plan.route_steps` and `plan.summary_details.routes`
([Results & Exit Codes](../reference/results-and-exit-codes.md#route-plane-fields)).

## 3. Apply and verify the FIB

```text
$ lxm apply config/
Applied 1 change(s) across 1 instance(s); 1 unchanged; 1 host-route step(s)
```

The apply runs the route phase after the pre-instance network phase and before any instance
mutation, so instances never start before their next hops exist. Verify on the member:

```text
$ ip route show proto 88
10.99.13.0/24 via 10.30.1.107 dev lxmrh0
$ ip route get 10.99.13.5
10.99.13.5 via 10.30.1.107 dev lxmrh0 src 10.30.1.11 uid 0
    cache
```

`ip route get` is the decisive check: it resolves through the route the kernel actually prefers. If
it selects a different device or gateway, a foreign route is still winning — see
[When things go wrong](#when-things-go-wrong).

After mutating the FIB, apply re-observes it and verifies the declared route won: a surviving
foreign route on an override destination or a missing managed route fails the apply with exit `4`
(`PROVIDER_ERROR`) instead of reporting success. The verified outcome is machine-readable as
`route_results[].ok`; a failed best-effort rollback is reported in the same `error` string.

## 4. Handle foreign routes and `override`

A destination that already has an unmanaged (or connected) route is protected. If the existing
route has a **different** next hop, lxm refuses to hijack it:

```text
$ lxm plan config/
Error: planning host routes: route 10.99.14.0/24 on member "lab" is already routed by an unmanaged route (proto boot via 10.30.1.200, dev lxmrh0); refusing to hijack a foreign route — remove it, or set override: true on the host_routes entry
$ echo $?
3
```

Remove the foreign route yourself, or grant explicit permission on that entry:

```yaml
host_routes:
  entries:
    - member: lab
      destination: 10.99.14.0/24
      via: 10.30.1.109
      override: true
```

With `override: true` the plan reports an `update_route` that replaces the foreign route, with an
inline warning. Where the declared route's FIB key does not collide with the foreign route, the
managed route is installed first at a non-colliding metric (so a failed add never destroys the
working route) and the foreign routes are removed afterwards; when the declared metric collides,
the exact foreign route is deleted first with rollback commands. If anything fails, already-executed
changes are rolled back best-effort.

If the foreign route already **satisfies** the declaration (same gateway and device), lxm reports it
as an observation and never adopts it:

```text
  - check_route 10.99.16.0/24 on lab via 10.30.1.110 dev lxmrh0 — already routed by an unmanaged route (proto boot via 10.30.1.110, dev lxmrh0) — left alone
```

That entry contributes `noop`, never a change; the warning explains how to adopt it
(`override: true`) if you want lxm to own it.

An observation-only route plan still reports `; N host-route step(s)` on the apply headline (with
`0 change(s)`), and `route_results` contains the observation as `changed: false, ok: true` — it was
looked at, not executed.

## 5. Retire routes without deleting the block

Deleting the whole `host_routes:` block disables the plane: lxm keeps no hidden state, so it no
longer knows those routes were once its own and leaves them in place. To clean up, keep the block
declared with an explicit scope and **no entries** — the cleanup-only form:

```yaml
host_routes:
  proto: 88
  members:
    - lab
```

```text
$ lxm plan config/
Plan: 0 to create, 0 to update, 0 to recreate, 1 to delete, 1 noop across 1 manifest(s)
Host routes: 1 step(s) on members lab
  * delete_route 10.99.13.0/24 on lab via 10.30.1.108 dev lxmrh0 — managed route no longer declared
```

`lxm apply` deletes every `proto`-tagged route in scope that is no longer declared. Points to keep
in mind:

* Removing the last **explicit** route for a member requires a cleanup-only block that names that
  member (as above), unless another declaration keeps the member in the computed scope.
* Removing a **member-homed vswitch** is cleaned automatically while the route plane stays enabled:
  the home member of a declared segment is part of the computed scope, so its stale override on the
  other members plans as `delete_route`.
* `delete_route` steps are destructive (a removed connected route is not restored automatically),
  so `apply` includes them in the interactive confirmation gate.

## 6. Per-node L3 segments (`vswitches[].member`)

Incus/LXD cannot create a member-local managed network: a network is instantiated on **every**
cluster member. To give a subnet a routing *home* on one member, declare `member:` (and optionally
`via:`) on a bridge vswitch. lxm then derives a managed `override` route for the subnet on every
other cluster member, via the home member's underlay address — exactly the manual
`ip route replace` fix, made declarative:

```yaml
# _base.yaml
hosts:
  lab: local
  node2: ssh://root@10.30.1.107

vswitches:
  - name: l3-lab
    ipv4: 10.99.11.1/24
    member: lab
  - name: l3-node2
    ipv4: 10.99.12.1/24
    member: node2
    via: 10.30.1.107        # optional: the underlay next hop for derived routes

# Instances for each segment must run on its home member:
#   target: lab  (for l3-lab)   target: node2  (for l3-node2)
```

On a clustered fleet the plan output contains the derived steps. The section has this shape (angle
brackets mark values that come from your cluster; every other token is the literal renderer
format):

```text
Host routes: 2 step(s) on members lab, node2
  * create_route 10.99.12.0/24 on lab via 10.30.1.107 (derived from vswitch:l3-node2)
  * create_route 10.99.11.0/24 on node2 via <lab-underlay> (derived from vswitch:l3-lab)
```

A complete, compile-gated example fleet (two member-homed segments plus an explicit
`host_routes:` entry) is in
[`docs/examples/l3-segments/_base.yaml`](../examples/l3-segments/_base.yaml); the leaf manifests
show the required `target:` placement.

Semantics and caveats:

* The segment's **home member keeps its connected route**; every other member gets the override so
  it forwards instead of black-holing into its own (unreachable) bridge address.
* Derived routes are ordinary route steps: they fold into the summary, appear in `route_steps`
  with `derived: "vswitch:<name>"`, execute in the route phase, and are removed when the vswitch
  declaration is removed (while the route plane stays enabled).
* **Place instances on the home member.** The subnet is routed home, so an instance on another
  member cannot use it. `plan` warns when a live instance's location or a manifest `target:`
  disagrees with the segment's home.
* **Re-homing is not handled live.** Moving `member:` from one host to another cannot restore the
  connected route that the previous override destroyed (the kernel does not recreate it). lxm
  fails such a plan with exit `3` and instructions: re-create the Incus network on the new home
  (`incus network delete` + re-create), or remove the stale override manually, then apply.
* **Forwarding must be enabled** on every member that forwards segment traffic
  (`net.ipv4.ip_forward=1`; `net.ipv6.conf.all.forwarding=1` for IPv6 routes). lxm probes and warns
  when forwarding is disabled or unreadable — it never changes sysctls.
* `member:` is bridge-only; `type: ovn` segments are routed by the OVN fabric and are rejected.

## 7. Keep routes up to date

* The plane is **kernel state, not daemon state**: a reboot clears it. Re-run `lxm apply` (for
  example from the same automation that converges the fleet) to reinstall routes.
* One `proto` per fleet. Two lxm fleets using the same tag on the same hosts will treat each
  other's routes as their own; assign each fleet a distinct unassigned tag.
* Routes live in the main table only. Policy-routing tables, multipath nexthops, default routes and
  dynamic routing protocols are out of scope (use your routing daemon for those).

## When things go wrong

| Symptom | Cause | Fix |
|---|---|---|
| `Permission denied` / `Operation not permitted` from `ip route`, exit `4` | lxm (or the ssh login user) lacks `CAP_NET_ADMIN` | Run lxm as root / with that capability, or declare `hosts[member]: ssh://root@…`. |
| `the iproute2 package is not installed or 'ip' is not on PATH`, exit `4` | Missing `ip` on the member | Install `iproute2` there. |
| `iproute2 on this host is too old to print JSON route tables`, exit `4` | `ip -j route show` unsupported | Install a modern iproute2 on that member. |
| `ssh could not authenticate non-interactively`, exit `4` | `BatchMode=yes` cannot prompt; no key or `known_hosts` entry | Set up key auth and a `known_hosts` entry for `<user>@<host>`; test `ssh -o BatchMode=yes <target> true`. |
| `ssh could not reach the member`, exit `4` | sshd down / wrong address or port | Fix the transport under `hosts:`. |
| `refusing to hijack a foreign route`, exit `3` | A foreign/connected route exists on a declared destination | Remove it, or set `override: true` on the entry. |
| `cannot decide whether host-route member "<m>" is this host`, exit `3` | The provider endpoint is remote/`--target` is set, so the daemon's member name is not this machine | Declare the member explicitly under `hosts:` (`ssh://…`, or `local` when lxm really runs there). |
| `hosts: "<m>" is declared local, but this machine is cluster member "<n>"`, exit `3` | A `local` transport was declared for a member but lxm runs on a different member (or a non-member host) | Either run lxm on the member named in `hosts:` with a local, untargeted daemon, or declare `hosts[<m>]: ssh://root@<address>` (issue #51). |
| `member "<m>" is not a member of the cluster`, exit `3` | Typo or a provider that is not clustered | Fix the member name, or drop `member:`. |
| `requires a clustered provider`, exit `3` | `vswitches[].member` on a standalone host | Remove `member:` or connect to the cluster. |
| Routed segment unreachable though the route exists | IPv4/IPv6 forwarding disabled or an instance is on the wrong member | Enable forwarding (`net.ipv4.ip_forward=1`), and place the instance on the segment's home member. |
| Re-home plan fails with re-create instructions | A stale override on the new home; the destroyed connected route is not restored | Re-create the Incus network on the new home, or remove the stale override manually, then apply. |
| Stale `proto 88` route survives after deleting a declaration | The whole `host_routes:` block was removed, or the member left `members:` scope (plane disabled or member unobserved) | Keep the block with `members: [<member>]` and no entries, apply, then remove the block. |
| `apply` exits `4` after mutating routes | Post-apply verification failed (foreign route survives or managed route missing); changes were rolled back best-effort | Read `route_results[].error` / the apply error text; remove the conflicting route or fix the transport, then re-apply. |

## Next steps

* [Configuring Networking](configure-networking.md) — virtual switches, ACL policy and the
  member-homed segment model.
* [Manifest Reference: host routes](../reference/manifest.md#host-routes-host_routes) — every field.
* [Results & Exit Codes: route plane](../reference/results-and-exit-codes.md#route-plane-fields) —
  JSON fields and `jq` gates.
* [Troubleshooting](../troubleshooting.md#cross-host-traffic-is-black-holed) — black-holed traffic,
  forwarding and conflict diagnosis.
