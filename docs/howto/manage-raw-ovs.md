# Managing raw Open vSwitch bridges

This guide shows you how to let lxm own an Open vSwitch bridge outright: its OpenFlow flows, routed
internal ports, SPAN mirrors, per-port policing and NetFlow/sFlow exporters — features Incus does
not expose. You declare the desired bridge in a manifest, preview it with `lxm ovs plan`, and lxm
keeps only the objects it created under control. Everything else on the switch is reported and left
alone.

!!! warning "One owner per bridge"

    A bridge must be **either** Incus-managed (`vswitches:` with `driver: openvswitch`) **or**
    lxm-managed (`ovs.bridges[]`) — never both. Two controllers on one switch cause silent drift;
    lxm refuses a manifest that declares both. Do not add `ovs:` state to a bridge you created with
    `incus network create`.

!!! warning "Raw OVS means you own the policy"

    Incus ACLs attached to an OVS bridge are compiled but **not enforced** (the rules appear in
    `nft list ruleset` and silently do nothing). On an OVS bridge managed through `ovs:`, write the
    policy yourself as OpenFlow flows. If you need Incus ACLs to enforce, use a native bridge
    instead. lxm never touches flows outside its own cookie range: a foreign flow is reported in
    `lxm ovs plan` and is never modified or deleted.

## Prerequisites

* lxm installed ([Installation](../getting-started/installation.md))
* Open vSwitch installed on every target host (`apt install openvswitch-switch`), with
  `ovs-vsctl`, `ovs-ofctl`, `ovs-dpctl`/`ovs-appctl` (used by `status`/`doctor`) and `ip` on `PATH`
* Permission on the target host to talk to the OVS database and configure interfaces — lxm never
  injects `sudo`, so run it as a user that can open `/var/run/openvswitch/db.sock` or declare a
  privileged transport (`ssh://root@…`) in `ovs.hosts`
* For remote hosts: key-based ssh access that works non-interactively (lxm uses
  `BatchMode=yes`, so a key or host-key prompt fails the command instead of hanging)
* [Authoring Manifests](author-manifests.md) — in particular the `include:`/`base: true` pattern

## 1. Declare the OVS state in a base manifest

Raw OVS state is fleet-scoped: declare it once in a `_base.yaml` next to `user:`/`wait:`, then
include the base from your instance manifests. A complete, compile-checked example lives in
[`docs/examples/ovs/_base.yaml`](../examples/ovs/_base.yaml).

```yaml
schema: lxm/config/v2
base: true
user: ubuntu

ovs:
  cookie_prefix: "0x6c78"   # default; only change it if two lxm instances share one switch
  hosts:
    lab: local              # or: ssh://ops@ovs-lab.example:22
  bridges:
    - name: lxm-lab0
      member: lab
      fail_mode: secure
      datapath_id: "00000000000000a1"

      flows:
        - id: drop-icmp
          priority: 100
          match: { icmp: true }
          actions: [ drop ]
        - id: deny-ssh
          priority: 95
          match: { ip_proto: 6, tcp_dst: 22 }
          actions: [ drop ]
        - id: default-normal
          priority: 10
          match: {}
          actions: [ normal ]

      l3_ports:
        - name: r1
          ipv4: 10.90.1.1/24
        - name: r2
          ipv4: 10.90.2.1/24

      mirrors:
        - name: span0
          select_all: true
          output_port: r2

      qos:
        - port: r1
          ingress_policing_rate: 1000
          ingress_policing_burst: 100

      netflow:
        targets: ["10.0.0.5:2055"]
      sflow:
        targets: ["10.0.0.5:6343"]
        sampling: 400
```

The fields that matter most:

* **`flows[].id`** is the stable identity of a flow. lxm turns it into a cookie; changing the
  actions or match under the same `id` is an update of that flow, not a new flow plus an orphan.
* **`member`** names a key under `ovs.hosts`; omit it for the local host.
* **`fail_mode`** and **`datapath_id`** are fixed when the bridge is created. Changing them later is
  a plan error — recreate the bridge outside lxm to change them.
* **`l3_ports[]`** creates OVS internal ports that become routed host interfaces. `mirrors[]` and
  `qos[]` may reference those ports by name.
* **`mirrors[].output_port`** must already be attached to the bridge or be one of the declared
  `l3_ports[]` names.

!!! note

    `ovs.hosts:` is the OVS-local transport form. The general fleet transport registry is the
    top-level [`hosts:`](../reference/manifest.md#host-transports-hosts); OVS resolves a missing `ovs.hosts` key
    through it (a key must not have two conflicting targets).

    `l3_ports[]` creates an OVS **interface** on the local switch; it does not create kernel
    **routes**. If you need a route to another subnet or host, use
    [`host_routes:`](../reference/manifest.md#host-routes-host_routes) (or a member-homed vswitch
    segment) — see [Managing host routes](manage-host-routes.md).

Then include the base from an instance manifest:

```yaml
schema: lxm/config/v2
include:
  - _base.yaml
name: ovs-leaf-01
status: present
state: running
image: ubuntu:22.04
user: ubuntu
sudo: false
inject_ssh_keys: false
networks:
  - name: eth0
    parent: lxdbr0
```

!!! tip "Every bridge needs a `member` unless lxm runs on the OVS node"

    `ovs.hosts` names logical OVS nodes, and `bridges[].member` selects one. With `member` omitted
    the bridge is planned and applied against **the machine lxm itself runs on** — correct only when
    that is the OVS node (as in the `lab: local` example). On the usual setup (lxm on a management
    host, OVS on the cluster nodes) set `member:` to the real node, otherwise the plan fails with a
    confusing "host local" error. Note that a `member` must already be declared under `ovs.hosts`;
    `lxm ovs plan --hosts NAME=TARGET` can then retarget that name for one run without editing the
    manifest.

## 2. Check the host before changing anything

`lxm ovs status` probes each OVS host and classifies every bridge by ownership. Without `--hosts`
it checks the local machine:

```console
$ lxm ovs status
Raw OVS status:
  [OK]   local (local): ovs-vsctl (Open vSwitch) 3.7.1
         datapath: system@ovs-system
         datapath types: netdev, system
         datapath capabilities: max_meter, ct_state, ct_zone
         conntrack: yes
         bridges:
           lxm-lab0 [lxm-managed fail_mode=secure datapath_id=00000000000000a1]
           incusbr0 [unmanaged] — not marked lxm-managed; ownership cannot be determined from OVS alone (may be Incus-managed)
```

!!! note "Illustrative output"

    The transcript above is illustrative: this feature was developed on a host without Open
    vSwitch. Your version string, datapath names and capabilities will differ; the **shape** is
    what `lxm ovs status` prints.

Key readings:

* `conntrack: yes` means the datapath can enforce stateful (`ct_state`) flows.
* `[lxm-managed]` means the bridge carries lxm's ownership marker; `[unmanaged]` means it does not.
  OVS cannot tell whether an unmanaged bridge belongs to Incus — verify before declaring it.
* `[SKIP]` with an error means lxm could not reach that host or `ovs-vsctl` is missing (exit code
  `4`). A reachable host and an unreachable host can be mixed; the command still reports both.

To check remote hosts before any manifest exists, pass `--hosts` (repeatable):

```console
$ lxm ovs status --hosts lab=ssh://ops@ovs-lab.example:22
```

## 3. Preview the reconciliation

`lxm ovs plan` loads your manifests, observes the live switches, and prints what it would do. It
never changes anything, so it is safe to run at any time:

```console
$ lxm ovs plan docs/examples/ovs/
Raw OVS plan: 6 change(s), 6 step(s)
  * reconcile_l3 lxm-lab0 (member lab): ports=+2 ~0 addrs=2 routes=1
  * reconcile_flows lxm-lab0 (member lab): add=3 update=0 orphaned=0 foreign=0
  * reconcile_mirrors lxm-lab0 (member lab): create=1 update=0 foreign=0
  * reconcile_qos lxm-lab0 (member lab): set=1
  * reconcile_netflow lxm-lab0 (member lab): create targets=10.0.0.5:2055
  * reconcile_sflow lxm-lab0 (member lab): create targets=10.0.0.5:6343
```

!!! note "Illustrative output"

    This transcript is illustrative (no OVS daemon was available while the feature was developed).
    The step kinds, ordering and counts are produced by the shipped plan logic.

Reading the plan:

* `*` marks a step that will change live state; `-` marks an observation that only carries warnings
  (for example a foreign flow or an unmarked bridge) and is never applied.
* `add=3 update=0 orphaned=0 foreign=0` is the flow summary for the bridge: three flows to install,
  none changed, none orphaned, no foreign flows seen. A foreign flow would make the line read
  `foreign=N` and add a warning:

  ```
  warning: 2 foreign flow(s) on bridge lxm-lab0 are outside the lxm cookie range and were left untouched
  ```

* Steps run in a fixed order: bridge first, then L3 ports and addresses, then flows, then mirrors,
  QoS and telemetry. `lxm ovs plan --format json` emits the same steps inside the standard result
  document under `plan.ovs_steps`; observation steps carry `"changed": false` and must not be
  applied.
* `--hosts NAME=TARGET` overrides an `ovs.hosts` target for this run (same NAME key as
  `lxm ovs status`), e.g. `lxm ovs plan . --hosts lab=ssh://root@10.30.1.10` when the lab node moved
  or needs a privileged transport.

## 4. Apply

`lxm apply` runs the raw-OVS steps as part of its normal reconciliation, **before** the network and
instance phases: create the bridge, add its internal ports and addresses, install flows, attach
mirrors, set policing, configure exporters. A failure in a raw-OVS step aborts the apply before any
instance is touched, and a re-apply against a reconciled switch changes nothing.

!!! note "Apply output is illustrative"

    The apply transcript is not shown verbatim here because this feature was developed on a host
    without an OVS daemon; run `lxm ovs plan` first and inspect the steps before applying.

```console
$ lxm apply docs/examples/ovs/
...
```

## Verify

After applying, confirm ownership and the installed flows directly on the host:

```console
$ lxm ovs status
Raw OVS status:
  [OK]   local (local): ovs-vsctl (Open vSwitch) 3.7.1
         ...
         bridges:
           lxm-lab0 [lxm-managed fail_mode=secure datapath_id=00000000000000a1]

$ sudo ovs-ofctl dump-flows lxm-lab0
 cookie=0x6c780000ca9721b5, duration=12.3s, table=0, n_packets=0, n_bytes=0, priority=100,icmp actions=drop
 cookie=0x6c7800006da59c4b, duration=12.3s, table=0, n_packets=0, n_bytes=0, priority=95,tcp,tp_dst=22 actions=drop
 cookie=0x6c780000bd23a2b5, duration=12.3s, table=0, n_packets=14, n_bytes=1176, priority=10 actions=NORMAL
```

!!! note "Illustrative output"

    The `dump-flows` transcript is illustrative. The cookies are the real ones lxm computes for
    those flow ids (`deny-ssh` → `0x6c7800006da59c4b`, `default-normal` →
    `0x6c780000bd23a2b5`, `drop-icmp` → `0x6c780000ca9721b5`); the counters are volatile.

Every flow lxm owns has a cookie starting with `0x6c78` (`cookie_prefix`). Flows with any other
cookie belong to someone else and lxm will never change or delete them.

## When things go wrong

| Symptom (exit code) | Cause | Fix |
|---|---|---|
| `ovs bridge "x" is declared by both ovs.bridges[] … and vswitches[] with driver: openvswitch` (`3`) | The ownership invariant was violated | Remove one declaration. A bridge is Incus-managed **or** lxm-managed. |
| `bridge "x": fail_mode is immutable after creation` (`3`) | `fail_mode`/`datapath_id` changed for an existing bridge | Recreate the bridge outside lxm, or revert the manifest. |
| `flow ids "a" and "b" compile to the same cookie` (`3`) | Two flow ids on one bridge hash to the same `crc32` | Rename one flow `id`, or change `cookie_prefix`. |
| `mirror "m": output_port "p" is not attached to the bridge and is not a declared l3 port` (`3`) | A mirror references a port that does not exist | Declare the port under `l3_ports[]` or attach the physical port first. |
| `ovs command failed … ovs-vsctl: executable file not found in $PATH` (`4`) | OVS is not installed on the target host — or `bridges[].member` is missing and this is the *local* host | Fix the hint in the error: install `openvswitch-switch` on the host, or set `bridges[].member` to the node that runs OVS. |
| `ovs command failed … database connection failed (Permission denied)` (`4`) | The OVS database socket is not readable by your user (lxm never injects `sudo`) | Run as a user allowed to open `/var/run/openvswitch/db.sock`, grant that access, or use a privileged transport (`ssh://root@…`) in `ovs.hosts`. The error message states these options. |
| `ovs command failed on host "lab" … ssh: … Connection refused` (`4`) | Remote transport is not reachable (or the key prompts) | Check the `ovs.hosts` target and that `ssh -o BatchMode=yes` works. |
| Warning: `bridge "x" exists and is not marked lxm-managed; it may be owned by Incus` | You declared a bridge lxm did not create | Verify who owns it. If Incus created it, use a different name — do not dual-manage. |
| Warning: `N foreign flow(s) … left untouched` | Another controller installed flows on the bridge | Expected and safe: lxm never touches them. Give the other controller a different cookie tag. |
| Warning: `internal port "p" on bridge "x" is not declared; left in place (lxm never deletes undeclared OVS ports — delete it manually or pass --quiet-warnings)` | An internal port exists that the manifest no longer declares | lxm never deletes it. Delete it manually, add it back to `l3_ports[]`, or pass `--quiet-warnings` to hide the recurring text warning (JSON keeps it). |

The same never-delete warnings cover undeclared mirrors, QoS policing, NetFlow/sFlow telemetry and
lxm-managed bridges. They recur on every plan/apply until you resolve them; `--quiet-warnings`
suppresses the text lines only, and `lxm plan --format json` still lists them in `warnings`.

Exit codes follow the standard catalogue: `2` usage, `3` config/plan error, `4` provider/transport
error, `5` manifest target not found ([Results & Exit Codes](../reference/results-and-exit-codes.md)).

## Next steps

* [`docs/examples/ovs/_base.yaml`](../examples/ovs/_base.yaml) — the complete example fleet used by this guide (`ovs-leaf-01.yaml` sits beside it).
* The provider's authoritative specification is `OVS-SPEC.md` in the repository root: cookie layout,
  canonicalisation rules, the full reconciliation matrix, transport contract and the verification
  status.
* [Configuring Networking](configure-networking.md) — when Incus should own the network and its
  ACLs instead.
* [Diagnose with Doctor](diagnose-with-doctor.md) — host-level diagnostics alongside `lxm ovs
  status`.
